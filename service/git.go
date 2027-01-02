package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	gitStatusMaxFiles   = 5000
	gitStatusMaxBytes   = 8 << 20
	gitDiffMaxBytes     = 1 << 20
	gitShowMaxBytes     = 1 << 20
	gitHunkRemovedLines = 200
	gitReadTimeout      = 20 * time.Second
	gitBusyRetries      = 2
)

var (
	errNotARepo   = errors.New("not a git repository")
	errGitTooBig  = errors.New("git output too large")
	gitRevPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/~^@{}:-]{0,199}$`)
	hunkHeader    = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)
)

// gitHost serves the read-only /git routes over the real git CLI, run as the caller's account like /fs.
type gitHost struct {
	fs      *fsHost
	mu      sync.Mutex
	repos   map[string]*gitRepo
	watches *gitWatches
	// onSwitch, when set, hears the root of a repository whose branch was just switched.
	onSwitch func(root string)
}

// gitRepo is the per-root state that lets a burst of status requests share one git run.
type gitRepo struct {
	gen    uint64
	flight *gitFlight
}

type gitFlight struct {
	gen uint64
	// who is the account the run is made as; only a request as the same account joins it.
	who  string
	done chan struct{}
	res  *gitStatus
	err  error
}

// gitFile is one changed path in GET /git/status. Index and Worktree are one of M A D R C T U ? . where
// "." means unchanged; Path and RenamedFrom are relative to the repo root.
type gitFile struct {
	Path        string `json:"path"`
	Index       string `json:"index"`
	Worktree    string `json:"worktree"`
	RenamedFrom string `json:"renamed_from,omitempty"`
}

// gitStatus is the GET /git/status answer for a path inside a repository.
type gitStatus struct {
	Root         string    `json:"root"`
	Branch       string    `json:"branch,omitempty"`
	Head         string    `json:"head,omitempty"`
	Upstream     string    `json:"upstream,omitempty"`
	Ahead        int       `json:"ahead"`
	Behind       int       `json:"behind"`
	Detached     bool      `json:"detached"`
	State        string    `json:"state"`
	Files        []gitFile `json:"files"`
	Truncated    bool      `json:"truncated"`
	WatchPartial bool      `json:"watch_partial,omitempty"`
}

// gitNoRepo is the GET /git/status answer for a path outside any repository: {"repo": null}.
type gitNoRepo struct {
	Repo *struct{} `json:"repo"`
}

// gitHunk is one changed range of the working file against HEAD. Start and Count are new-file lines;
// for kind "deleted" Count is 0 and Start is the line after which the Removed lines were.
type gitHunk struct {
	Kind     string   `json:"kind"`
	Start    int      `json:"start"`
	Count    int      `json:"count"`
	OldStart int      `json:"old_start"`
	OldCount int      `json:"old_count"`
	Removed  []string `json:"removed,omitempty"`
}

type gitHunksResponse struct {
	Path  string    `json:"path"`
	Hunks []gitHunk `json:"hunks"`
}

type gitDiffResponse struct {
	Path    string `json:"path"`
	Against string `json:"against"`
	Diff    string `json:"diff"`
}

type gitShowResponse struct {
	Path    string `json:"path"`
	Rev     string `json:"rev"`
	Content string `json:"content"`
	Size    int    `json:"size"`
}

// newGitHost returns the git API over f's host and change bus.
func newGitHost(f *fsHost) *gitHost {
	g := &gitHost{fs: f, repos: map[string]*gitRepo{}}
	g.watches = newGitWatches(g)
	return g
}

// register mounts the /git routes on mux, each run as the account its caller names (asCaller).
func (g *gitHost) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /git/status", g.fs.asCaller(g.handleStatus))
	mux.HandleFunc("GET /git/hunks", g.fs.asCaller(g.handleHunks))
	mux.HandleFunc("GET /git/diff", g.fs.asCaller(g.handleDiff))
	mux.HandleFunc("GET /git/show", g.fs.asCaller(g.handleShow))
	g.registerWrites(mux)
}

// locate resolves raw (an absolute path or file:/// URL) inside the owner's home and walks up to the
// directory holding .git. root is "" when the path is in no repository, which costs no process.
func (g *gitHost) locate(raw string) (abs, root string, err error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "file://") {
		u, perr := url.Parse(raw)
		if perr != nil || u.Path == "" {
			return "", "", fmt.Errorf("%w: bad file URL", errInvalidPath)
		}
		raw = u.Path
	}
	abs, err = g.fs.host.resolveHomePath(raw, false, false)
	if err != nil {
		return "", "", err
	}
	dir := abs
	if info, serr := os.Stat(abs); serr != nil || !info.IsDir() {
		dir = filepath.Dir(abs)
	}
	for pathUnderPrefix(dir, g.fs.host.ownerHome) {
		if _, serr := os.Lstat(filepath.Join(dir, ".git")); serr == nil {
			return abs, dir, nil
		}
		if dir == g.fs.host.ownerHome {
			break
		}
		dir = filepath.Dir(dir)
	}
	return abs, "", nil
}

// gitTarget answers the request's path query as a root and a root-relative file, or writes the error.
func (g *gitHost) gitTarget(w http.ResponseWriter, r *http.Request) (root, rel string, ok bool) {
	abs, root, err := g.locate(r.URL.Query().Get("path"))
	if err != nil {
		writePathError(w, r, err)
		return "", "", false
	}
	if root == "" {
		writeError(w, r, http.StatusNotFound, CodeNotARepo, "not a git repository")
		return "", "", false
	}
	rel, err = filepath.Rel(root, abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "path must be a file inside the repository")
		return "", "", false
	}
	return root, rel, true
}

type limitBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
	stop func()
}

func (l *limitBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); len(p) <= room {
		l.buf.Write(p)
		return len(p), nil
	} else if room > 0 {
		l.buf.Write(p[:room])
	}
	if !l.over {
		l.over = true
		l.stop()
	}
	return len(p), nil
}

var gitURLSecret = regexp.MustCompile(`://[^/@\s]+@`)

// runGit runs a read-only git command in root as the account in ctx (callerAccount) and returns
// stdout; output past max is errGitTooBig. Hooks, fsmonitor and optional locks are off, paths are
// literal, and the process group is killed on timeout. safe.directory names root, per invocation,
// so a repository another account owns can be read without editing any git config.
func (g *gitHost) runGit(ctx context.Context, root string, max int, args ...string) ([]byte, error) {
	full := append([]string{
		"--no-optional-locks", "--literal-pathspecs",
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "safe.directory=" + root,
		"-c", "color.ui=false", "-c", "core.quotepath=off",
	}, args...)
	var lastErr error
	for attempt := 0; attempt <= gitBusyRetries; attempt++ {
		out, err := g.runGitOnce(ctx, root, max, full)
		if err == nil || !strings.Contains(err.Error(), ".lock") {
			return out, err
		}
		lastErr = err
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func (g *gitHost) runGitOnce(ctx context.Context, root string, max int, args []string) ([]byte, error) {
	cmd := g.fs.host.command("git", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "HOME="+g.fs.host.ownerHome, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=0", "LC_ALL=C")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	kill := func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	stdout := &limitBuffer{max: max, stop: kill}
	stderr := &limitBuffer{max: 8 << 10, stop: func() {}}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			kill()
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	switch {
	case stdout.over:
		return nil, errGitTooBig
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, errors.New(gitURLSecret.ReplaceAllString(strings.TrimSpace(stderr.buf.String()), "://"))
	}
	return stdout.buf.Bytes(), nil
}

// writeGitError maps a git failure to a typed response.
func writeGitError(w http.ResponseWriter, r *http.Request, err error) {
	msg := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, r, http.StatusGatewayTimeout, CodeCommandTimeout, "git timed out")
	case errors.Is(err, context.Canceled):
	case errors.Is(err, errGitTooBig):
		writeError(w, r, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "git output too large")
	case strings.Contains(msg, "not a git repository"):
		writeError(w, r, http.StatusNotFound, CodeNotARepo, "not a git repository")
	case strings.Contains(msg, ".lock"):
		writeError(w, r, http.StatusConflict, CodeGitBusy, msg)
	case strings.Contains(msg, "does not exist in") || strings.Contains(msg, "exists on disk, but not in") ||
		strings.Contains(msg, "unknown revision") || strings.Contains(msg, "bad revision") || strings.Contains(msg, "invalid object name"):
		writeError(w, r, http.StatusNotFound, CodeNotFound, msg)
	default:
		writeError(w, r, http.StatusInternalServerError, CodeInternal, msg)
	}
}

func (g *gitHost) repo(root string) *gitRepo {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.repos[root] == nil {
		g.repos[root] = &gitRepo{}
	}
	return g.repos[root]
}

// invalidate marks root changed, so a status request that arrives next starts a new git run
// instead of joining one that began before the change.
func (g *gitHost) invalidate(root string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if rp := g.repos[root]; rp != nil {
		rp.gen++
	}
}

// status returns root's status, sharing one git run among requests made as one account while no
// change was seen.
func (g *gitHost) status(ctx context.Context, root string) (*gitStatus, error) {
	rp := g.repo(root)
	a := g.fs.host.callerAccount(ctx)
	g.mu.Lock()
	f := rp.flight
	if f == nil || f.gen != rp.gen || f.who != a.name {
		f = &gitFlight{gen: rp.gen, who: a.name, done: make(chan struct{})}
		rp.flight = f
		go func() {
			rctx, cancel := context.WithTimeout(context.WithValue(context.Background(), accountKey{}, a), gitReadTimeout)
			defer cancel()
			f.res, f.err = g.readStatus(rctx, root)
			close(f.done)
		}()
	}
	g.mu.Unlock()
	select {
	case <-f.done:
		return f.res, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (g *gitHost) readStatus(ctx context.Context, root string) (*gitStatus, error) {
	out, err := g.runGit(ctx, root, gitStatusMaxBytes, "status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all")
	truncated := false
	if errors.Is(err, errGitTooBig) {
		truncated = true
	} else if err != nil {
		return nil, err
	}
	st := &gitStatus{Root: root, State: gitRepoState(root), Files: []gitFile{}, Truncated: truncated}
	parts := strings.Split(string(out), "\x00")
	for i := 0; i < len(parts); i++ {
		line := parts[i]
		switch {
		case strings.HasPrefix(line, "# branch.oid "):
			if v := strings.TrimPrefix(line, "# branch.oid "); v != "(initial)" {
				st.Head = v
			}
		case strings.HasPrefix(line, "# branch.head "):
			if v := strings.TrimPrefix(line, "# branch.head "); v == "(detached)" {
				st.Detached = true
			} else {
				st.Branch = v
			}
		case strings.HasPrefix(line, "# branch.upstream "):
			st.Upstream = strings.TrimPrefix(line, "# branch.upstream ")
		case strings.HasPrefix(line, "# branch.ab "):
			fmt.Sscanf(strings.TrimPrefix(line, "# branch.ab "), "+%d -%d", &st.Ahead, &st.Behind)
		case strings.HasPrefix(line, "1 ") || strings.HasPrefix(line, "2 ") || strings.HasPrefix(line, "u ") || strings.HasPrefix(line, "? "):
			var file gitFile
			switch line[0] {
			case '?':
				file = gitFile{Path: line[2:], Index: "?", Worktree: "?"}
			case '1':
				f := strings.SplitN(line, " ", 9)
				if len(f) == 9 {
					file = gitFile{Path: f[8], Index: f[1][:1], Worktree: f[1][1:]}
				}
			case '2':
				f := strings.SplitN(line, " ", 10)
				if len(f) == 10 {
					file = gitFile{Path: f[9], Index: f[1][:1], Worktree: f[1][1:]}
					if i+1 < len(parts) {
						i++
						file.RenamedFrom = parts[i]
					}
				}
			case 'u':
				f := strings.SplitN(line, " ", 11)
				if len(f) == 11 {
					file = gitFile{Path: f[10], Index: "U", Worktree: "U"}
				}
			}
			if file.Path == "" {
				continue
			}
			if len(st.Files) >= gitStatusMaxFiles {
				st.Truncated = true
				continue
			}
			st.Files = append(st.Files, file)
		}
	}
	return st, nil
}

// gitRepoState reports an operation in progress from the files git leaves in its directory.
func gitRepoState(root string) string {
	dir := gitDirOf(root)
	for _, c := range []struct{ name, state string }{
		{"rebase-merge", "rebase"}, {"rebase-apply", "rebase"}, {"MERGE_HEAD", "merge"},
		{"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"}, {"BISECT_LOG", "bisect"},
	} {
		if _, err := os.Lstat(filepath.Join(dir, c.name)); err == nil {
			return c.state
		}
	}
	return "none"
}

// gitDirOf returns root's git directory, following the "gitdir:" file of a worktree or submodule.
func gitDirOf(root string) string {
	dot := filepath.Join(root, ".git")
	if info, err := os.Stat(dot); err != nil || info.IsDir() {
		return dot
	}
	raw, err := os.ReadFile(dot)
	if err != nil {
		return dot
	}
	dir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(raw)), "gitdir:"))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	return dir
}

// handleStatus is GET /git/status?path=: the repository holding path, or {"repo": null}.
func (g *gitHost) handleStatus(w http.ResponseWriter, r *http.Request) {
	_, root, err := g.locate(r.URL.Query().Get("path"))
	if err != nil {
		writePathError(w, r, err)
		return
	}
	if root == "" {
		writeJSON(w, http.StatusOK, gitNoRepo{})
		return
	}
	st, err := g.status(r.Context(), root)
	if err != nil {
		if !clientGone(r) {
			writeGitError(w, r, err)
		}
		return
	}
	out := *st
	out.WatchPartial = g.watches.ensure(root)
	writeJSON(w, http.StatusOK, out)
}

func gitAgainst(w http.ResponseWriter, r *http.Request) (string, bool) {
	against := r.URL.Query().Get("against")
	if against == "" {
		return "head", true
	}
	if against != "head" {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "against must be head")
		return "", false
	}
	return against, true
}

// fileDiff runs the zero-context or given-context diff of rel in root against HEAD. A repository
// without a commit has nothing to diff against.
func (g *gitHost) fileDiff(ctx context.Context, root, rel string, lines int) ([]byte, error) {
	out, err := g.runGit(ctx, root, gitDiffMaxBytes, "diff", "HEAD", "--no-ext-diff", "--no-textconv", "--no-color",
		"-U"+strconv.Itoa(lines), "--", rel)
	if err != nil && (strings.Contains(err.Error(), "ambiguous argument 'HEAD'") || strings.Contains(err.Error(), "bad revision 'HEAD'")) {
		return nil, nil
	}
	return out, err
}

// handleDiff is GET /git/diff?path=&against=head&context=: the unified diff of a tracked file.
func (g *gitHost) handleDiff(w http.ResponseWriter, r *http.Request) {
	root, rel, ok := g.gitTarget(w, r)
	if !ok {
		return
	}
	against, ok := gitAgainst(w, r)
	if !ok {
		return
	}
	lines := 3
	if v := r.URL.Query().Get("context"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 1000 {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "context must be 0 to 1000")
			return
		}
		lines = n
	}
	ctx, cancel := gitCtx(r)
	defer cancel()
	out, err := g.fileDiff(ctx, root, rel, lines)
	if errors.Is(err, errGitTooBig) {
		writeError(w, r, http.StatusRequestEntityTooLarge, CodeDiffTooLarge, "diff too large")
		return
	}
	if err != nil {
		writeGitError(w, r, err)
		return
	}
	if bytes.Contains(out, []byte("\nBinary files ")) || bytes.HasPrefix(out, []byte("Binary files ")) || bytes.Contains(out, []byte("\nGIT binary patch")) {
		writeError(w, r, http.StatusUnsupportedMediaType, CodeBinaryFile, "binary file")
		return
	}
	writeJSON(w, http.StatusOK, gitDiffResponse{Path: rel, Against: against, Diff: string(out)})
}

// handleHunks is GET /git/hunks?path=&against=head: the changed line ranges of a tracked file.
func (g *gitHost) handleHunks(w http.ResponseWriter, r *http.Request) {
	root, rel, ok := g.gitTarget(w, r)
	if !ok {
		return
	}
	if _, ok := gitAgainst(w, r); !ok {
		return
	}
	ctx, cancel := gitCtx(r)
	defer cancel()
	out, err := g.fileDiff(ctx, root, rel, 0)
	if errors.Is(err, errGitTooBig) {
		writeError(w, r, http.StatusRequestEntityTooLarge, CodeDiffTooLarge, "diff too large")
		return
	}
	if err != nil {
		writeGitError(w, r, err)
		return
	}
	if bytes.Contains(out, []byte("\nBinary files ")) || bytes.HasPrefix(out, []byte("Binary files ")) {
		writeError(w, r, http.StatusUnsupportedMediaType, CodeBinaryFile, "binary file")
		return
	}
	writeJSON(w, http.StatusOK, gitHunksResponse{Path: rel, Hunks: parseHunks(string(out))})
}

// parseHunks reads a zero-context unified diff into line ranges, keeping the removed text of each.
func parseHunks(diff string) []gitHunk {
	hunks := []gitHunk{}
	for _, line := range strings.Split(diff, "\n") {
		if m := hunkHeader.FindStringSubmatch(line); m != nil {
			h := gitHunk{OldStart: atoiOr(m[1], 0), OldCount: atoiOr(m[2], 1), Start: atoiOr(m[3], 0), Count: atoiOr(m[4], 1)}
			switch {
			case h.OldCount == 0:
				h.Kind = "added"
			case h.Count == 0:
				h.Kind = "deleted"
			default:
				h.Kind = "modified"
			}
			hunks = append(hunks, h)
			continue
		}
		if n := len(hunks); n > 0 && strings.HasPrefix(line, "-") && len(hunks[n-1].Removed) < gitHunkRemovedLines {
			hunks[n-1].Removed = append(hunks[n-1].Removed, line[1:])
		}
	}
	return hunks
}

func atoiOr(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// handleShow is GET /git/show?path=&rev=: the file's content at rev (default HEAD).
func (g *gitHost) handleShow(w http.ResponseWriter, r *http.Request) {
	root, rel, ok := g.gitTarget(w, r)
	if !ok {
		return
	}
	rev := r.URL.Query().Get("rev")
	if rev == "" {
		rev = "HEAD"
	}
	if !gitRevPattern.MatchString(rev) || strings.Contains(rev, "..") {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid rev")
		return
	}
	ctx, cancel := gitCtx(r)
	defer cancel()
	out, err := g.runGit(ctx, root, gitShowMaxBytes, "show", "--no-textconv", rev+":"+filepath.ToSlash(rel))
	if err != nil {
		writeGitError(w, r, err)
		return
	}
	if bytes.IndexByte(out[:min(len(out), 8000)], 0) >= 0 {
		writeError(w, r, http.StatusUnsupportedMediaType, CodeBinaryFile, "binary file")
		return
	}
	writeJSON(w, http.StatusOK, gitShowResponse{Path: rel, Rev: rev, Content: string(out), Size: len(out)})
}

func gitCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), gitReadTimeout)
}
