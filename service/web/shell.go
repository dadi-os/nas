package web

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"
)

// ErrTerminalGone is what Terminals.Attach returns for a session that no longer exists.
var ErrTerminalGone = errors.New("terminal session is gone")

// ErrTerminalBusy is what Terminals.ChangeDir returns for a session that is not idle at a prompt.
var ErrTerminalBusy = errors.New("terminal is running a command")

// TerminalState is one tmux session as the host reports it.
type TerminalState struct {
	Busy bool
	// Command is the command line in the foreground, "" at a prompt.
	Command string
	Cwd     string
}

// Terminals is the tmux host terminal tabs run on. Sessions are t<n>; Create and Kill are the
// host's own, so a terminal tab and an agent's POST /terminals are the same kind of session.
type Terminals interface {
	// Home is the working directory a session gets when none is asked for.
	Home() string
	// Create starts a session in cwd (Home when empty) and returns its id and directory. Its shell
	// keeps its command history in the file of tab history, which outlives the session. A cwd that
	// is not an existing absolute directory is an Error.
	Create(cwd, history string) (id, dir string, err error)
	// Kill ends the session with every process under it; a session already gone is not an error.
	Kill(id string) error
	// Forget deletes the command history of tab history; one never written is not an error.
	Forget(history string) error
	// List returns every t<n> session.
	List() (map[string]TerminalState, error)
	// Attach opens an interactive connection to session id at cols by rows, or ErrTerminalGone.
	Attach(id string, cols, rows int) (TerminalConn, error)
	// ChangeDir types `cd` to dir into session id and runs it, only when the shell is idle at a
	// prompt; otherwise it sends nothing and returns ErrTerminalBusy. Whatever the prompt's line held
	// is discarded first. A dir that cannot be typed safely is an Error and nothing is sent.
	ChangeDir(id, dir string) error
	// Dir is dir, cleaned, when a session may be started in it or sent to it; one that is not an
	// existing absolute directory is the Error Create answers for such a cwd.
	Dir(dir string) (string, error)
	// Cwd is the directory session id's shell is in now.
	Cwd(id string) (string, error)
	// Idle reports whether ending session id would end nothing but its shells: no pane has a
	// foreground, background or stopped job and no exec runs in it. A session that is not there is
	// ErrTerminalGone.
	Idle(id string) (bool, error)
	// Helper returns the state of the helper task whose shell is session id; ok is false when
	// no task works in it. A reconcile leaves such a session alone.
	Helper(id string) (state HelperState, ok bool)
}

// HelperState is a helper task as a terminal tab shows it: its status (working, idle or asking)
// and, only while it works, the run Ankur can interrupt.
type HelperState struct {
	Status  string
	Driving *Driving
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

// ShellConfig is what terminal tabs run on.
type ShellConfig struct {
	Terminals Terminals
	// Every is the reconcile interval.
	Every time.Duration
}

// shellState is the terminal side of a Manager.
type shellState struct {
	terminals Terminals
	mu        sync.Mutex
	ptys      map[string]*ptyHub
	// orphans counts the timed reconciles that saw each stray session, which is logged on the second
	// so a session made a moment before its tab is recorded is not reported.
	orphans map[string]int
	// doomed are sessions no tab shows any more whose kill failed, each tried again at the timed
	// reconciles until it is gone (killTerminal).
	doomed map[string]struct{}
	// reconciling makes one reconcile's reading of the box and its writes a single step.
	reconciling sync.Mutex
	// soon and later are the reconciles waiting to run after a viewer pressed Enter, nil when none
	// waits; soonAfter and laterAfter are how long each waits.
	soon, later           *time.Timer
	soonAfter, laterAfter time.Duration
	// cdWait is how long a shell sent to a directory is given to arrive, cdPoll how often it is asked.
	cdWait, cdPoll time.Duration
}

// How fresh a terminal tab's live state is kept between the timed reconciles.
const (
	// enterReconcileSoon and enterReconcileLater are how long after a viewer's Enter the terminal
	// tabs are reconciled: once for a command that has started, once for one that was quick.
	enterReconcileSoon  = 150 * time.Millisecond
	enterReconcileLater = 700 * time.Millisecond
	// changeDirWait is how long PATCH cwd waits for the shell to be in the directory it was sent to.
	changeDirWait = 400 * time.Millisecond
	changeDirPoll = 40 * time.Millisecond
)

// StartShell enables terminal tabs, reconciles them with the box once, and keeps doing
// so every c.Every until stop closes. Before it is called they answer web_unavailable.
func (m *Manager) StartShell(c ShellConfig, stop <-chan struct{}) error {
	if c.Terminals == nil || c.Every <= 0 {
		return errors.New("the shell needs terminals and a reconcile interval")
	}
	m.shellMu.Lock()
	m.shell = &shellState{terminals: c.Terminals, ptys: map[string]*ptyHub{}, orphans: map[string]int{}, doomed: map[string]struct{}{},
		soonAfter: enterReconcileSoon, laterAfter: enterReconcileLater, cdWait: changeDirWait, cdPoll: changeDirPoll}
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
		return nil, Error{503, CodeWebUnavailable, "terminals are not available yet"}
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
	cwd, err := terminalCwd(req.Cwd)
	if err != nil {
		return Tab{}, false, err
	}
	if req.ID == "" {
		req.ID = m.store.NewTabID()
	}
	id, dir, err := sh.create(cwd, req.ID)
	if err != nil {
		return Tab{}, false, err
	}
	req.TerminalID, req.Cwd = id, dir
	tab, made, err := m.store.CreateTabOnce(workspace, req, createdBy)
	if err != nil || !made {
		m.killTerminal(sh, id)
		return tab, false, err
	}
	return tab, true, nil
}

// Become turns one of the user's new, web, file or terminal tabs into what req says, in place
// (Store.Become). A tab that is of the asked kind already is returned as it is, so a repeat whose
// first answer was lost is harmless; an agent's tab is workspace_system_owned. A terminal that is not
// Terminals.Idle, read from the box now, is terminal_busy unless req.EndRunning, as is one that is not
// yet known to be gone but cannot be found.
//
// The new content is made before the old goes: a terminal's session is started first and ended again
// when the tab cannot take it, the tab is rewritten in one commit, and only then is what it showed
// ended, as closing the tab would end it: a terminal's session with its viewers' connections, or a
// page on the box. A refusal or failure before the commit leaves the tab and what it shows as they
// were. A page on the box is opened last; when it does not open, the tab stays, frozen on its address.
func (m *Manager) Become(ctx context.Context, id string, req TabBecome) (Tab, error) {
	l := m.tabLock(id)
	l.Lock()
	defer l.Unlock()
	d, err := m.store.Tab(id)
	if err != nil {
		return Tab{}, err
	}
	old := d.Tab
	if err := m.store.userTab(id, nil); err != nil {
		return Tab{}, err
	}
	switch {
	case isAgentTab(old):
		return Tab{}, systemOwned("tab " + id)
	case old.Kind == KindNew:
	case old.Kind == req.Kind:
		return old, nil
	}
	var sh *shellState
	if old.Kind == KindTerminal || req.Kind == KindTerminal {
		if sh, err = m.shellOf(); err != nil {
			return Tab{}, err
		}
	}
	session := ""
	if req.Kind == KindTerminal {
		cwd, err := terminalCwd(req.Cwd)
		if err != nil {
			return Tab{}, err
		}
		if session, req.Cwd, err = sh.create(cwd, id); err != nil {
			return Tab{}, err
		}
	} else if _, err := becomeContent(req, ""); err != nil {
		return Tab{}, err
	}
	tab, err := m.replaceContent(sh, old, req, session)
	if err != nil {
		if session != "" {
			m.killTerminal(sh, session)
		}
		return Tab{}, err
	}
	if tab.Kind == old.Kind {
		return tab, nil
	}
	if old.Kind == KindTerminal {
		m.closePTY(sh, id)
		m.dropShellTab(sh, old)
	}
	if !isWebTab(tab) || tab.Where == WhereLocal {
		return tab, nil
	}
	return m.wake(ctx, id)
}

// replaceContent is the commit of Become and the end of a page on the box that old showed. A
// terminal that is not idle is refused first unless req.EndRunning, and no reconcile runs
// across the commit, so none writes a terminal's state to the tab it has become. The page of a live
// web tab is set aside before the commit, so nothing its browser reports reaches the tab meanwhile:
// it is closed once the tab is rewritten and taken back when it is not.
func (m *Manager) replaceContent(sh *shellState, old Tab, req TabBecome, session string) (Tab, error) {
	if old.Kind == KindTerminal {
		sh.reconciling.Lock()
		defer sh.reconciling.Unlock()
		if !req.EndRunning && old.State != TabGone {
			idle, err := sh.terminals.Idle(old.TerminalID)
			if errors.Is(err, ErrTerminalGone) {
				return Tab{}, Error{409, CodeTerminalBusy, "terminal " + old.TerminalID + " could not be read, so it may be running a command; end_running ends it with the shell"}
			}
			if err != nil {
				return Tab{}, internal("read terminal %s: %v", old.TerminalID, err)
			}
			if !idle {
				return Tab{}, Error{409, CodeTerminalBusy, "terminal " + old.TerminalID + " is running a command or job; end_running ends it with the shell"}
			}
		}
	}
	lt, h := m.liveOf(old.ID)
	if lt != nil {
		m.setAside(lt)
	}
	tab, err := m.store.Become(old.ID, req, session)
	if err != nil || tab.Kind == old.Kind {
		if lt != nil {
			m.takeBack(lt, h)
		}
		return tab, err
	}
	if isWebTab(old) && old.Where != WhereLocal {
		if lt != nil {
			m.unregister(lt, errStreamClosed)
			m.closePage(context.Background(), lt, h)
		}
		m.dropPrompts(old.ID, ClosedByPage)
		m.snaps.remove(old.ID)
		m.stopIfIdle(old.WorkspaceID)
	}
	return tab, nil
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

// terminalCwd is the directory a new terminal tab starts in: the request's, else "" for the box
// home.
func terminalCwd(cwd string) (string, error) {
	if cwd != "" {
		if err := validateFilePath(cwd); err != nil {
			return "", err
		}
		return fileDir(cwd), nil
	}
	return "", nil
}

// fileDir is the absolute path a file:// URL or an absolute path names.
func fileDir(p string) string {
	return strings.TrimPrefix(p, "file://")
}

// create is Terminals.Create. The session it starts is a new one whatever its id, so an earlier
// session of that id that could not be killed is no longer waited for.
func (sh *shellState) create(cwd, history string) (id, dir string, err error) {
	if id, dir, err = sh.terminals.Create(cwd, history); err == nil {
		sh.mu.Lock()
		delete(sh.doomed, id)
		sh.mu.Unlock()
	}
	return id, dir, err
}

// killTerminal ends session id, which no tab shows: the tab was closed or became another kind, or
// never took the session. A kill that fails is logged once and tried again at every timed reconcile
// until the session is gone, so a shell and what runs in it are not left going where nobody sees them.
func (m *Manager) killTerminal(sh *shellState, id string) {
	err := sh.terminals.Kill(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	_, waiting := sh.doomed[id]
	switch {
	case err == nil && waiting:
		delete(sh.doomed, id)
		slog.Info("terminal ended on a later try", "code", LogTerminalKillFailed, "terminal", id)
	case err != nil && !waiting:
		sh.doomed[id] = struct{}{}
		slog.Error("kill terminal failed; trying again until it is gone", "code", LogTerminalKillFailed, "terminal", id, "err", err)
	}
}

// dropShellTab ends what terminal tab d owned once its record is gone or shows something else, when
// nothing can be refused any more: its session (killTerminal) and its shell's command history.
func (m *Manager) dropShellTab(sh *shellState, d Tab) {
	if d.State != TabGone {
		m.killTerminal(sh, d.TerminalID)
	}
	if err := sh.terminals.Forget(d.ID); err != nil {
		slog.Error("forget the history of a terminal tab failed", "code", CodeInternal, "tab", d.ID, "err", err)
	}
}

// ReconcileShell makes terminal tabs true to the box: a tab whose tmux session vanished becomes
// gone, the rest carry their live state, and a tmux session that no
// tab and no helper owns is logged once and left alone.
func (m *Manager) ReconcileShell() {
	if sh, err := m.shellOf(); err == nil {
		m.reconcileShell(sh, true)
	}
}

// reconcileShell is ReconcileShell; strangers says whether to look for sessions that belong to
// nobody, which only the timed reconcile does.
func (m *Manager) reconcileShell(sh *shellState, strangers bool) {
	sh.reconciling.Lock()
	defer sh.reconciling.Unlock()
	tabs := m.store.ShellTabs()
	sessions, listErr := sh.terminals.List()
	if listErr != nil {
		slog.Error("list terminals failed", "code", LogTerminalListFailed, "err", listErr)
	}
	known := map[string]bool{}
	for _, tab := range tabs {
		known[tab.TerminalID] = true
		if listErr == nil {
			m.reconcileTerminal(sh, tab, sessions)
		}
	}
	if listErr != nil || !strangers {
		return
	}
	// A session whose kill failed is tried again while it is there and still shown by no tab.
	var again []string
	sh.mu.Lock()
	for id := range sh.doomed {
		if _, there := sessions[id]; !there || known[id] {
			delete(sh.doomed, id)
			continue
		}
		again = append(again, id)
	}
	sh.mu.Unlock()
	for _, id := range again {
		m.killTerminal(sh, id)
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for id := range sessions {
		_, doomed := sh.doomed[id]
		if _, helped := sh.terminals.Helper(id); known[id] || helped || doomed {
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
	if tab.State == TabGone {
		alive = false
	}
	state := TabLive
	if !alive {
		state = TabGone
	}
	live := TerminalLive{Alive: alive, Busy: s.Busy, Command: s.Command, Cwd: s.Cwd}
	if !alive && tab.Terminal != nil {
		live.Cwd = tab.Terminal.Cwd
	}
	var driving *Driving
	if alive {
		helper, _ := sh.terminals.Helper(tab.TerminalID)
		live.Helper, driving = helper.Status, helper.Driving
	}
	if tab.State == state && tab.Terminal != nil && *tab.Terminal == live && reflect.DeepEqual(tab.Driving, driving) {
		return
	}
	if tab.State != TabGone && !alive {
		slog.Warn("terminal tab lost its tmux session", "code", LogTerminalGone, "tab", tab.ID, "terminal", tab.TerminalID)
	}
	if err := m.store.UpdateTab(tab.ID, TabUpdate{State: &state, Terminal: &live}); err != nil && !isMissing(err) {
		slog.Error("update terminal tab failed", "code", CodeInternal, "tab", tab.ID, "err", err)
	}
	if !reflect.DeepEqual(tab.Driving, driving) {
		if err := m.store.SetDriving(tab.ID, driving); err != nil && !isMissing(err) {
			slog.Error("update terminal tab failed", "code", CodeInternal, "tab", tab.ID, "err", err)
		}
	}
}

// enterPressed reconciles the terminal tabs shortly after a viewer's input ran a line, so busy,
// command and cwd do not wait for the timed reconcile: once soonAfter the first Enter and once
// laterAfter the last, however many are typed.
func (m *Manager) enterPressed(sh *shellState) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.soon == nil {
		sh.soon = time.AfterFunc(sh.soonAfter, func() {
			sh.mu.Lock()
			sh.soon = nil
			sh.mu.Unlock()
			m.reconcileShell(sh, false)
		})
	}
	if sh.later != nil {
		sh.later.Reset(sh.laterAfter)
		return
	}
	sh.later = time.AfterFunc(sh.laterAfter, func() {
		sh.mu.Lock()
		sh.later = nil
		sh.mu.Unlock()
		m.reconcileShell(sh, false)
	})
}

func isMissing(err error) bool {
	var e Error
	return errors.As(err, &e) && e.Status == 404
}

// returnHome sends a pinned file or terminal tab back to its home, the explicit return a
// double-click makes. A file tab's path becomes its pinned_path and its view its pinned_view. A
// terminal tab's live shell is sent `cd` to its pinned_cwd, only when it is idle at a prompt: one
// running a command, or an exec of a helper, is left alone and the answer is 409 terminal_busy.
func (m *Manager) returnHome(d Tab, req TabPatch) (TabPatched, error) {
	if req.Pinned != nil || req.After != nil || req.WorkspaceID != nil || req.PinnedURL != nil || req.PinnedPath != nil || req.PinnedCwd != nil || req.PinnedView != nil || req.FolderID != nil || req.Path != nil || req.ViewState != nil || req.Cwd != nil || !*req.Home {
		return TabPatched{}, invalid("home is patched alone, and only as true")
	}
	switch {
	case isAgentTab(d):
		return TabPatched{}, systemOwned("tab " + d.ID)
	case d.Kind != KindFile && d.Kind != KindTerminal:
		return TabPatched{}, invalid("only a file or terminal tab has a home to return to")
	case !d.Pinned:
		return TabPatched{}, Error{409, CodeTabNotPinned, "tab " + d.ID + " is not pinned; pin it first"}
	case d.Kind == KindFile:
		if err := m.store.ResetToHome(d.ID, req.Device); err != nil {
			return TabPatched{}, err
		}
	default:
		sh, err := m.shellOf()
		if err != nil {
			return TabPatched{}, err
		}
		if d.State == TabGone {
			return TabPatched{}, Error{409, CodeTerminalGone, "tab " + d.ID + "'s terminal session no longer exists; open the tab to start a fresh shell"}
		}
		if err := sh.terminals.ChangeDir(d.TerminalID, fileDir(d.PinnedCwd)); errors.Is(err, ErrTerminalBusy) {
			return TabPatched{}, Error{409, CodeTerminalBusy, "terminal " + d.TerminalID + " is running a command; it was not sent anything"}
		} else if refused := (Error{}); errors.As(err, &refused) {
			return TabPatched{}, refused
		} else if err != nil {
			return TabPatched{}, internal("return terminal %s home: %v", d.TerminalID, err)
		}
	}
	cur, err := m.store.Tab(d.ID)
	return TabPatched{Tab: cur.Tab}, err
}

// changeDir sends the live shell of Ankur's terminal tab `cd` to the directory req names, only when
// it is idle at a prompt: one running a command is left alone and the answer is 409 terminal_busy.
// The directory is checked as a new terminal's cwd is. The tab is reconciled once the shell has
// arrived, or after cdWait when it has not, so the answer and a tab_state carry where it is.
func (m *Manager) changeDir(d Tab, req TabPatch) (TabPatched, error) {
	if req.Pinned != nil || req.After != nil || req.WorkspaceID != nil || req.PinnedURL != nil || req.PinnedPath != nil || req.PinnedCwd != nil || req.PinnedView != nil || req.FolderID != nil || req.Path != nil || req.ViewState != nil || req.Home != nil {
		return TabPatched{}, invalid("cwd is patched alone")
	}
	if req.Device != nil && len(*req.Device) > 64 {
		return TabPatched{}, invalid("device is longer than 64 bytes")
	}
	switch {
	case isAgentTab(d):
		return TabPatched{}, systemOwned("tab " + d.ID)
	case d.Kind != KindTerminal:
		return TabPatched{}, invalid("only a terminal tab has a shell to send to a directory")
	case *req.Cwd == "":
		return TabPatched{}, invalid("cwd must be a file:// URL or an absolute path")
	}
	sh, err := m.shellOf()
	if err != nil {
		return TabPatched{}, err
	}
	if d.State == TabGone {
		return TabPatched{}, Error{409, CodeTerminalGone, "tab " + d.ID + "'s terminal session no longer exists; open the tab to start a fresh shell"}
	}
	cwd, err := terminalCwd(*req.Cwd)
	if err != nil {
		return TabPatched{}, err
	}
	dir, err := sh.terminals.Dir(cwd)
	if err != nil {
		return TabPatched{}, err
	}
	from, _ := sh.terminals.Cwd(d.TerminalID)
	if err := sh.terminals.ChangeDir(d.TerminalID, dir); errors.Is(err, ErrTerminalBusy) {
		return TabPatched{}, Error{409, CodeTerminalBusy, "terminal " + d.TerminalID + " is running a command; it was not sent anything"}
	} else if refused := (Error{}); errors.As(err, &refused) {
		return TabPatched{}, refused
	} else if err != nil {
		return TabPatched{}, internal("send terminal %s to %s: %v", d.TerminalID, dir, err)
	}
	for waited := time.Duration(0); from != dir && waited < sh.cdWait; waited += sh.cdPoll {
		if at, err := sh.terminals.Cwd(d.TerminalID); err != nil || at != from {
			break
		}
		time.Sleep(sh.cdPoll)
	}
	m.reconcileShell(sh, false)
	cur, err := m.store.Tab(d.ID)
	return TabPatched{Tab: cur.Tab}, err
}

// unloadTerminal ends the shell of terminal tab id with everything running in it and keeps the
// tab: it becomes gone, at the directory its shell was in, and its command history stays, so
// opening it again (MarkOpened) starts a shell there with that history. A tab whose shell is
// already gone is returned as is.
func (m *Manager) unloadTerminal(id string) (Tab, error) {
	if err := m.refuseAgentTab(id); err != nil {
		return Tab{}, err
	}
	l := m.tabLock(id)
	l.Lock()
	defer l.Unlock()
	d, err := m.store.Tab(id)
	if err != nil {
		return Tab{}, err
	}
	if d.Kind != KindTerminal {
		return Tab{}, notWeb(d.Tab)
	}
	if d.State == TabGone {
		return d.Tab, nil
	}
	sh, err := m.shellOf()
	if err != nil {
		return Tab{}, err
	}
	left := TerminalLive{}
	if d.Terminal != nil {
		left.Cwd = d.Terminal.Cwd
	}
	if cwd, err := sh.terminals.Cwd(d.TerminalID); err == nil && cwd != "" {
		left.Cwd = cwd
	}
	if err := sh.terminals.Kill(d.TerminalID); err != nil {
		return Tab{}, internal("kill terminal %s: %v", d.TerminalID, err)
	}
	if err := m.store.UpdateTab(id, TabUpdate{State: to(TabGone), Terminal: &left}); err != nil {
		return Tab{}, err
	}
	if d.Driving != nil {
		if err := m.store.SetDriving(id, nil); err != nil {
			return Tab{}, err
		}
	}
	slog.Info("terminal tab unloaded", "code", LogTerminalUnloaded, "tab", id, "terminal", d.TerminalID)
	cur, err := m.store.Tab(id)
	return cur.Tab, err
}

// MarkOpened records that a client opened a tab. Opening a terminal tab whose shell is gone (its tmux session ended outside Nas, such as a reboot) starts
// a fresh one, in pinned_cwd when the tab is pinned, else in the last directory the tab showed (the
// box home after a restart), and the new terminal_id is a structural change. It holds the tab's lock,
// so a shell is never started for a tab that is becoming another kind.
func (m *Manager) MarkOpened(id string) (Tab, error) {
	l := m.tabLock(id)
	l.Lock()
	defer l.Unlock()
	d, err := m.store.Tab(id)
	if err != nil {
		return Tab{}, err
	}
	if d.Kind == KindTerminal && d.State == TabGone {
		if err := m.restartTerminal(d.Tab); err != nil {
			return Tab{}, err
		}
	}
	return m.store.MarkOpened(id)
}

func (m *Manager) restartTerminal(d Tab) error {
	sh, err := m.shellOf()
	if err != nil {
		return err
	}
	cwd := d.PinnedCwd
	if cwd == "" && d.Terminal != nil {
		cwd = d.Terminal.Cwd
	}
	id, _, err := sh.create(fileDir(cwd), d.ID)
	if err != nil {
		return err
	}
	if err := m.store.SetTerminal(d.ID, id); err != nil {
		m.killTerminal(sh, id)
		return err
	}
	return nil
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
	if d.State != TabGone {
		if err := sh.terminals.Kill(d.TerminalID); err != nil {
			return internal("kill terminal %s: %v", d.TerminalID, err)
		}
	}
	if err := sh.terminals.Forget(d.ID); err != nil {
		return internal("forget history of tab %s: %v", d.ID, err)
	}
	return nil
}
