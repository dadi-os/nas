package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/web"
)

// shellTerminals serves the web package's terminal tabs: a user tab's shell (u<n>) is on user,
// the owner's tmux server, and a helper's tab shows its shell (t<n>) on helpers, the server the
// /terminals routes use.
type shellTerminals struct {
	user    *terminalHost
	helpers *terminalHost
	runner  *helpers.Runner
}

// server is the tmux host of session id, by its prefix.
func (s shellTerminals) server(id string) *terminalHost {
	if s.user.names.MatchString(id) {
		return s.user
	}
	return s.helpers
}

func (s shellTerminals) Home() string { return s.user.host.defaultCwd() }

func (s shellTerminals) Create(cwd, history string) (string, string, error) {
	created, err := s.user.create("", cwd, history)
	var api apiError
	if errors.As(err, &api) {
		return "", "", web.Error{Status: api.status, Code: api.code, Message: api.message}
	}
	return created.ID, created.Cwd, err
}

func (s shellTerminals) Forget(history string) error { return s.user.forgetHistory(history) }

func (s shellTerminals) Kill(id string) error { return s.server(id).kill(id, true) }

// Helper is the status of the task whose shell is session id, with its run while it works.
func (s shellTerminals) Helper(id string) (web.HelperState, bool) {
	status, driving, ok := s.runner.Holder(helpers.TerminalKind, id)
	state := web.HelperState{Status: string(status)}
	if driving != nil {
		state.Driving = &web.Driving{Task: driving.Task, Since: driving.Since, Instruction: driving.Instruction}
	}
	return state, ok
}

// List reads every session's foreground command and directory, one tmux call per server. A session
// with several panes is busy when any of them is, and carries that pane's command and directory.
func (s shellTerminals) List() (map[string]web.TerminalState, error) {
	sessions := map[string]web.TerminalState{}
	for _, t := range []*terminalHost{s.user, s.helpers} {
		out, err := t.tmuxCmd("list-panes", "-a", "-F", "#{session_name}\t#{pane_pid}\t#{pane_current_path}").CombinedOutput()
		if err != nil {
			if isTmuxIdleError(err, out) {
				continue
			}
			return nil, fmt.Errorf("tmux list-panes: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		t.mu.Lock()
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.SplitN(line, "\t", 3)
			if len(f) != 3 || !t.names.MatchString(f[0]) {
				continue
			}
			pid, err := strconv.Atoi(f[1])
			if err != nil {
				t.mu.Unlock()
				return nil, fmt.Errorf("tmux list-panes: pane pid %q: %w", f[1], err)
			}
			fg, own, err := shellGroups(pid)
			if err != nil {
				t.mu.Unlock()
				return nil, err
			}
			state := web.TerminalState{Cwd: f[2]}
			if fg > 0 && fg != own {
				state.Busy = true
				if state.Command, err = groupCommand(fg); err != nil {
					t.mu.Unlock()
					return nil, err
				}
			}
			if _, execBusy := t.busy[f[0]]; execBusy {
				state.Busy = true
			}
			if sessions[f[0]].Busy && !state.Busy {
				continue
			}
			sessions[f[0]] = state
		}
		t.mu.Unlock()
	}
	return sessions, nil
}

// Idle looks at every process on each of session id's pane ttys, the set a kill ends, so a
// background or stopped job counts though List does not call the session busy for it.
func (s shellTerminals) Idle(id string) (bool, error) {
	t := s.server(id)
	out, err := t.tmuxCmd("list-panes", "-a", "-F", "#{session_name}\t#{pane_pid}\t#{pane_tty}").CombinedOutput()
	if err != nil {
		if isTmuxIdleError(err, out) {
			return false, web.ErrTerminalGone
		}
		return false, fmt.Errorf("tmux list-panes: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	t.mu.Lock()
	_, running := t.busy[id]
	t.mu.Unlock()
	found := false
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 || f[0] != id {
			continue
		}
		found = true
		shell, err := strconv.Atoi(f[1])
		if err != nil {
			return false, fmt.Errorf("tmux list-panes: pane pid %q: %w", f[1], err)
		}
		procs, err := listProcesses(strings.TrimPrefix(f[2], "/dev/"))
		if err != nil {
			return false, err
		}
		for _, p := range procs {
			if p.pid != shell {
				return false, nil
			}
		}
	}
	if !found {
		return false, web.ErrTerminalGone
	}
	return !running, nil
}

// Dir is dir as terminalHost.create takes a cwd.
func (s shellTerminals) Dir(dir string) (string, error) {
	dir, err := startDir(dir)
	var api apiError
	if errors.As(err, &api) {
		return "", web.Error{Status: api.status, Code: api.code, Message: api.message}
	}
	return dir, err
}

// Cwd reads the directory of session id's pane, one tmux call.
func (s shellTerminals) Cwd(id string) (string, error) {
	out, err := s.server(id).tmuxOutput("display-message", "-p", "-t", id, "#{pane_current_path}")
	return strings.TrimRight(out, "\n"), err
}

// ChangeDir types `cd` to dir into session id when it is idle at a prompt and no exec runs in it.
// The line editor reads what is typed before the shell does, so a dir that holds a control character
// (which would edit the line, or run it) is an invalid_request Error and nothing is sent; and the
// prompt's line is emptied first, so `cd` is never added to a command left half typed there.
func (s shellTerminals) ChangeDir(id, dir string) error {
	if strings.ContainsFunc(dir, unicode.IsControl) {
		return web.Error{Status: http.StatusBadRequest, Code: CodeInvalidRequest, Message: "cwd holds a control character, so it cannot be typed into a shell"}
	}
	t := s.server(id)
	t.mu.Lock()
	_, running := t.busy[id]
	t.mu.Unlock()
	busy, err := t.isPaneBusy(id)
	if err != nil {
		return err
	}
	if running || busy {
		return web.ErrTerminalBusy
	}
	if err := t.tmuxCmd("send-keys", "-t", id, "C-e", "C-u").Run(); err != nil {
		return fmt.Errorf("send-keys: %w", err)
	}
	if err := t.tmuxCmd("send-keys", "-t", id, "-l", "--", "cd -- "+shellSingleQuote(dir)).Run(); err != nil {
		return fmt.Errorf("send-keys: %w", err)
	}
	return t.tmuxCmd("send-keys", "-t", id, "Enter").Run()
}

// Attach starts a tmux control-mode client on session id. Control mode speaks over plain pipes, so
// no pty is allocated: output arrives as %output lines, input goes in as send-keys -H, and the
// window size is the client's own (refresh-client -C).
func (s shellTerminals) Attach(id string, cols, rows int) (web.TerminalConn, error) {
	t := s.server(id)
	if !t.names.MatchString(id) || !t.hasSession(id) {
		return nil, web.ErrTerminalGone
	}
	cmd := t.tmuxCmd("-C", "attach-session", "-t", id)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("tmux -C attach-session: %w", err)
	}
	c := &tmuxConn{t: t, id: id, cmd: cmd, stdin: stdin, out: make(chan []byte, 64), done: make(chan struct{})}
	go c.read(stdout)
	if err := c.Resize(cols, rows); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// tmuxConn is a control-mode client of one tmux session.
type tmuxConn struct {
	t     *terminalHost
	id    string
	cmd   *exec.Cmd
	stdin io.WriteCloser
	wmu   sync.Mutex
	out   chan []byte
	done  chan struct{}
	once  sync.Once
}

func (c *tmuxConn) Output() <-chan []byte { return c.out }

// read turns %output lines into output chunks until tmux exits, then closes the output.
func (c *tmuxConn) read(r io.Reader) {
	defer func() {
		_ = c.cmd.Wait()
		close(c.out)
	}()
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if rest, ok := strings.CutPrefix(strings.TrimRight(string(line), "\r\n"), "%output "); ok {
			if _, data, found := strings.Cut(rest, " "); found {
				select {
				case c.out <- unescapeOutput(data):
				case <-c.done:
					return
				}
			}
		}
		if err != nil || strings.HasPrefix(string(line), "%exit") {
			return
		}
	}
}

// unescapeOutput undoes tmux's control-mode escaping: characters below space and the backslash
// arrive as a backslash and three octal digits.
func unescapeOutput(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				out = append(out, byte(n))
				i += 3
				continue
			}
		}
		out = append(out, s[i])
	}
	return out
}

func (c *tmuxConn) command(format string, args ...any) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := fmt.Fprintf(c.stdin, format+"\n", args...)
	return err
}

// Write sends p as hexadecimal bytes in chunks, which reach the pane unchanged.
func (c *tmuxConn) Write(p []byte) error {
	for len(p) > 0 {
		n := min(len(p), 256)
		hex := make([]string, n)
		for i, b := range p[:n] {
			hex[i] = fmt.Sprintf("%02x", b)
		}
		if err := c.command("send-keys -t %s -H %s", c.id, strings.Join(hex, " ")); err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

func (c *tmuxConn) Resize(cols, rows int) error {
	return c.command("refresh-client -C %dx%d", cols, rows)
}

// Replay draws the pane's last 2000 lines and visible screen and puts the cursor back. A pane in
// the alternate screen (an editor, a pager) is drawn as that screen.
func (c *tmuxConn) Replay() ([]byte, error) {
	state, err := c.t.tmuxOutput("display-message", "-p", "-t", c.id, "#{alternate_on} #{cursor_x} #{cursor_y}")
	if err != nil {
		return nil, err
	}
	f := strings.Fields(state)
	if len(f) != 3 {
		return nil, fmt.Errorf("pane state %q", strings.TrimSpace(state))
	}
	x, err1 := strconv.Atoi(f[1])
	y, err2 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("pane cursor %q", strings.TrimSpace(state))
	}
	args := []string{"capture-pane", "-p", "-e", "-t", c.id}
	prefix := "\x1b[2J\x1b[H"
	if f[0] == "1" {
		args = append(args, "-a")
		prefix = "\x1b[?1049h" + prefix
	} else {
		args = append(args, "-S", "-2000")
	}
	text, err := c.t.tmuxOutput(args...)
	if err != nil {
		return nil, err
	}
	text = strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\r\n")
	return []byte(prefix + text + fmt.Sprintf("\x1b[%d;%dH", y+1, x+1)), nil
}

// Close ends the control client; tmux exits when its input closes, and is killed if it does not.
func (c *tmuxConn) Close() error {
	c.once.Do(func() {
		close(c.done)
		_ = c.stdin.Close()
		time.AfterFunc(2*time.Second, func() { _ = c.cmd.Process.Kill() })
	})
	return nil
}
