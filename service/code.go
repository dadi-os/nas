package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// languageDir is where the OS image keeps the language servers and what they need
// (os/Containerfile): they are not on anyone's PATH. It is under /usr/libexec because of the
// label files get there (bin_t): a service started from it leaves systemd's own SELinux domain,
// in which Node cannot map executable memory.
const languageDir = "/usr/libexec/dadi/language"

// languageSlice caps every language server together (os/etc/systemd/system).
const languageSlice = "dadi-language.slice"

// languageUnitPrefix names the transient unit of each server on the appliance.
const languageUnitPrefix = "dadi-language-"

const (
	// codeMaxLive is how many language servers run at once; one more stops the least recently used.
	codeMaxLive = 2
	// codeIdleAfter is how long a server nothing asks is kept.
	codeIdleAfter = 10 * time.Minute
	// codeStartWait bounds a server's start up to its answer to initialize.
	codeStartWait = 30 * time.Second
	// codeHoverWait bounds one hover, the first of which waits for the project to load.
	codeHoverWait = 20 * time.Second
	// codeMaxFile is the largest file a hover is answered in.
	codeMaxFile = 1 << 20
	// codeMaxDocs is how many files one server keeps open; one more closes the oldest.
	codeMaxDocs = 40
	// codeMaxFrame is the largest message read from a server.
	codeMaxFrame = 16 << 20
)

// codeLanguage is one language server: the files it is asked about, where its project starts,
// how it is started and what it is told when it asks for settings.
type codeLanguage struct {
	// id names the language in answers and logs.
	id string
	// kinds maps a file extension to the LSP language id of such a file.
	kinds map[string]string
	// markers are the files that make a folder the project's root, nearest first.
	markers []string
	argv    []string
	env     []string
	// settings answers workspace/configuration by section.
	settings map[string]any
}

// codeLanguages is the servers the image ships. Each is told nothing of the workspace that
// would make it run a program from there: TypeScript's server is the native one and loads no
// plugin, pyright is given the image's Python rather than a workspace interpreter, and gopls's
// go uses the image's toolchain only, fetches nothing and runs no C compiler.
func codeLanguages() []codeLanguage {
	goBin := languageDir + "/go/bin"
	return []codeLanguage{
		{
			id:      "typescript",
			kinds:   map[string]string{".ts": "typescript", ".mts": "typescript", ".cts": "typescript", ".tsx": "typescriptreact", ".js": "javascript", ".mjs": "javascript", ".cjs": "javascript", ".jsx": "javascriptreact"},
			markers: []string{"tsconfig.json", "jsconfig.json", "package.json"},
			argv:    []string{languageDir + "/typescript/tsc", "--lsp", "--stdio"},
		},
		{
			id:      "python",
			kinds:   map[string]string{".py": "python", ".pyi": "python"},
			markers: []string{"pyrightconfig.json", "pyproject.toml", "setup.py", "setup.cfg", "requirements.txt"},
			argv:    []string{languageDir + "/node/bin/node", "--max-old-space-size=1024", languageDir + "/pyright/langserver.index.js", "--stdio"},
			settings: map[string]any{
				"python":          map[string]any{"pythonPath": "/usr/bin/python3"},
				"python.analysis": map[string]any{"diagnosticMode": "openFilesOnly", "autoSearchPaths": true, "useLibraryCodeForTypes": true},
			},
		},
		{
			id:      "go",
			kinds:   map[string]string{".go": "go"},
			markers: []string{"go.work", "go.mod"},
			argv:    []string{languageDir + "/gopls", "serve"},
			env:     []string{"PATH=" + goBin + ":/usr/bin:/bin", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=0", "GOTELEMETRY=off"},
		},
	}
}

// codeHoverRequest is the body of POST /code/hover: a position in a file of the owner's home,
// as the Language Server Protocol counts it (line and character from 0, character in UTF-16
// code units).
type codeHoverRequest struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Character int    `json:"character"`
}

// codePosition is a position as the Language Server Protocol counts it.
type codePosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// codeRange is the stretch of the file an answer is about.
type codeRange struct {
	Start codePosition `json:"start"`
	End   codePosition `json:"end"`
}

// codeHoverResponse is what the language server knows of the symbol at the position: Contents
// is Markdown (a signature in a fenced block, then its documentation), empty when there is
// nothing there. Range is absent when the server named none.
type codeHoverResponse struct {
	Language string     `json:"language"`
	Contents string     `json:"contents"`
	Range    *codeRange `json:"range,omitempty"`
}

// codeHost answers POST /code/hover from language servers it starts when first asked, one for
// each language and project root, and stops when idle.
type codeHost struct {
	fs        *fsHost
	languages []codeLanguage
	maxLive   int
	idleAfter time.Duration
	startWait time.Duration
	hoverWait time.Duration
	// command builds the process of a server of lang at root; tests put their own in its place.
	command func(lang codeLanguage, root, unit string) *exec.Cmd

	mu   sync.Mutex
	live map[string]*codeServer
	seq  int
}

// newCodeHost returns the hover API over f's host. On the appliance it first stops the servers
// a Nas before it left running.
func newCodeHost(f *fsHost) *codeHost {
	c := &codeHost{fs: f, languages: codeLanguages(), maxLive: codeMaxLive, idleAfter: codeIdleAfter, startWait: codeStartWait, hoverWait: codeHoverWait, live: map[string]*codeServer{}}
	c.command = c.sandboxed
	if f.host.switchUser {
		if out, err := exec.Command("systemctl", "stop", languageUnitPrefix+"*.service").CombinedOutput(); err != nil {
			slog.Warn("stop of earlier language servers failed", "code", CodeInternal, "err", err, "output", strings.TrimSpace(string(out)))
		}
	}
	return c
}

// register mounts the /code route on mux and starts the idle reaper.
func (c *codeHost) register(mux *http.ServeMux) {
	mux.HandleFunc("POST /code/hover", c.fs.asCaller(c.handleHover))
	go func() {
		for now := range time.Tick(30 * time.Second) {
			c.reap(now)
		}
	}()
}

// sandboxed is the process of a server of lang at root. On the appliance it is a transient
// service in the language slice, run as the agent account (which can already write every
// workspace, so nothing a workspace makes a server do gains on what an agent can do) with no
// network, the whole filesystem read-only but its own cache and a private /tmp, and no way to
// gain privileges. Elsewhere it is a plain child with the same environment.
func (c *codeHost) sandboxed(lang codeLanguage, root, unit string) *exec.Cmd {
	host := c.fs.host
	if !host.switchUser {
		home := filepath.Join(os.TempDir(), "dadi-language")
		cmd := exec.Command(lang.argv[0], lang.argv[1:]...)
		cmd.Dir = root
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "XDG_CACHE_HOME=" + home, "LANG=C.UTF-8"}, lang.env...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return cmd
	}
	const cache = "/var/cache/dadi-language"
	argv := []string{
		"systemd-run", "--pipe", "--wait", "--quiet", "--collect", "--service-type=exec",
		"--unit=" + unit, "--slice=" + languageSlice, "--working-directory=" + root,
		"-p", "User=" + host.agent.name,
		"-p", "CacheDirectory=dadi-language",
		"-p", "PrivateNetwork=yes",
		"-p", "ProtectSystem=strict",
		// strict leaves the homes writable; this is what makes every workspace read-only to a server.
		"-p", "ProtectHome=read-only",
		"-p", "PrivateTmp=yes",
		"-p", "PrivateDevices=yes",
		"-p", "NoNewPrivileges=yes",
		"-p", "RestrictSUIDSGID=yes",
		"-p", "ProtectKernelTunables=yes",
		"-p", "ProtectControlGroups=yes",
		"-p", "OOMPolicy=kill",
	}
	for _, kv := range append([]string{"PATH=/usr/bin:/bin", "HOME=" + cache, "XDG_CACHE_HOME=" + cache, "LANG=C.UTF-8"}, lang.env...) {
		argv = append(argv, "--setenv="+kv)
	}
	argv = append(append(argv, "--"), lang.argv...)
	return exec.Command(argv[0], argv[1:]...)
}

// languageOf answers the server for path by its extension.
func (c *codeHost) languageOf(path string) (codeLanguage, string, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	for _, lang := range c.languages {
		if kind, ok := lang.kinds[ext]; ok {
			return lang, kind, true
		}
	}
	return codeLanguage{}, "", false
}

// projectRoot is the nearest folder at or above file that holds one of markers, else the
// repository file is in, else file's own folder; never above the owner's home.
func (c *codeHost) projectRoot(file string, markers []string) string {
	home := c.fs.host.ownerHome
	repo := ""
	for dir := filepath.Dir(file); pathUnderPrefix(dir, home); dir = filepath.Dir(dir) {
		for _, m := range markers {
			if info, err := os.Stat(filepath.Join(dir, m)); err == nil && !info.IsDir() {
				return dir
			}
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil && repo == "" {
			repo = dir
		}
		if dir == home {
			break
		}
	}
	if repo != "" {
		return repo
	}
	return filepath.Dir(file)
}

// fileURI is path as a file URL.
func fileURI(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

// errLanguageUnavailable is a language server that did not start or went away.
var errLanguageUnavailable = errors.New("language server unavailable")

// handleHover is POST /code/hover: what the language server of the file's language says of the
// symbol at a position. Only the owner asks. The file is read as it is on disk, so an editor
// asks once its buffer is saved.
func (c *codeHost) handleHover(w http.ResponseWriter, r *http.Request) {
	host := c.fs.host
	if host.switchUser {
		if owner, err := host.accountFor("user"); err != nil || owner.name != host.callerAccount(r.Context()).name {
			writeError(w, r, http.StatusForbidden, CodeForbidden, "code hover is the owner's: send "+headerBy+": user")
			return
		}
	}
	var req codeHoverRequest
	if err := decodeGitBody(r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	if req.Line < 0 || req.Character < 0 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "line and character count from 0")
		return
	}
	abs, err := host.resolveHomePath(req.Path, true, false)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	lang, kind, ok := c.languageOf(abs)
	if !ok {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "no language server for "+filepath.Ext(abs)+" files")
		return
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "path is not a file")
		return
	}
	if info.Size() > codeMaxFile {
		writeError(w, r, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "file is too large for hover")
		return
	}
	text, err := os.ReadFile(abs)
	if err != nil {
		writePathError(w, r, err)
		return
	}
	if !utf8.Valid(text) {
		writeError(w, r, http.StatusUnprocessableEntity, CodeBinaryFile, "file is not text")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), c.startWait+c.hoverWait)
	defer cancel()
	server, err := c.serverFor(ctx, lang, c.projectRoot(abs, lang.markers))
	if err == nil {
		var out codeHoverResponse
		out, err = server.hover(ctx, c.hoverWait, abs, kind, string(text), docStamp(info), req.Line, req.Character)
		if err == nil {
			out.Language = lang.id
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, r, http.StatusGatewayTimeout, CodeLanguageTimeout, lang.id+" language server did not answer in time")
	case errors.Is(err, context.Canceled):
		writeError(w, r, http.StatusRequestTimeout, CodeLanguageTimeout, "hover was abandoned")
	default:
		slog.Warn("code hover failed", "code", CodeLanguageUnavailable, "language", lang.id, "err", err)
		writeError(w, r, http.StatusServiceUnavailable, CodeLanguageUnavailable, lang.id+" language server is unavailable: "+err.Error())
	}
}

// docStamp names a file's bytes well enough to know it changed.
func docStamp(info os.FileInfo) string {
	return strconv.FormatInt(info.ModTime().UnixNano(), 10) + "-" + strconv.FormatInt(info.Size(), 10)
}

// serverFor answers the running server of lang at root, starting it (and stopping the least
// recently used one beyond maxLive) when there is none.
func (c *codeHost) serverFor(ctx context.Context, lang codeLanguage, root string) (*codeServer, error) {
	key := lang.id + "\x00" + root
	c.mu.Lock()
	s, ok := c.live[key]
	if !ok {
		var evict []*codeServer
		for len(c.live)-len(evict) >= c.maxLive {
			var oldest *codeServer
			for _, other := range c.live {
				if !containsServer(evict, other) && (oldest == nil || other.used.Before(oldest.used)) {
					oldest = other
				}
			}
			evict = append(evict, oldest)
		}
		for _, old := range evict {
			delete(c.live, old.key)
			go old.stop("made room for " + lang.id)
		}
		c.seq++
		s = &codeServer{host: c, key: key, lang: lang, root: root, unit: fmt.Sprintf("%s%d-%d.service", languageUnitPrefix, os.Getpid(), c.seq), ready: make(chan struct{}), done: make(chan struct{}), pending: map[int]chan lspReply{}, docs: map[string]*codeDoc{}}
		c.live[key] = s
		go s.start()
	}
	s.used = time.Now()
	c.mu.Unlock()
	select {
	case <-s.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if s.err != nil {
		return nil, s.err
	}
	return s, nil
}

func containsServer(list []*codeServer, s *codeServer) bool {
	for _, one := range list {
		if one == s {
			return true
		}
	}
	return false
}

// forget takes s out of the live set if it is still the server of its key.
func (c *codeHost) forget(s *codeServer) {
	c.mu.Lock()
	if c.live[s.key] == s {
		delete(c.live, s.key)
	}
	c.mu.Unlock()
}

// reap stops the servers nothing has asked since now minus idleAfter.
func (c *codeHost) reap(now time.Time) {
	c.mu.Lock()
	var idle []*codeServer
	for key, s := range c.live {
		if now.Sub(s.used) >= c.idleAfter {
			delete(c.live, key)
			idle = append(idle, s)
		}
	}
	c.mu.Unlock()
	for _, s := range idle {
		s.stop("idle")
	}
}

// running lists the live servers as "language root", sorted.
func (c *codeHost) running() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.live))
	for _, s := range c.live {
		out = append(out, s.lang.id+" "+s.root)
	}
	sort.Strings(out)
	return out
}

// fileChanged tells the servers whose project holds path that it changed on disk (gone when it
// was removed), since a server reads a file it has not been shown only once.
func (c *codeHost) fileChanged(path string, gone bool) {
	kind := 2
	if gone {
		kind = 3
	}
	c.mu.Lock()
	var told []*codeServer
	for _, s := range c.live {
		if pathUnderPrefix(path, s.root) {
			told = append(told, s)
		}
	}
	c.mu.Unlock()
	for _, s := range told {
		select {
		case <-s.ready:
			if s.err == nil {
				_ = s.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": fileURI(path), "type": kind}}})
			}
		default:
		}
	}
}

// treeChanged stops the servers of projects at or under root: its files changed wholesale (a
// branch switch), and a server started afresh reads them all again.
func (c *codeHost) treeChanged(root string) {
	c.mu.Lock()
	var stale []*codeServer
	for key, s := range c.live {
		if pathUnderPrefix(s.root, root) {
			delete(c.live, key)
			stale = append(stale, s)
		}
	}
	c.mu.Unlock()
	for _, s := range stale {
		go s.stop("its tree changed")
	}
}

// codeDoc is a file a server has been shown.
type codeDoc struct {
	version int
	stamp   string
	shown   time.Time
}

// lspReply is a server's answer to one request.
type lspReply struct {
	Result json.RawMessage
	Err    *lspError
}

// lspError is a JSON-RPC error.
type lspError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// lspMessage is any JSON-RPC message a server sends.
type lspMessage struct {
	ID     *json.RawMessage `json:"id"`
	Method string           `json:"method"`
	Params json.RawMessage  `json:"params"`
	Result json.RawMessage  `json:"result"`
	Error  *lspError        `json:"error"`
}

// codeServer is one running language server, spoken to over its standard streams.
type codeServer struct {
	host *codeHost
	key  string
	lang codeLanguage
	root string
	unit string
	// used is when it was last asked; guarded by host.mu.
	used time.Time

	cmd   *exec.Cmd
	stdin io.WriteCloser
	// ready closes once initialize is answered or the start failed (err).
	ready chan struct{}
	err   error
	// done closes when the server's output ends.
	done chan struct{}

	wmu     sync.Mutex
	pmu     sync.Mutex
	pending map[int]chan lspReply
	next    int
	// dmu makes showing a file and asking about it one step.
	dmu  sync.Mutex
	docs map[string]*codeDoc
	once sync.Once
}

// start runs the server and the initialize handshake, then closes ready.
func (s *codeServer) start() {
	defer close(s.ready)
	began := time.Now()
	cmd := s.host.command(s.lang, s.root, s.unit)
	stdin, err := cmd.StdinPipe()
	if err == nil {
		var stdout io.ReadCloser
		if stdout, err = cmd.StdoutPipe(); err == nil {
			cmd.Stderr = &logTail{language: s.lang.id}
			if err = cmd.Start(); err == nil {
				s.cmd, s.stdin = cmd, stdin
				go s.read(stdout)
			}
		}
	}
	if err != nil {
		s.err = fmt.Errorf("%w: %v", errLanguageUnavailable, err)
		s.host.forget(s)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.host.startWait)
	defer cancel()
	_, err = s.call(ctx, "initialize", map[string]any{
		"processId":        nil,
		"rootUri":          fileURI(s.root),
		"workspaceFolders": []any{map[string]any{"uri": fileURI(s.root), "name": filepath.Base(s.root)}},
		"capabilities": map[string]any{
			"general":      map[string]any{"positionEncodings": []string{"utf-16"}},
			"workspace":    map[string]any{"configuration": true, "workspaceFolders": true, "didChangeWatchedFiles": map[string]any{"dynamicRegistration": true}},
			"textDocument": map[string]any{"hover": map[string]any{"contentFormat": []string{"markdown", "plaintext"}}, "synchronization": map[string]any{}},
		},
	})
	if err == nil {
		err = s.notify("initialized", map[string]any{})
	}
	if err != nil {
		s.err = fmt.Errorf("%w: %v", errLanguageUnavailable, err)
		s.host.forget(s)
		go s.stop("did not start")
		return
	}
	slog.Info("language server started", "language", s.lang.id, "root", s.root, "ms", time.Since(began).Milliseconds())
}

// write sends one framed message.
func (s *codeServer) write(msg any) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if _, err := fmt.Fprintf(s.stdin, "Content-Length: %d\r\n\r\n", len(raw)); err != nil {
		return err
	}
	_, err = s.stdin.Write(raw)
	return err
}

// notify sends a notification.
func (s *codeServer) notify(method string, params any) error {
	return s.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// call sends a request and waits for its answer, the server's end or ctx.
func (s *codeServer) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	reply := make(chan lspReply, 1)
	s.pmu.Lock()
	s.next++
	id := s.next
	s.pending[id] = reply
	s.pmu.Unlock()
	defer func() {
		s.pmu.Lock()
		delete(s.pending, id)
		s.pmu.Unlock()
	}()
	if err := s.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, fmt.Errorf("%w: %v", errLanguageUnavailable, err)
	}
	select {
	case got := <-reply:
		if got.Err != nil {
			return nil, fmt.Errorf("%s: %s", method, got.Err.Message)
		}
		return got.Result, nil
	case <-s.done:
		return nil, fmt.Errorf("%w: it ended", errLanguageUnavailable)
	case <-ctx.Done():
		_ = s.notify("$/cancelRequest", map[string]any{"id": id})
		return nil, ctx.Err()
	}
}

// read takes the server's messages until its output ends: answers go to their callers, its own
// requests are answered (settings for workspace/configuration, nothing for the rest) and its
// notifications are dropped.
func (s *codeServer) read(out io.Reader) {
	defer func() {
		close(s.done)
		s.host.forget(s)
		if s.cmd != nil {
			_ = s.cmd.Wait()
		}
	}()
	in := bufio.NewReaderSize(out, 64<<10)
	for {
		length := -1
		for {
			line, err := in.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if name, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(name, "Content-Length") {
				length, _ = strconv.Atoi(strings.TrimSpace(value))
			}
		}
		if length < 0 || length > codeMaxFrame {
			slog.Warn("language server sent a bad frame", "code", CodeLanguageUnavailable, "language", s.lang.id, "length", length)
			return
		}
		raw := make([]byte, length)
		if _, err := io.ReadFull(in, raw); err != nil {
			return
		}
		var msg lspMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch {
		case msg.Method != "" && msg.ID != nil:
			_ = s.write(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": s.answer(msg.Method, msg.Params)})
		case msg.Method == "" && msg.ID != nil:
			id, err := strconv.Atoi(string(*msg.ID))
			if err != nil {
				continue
			}
			s.pmu.Lock()
			reply := s.pending[id]
			s.pmu.Unlock()
			if reply != nil {
				reply <- lspReply{Result: msg.Result, Err: msg.Error}
			}
		}
	}
}

// answer is the result of a request the server makes of its client.
func (s *codeServer) answer(method string, params json.RawMessage) any {
	if method != "workspace/configuration" {
		return nil
	}
	var asked struct {
		Items []struct {
			Section string `json:"section"`
		} `json:"items"`
	}
	_ = json.Unmarshal(params, &asked)
	out := make([]any, len(asked.Items))
	for i, item := range asked.Items {
		out[i] = s.lang.settings[item.Section]
	}
	return out
}

// hover shows the server path as it is on disk (text, named by stamp) and asks what is at the
// position.
func (s *codeServer) hover(ctx context.Context, wait time.Duration, path, kind, text, stamp string, line, character int) (codeHoverResponse, error) {
	uri := fileURI(path)
	s.dmu.Lock()
	doc := s.docs[uri]
	var err error
	switch {
	case doc == nil:
		if len(s.docs) >= codeMaxDocs {
			oldest := ""
			for other, d := range s.docs {
				if oldest == "" || d.shown.Before(s.docs[oldest].shown) {
					oldest = other
				}
			}
			delete(s.docs, oldest)
			_ = s.notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": oldest}})
		}
		doc = &codeDoc{version: 1, stamp: stamp}
		s.docs[uri] = doc
		err = s.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": kind, "version": 1, "text": text}})
	case doc.stamp != stamp:
		doc.version++
		doc.stamp = stamp
		err = s.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri, "version": doc.version}, "contentChanges": []any{map[string]any{"text": text}}})
	}
	doc.shown = time.Now()
	s.dmu.Unlock()
	if err != nil {
		return codeHoverResponse{}, fmt.Errorf("%w: %v", errLanguageUnavailable, err)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	raw, err := s.call(ctx, "textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": codePosition{Line: line, Character: character}})
	if err != nil {
		if errors.Is(err, errLanguageUnavailable) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return codeHoverResponse{}, err
		}
		// A server's own refusal of a position (past the end of a line, no package for the file) is nothing to say.
		slog.Debug("language server refused a hover", "language", s.lang.id, "err", err)
		return codeHoverResponse{}, nil
	}
	return readHover(raw), nil
}

// readHover turns a hover result, in any of the shapes the protocol has had, into Markdown.
func readHover(raw json.RawMessage) codeHoverResponse {
	var hover struct {
		Contents json.RawMessage `json:"contents"`
		Range    *codeRange      `json:"range"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &hover) != nil || len(hover.Contents) == 0 {
		return codeHoverResponse{}
	}
	var parts []json.RawMessage
	if json.Unmarshal(hover.Contents, &parts) != nil {
		parts = []json.RawMessage{hover.Contents}
	}
	var out []string
	for _, part := range parts {
		var plain string
		var marked struct {
			Kind     string `json:"kind"`
			Language string `json:"language"`
			Value    string `json:"value"`
		}
		switch {
		case json.Unmarshal(part, &plain) == nil:
		case json.Unmarshal(part, &marked) == nil && marked.Language != "":
			plain = "```" + marked.Language + "\n" + marked.Value + "\n```"
		default:
			plain = marked.Value
		}
		if plain = strings.TrimSpace(plain); plain != "" {
			out = append(out, plain)
		}
	}
	contents := strings.Join(out, "\n\n")
	if contents == "" {
		return codeHoverResponse{}
	}
	return codeHoverResponse{Contents: contents, Range: hover.Range}
}

// stop ends the server: asked first, then its input closed, then killed.
func (s *codeServer) stop(why string) {
	s.once.Do(func() {
		<-s.ready
		if s.cmd == nil {
			return
		}
		slog.Info("language server stopped", "language", s.lang.id, "root", s.root, "why", why)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if _, err := s.call(ctx, "shutdown", nil); err == nil {
			_ = s.notify("exit", nil)
		}
		cancel()
		_ = s.stdin.Close()
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
		}
		if s.host.fs.host.switchUser {
			_ = exec.Command("systemctl", "stop", s.unit).Run()
		} else if s.cmd.Process != nil {
			_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
			_ = s.cmd.Process.Kill()
		}
	})
}

// logTail keeps a server's stderr out of Nas's log but for debugging.
type logTail struct{ language string }

func (l *logTail) Write(p []byte) (int, error) {
	if line := strings.TrimSpace(string(p)); line != "" && len(line) < 2000 {
		slog.Debug("language server", "language", l.language, "stderr", line)
	}
	return len(p), nil
}
