package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	gitSwitchTimeout  = 90 * time.Second
	gitBranchesMax    = 2000
	gitBranchesBytes  = 1 << 20
	gitPatchMaxBytes  = 1 << 20
	gitConfigMaxBytes = 1 << 20
	gitRefusalBytes   = 4 << 10
)

// errGitLayout is a repository the sealed runner does not take: its git directory is not a plain
// folder, or its config names a format extension the sealed config does not carry.
var errGitLayout = errors.New("unsupported repository layout")

// sealedCommon are the entries of a repository's git directory that a sealed run reaches through
// links: the object store, the refs and their logs, and the data-only info folder. Its config and
// hooks are not among them.
var sealedCommon = []string{"objects", "refs", "packed-refs", "info", "logs", "shallow", "reftable"}

// sealedKeys are the config keys a sealed run keeps from the repository's own config, by section
// and name; none of them names a program. remote and branch carry only what tracking reads.
var sealedKeys = map[string]map[string]bool{
	"core": {
		"repositoryformatversion": true, "filemode": true, "ignorecase": true, "precomposeunicode": true, "symlinks": true,
		"autocrlf": true, "eol": true, "safecrlf": true, "sparsecheckout": true, "sparsecheckoutcone": true,
	},
	"extensions": {"objectformat": true, "refstorage": true},
	"remote":     {"url": true, "fetch": true},
	"branch":     {"remote": true, "merge": true, "rebase": true},
	"user":       {"name": true, "email": true},
}

// gitBranch is one branch in GET /git/branches. Upstream, Ahead and Behind are a local branch's;
// At is the commit time in Unix seconds.
type gitBranch struct {
	Name     string `json:"name"`
	Head     string `json:"head"`
	Upstream string `json:"upstream,omitempty"`
	Ahead    int    `json:"ahead,omitempty"`
	Behind   int    `json:"behind,omitempty"`
	At       int64  `json:"at"`
}

// gitBranchesResponse is GET /git/branches: the local and remote-tracking branches, newest commit
// first. Current is empty while HEAD is detached.
type gitBranchesResponse struct {
	Root      string      `json:"root"`
	Current   string      `json:"current"`
	Local     []gitBranch `json:"local"`
	Remote    []gitBranch `json:"remote"`
	Truncated bool        `json:"truncated"`
}

// gitSwitchRequest is POST /git/switch. Branch is a name from GET /git/branches; Remote says it
// is one of the remote-tracking ones.
type gitSwitchRequest struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Remote bool   `json:"remote,omitempty"`
}

type gitSwitchResponse struct {
	Root   string `json:"root"`
	Branch string `json:"branch"`
}

// gitStaging is a file's two unified diffs: Unstaged is the index against the working file and
// Staged is HEAD against the index. Rev names the pair; POST /git/stage takes it back.
type gitStaging struct {
	Path     string `json:"path"`
	Rev      string `json:"rev"`
	Unstaged string `json:"unstaged"`
	Staged   string `json:"staged"`
}

// gitStageRequest is POST /git/stage: Patch is applied to the index, or taken out of it with
// Reverse. It is made of hunks of the diff Rev named (Unstaged, or Staged with Reverse).
type gitStageRequest struct {
	Path    string `json:"path"`
	Rev     string `json:"rev"`
	Patch   string `json:"patch"`
	Reverse bool   `json:"reverse,omitempty"`
}

// registerWrites mounts the routes that read and change a repository through the sealed runner.
// None is in boxRoutes: they are the owner's.
func (g *gitHost) registerWrites(mux *http.ServeMux) {
	mux.HandleFunc("GET /git/branches", g.fs.asCaller(g.handleBranches))
	mux.HandleFunc("POST /git/switch", g.fs.asCaller(g.handleSwitch))
	mux.HandleFunc("GET /git/staging", g.fs.asCaller(g.handleStaging))
	mux.HandleFunc("POST /git/stage", g.fs.asCaller(g.handleStage))
}

// sealedConfig is the config a sealed run reads in place of the repository's own: the sealedKeys
// of raw (the output of git config --list -z) and the identity, written out afresh.
func sealedConfig(raw []byte, identity map[string]string) (string, error) {
	type section struct {
		name, sub string
		lines     []string
	}
	var order []*section
	byName := map[string]*section{}
	add := func(name, sub, key, value string) {
		id := name + "\x00" + sub
		if byName[id] == nil {
			byName[id] = &section{name: name, sub: sub}
			order = append(order, byName[id])
		}
		byName[id].lines = append(byName[id].lines, "\t"+key+" = "+quoteConfig(value))
	}
	seen := map[string]bool{}
	for _, entry := range bytes.Split(raw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		full, value, _ := strings.Cut(string(entry), "\n")
		first, last := strings.Index(full, "."), strings.LastIndex(full, ".")
		if first < 0 {
			continue
		}
		name, key, sub := strings.ToLower(full[:first]), strings.ToLower(full[last+1:]), ""
		if last > first {
			sub = full[first+1 : last]
		}
		if name == "extensions" && !sealedKeys[name][key] {
			return "", fmt.Errorf("%w: extension %s", errGitLayout, key)
		}
		if !sealedKeys[name][key] || strings.ContainsAny(sub, "\n\x00") {
			continue
		}
		seen[name+"."+key] = true
		add(name, sub, key, value)
	}
	for _, key := range []string{"name", "email"} {
		if v := identity[key]; v != "" && !seen["user."+key] {
			add("user", "", key, v)
		}
	}
	var b strings.Builder
	b.WriteString("[core]\n\tbare = false\n")
	for _, s := range order {
		if s.sub == "" {
			fmt.Fprintf(&b, "[%s]\n", s.name)
		} else {
			fmt.Fprintf(&b, "[%s \"%s\"]\n", s.name, strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s.sub))
		}
		b.WriteString(strings.Join(s.lines, "\n") + "\n")
	}
	return b.String(), nil
}

// quoteConfig writes value as a quoted git config value.
func quoteConfig(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`).Replace(value) + `"`
}

// sealedEnv is the environment of every git a sealed run starts: nothing of Nas's own git
// environment, no system or global config, no home to find one in, no prompt and no editor.
func sealedEnv(home string, more ...string) []string {
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			env = append(env, kv)
		}
	}
	return append(append(env,
		"HOME="+home, "XDG_CONFIG_HOME="+home, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=:", "GIT_PAGER=cat", "LC_ALL=C"), more...)
}

// execGit runs cmd as the account in ctx with stdin and returns its stdout, at most max bytes.
// The process group is killed on timeout; a failure is git's own words.
func (g *gitHost) execGit(ctx context.Context, cmd *exec.Cmd, stdin []byte, max int) ([]byte, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	g.fs.host.runAs(cmd, g.fs.host.callerAccount(ctx))
	kill := func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	stdout := &limitBuffer{max: max, stop: kill}
	stderr := &limitBuffer{max: 8 << 10, stop: func() {}}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), stdout, stderr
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

// configList reads one config file as git config --list -z prints it, following no include and
// with no repository, so nothing the file says is acted on. A file that is not there is empty.
func (g *gitHost) configList(ctx context.Context, file string) ([]byte, error) {
	if _, err := os.Stat(file); err != nil {
		return nil, nil
	}
	cmd := exec.Command("git", "config", "--file", file, "--no-includes", "--list", "-z")
	cmd.Dir, cmd.Env = os.TempDir(), sealedEnv(os.TempDir())
	return g.execGit(ctx, cmd, nil, gitConfigMaxBytes)
}

// sealed is one repository prepared for sealed runs: a private folder git is told is the common
// directory, holding a config Nas wrote and links to the repository's objects and refs.
type sealed struct {
	g      *gitHost
	root   string
	gitDir string
	dir    string
	// remotes are the names of the repository's remotes, longest first.
	remotes []string
}

// seal prepares root for sealed runs. The repository is writable by the agents' account, so a git
// that works in it as the owner must act on nothing it says: git is given GIT_COMMON_DIR, a folder
// only the caller's account can enter, whose config is the sealedKeys of the repository's config
// (read as data) and whose other entries link to the repository's objects and refs. Its own
// config, hooks and any include are therefore never read, and with them every program a
// repository can name: hooks, fsmonitor, filters (clean, smudge, process), diff and merge drivers,
// textconv, the pager, the editor, credential helpers and ssh commands. .gitattributes can still
// name a filter, but no config defines one, so it is not run. close removes the folder.
func (g *gitHost) seal(ctx context.Context, root string) (*sealed, error) {
	gitDir := filepath.Join(root, ".git")
	if info, err := os.Lstat(gitDir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%w: .git is not a folder", errGitLayout)
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "commondir")); err == nil {
		return nil, fmt.Errorf("%w: a linked worktree", errGitLayout)
	}
	raw, err := g.configList(ctx, filepath.Join(gitDir, "config"))
	if err != nil {
		return nil, err
	}
	identity := map[string]string{}
	if home := g.fs.host.callerAccount(ctx).home; home != "" {
		// The top of a person's home is theirs alone to write (see README, Owner's home), and the
		// file is read as data: only the name and address that sign the reflog are taken from it.
		global, _ := g.configList(ctx, filepath.Join(home, ".gitconfig"))
		for _, entry := range bytes.Split(global, []byte{0}) {
			key, value, _ := strings.Cut(string(entry), "\n")
			if key == "user.name" || key == "user.email" {
				identity[strings.TrimPrefix(key, "user.")] = value
			}
		}
	}
	config, err := sealedConfig(raw, identity)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "dadi-git-")
	if err != nil {
		return nil, err
	}
	s := &sealed{g: g, root: root, gitDir: gitDir, dir: dir}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(config), 0o600); err != nil {
		s.close()
		return nil, err
	}
	for _, name := range sealedCommon {
		if err := os.Symlink(filepath.Join(gitDir, name), filepath.Join(dir, name)); err != nil {
			s.close()
			return nil, err
		}
	}
	for _, entry := range bytes.Split(raw, []byte{0}) {
		key, _, _ := strings.Cut(string(entry), "\n")
		if strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".url") {
			s.remotes = append(s.remotes, key[len("remote."):len(key)-len(".url")])
		}
	}
	sort.Slice(s.remotes, func(i, j int) bool { return len(s.remotes[i]) > len(s.remotes[j]) })
	return s, nil
}

func (s *sealed) close() { _ = os.RemoveAll(s.dir) }

// run runs one git command in the sealed repository and returns its stdout.
func (s *sealed) run(ctx context.Context, stdin []byte, max int, args ...string) ([]byte, error) {
	full := append([]string{
		"--no-pager", "--literal-pathspecs",
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "safe.directory=" + s.root,
		"-c", "submodule.recurse=false", "-c", "color.ui=false", "-c", "core.quotepath=off", "-c", "advice.detachedHead=false",
	}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = s.root
	cmd.Env = sealedEnv(s.dir, "GIT_DIR="+s.gitDir, "GIT_COMMON_DIR="+s.dir, "GIT_WORK_TREE="+s.root)
	return s.g.execGit(ctx, cmd, stdin, max)
}

// track records in the repository's own config that branch follows remote's branch of the same
// name. git config edits the file as data; nothing in it is acted on.
func (s *sealed) track(ctx context.Context, branch, remote string) error {
	for key, value := range map[string]string{"remote": remote, "merge": "refs/heads/" + branch} {
		cmd := exec.Command("git", "config", "--file", filepath.Join(s.gitDir, "config"), "branch."+branch+"."+key, value)
		cmd.Dir, cmd.Env = os.TempDir(), sealedEnv(s.dir)
		if _, err := s.g.execGit(ctx, cmd, nil, 4<<10); err != nil {
			return err
		}
	}
	return nil
}

// ownerOnly refuses a request that would not work as the owner's account: what these routes
// change is his working tree and index.
func (g *gitHost) ownerOnly(w http.ResponseWriter, r *http.Request) bool {
	if !g.fs.host.switchUser {
		return true
	}
	if owner, err := g.fs.host.accountFor("user"); err == nil && owner.name == g.fs.host.callerAccount(r.Context()).name {
		return true
	}
	writeError(w, r, http.StatusForbidden, CodeForbidden, "changing a repository is the owner's: send "+headerBy+": user")
	return false
}

// repoOf answers the repository raw (a file or folder) is in, or writes the error.
func (g *gitHost) repoOf(w http.ResponseWriter, r *http.Request, raw string) (abs, root string, ok bool) {
	abs, root, err := g.locate(raw)
	if err != nil {
		writePathError(w, r, err)
		return "", "", false
	}
	if root == "" {
		writeError(w, r, http.StatusNotFound, CodeNotARepo, "not a git repository")
		return "", "", false
	}
	return abs, root, true
}

// writeSealedError maps a failure of a sealed run. refused is the code for git declining the
// request itself, whose words are passed on as the message.
func writeSealedError(w http.ResponseWriter, r *http.Request, err error, refused string) {
	msg := err.Error()
	if len(msg) > gitRefusalBytes {
		msg = msg[:gitRefusalBytes]
	}
	switch {
	case errors.Is(err, errGitLayout):
		writeError(w, r, http.StatusConflict, CodeGitUnsupported, msg)
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, r, http.StatusGatewayTimeout, CodeCommandTimeout, "git timed out")
	case errors.Is(err, context.Canceled):
	case errors.Is(err, errGitTooBig):
		writeError(w, r, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "git output too large")
	case strings.Contains(msg, ".lock"):
		writeError(w, r, http.StatusConflict, CodeGitBusy, msg)
	case refused != "":
		writeError(w, r, http.StatusConflict, refused, msg)
	default:
		writeError(w, r, http.StatusInternalServerError, CodeInternal, msg)
	}
}

// handleBranches is GET /git/branches?path=: the branches of the repository path is in.
func (g *gitHost) handleBranches(w http.ResponseWriter, r *http.Request) {
	_, root, ok := g.repoOf(w, r, r.URL.Query().Get("path"))
	if !ok {
		return
	}
	ctx, cancel := gitCtx(r)
	defer cancel()
	s, err := g.seal(ctx, root)
	if err != nil {
		writeSealedError(w, r, err, "")
		return
	}
	defer s.close()
	out, err := s.run(ctx, nil, gitBranchesBytes, "for-each-ref", "--sort=-committerdate", "--count="+strconv.Itoa(gitBranchesMax+1),
		"--format=%(refname)%00%(objectname:short)%00%(upstream:short)%00%(upstream:track,nobracket)%00%(committerdate:unix)%00%(symref)%00%(HEAD)",
		"refs/heads", "refs/remotes")
	if err != nil {
		writeSealedError(w, r, err, "")
		return
	}
	res := gitBranchesResponse{Root: root, Local: []gitBranch{}, Remote: []gitBranch{}}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) > gitBranchesMax {
		lines, res.Truncated = lines[:gitBranchesMax], true
	}
	for _, line := range lines {
		f := strings.Split(line, "\x00")
		if len(f) != 7 || f[5] != "" {
			continue
		}
		at, _ := strconv.ParseInt(f[4], 10, 64)
		b := gitBranch{Head: f[1], At: at}
		if name, ok := strings.CutPrefix(f[0], "refs/heads/"); ok {
			b.Name, b.Upstream = name, f[2]
			b.Ahead, b.Behind = trackCounts(f[3])
			if f[6] == "*" {
				res.Current = name
			}
			res.Local = append(res.Local, b)
		} else if name, ok := strings.CutPrefix(f[0], "refs/remotes/"); ok {
			b.Name = name
			res.Remote = append(res.Remote, b)
		}
	}
	writeJSON(w, http.StatusOK, res)
}

// trackCounts reads "ahead 2, behind 1" as for-each-ref prints a branch's distance to its upstream.
func trackCounts(track string) (ahead, behind int) {
	for _, part := range strings.Split(track, ", ") {
		if n, ok := strings.CutPrefix(part, "ahead "); ok {
			ahead = atoiOr(n, 0)
		} else if n, ok := strings.CutPrefix(part, "behind "); ok {
			behind = atoiOr(n, 0)
		}
	}
	return ahead, behind
}

// branchNameOK reports whether name can be put after refs/heads/ on a command line.
func branchNameOK(name string) bool {
	return name != "" && len(name) <= 200 && !strings.HasPrefix(name, "-") && !strings.ContainsAny(name, " \t\n\x00~^:?*[\\") && !strings.Contains(name, "..")
}

// handleSwitch is POST /git/switch: check a branch out as git switch does, never forced. A
// remote-tracking branch is checked out as the local branch of its name, made to follow it when
// there is none yet. What git refuses (work that would be overwritten) is 409 git_refused with
// git's own words.
func (g *gitHost) handleSwitch(w http.ResponseWriter, r *http.Request) {
	var req gitSwitchRequest
	if err := decodeGitBody(r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, err.Error())
		return
	}
	if !branchNameOK(req.Branch) {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "branch is not a branch name")
		return
	}
	if !g.ownerOnly(w, r) {
		return
	}
	_, root, ok := g.repoOf(w, r, req.Path)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gitSwitchTimeout)
	defer cancel()
	s, err := g.seal(ctx, root)
	if err != nil {
		writeSealedError(w, r, err, "")
		return
	}
	defer s.close()
	has := func(ref string) bool {
		_, err := s.run(ctx, nil, 4<<10, "show-ref", "--verify", "--quiet", ref)
		return err == nil
	}
	local, remote := req.Branch, ""
	if req.Remote {
		if !has("refs/remotes/" + req.Branch) {
			writeError(w, r, http.StatusNotFound, CodeNotFound, "no remote branch "+req.Branch)
			return
		}
		_, local, _ = strings.Cut(req.Branch, "/")
		for _, name := range s.remotes {
			if rest, ok := strings.CutPrefix(req.Branch, name+"/"); ok {
				remote, local = name, rest
				break
			}
		}
		if !branchNameOK(local) {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "branch is not a branch of a remote")
			return
		}
	}
	args := []string{"switch", "--no-recurse-submodules", "--no-guess", local}
	create := req.Remote && !has("refs/heads/"+local)
	if create {
		args = []string{"switch", "--no-recurse-submodules", "--no-guess", "--no-track", "-c", local, "refs/remotes/" + req.Branch}
	} else if !req.Remote && !has("refs/heads/"+local) {
		writeError(w, r, http.StatusNotFound, CodeNotFound, "no branch "+local)
		return
	}
	if _, err := s.run(ctx, nil, 64<<10, args...); err != nil {
		writeSealedError(w, r, err, CodeGitRefused)
		return
	}
	g.invalidate(root)
	if create && remote != "" {
		if err := s.track(ctx, local, remote); err != nil {
			writeSealedError(w, r, err, "")
			return
		}
	}
	if g.onSwitch != nil {
		g.onSwitch(root)
	}
	writeJSON(w, http.StatusOK, gitSwitchResponse{Root: root, Branch: local})
}

// decodeGitBody reads a JSON body of at most 2 MiB with no unknown field.
func decodeGitBody(r *http.Request, into any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 2<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(into)
}

// staging reads rel's two diffs through s.
func (s *sealed) staging(ctx context.Context, rel string) (*gitStaging, error) {
	unstaged, err := s.run(ctx, nil, gitDiffMaxBytes, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "-U3", "--", rel)
	if err != nil {
		return nil, err
	}
	staged, err := s.run(ctx, nil, gitDiffMaxBytes, "diff", "--cached", "--no-ext-diff", "--no-textconv", "--no-color", "-U3", "--", rel)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append(append(append([]byte{}, unstaged...), 0), staged...))
	return &gitStaging{Path: rel, Rev: hex.EncodeToString(sum[:16]), Unstaged: string(unstaged), Staged: string(staged)}, nil
}

// writeStagingError maps a failure to read a file's two diffs.
func writeStagingError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errGitTooBig) {
		writeError(w, r, http.StatusRequestEntityTooLarge, CodeDiffTooLarge, "diff too large")
		return
	}
	writeSealedError(w, r, err, "")
}

// handleStaging is GET /git/staging?path=: what of a file is staged and what is not.
func (g *gitHost) handleStaging(w http.ResponseWriter, r *http.Request) {
	root, rel, ok := g.gitTarget(w, r)
	if !ok {
		return
	}
	ctx, cancel := gitCtx(r)
	defer cancel()
	s, err := g.seal(ctx, root)
	if err != nil {
		writeSealedError(w, r, err, "")
		return
	}
	defer s.close()
	st, err := s.staging(ctx, rel)
	if err != nil {
		writeStagingError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// patchHead is the part of a unified diff before its first hunk.
func patchHead(diff string) string {
	if at := strings.Index(diff, "\n@@ "); at >= 0 {
		return diff[:at+1]
	}
	return diff
}

// plainHead reports whether head is the header of an edit to one file's text: no creation,
// deletion, rename, mode change or binary content, which a patch of chosen lines cannot carry.
func plainHead(head string) bool {
	lines := strings.Split(strings.TrimRight(head, "\n"), "\n")
	if len(lines) != 4 {
		return false
	}
	for i, prefix := range []string{"diff --git ", "index ", "--- ", "+++ "} {
		if !strings.HasPrefix(lines[i], prefix) {
			return false
		}
	}
	return !strings.HasSuffix(lines[2], "/dev/null") && !strings.HasSuffix(lines[3], "/dev/null")
}

// patchOf checks that patch is hunks under the header of diff and nothing else.
func patchOf(patch, diff string) error {
	head := patchHead(diff)
	if !plainHead(head) {
		return apiError{http.StatusConflict, CodeGitUnsupported, "only edits to a file's text can be staged by lines"}
	}
	body, ok := strings.CutPrefix(patch, head)
	if !ok || !strings.HasPrefix(body, "@@ ") || !strings.HasSuffix(body, "\n") {
		return apiError{http.StatusBadRequest, CodeInvalidRequest, "patch must be hunks of the file's current diff, under its header"}
	}
	for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		if line == "" || !strings.ContainsRune(" +-\\@", rune(line[0])) {
			return apiError{http.StatusBadRequest, CodeInvalidRequest, "patch holds a line that is not part of a hunk"}
		}
	}
	return nil
}

// handleStage is POST /git/stage: apply hunks of a file's diff to the index, or take staged ones
// out of it. The working file is never touched. The patch must be made from the diffs rev names:
// when either has changed since, or the patch does not apply exactly, it is 409 git_stale.
func (g *gitHost) handleStage(w http.ResponseWriter, r *http.Request) {
	var req gitStageRequest
	if err := decodeGitBody(r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, err.Error())
		return
	}
	if len(req.Patch) > gitPatchMaxBytes {
		writeError(w, r, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "patch too large")
		return
	}
	if !g.ownerOnly(w, r) {
		return
	}
	abs, root, ok := g.repoOf(w, r, req.Path)
	if !ok {
		return
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "path must be a file inside the repository")
		return
	}
	ctx, cancel := gitCtx(r)
	defer cancel()
	s, err := g.seal(ctx, root)
	if err != nil {
		writeSealedError(w, r, err, "")
		return
	}
	defer s.close()
	now, err := s.staging(ctx, rel)
	if err != nil {
		writeStagingError(w, r, err)
		return
	}
	if now.Rev != req.Rev {
		writeError(w, r, http.StatusConflict, CodeGitStale, "the file or what is staged of it has changed")
		return
	}
	diff := now.Unstaged
	args := []string{"apply", "--cached", "--whitespace=nowarn"}
	if req.Reverse {
		diff, args = now.Staged, append(args, "--reverse")
	}
	if err := patchOf(req.Patch, diff); err != nil {
		writeAPIError(w, r, err)
		return
	}
	if _, err := s.run(ctx, []byte(req.Patch), 64<<10, append(args, "-")...); err != nil {
		writeSealedError(w, r, err, CodeGitStale)
		return
	}
	g.invalidate(root)
	after, err := s.staging(ctx, rel)
	if err != nil {
		writeStagingError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, after)
}
