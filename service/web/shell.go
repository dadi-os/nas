package web

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// ErrTerminalGone is what Terminals.Attach returns for a session that no longer exists.
var ErrTerminalGone = errors.New("terminal session is gone")

// ErrTaskNotFound is what Tasks.Task returns for a task that does not exist.
var ErrTaskNotFound = errors.New("helper task does not exist")

// TerminalState is one tmux session as the host reports it.
type TerminalState struct {
	Busy bool
	Cwd  string
}

// Terminals is the tmux host terminal tabs run on. Sessions are t<n>; Create and Kill are the
// host's own, so a terminal tab and an agent's POST /terminals are the same kind of session.
type Terminals interface {
	// Home is the working directory a session gets when none is asked for.
	Home() string
	// Create starts a session in cwd (Home when empty) and returns its id and directory. A cwd that
	// is not an existing absolute directory is an Error.
	Create(cwd string) (id, dir string, err error)
	// Kill ends the session with every process under it; a session already gone is not an error.
	Kill(id string) error
	// List returns every t<n> session.
	List() (map[string]TerminalState, error)
	// Attach opens an interactive connection to session id at cols by rows, or ErrTerminalGone.
	Attach(id string, cols, rows int) (TerminalConn, error)
	// Helper returns the status of the helper task whose shell is session id; ok is false when
	// no task works in it. A reconcile leaves such a session alone.
	Helper(id string) (status string, ok bool)
}

// TerminalConn is one live connection to a terminal's pane, shared by every viewer of its tab.
type TerminalConn interface {
	// Output carries the pane's output in order and closes when the session ends or the
	// connection is closed.
	Output() <-chan []byte
	// Write sends p to the pane as typed input.
	Write(p []byte) error
	// Resize sets the size of the window the pane shows in.
	Resize(cols, rows int) error
	// Replay returns bytes that draw the pane's recent scrollback and visible screen on a fresh
	// terminal, ending with the cursor in place.
	Replay() ([]byte, error)
	// Close releases the connection and what it holds.
	Close() error
}

// TaskInfo is a helper task as a session tab mirrors it.
type TaskInfo struct {
	Status    string
	ReportSeq int64
}

// Tasks looks up helper tasks. Task returns ErrTaskNotFound for one that does not exist.
type Tasks interface {
	Task(kind, id string) (TaskInfo, error)
}

// ShellConfig is what terminal and session tabs run on; both are required.
type ShellConfig struct {
	Terminals Terminals
	Tasks     Tasks
	// Every is the reconcile interval.
	Every time.Duration
}

// shellState is the terminal and session side of a Manager.
type shellState struct {
	terminals Terminals
	tasks     Tasks
	mu        sync.Mutex
	ptys      map[string]*ptyHub
	// orphans counts the reconciles that saw each stray session, which is logged on the second so a
	// session made a moment before its tab is recorded is not reported.
	orphans map[string]int
}

// StartShell enables terminal and session tabs, reconciles them with the box once, and keeps doing
// so every c.Every until stop closes. Before it is called such tabs answer web_unavailable.
func (m *Manager) StartShell(c ShellConfig, stop <-chan struct{}) error {
	if c.Terminals == nil || c.Tasks == nil || c.Every <= 0 {
		return errors.New("the shell needs terminals, tasks and a reconcile interval")
	}
	m.shellMu.Lock()
	m.shell = &shellState{terminals: c.Terminals, tasks: c.Tasks, ptys: map[string]*ptyHub{}, orphans: map[string]int{}}
	m.shellMu.Unlock()
	m.ReconcileShell()
	go func() {
		t := time.NewTicker(c.Every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				m.ReconcileShell()
			}
		}
	}()
	return nil
}

func (m *Manager) shellOf() (*shellState, error) {
	m.shellMu.Lock()
	defer m.shellMu.Unlock()
	if m.shell == nil {
		return nil, Error{503, CodeWebUnavailable, "terminals and sessions are not available yet"}
	}
	return m.shell, nil
}

// createTerminal makes the tmux session of a terminal tab and records the tab. A create that
// repeats a client tab id returns the tab that exists and starts nothing.
func (m *Manager) createTerminal(workspace string, req TabCreate, createdBy string) (Tab, bool, error) {
	sh, err := m.shellOf()
	if err != nil {
		return Tab{}, false, err
	}
	if req.TerminalID != "" {
		return Tab{}, false, invalid("terminal_id is chosen by the box")
	}
	if req.ID != "" {
		l := m.tabLock(req.ID)
		l.Lock()
		defer l.Unlock()
		if d, err := m.store.Tab(req.ID); err == nil {
			if d.WorkspaceID != workspace {
				return Tab{}, false, Error{409, CodeTabIDConflict, "tab " + req.ID + " exists in another workspace"}
			}
			return d.Tab, false, nil
		}
	}
	cwd, err := m.terminalCwd(sh, workspace, req)
	if err != nil {
		return Tab{}, false, err
	}
	id, _, err := sh.terminals.Create(cwd)
	if err != nil {
		return Tab{}, false, err
	}
	req.TerminalID = id
	tab, made, err := m.store.CreateTabOnce(workspace, req, createdBy)
	if err != nil || !made {
		m.killTerminal(sh, id)
		return tab, false, err
	}
	return tab, true, nil
}

// OpenAgentTerminal records tab id, a terminal tab in agent's workspace (made the first time), for
// session terminal, the shell of a helper task, and returns the id. The tab is made by
// agent:<agent> and titled title; no tmux session is started, the helper's own is shown. A repeat
// for the same id returns the tab that exists; one that shows another session is an error.
func (m *Manager) OpenAgentTerminal(agent, id, title, terminal string) (string, error) {
	if _, err := m.shellOf(); err != nil {
		return "", err
	}
	ws, err := m.store.EnsureAgentWorkspace(agent, FitName(agent))
	if err != nil {
		return "", err
	}
	tab, made, err := m.store.CreateTabOnce(ws, TabCreate{ID: id, Kind: KindTerminal, Title: title, TerminalID: terminal}, "agent:"+agent)
	if err != nil {
		return "", err
	}
	if !made && tab.TerminalID != terminal {
		return "", internal("tab %s shows terminal %s, not %s", id, tab.TerminalID, terminal)
	}
	return tab.ID, nil
}

// CloseAgentTerminal removes the tab of a helper's shell; the tmux session is the helper's to end.
// A tab already gone, closed by Ankur or dropped by a restart, is not an error.
func (m *Manager) CloseAgentTerminal(id string) error {
	if err := m.store.DeleteTab(id); err != nil && !isMissing(err) {
		return err
	}
	return nil
}

// terminalCwd is the directory a new terminal tab starts in: the request's, else the folder's bound
// path when it is a directory, else "" for the box home.
func (m *Manager) terminalCwd(sh *shellState, workspace string, req TabCreate) (string, error) {
	if req.Cwd != "" {
		if err := validateBoxPath(req.Cwd); err != nil {
			return "", err
		}
		return boxDir(sh.terminals.Home(), req.Cwd), nil
	}
	if f, ok := m.store.Folder(req.FolderID); ok && f.WorkspaceID == workspace && f.Path != "" {
		if dir := boxDir(sh.terminals.Home(), f.Path); isDir(dir) {
			return dir, nil
		}
	}
	return "", nil
}

// boxDir turns a box:// address into a path under home and leaves an absolute path as it is.
func boxDir(home, p string) string {
	if rest, ok := strings.CutPrefix(p, "box://"); ok {
		return strings.TrimSuffix(home, "/") + "/" + rest
	}
	return p
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func (m *Manager) killTerminal(sh *shellState, id string) {
	if err := sh.terminals.Kill(id); err != nil {
		slog.Error("kill terminal failed", "code", LogTerminalKillFailed, "terminal", id, "err", err)
	}
}

// checkTask refuses a session tab for a helper task that does not exist.
func (m *Manager) checkTask(req TabCreate) error {
	if req.TaskKind == "" || req.TaskID == "" {
		return nil
	}
	sh, err := m.shellOf()
	if err != nil {
		return err
	}
	if _, err := sh.tasks.Task(req.TaskKind, req.TaskID); err != nil {
		return taskError(req.TaskKind, req.TaskID, err)
	}
	return nil
}

func taskError(kind, id string, err error) error {
	if errors.Is(err, ErrTaskNotFound) {
		return Error{404, CodeTaskNotFound, fmt.Sprintf("task/%s/%s does not exist", kind, id)}
	}
	return internal("task/%s/%s: %v", kind, id, err)
}

// ReconcileShell makes terminal and session tabs true to the box: a tab whose tmux session or
// helper task vanished becomes gone, the rest carry their live state, and a tmux session that no
// tab and no helper owns is logged once and left alone.
func (m *Manager) ReconcileShell() {
	sh, err := m.shellOf()
	if err != nil {
		return
	}
	tabs := m.store.ShellTabs()
	sessions, listErr := sh.terminals.List()
	if listErr != nil {
		slog.Error("list terminals failed", "code", LogTerminalListFailed, "err", listErr)
	}
	known := map[string]bool{}
	for _, tab := range tabs {
		switch tab.Kind {
		case KindTerminal:
			known[tab.TerminalID] = true
			if listErr == nil {
				m.reconcileTerminal(sh, tab, sessions)
			}
		case KindSession:
			m.reconcileSession(sh, tab)
		}
	}
	if listErr != nil {
		return
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for id := range sessions {
		if _, helped := sh.terminals.Helper(id); known[id] || helped {
			continue
		}
		if sh.orphans[id]++; sh.orphans[id] == 2 {
			slog.Warn("terminal session belongs to no tab and no helper", "code", LogTerminalOrphan, "terminal", id)
		}
	}
	for id := range sh.orphans {
		if _, ok := sessions[id]; !ok {
			delete(sh.orphans, id)
		}
	}
}

func (m *Manager) reconcileTerminal(sh *shellState, tab Tab, sessions map[string]TerminalState) {
	s, alive := sessions[tab.TerminalID]
	state := TabLive
	if !alive {
		state = TabGone
	}
	live := TerminalLive{Alive: alive, Busy: s.Busy, Cwd: s.Cwd}
	if alive {
		live.Helper, _ = sh.terminals.Helper(tab.TerminalID)
	}
	if tab.State == state && tab.Terminal != nil && *tab.Terminal == live {
		return
	}
	if tab.State != TabGone && !alive {
		slog.Warn("terminal tab lost its tmux session", "code", LogTerminalGone, "tab", tab.ID, "terminal", tab.TerminalID)
	}
	if err := m.store.UpdateTab(tab.ID, TabUpdate{State: &state, Terminal: &live}); err != nil && !isMissing(err) {
		slog.Error("update terminal tab failed", "code", CodeInternal, "tab", tab.ID, "err", err)
	}
}

func (m *Manager) reconcileSession(sh *shellState, tab Tab) {
	info, err := sh.tasks.Task(tab.TaskKind, tab.TaskID)
	if errors.Is(err, ErrTaskNotFound) {
		if tab.State != TabGone {
			slog.Warn("session tab lost its task", "code", LogSessionGone, "tab", tab.ID, "task", tab.TaskKind+"/"+tab.TaskID)
			gone := TabGone
			if err := m.store.UpdateTab(tab.ID, TabUpdate{State: &gone, Session: &SessionLive{Status: "gone"}}); err != nil && !isMissing(err) {
				slog.Error("update session tab failed", "code", CodeInternal, "tab", tab.ID, "err", err)
			}
		}
		return
	}
	if err != nil {
		slog.Error("look up session task failed", "code", LogSessionLookup, "tab", tab.ID, "err", err)
		return
	}
	live := SessionLive{Status: info.Status, ReportSeq: info.ReportSeq}
	if tab.State == TabLive && tab.Session != nil && *tab.Session == live {
		return
	}
	state := TabLive
	if err := m.store.UpdateTab(tab.ID, TabUpdate{State: &state, Session: &live}); err != nil && !isMissing(err) {
		slog.Error("update session tab failed", "code", CodeInternal, "tab", tab.ID, "err", err)
	}
}

func isMissing(err error) bool {
	var e Error
	return errors.As(err, &e) && e.Status == 404
}

// closeShellTab ends what a terminal tab owns before the record goes: its tmux session, which
// ends its viewers' connections.
func (m *Manager) closeShellTab(d Tab) error {
	if d.Kind != KindTerminal {
		return nil
	}
	sh, err := m.shellOf()
	if err != nil {
		return err
	}
	if err := sh.terminals.Kill(d.TerminalID); err != nil {
		return internal("kill terminal %s: %v", d.TerminalID, err)
	}
	return nil
}
