package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	execMarker       = "__NAS_EXEC__"
	execBegin        = "__NAS_BEGIN__"
	defaultExecTO    = 120
	maxExecTO        = 3600
	defaultMaxBytes  = 32768
	defaultCaptureN  = 200
	historyLimit     = 50000
	historyEntries   = 10000
	execPollInterval = 200 * time.Millisecond
)

var (
	// sessionNameRe names the helpers' sessions (POST /terminals), t<n>.
	sessionNameRe = regexp.MustCompile(`^t([1-9][0-9]*)$`)
	// userSessionNameRe names the sessions of the user's terminal tabs, u<n>.
	userSessionNameRe = regexp.MustCompile(`^u([1-9][0-9]*)$`)
)

// terminalHost is one tmux server and the shells in it, all run as one account. Nas runs two:
// the helpers' (POST /terminals, as dadi) and the user's terminal tabs (as the owner), on
// separate sockets so neither account reaches the other's shells.
type terminalHost struct {
	host *hostRuntime
	// socket is this server's tmux socket, in a folder only its account may use.
	socket string
	// runAs is the account the server and its shells run as on the appliance.
	runAs string
	// prefix and names are the session ids of this server: t<n> or u<n>.
	prefix   string
	names    *regexp.Regexp
	mu       sync.Mutex
	createMu sync.Mutex
	// busy holds a channel per session with an exec in flight; closing it interrupts that exec.
	busy map[string]chan struct{}
	// killGrace is how long a shell gets, after the command that outlived its timeout is
	// killed, to print the exec marker before the session itself is ended.
	killGrace time.Duration
}

// newTerminalHost returns the helpers' terminal API, t<n> sessions run as dadi on
// host.tmuxSocket. killGrace is TERMINAL_KILL_GRACE_SECONDS.
func newTerminalHost(host *hostRuntime, killGrace time.Duration) *terminalHost {
	return &terminalHost{
		host:      host,
		socket:    host.tmuxSocket,
		runAs:     dadiUsername,
		prefix:    "t",
		names:     sessionNameRe,
		busy:      make(map[string]chan struct{}),
		killGrace: killGrace,
	}
}

// newUserTerminalHost returns the server of the user's terminal tabs: u<n> sessions run as the
// owner, starting in the owner's home, on host.userTmuxSocket.
func newUserTerminalHost(host *hostRuntime, killGrace time.Duration) *terminalHost {
	t := newTerminalHost(host, killGrace)
	t.socket, t.prefix, t.names, t.runAs = host.userTmuxSocket, "u", userSessionNameRe, host.owner
	return t
}

// tmuxCmd returns a tmux command on this server's socket, run as runAs on the appliance. There,
// the two commands a shell's environment comes from go through runuser, which opens a login
// session for the account: new-session, the one command that can start the tmux server, in a
// transient scope under dadi-terminals.slice, so the server and every shell and build under it are
// capped apart from nas.service and an OOM kills a build, not Nas; and the control client of an
// attach (-C). Every other command only talks to the server over its socket, so it is started with
// the account's ids and nothing else: the reconcile asks both servers for their panes every two
// seconds, and a runuser for each wrote a session to the journal and the audit log each time. -u
// makes tmux print tabs and non-ASCII paths as they are whatever the locale (without a UTF-8 one it
// prints them as "_").
func (t *terminalHost) tmuxCmd(args ...string) *exec.Cmd {
	full := append([]string{"-u", "-S", t.socket}, args...)
	if !t.host.switchUser {
		return exec.Command("tmux", full...)
	}
	if len(args) == 0 || (args[0] != "new-session" && args[0] != "-C") {
		cmd := exec.Command("tmux", full...)
		a, err := t.account()
		if err != nil {
			cmd.Err = err
			return cmd
		}
		groups := make([]uint32, len(a.groups))
		for i, g := range a.groups {
			groups[i] = uint32(g)
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(a.uid), Gid: uint32(a.gid), Groups: groups}}
		return cmd
	}
	argv := append([]string{"runuser", "-u", t.runAs, "--", "tmux"}, full...)
	if args[0] == "new-session" {
		argv = append([]string{"systemd-run", "--scope", "--quiet", "--collect", "--slice=dadi-terminals.slice", "--"}, argv...)
	}
	return exec.Command(argv[0], argv[1:]...)
}

// account is runAs as the account database has it now: dadi's is read once at start, the owner's
// each time, since the owner may be made, or join a group, after Nas starts.
func (t *terminalHost) account() (account, error) {
	if t.runAs == t.host.agent.name {
		return t.host.agent, nil
	}
	return lookupAccount(t.runAs)
}

// tmuxOutput runs tmux with args and returns its combined output, with the output in the
// error on failure.
func (t *terminalHost) tmuxOutput(args ...string) (string, error) {
	out, err := t.tmuxCmd(args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("tmux %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// writeTmuxError answers a failed tmux call on session id: a pane or session that is gone
// (the shell ended, or the task slept, between the check and the call) is 404, anything else 500.
func writeTmuxError(w http.ResponseWriter, r *http.Request, id string, err error) {
	if msg := err.Error(); strings.Contains(msg, "can't find pane") || strings.Contains(msg, "can't find session") {
		writeError(w, r, http.StatusNotFound, CodeNotFound, fmt.Sprintf("terminal %s is not running", id))
		return
	}
	writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
}

// hasSession reports whether tmux session id exists.
func (t *terminalHost) hasSession(id string) bool {
	err := t.tmuxCmd("has-session", "-t", id).Run()
	return err == nil
}

// requireSession writes 404 and returns false when id is not a running terminal.
func (t *terminalHost) requireSession(w http.ResponseWriter, r *http.Request, id string) bool {
	if !t.names.MatchString(id) || !t.hasSession(id) {
		writeError(w, r, http.StatusNotFound, CodeNotFound, fmt.Sprintf("terminal %s is not running", id))
		return false
	}
	return true
}

// isPaneBusy reports whether session id's pane runs a command: a process group other than the
// shell's own holds its terminal. It is the one meaning of busy that exec, interrupt and the
// listings share; the name of the pane's command cannot give it, since a shell script run
// with the idle shell's name looks idle.
func (t *terminalHost) isPaneBusy(id string) (bool, error) {
	pid, err := t.panePID(id)
	if err != nil {
		return false, err
	}
	fg, own, err := shellGroups(pid)
	return fg > 0 && fg != own, err
}

// shellGroups returns the foreground process group of the terminal of the shell with pid, and the
// shell's own group. A shell that has ended has neither.
func shellGroups(pid int) (fg, own int, err error) {
	out, err := exec.Command("ps", "-o", "tpgid=,pgid=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(strings.TrimSpace(string(out))) == 0 {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("ps %d: %w", pid, err)
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("ps %d: unreadable row %q", pid, strings.TrimSpace(string(out)))
	}
	fg, err1 := strconv.Atoi(f[0])
	own, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("ps %d: unreadable row %q", pid, strings.TrimSpace(string(out)))
	}
	return fg, own, nil
}

// maxCommandRunes bounds the running command a terminal tab carries.
const maxCommandRunes = 80

// groupCommand returns the command line of the leader of process group pgid on one line, its
// program without the directory ("npm run dev"), or "" when the leader has ended.
func groupCommand(pgid int) (string, error) {
	out, err := exec.Command("ps", "-o", "args=", "-p", strconv.Itoa(pgid)).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(strings.TrimSpace(string(out))) == 0 {
			return "", nil
		}
		return "", fmt.Errorf("ps %d: %w", pgid, err)
	}
	words := strings.Fields(string(out))
	if len(words) == 0 {
		return "", nil
	}
	words[0] = filepath.Base(words[0])
	line := []rune(strings.Join(words, " "))
	if len(line) > maxCommandRunes {
		line = append(line[:maxCommandRunes-1], '…')
	}
	return string(line), nil
}

// listSessionNames returns the tmux session names. No running tmux server means no sessions.
func (t *terminalHost) listSessionNames() (map[string]struct{}, error) {
	out, err := t.tmuxCmd("ls", "-F", "#{session_name}").CombinedOutput()
	if err != nil {
		if isTmuxIdleError(err, out) {
			return map[string]struct{}{}, nil
		}
		return nil, fmt.Errorf("tmux ls: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	names := map[string]struct{}{}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		names[line] = struct{}{}
	}
	return names, nil
}

// isTmuxIdleError reports whether a tmux ls failure only means no server is running.
func isTmuxIdleError(err error, out []byte) bool {
	text := string(out) + err.Error()
	return strings.Contains(text, "no server running") ||
		strings.Contains(text, "error connecting") ||
		strings.Contains(err.Error(), "exit status 1")
}

// nextSessionID returns the lowest <prefix><n> not in use.
func (t *terminalHost) nextSessionID() (string, error) {
	names, err := t.listSessionNames()
	if err != nil {
		return "", err
	}
	for n := 1; ; n++ {
		id := fmt.Sprintf("%s%d", t.prefix, n)
		if _, ok := names[id]; !ok {
			return id, nil
		}
	}
}

type createTerminalRequest struct {
	ID  string `json:"id"`
	Cwd string `json:"cwd"`
}

type createTerminalResponse struct {
	ID  string `json:"id"`
	Cwd string `json:"cwd"`
}

// handleCreate is POST /terminals: starts a tmux session in cwd (the owner's home when omitted)
// under the requested id, or the lowest free one.
func (t *terminalHost) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req createTerminalRequest
	if r.Body != nil {
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&req); err != nil && err != io.EOF {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
			return
		}
	}
	created, err := t.create(req.ID, req.Cwd, "")
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, created)
}

// historyDir holds one command history file per terminal tab, named by the tab's id, in a folder
// only runAs may read.
func (t *terminalHost) historyDir() string {
	return filepath.Join(t.host.stateDir, "web", "terminal-history")
}

// historyEnv returns the tmux -e arguments that make the shell keep its command history in the
// file of tab history, writing each command as it runs so a killed shell loses nothing. The
// shell's own startup files still run after it.
func (t *terminalHost) historyEnv(history string) ([]string, error) {
	dir := t.historyDir()
	if err := t.ownedDir(dir); err != nil {
		return nil, err
	}
	return []string{
		"-e", "HISTFILE=" + filepath.Join(dir, history),
		"-e", "HISTSIZE=" + strconv.Itoa(historyEntries),
		"-e", "HISTFILESIZE=" + strconv.Itoa(historyEntries),
		"-e", "PROMPT_COMMAND=history -a",
	}, nil
}

// forgetHistory deletes the command history of tab history; one that was never written is fine.
func (t *terminalHost) forgetHistory(history string) error {
	if err := os.Remove(filepath.Join(t.historyDir(), history)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ownedDir makes dir, mode 0700, and on the appliance gives it to runAs, so this server's socket
// and history files are its account's alone.
func (t *terminalHost) ownedDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	if !t.host.switchUser {
		return nil
	}
	a, err := lookupAccount(t.runAs)
	if err != nil {
		return err
	}
	if err := os.Lchown(dir, a.uid, a.gid); err != nil {
		return fmt.Errorf("chown %s: %w", dir, err)
	}
	return nil
}

// create starts a tmux session in cwd (the owner's home when empty) under id, or the lowest free
// <prefix><n> when id is empty. A non-empty history is the id of the terminal tab whose command
// history the shell keeps. Bad input and a running id are apiErrors.
// startDir is cwd as a shell may be started in it or sent to it, cleaned: an existing absolute
// directory, else an invalid_request apiError.
func startDir(cwd string) (string, error) {
	if !filepathIsAbs(cwd) {
		return "", apiError{http.StatusBadRequest, CodeInvalidRequest, "cwd must be absolute"}
	}
	cwd = filepath.Clean(cwd)
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return "", apiError{http.StatusBadRequest, CodeInvalidRequest, "cwd must be an existing directory"}
	}
	return cwd, nil
}

func (t *terminalHost) create(id, cwd, history string) (createTerminalResponse, error) {
	t.createMu.Lock()
	defer t.createMu.Unlock()

	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		cwd = t.host.defaultCwd()
	}
	cwd, err := startDir(cwd)
	if err != nil {
		return createTerminalResponse{}, err
	}
	if err := t.ownedDir(filepath.Dir(t.socket)); err != nil {
		return createTerminalResponse{}, err
	}
	id = strings.TrimSpace(id)
	if id != "" {
		if !t.names.MatchString(id) {
			return createTerminalResponse{}, apiError{http.StatusBadRequest, CodeInvalidRequest, "id must be " + t.prefix + "<n> for a positive integer n"}
		}
		if t.hasSession(id) {
			return createTerminalResponse{}, apiError{http.StatusConflict, CodeConflict, "terminal id is already running"}
		}
	} else {
		var err error
		id, err = t.nextSessionID()
		if err != nil {
			return createTerminalResponse{}, err
		}
	}
	args := []string{"new-session", "-d", "-s", id, "-c", cwd}
	if history != "" {
		env, err := t.historyEnv(history)
		if err != nil {
			return createTerminalResponse{}, err
		}
		args = append(args, env...)
	}
	// Every window of this server is as large as its smallest client. tmux's own rule sizes it to
	// the client that attached or typed last, which draws a screen larger than their own for the
	// others: a tab's stream beside a tmux attached over SSH. It is set in the call that makes the
	// session, since only a running server takes an option.
	args = append(args, ";", "set-option", "-g", "window-size", "smallest")
	if _, err := t.tmuxOutput(args...); err != nil {
		return createTerminalResponse{}, err
	}
	if _, err := t.tmuxOutput("set-option", "-t", id, "history-limit", strconv.Itoa(historyLimit)); err != nil {
		_ = t.tmuxCmd("kill-session", "-t", id).Run()
		return createTerminalResponse{}, err
	}
	return createTerminalResponse{ID: id, Cwd: cwd}, nil
}

type terminalInfo struct {
	ID        string `json:"id"`
	Cwd       string `json:"cwd"`
	CreatedAt string `json:"created_at"`
	Busy      bool   `json:"busy"`
}

// sessionInfo returns session id's cwd, creation time and whether it is busy with an exec
// or a foreground command.
func (t *terminalHost) sessionInfo(id string) (terminalInfo, error) {
	cwd, err := t.tmuxOutput("display-message", "-p", "-t", id, "#{pane_current_path}")
	if err != nil {
		return terminalInfo{}, err
	}
	createdRaw, err := t.tmuxOutput("display-message", "-p", "-t", id, "#{session_created}")
	if err != nil {
		return terminalInfo{}, err
	}
	paneBusy, err := t.isPaneBusy(id)
	if err != nil {
		return terminalInfo{}, err
	}
	createdUnix, _ := strconv.ParseInt(strings.TrimSpace(createdRaw), 10, 64)
	_, execBusy := t.busy[id]
	busy := execBusy || paneBusy
	return terminalInfo{
		ID:        id,
		Cwd:       strings.TrimSpace(cwd),
		CreatedAt: time.Unix(createdUnix, 0).UTC().Format(time.RFC3339),
		Busy:      busy,
	}, nil
}

// handleList is GET /terminals: every session of this server, sorted by id. A session whose details
// cannot be read is logged with CodeInternal and left out.
func (t *terminalHost) handleList(w http.ResponseWriter, r *http.Request) {
	names, err := t.listSessionNames()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	ids := make([]string, 0, len(names))
	for id := range names {
		if t.names.MatchString(id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)

	t.mu.Lock()
	defer t.mu.Unlock()
	list := make([]terminalInfo, 0, len(ids))
	for _, id := range ids {
		info, err := t.sessionInfo(id)
		if err != nil {
			slog.Error("terminal info failed", "code", CodeInternal, "terminal", id, "err", err)
			continue
		}
		list = append(list, info)
	}
	writeJSON(w, http.StatusOK, list)
}

type execRequest struct {
	Command        string `json:"command"`
	TimeoutSeconds *int   `json:"timeout_seconds"`
	MaxBytes       *int   `json:"max_bytes"`
}

type execResponse struct {
	ExitCode  *int   `json:"exit_code"`
	Output    string `json:"output"`
	Truncated bool   `json:"truncated"`
	TimedOut  bool   `json:"timed_out"`
	// Killed is true when the command outlived its timeout and its process group was killed;
	// the shell is still usable.
	Killed bool `json:"killed"`
	// Interrupted is true when POST /terminals/{id}/interrupt ended the command; the shell is
	// still usable.
	Interrupted bool `json:"interrupted"`
	// ShellEnded is true when the shell did not answer within killGrace of that kill and the
	// session was ended with every process under it; the terminal id is gone.
	ShellEnded bool `json:"shell_ended"`
}

// handleExec runs one command in session id and waits for its exit marker. The command is
// evaluated in a subshell with stdin closed, so nothing it does to shell state (set -e, exit,
// exec, cd) outlives it or ends the session, and it cannot swallow what is typed after it.
// A command still running at its timeout is killed (see endCommand).
func (t *terminalHost) handleExec(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !t.requireSession(w, r, id) {
		return
	}
	var req execRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.Command) == "" {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "command is required")
		return
	}
	timeout := defaultExecTO
	if req.TimeoutSeconds != nil {
		timeout = *req.TimeoutSeconds
	}
	if timeout < 1 || timeout > maxExecTO {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "timeout_seconds must be 1..3600")
		return
	}
	maxBytes := defaultMaxBytes
	if req.MaxBytes != nil {
		maxBytes = *req.MaxBytes
	}
	if maxBytes < 1 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "max_bytes must be positive")
		return
	}

	t.mu.Lock()
	if _, ok := t.busy[id]; ok {
		t.mu.Unlock()
		writeError(w, r, http.StatusConflict, CodeBusy, "terminal is busy")
		return
	}
	paneBusy, err := t.isPaneBusy(id)
	if err != nil {
		t.mu.Unlock()
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	if paneBusy {
		t.mu.Unlock()
		writeError(w, r, http.StatusConflict, CodeBusy, "terminal is busy")
		return
	}
	stop := make(chan struct{})
	t.busy[id] = stop
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.busy, id)
		t.mu.Unlock()
	}()

	nonceBytes := make([]byte, 8)
	if _, err := rand.Read(nonceBytes); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, "nonce")
		return
	}
	nonce := hex.EncodeToString(nonceBytes)
	execLine := "printf '\\n" + execBegin + "%s\\n' " + shellSingleQuote(nonce) + "; ( eval " + shellSingleQuote(req.Command) + " ) </dev/null; printf '\\n" + execMarker + "%s %d\\n' " + shellSingleQuote(nonce) + " $?"
	if err := t.tmuxCmd("send-keys", "-t", id, "-l", "--", execLine).Run(); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, "send-keys: "+err.Error())
		return
	}
	if err := t.tmuxCmd("send-keys", "-t", id, "Enter").Run(); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, "send-keys enter: "+err.Error())
		return
	}

	var resp execResponse
	code, output, capOut, ok, err := t.awaitMarker(id, nonce, time.Now().Add(time.Duration(timeout)*time.Second), stop)
	if err != nil {
		writeTmuxError(w, r, id, err)
		return
	}
	if ok {
		resp.ExitCode = &code
	} else {
		resp.Interrupted = isClosed(stop)
		resp.TimedOut = !resp.Interrupted
		output = partialExecOutput(capOut, nonce)
		resp.Killed, resp.ShellEnded = t.endCommand(id, nonce, timeout)
		if resp.Killed && resp.Interrupted {
			slog.Warn("terminal command interrupted", "code", CodeCommandInterrupted, "terminal", id)
		} else if resp.Killed {
			slog.Warn("terminal command killed at its timeout", "code", CodeCommandTimeout, "terminal", id, "timeout_seconds", timeout)
		}
	}

	truncated, trunc := truncateHeadTail(output, maxBytes)
	resp.Output = truncated
	resp.Truncated = trunc
	writeJSON(w, http.StatusOK, resp)
}

// isClosed reports whether stop is closed.
func isClosed(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// awaitMarker polls session id's pane until the exit-code line of the exec with nonce appears, deadline
// passes or stop (nil for none) is closed. It returns the exit code and output when ok, and always
// the last capture.
func (t *terminalHost) awaitMarker(id, nonce string, deadline time.Time, stop <-chan struct{}) (code int, output, capture string, ok bool, err error) {
	for {
		capture, err = t.tmuxOutput("capture-pane", "-p", "-J", "-t", id, "-S", "-")
		if err != nil {
			return 0, "", "", false, err
		}
		if code, output, ok = parseExecCapture(capture, nonce); ok {
			return code, output, capture, true, nil
		}
		if time.Now().After(deadline) || isClosed(stop) {
			return 0, "", capture, false, nil
		}
		time.Sleep(execPollInterval)
	}
}

// endCommand deals with a command that outlived its timeout or was interrupted: it kills the pane's foreground
// process group, then waits up to killGrace for the shell to print the exec marker. A shell
// that does so is killed=true and stays; one that does not is ended with every process under
// it (shellEnded=true), so a wedged shell is never left behind for the next exec to queue on.
func (t *terminalHost) endCommand(id, nonce string, timeout int) (killed, shellEnded bool) {
	if err := t.killForeground(id); err != nil {
		slog.Error("terminal foreground kill failed", "code", CodeInternal, "terminal", id, "err", err)
	} else if _, _, _, ok, err := t.awaitMarker(id, nonce, time.Now().Add(t.killGrace), nil); err == nil && ok {
		return true, false
	}
	if err := t.kill(id, true); err != nil {
		slog.Error("terminal kill failed", "code", CodeInternal, "terminal", id, "err", err)
	}
	slog.Error("terminal shell unresponsive after its command was killed, session ended", "code", CodeShellUnresponsive, "terminal", id, "timeout_seconds", timeout)
	return false, true
}

// processEntry is one row of the process table.
type processEntry struct{ pid, pgid int }

// listProcesses returns the processes that have tty (such as "pts/3") as their controlling
// terminal, as pid and process group.
func listProcesses(tty string) ([]processEntry, error) {
	out, err := exec.Command("ps", "-t", tty, "-o", "pid=,pgid=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps -t %s: %w", tty, err)
	}
	var procs []processEntry
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		pgid, err2 := 0, error(nil)
		if len(f) == 2 {
			pgid, err2 = strconv.Atoi(f[1])
		}
		if len(f) != 2 || err1 != nil || err2 != nil {
			return nil, fmt.Errorf("ps -t %s: unreadable row %q", tty, line)
		}
		procs = append(procs, processEntry{pid, pgid})
	}
	return procs, nil
}

// panePID returns the pid of session id's shell.
func (t *terminalHost) panePID(id string) (int, error) {
	out, err := t.tmuxOutput("display-message", "-p", "-t", id, "#{pane_pid}")
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("pane pid %q: %w", strings.TrimSpace(out), err)
	}
	return pid, nil
}

// killForeground SIGKILLs the foreground process group of session id's terminal, the running
// command and everything it started, unless that group is the shell's own.
func (t *terminalHost) killForeground(id string) error {
	pid, err := t.panePID(id)
	if err != nil {
		return err
	}
	fg, own, err := shellGroups(pid)
	if err != nil {
		return err
	}
	if fg <= 0 || fg == own {
		return nil
	}
	if err := syscall.Kill(-fg, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		return fmt.Errorf("kill group %d: %w", fg, err)
	}
	return nil
}

// killTree SIGKILLs every process on the controlling terminal tty, with each process group
// they occupy. A background job started from the shell keeps that terminal after its subshell
// exits and Nas's exec leaves it orphaned, so walking children would miss it. Nas's own group
// is never signalled. A process that started its own session (setsid) is out of reach.
func killTree(tty string) error {
	procs, err := listProcesses(tty)
	if err != nil {
		return err
	}
	self := syscall.Getpgrp()
	groups := map[int]bool{}
	for _, p := range procs {
		if p.pgid > 1 && p.pgid != self {
			groups[p.pgid] = true
		}
	}
	for g := range groups {
		_ = syscall.Kill(-g, syscall.SIGKILL)
	}
	for _, p := range procs {
		if p.pid != os.Getpid() {
			_ = syscall.Kill(p.pid, syscall.SIGKILL)
		}
	}
	return nil
}

// parseExecCapture finds the exit-code line of the exec with nonce in a pane capture and returns
// the output between its begin line and that line. ok is false until the exit-code line appears.
// Both lines are found by their nonce, never by the echo of the typed command: a command echo that
// fills the pane's width is joined by capture-pane -J to the output that follows it, and an echo
// cannot be told from the output by its shape.
func parseExecCapture(capture, nonce string) (exitCode int, output string, ok bool) {
	capture = normalizePane(capture)
	endTok := execMarker + nonce + " "
	end := strings.Index(capture, endTok)
	for end >= 0 {
		rest := capture[end+len(endTok):]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[:nl]
		}
		if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil {
			body, begun := afterBegin(capture[:end], nonce)
			if !begun {
				return 0, "", false
			}
			return n, strings.TrimSuffix(body, "\n"), true
		}
		next := strings.Index(capture[end+len(endTok):], endTok)
		if next < 0 {
			break
		}
		end += len(endTok) + next
	}
	return 0, "", false
}

// partialExecOutput returns what the exec with nonce has printed so far, for a timed-out exec.
func partialExecOutput(capture, nonce string) string {
	body, _ := afterBegin(normalizePane(capture), nonce)
	return strings.TrimRight(body, "\n")
}

// afterBegin returns the text after the begin line of the exec with nonce, and whether that line
// is there.
func afterBegin(capture, nonce string) (string, bool) {
	tok := execBegin + nonce
	i := strings.Index(capture, tok)
	if i < 0 {
		return "", false
	}
	rest := capture[i+len(tok):]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		return rest[nl+1:], true
	}
	return "", true
}

func normalizePane(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// truncateHeadTail keeps s within maxBytes by eliding its middle, and reports whether it did.
func truncateHeadTail(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	elided := len(s)
	note := fmt.Sprintf("\n... [%d bytes elided] ...\n", elided)
	if len(note) >= maxBytes {
		return s[:maxBytes], true
	}
	keep := maxBytes - len(note)
	head := keep / 2
	tail := keep - head
	return s[:head] + note + s[len(s)-tail:], true
}

// shellSingleQuote quotes s as a single POSIX shell word.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type captureResponse struct {
	Output string `json:"output"`
}

// handleCapture is GET /terminals/{id}/capture: the last lines (default 200) of the pane.
func (t *terminalHost) handleCapture(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !t.requireSession(w, r, id) {
		return
	}
	lines := defaultCaptureN
	if raw := strings.TrimSpace(r.URL.Query().Get("lines")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "lines must be a positive integer")
			return
		}
		lines = n
	}
	out, err := t.tmuxOutput("capture-pane", "-p", "-t", id, "-S", fmt.Sprintf("-%d", lines))
	if err != nil {
		writeTmuxError(w, r, id, err)
		return
	}
	writeJSON(w, http.StatusOK, captureResponse{Output: out})
}

type keysRequest struct {
	Keys []string `json:"keys"`
	// Literal sends each entry as the text it is, where otherwise a name such as Enter or C-c
	// is read as the key it names.
	Literal bool `json:"literal"`
}

// handleKeys is POST /terminals/{id}/keys: sends keys to the pane with tmux send-keys, as
// key names or, when literal, as typed text.
func (t *terminalHost) handleKeys(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !t.requireSession(w, r, id) {
		return
	}
	var req keysRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	if len(req.Keys) == 0 {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "keys is required")
		return
	}
	args := []string{"send-keys", "-t", id}
	if req.Literal {
		args = append(args, "-l")
	}
	args = append(args, "--")
	args = append(args, req.Keys...)
	if err := t.tmuxCmd(args...).Run(); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, "send-keys: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"sent": true})
}

type interruptResponse struct {
	// Interrupted is true when a command was running and has been cancelled; false when nothing
	// ran.
	Interrupted bool `json:"interrupted"`
	// Killed is true when the command did not stop on Ctrl-C within killGrace and its process
	// group was killed.
	Killed bool `json:"killed"`
}

// handleInterrupt is POST /terminals/{id}/interrupt: cancels the command running in the session
// and leaves the shell alive. An exec in flight is ended through its own kill path, since Ctrl-C
// would make the shell drop the line that prints the exec marker; any other foreground command
// gets Ctrl-C, then the foreground process group is killed if the pane is still busy after
// killGrace. With nothing running it answers interrupted false.
func (t *terminalHost) handleInterrupt(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !t.requireSession(w, r, id) {
		return
	}
	t.mu.Lock()
	stop := t.busy[id]
	if stop != nil && !isClosed(stop) {
		close(stop)
	}
	t.mu.Unlock()
	if stop != nil {
		writeJSON(w, http.StatusOK, interruptResponse{Interrupted: true})
		return
	}
	busy, err := t.isPaneBusy(id)
	if err != nil {
		writeTmuxError(w, r, id, err)
		return
	}
	if !busy {
		writeJSON(w, http.StatusOK, interruptResponse{})
		return
	}
	if err := t.tmuxCmd("send-keys", "-t", id, "C-c").Run(); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, "send-keys: "+err.Error())
		return
	}
	resp := interruptResponse{Interrupted: true}
	for deadline := time.Now().Add(t.killGrace); ; time.Sleep(execPollInterval) {
		if busy, err = t.isPaneBusy(id); err != nil {
			writeTmuxError(w, r, id, err)
			return
		}
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			if err := t.killForeground(id); err != nil {
				writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
				return
			}
			resp.Killed = true
			slog.Warn("terminal command ignored Ctrl-C; its process group was killed", "code", CodeInterruptEscalated, "terminal", id)
			break
		}
	}
	slog.Info("terminal command interrupted", "code", CodeCommandInterrupted, "terminal", id)
	writeJSON(w, http.StatusOK, resp)
}

// handleDelete is DELETE /terminals/{id}: kills the session. With ?tree=true every process the
// shell started, background jobs included, is killed with it. A session that is already gone
// is a success.
func (t *terminalHost) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !t.names.MatchString(id) {
		writeError(w, r, http.StatusNotFound, CodeNotFound, "not_found")
		return
	}
	if err := t.kill(id, r.URL.Query().Get("tree") == "true"); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// kill ends session id; a session that is already gone is not an error. With tree, every
// process under the shell is killed first.
func (t *terminalHost) kill(id string, tree bool) error {
	if !t.hasSession(id) {
		return nil
	}
	if tree {
		tty, err := t.tmuxOutput("display-message", "-p", "-t", id, "#{pane_tty}")
		if err != nil {
			return err
		}
		if err := killTree(strings.TrimPrefix(strings.TrimSpace(tty), "/dev/")); err != nil {
			return err
		}
		if !t.hasSession(id) {
			return nil
		}
	}
	if err := t.tmuxCmd("kill-session", "-t", id).Run(); err != nil {
		return fmt.Errorf("kill-session: %w", err)
	}
	return nil
}

// register mounts the /terminals routes on mux.
func (t *terminalHost) register(mux *http.ServeMux) {
	mux.HandleFunc("POST /terminals", t.handleCreate)
	mux.HandleFunc("GET /terminals", t.handleList)
	mux.HandleFunc("POST /terminals/{id}/exec", t.handleExec)
	mux.HandleFunc("GET /terminals/{id}/capture", t.handleCapture)
	mux.HandleFunc("POST /terminals/{id}/keys", t.handleKeys)
	mux.HandleFunc("POST /terminals/{id}/interrupt", t.handleInterrupt)
	mux.HandleFunc("DELETE /terminals/{id}", t.handleDelete)
}

// filepathIsAbs reports whether p is an absolute POSIX path, regardless of the build OS.
func filepathIsAbs(p string) bool {
	return len(p) > 0 && p[0] == '/'
}
