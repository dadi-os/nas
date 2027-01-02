package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Lifecycle timeouts.
const (
	wakeTimeout    = 45 * time.Second
	freezeTimeout  = 15 * time.Second
	captureTimeout = 5 * time.Second
	closeWait      = 2 * time.Second
	forcedCloseMax = 5 * time.Second
)

// Log codes of tab lifecycle failures.
const (
	LogSnapshotFailed = "web_snapshot_failed"
	LogTabWakeFailed  = "web_tab_wake_failed"
)

// ManagerConfig configures a Manager; every field but Now is required.
type ManagerConfig struct {
	Store     *Store
	Processes Processes
	Memory    MemoryReader
	// Sink receives prompt events; the store publishes tab_state itself.
	Sink Sink
	// DownloadsDir is where Chromium puts downloads (<home>/Inbox/Downloads).
	DownloadsDir string
	// SnapshotDir holds the snapshots of frozen tabs.
	SnapshotDir string
	// FaviconDir holds the cached favicons of tabs.
	FaviconDir string
	Now        func() time.Time
	// FFmpeg is the ffmpeg binary streams use; empty means ffmpeg on the PATH. Encoder is the
	// one SelectEncoder chose at start; the zero Encoder means none opened and streams answer
	// encoder_unavailable.
	FFmpeg  string
	Encoder Encoder
	// Masker passes every snapshot before it is stored; nil stores pictures as they are.
	Masker Masker
	// RetireAgent stops every helper task of an agent whose workspace is being removed and closes
	// their tabs and shells; nil stops none.
	RetireAgent func(agent string)
	// ResolveFile turns a box path a file_chooser answer names into the file to attach, or
	// refuses it. Required.
	ResolveFile func(path string) (string, error)
	// RTC is the WebRTC transport; nil means offers answer rtc_failed.
	RTC *RTCTransport
	// Stages receives the server-side stage timings of each discrete input that reached a
	// viewer; nil logs them as web_input_stages.
	Stages func(StageTimings)
}

// liveTab is a tab that has a page in a running Chromium.
type liveTab struct {
	id, workspace, target string
	blankOK               bool
	// content is the tab's content number (Tab.content) when the page opened.
	content uint64
}

type promptRec struct {
	Prompt
	tab string
	// request is the paused request an auth prompt waits on; node the file input behind a
	// file_chooser prompt.
	request string
	node    int64
}

// Manager runs the lifecycle of tabs over the store, the supervisor and the hubs: it opens,
// navigates, freezes, wakes and closes pages and keeps the tree's tab records true to what
// Chromium reports. Memory is admitted by the governor before a process starts or a tab wakes.
type Manager struct {
	store  *Store
	procs  Processes
	mem    MemoryReader
	sink   Sink
	dl     string
	snaps  snapshotStore
	now    func() time.Time
	mu     sync.Mutex
	hubs   map[string]*Hub
	live   map[string]*liveTab
	target map[string]string
	locks  map[string]*sync.Mutex
	// opening counts wakes in flight per workspace, so a workspace is not stopped as idle under
	// a tab that is about to open in it.
	opening map[string]int
	prompts map[string][]promptRec
	viewers map[string]int
	crashed map[string]bool
	rtc     rtcState
	// icons caches favicons; iconSources is the icon address each live tab was last asked to
	// fetch, under mu.
	icons       *iconCache
	iconSources map[string]string
	iconResolve func(ctx context.Context, host string) ([]net.IP, error)
	iconBackoff []time.Duration
	imuIcons    sync.Mutex
	iconCalls   map[string]*iconCall
	iconFailed  map[string]time.Time
	retireAgent func(agent string)
	// closing is set when Shutdown begins; no Chromium starts after it.
	closing atomic.Bool
	// shell is the terminal and session side, nil until StartShell.
	shellMu sync.Mutex
	shell   *shellState
	streamState
}

// NewManager returns a Manager and installs itself as the store's workspace stopper. It reads
// the memory slice once, so a misconfigured cgroup stops Nas at start.
func NewManager(c ManagerConfig) (*Manager, error) {
	if c.Store == nil || c.Processes == nil || c.Memory == nil || c.Sink == nil || c.DownloadsDir == "" || c.SnapshotDir == "" || c.FaviconDir == "" || c.ResolveFile == nil {
		return nil, errors.New("web manager needs a store, processes, a memory reader, a sink, a downloads directory, a snapshot and a favicon directory and a file resolver")
	}
	if _, err := c.Memory.Read(); err != nil {
		return nil, fmt.Errorf("browser memory: %w", err)
	}
	now := c.Now
	if now == nil {
		now = time.Now
	}
	m := &Manager{store: c.Store, procs: c.Processes, mem: c.Memory, sink: c.Sink, dl: c.DownloadsDir,
		snaps: snapshotStore{dir: c.SnapshotDir}, now: now,
		hubs: map[string]*Hub{}, live: map[string]*liveTab{}, target: map[string]string{}, locks: map[string]*sync.Mutex{},
		opening: map[string]int{}, prompts: map[string][]promptRec{}, viewers: map[string]int{}, crashed: map[string]bool{},
		icons: &iconCache{dir: c.FaviconDir, max: iconCacheBytes}, iconSources: map[string]string{},
		iconResolve: func(ctx context.Context, host string) ([]net.IP, error) {
			return net.DefaultResolver.LookupIP(ctx, "ip", host)
		},
		iconBackoff: []time.Duration{time.Second, 4 * time.Second}, iconCalls: map[string]*iconCall{}, iconFailed: map[string]time.Time{}, retireAgent: c.RetireAgent}
	m.initStreams(c)
	m.rtc = rtcState{transport: c.RTC, sessions: map[string]*rtcSession{}, perTab: map[string]int{}}
	c.Store.SetWorkspaceStopper(m.removeWorkspace)
	return m, nil
}

// Store is the tree the manager keeps true.
func (m *Manager) Store() *Store { return m.store }

func (m *Manager) lockFor(key string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.locks[key]
	if l == nil {
		l = &sync.Mutex{}
		m.locks[key] = l
	}
	return l
}

func (m *Manager) tabLock(id string) *sync.Mutex { return m.lockFor("tab:" + id) }
func (m *Manager) wsLock(id string) *sync.Mutex  { return m.lockFor("ws:" + id) }

func targetKey(ws, target string) string { return ws + "/" + target }

func (m *Manager) liveOf(id string) (*liveTab, *Hub) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lt := m.live[id]
	if lt == nil {
		return nil, nil
	}
	return lt, m.hubs[lt.workspace]
}

// Hub returns the hub of a running workspace, for consumers that register listeners.
func (m *Manager) Hub(workspace string) (*Hub, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hubs[workspace]
	return h, h != nil
}

// Target returns the hub and page of a live tab.
func (m *Manager) Target(tab string) (*Hub, string, bool) {
	lt, h := m.liveOf(tab)
	if lt == nil || h == nil {
		return nil, "", false
	}
	return h, lt.target, true
}

func (m *Manager) register(lt *liveTab) {
	m.mu.Lock()
	m.live[lt.id] = lt
	m.target[targetKey(lt.workspace, lt.target)] = lt.id
	m.mu.Unlock()
}

// unregister forgets a live tab; events for its page are ignored from then on.
func (m *Manager) unregister(lt *liveTab, reason error) {
	m.mu.Lock()
	delete(m.live, lt.id)
	delete(m.iconSources, lt.id)
	delete(m.target, targetKey(lt.workspace, lt.target))
	m.mu.Unlock()
	m.closeStream(lt.id, reason)
}

// takeLive unregisters every live tab of ws and returns them.
func (m *Manager) takeLive(ws string, reason error) []*liveTab {
	m.mu.Lock()
	var out []*liveTab
	for id, lt := range m.live {
		if lt.workspace == ws {
			out = append(out, lt)
			delete(m.live, id)
			delete(m.iconSources, id)
			delete(m.target, targetKey(ws, lt.target))
		}
	}
	m.mu.Unlock()
	for _, lt := range out {
		m.closeStream(lt.id, reason)
	}
	return out
}

func (m *Manager) lookup(h *Hub, target string) *liveTab {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.target[targetKey(h.workspace, target)]; ok {
		return m.live[id]
	}
	return nil
}

func (m *Manager) liveCount(ws string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.opening[ws]
	for _, lt := range m.live {
		if lt.workspace == ws {
			n++
		}
	}
	return n
}

// setState writes u to a page's tab for a caller that holds the tab (its lock) or records only a use.
func (m *Manager) setState(id string, u TabUpdate) {
	m.wrote(id, u, m.store.UpdatePage(id, u))
}

// report writes what lt's page says of itself, or what became of it, to its tab. It runs on the
// browser's time, not under the tab's lock, so it is dropped when the tab has become something else
// since the page opened: another page too, which has its own liveTab.
func (m *Manager) report(lt *liveTab, u TabUpdate) {
	m.wrote(lt.id, u, m.store.ReportPage(lt.id, lt.content, u))
}

// wrote finishes a write of u to tab id that answered err: an agent's tab whose page is lost goes.
func (m *Manager) wrote(id string, u TabUpdate, err error) {
	if err != nil {
		var e Error
		if !errors.As(err, &e) || e.Code != CodeNotFound {
			slog.Error("update web tab failed", "code", CodeInternal, "tab", id, "err", err)
		}
		return
	}
	if u.State != nil && (*u.State == TabCrashed || *u.State == TabFrozen) {
		if d, err := m.store.Tab(id); err == nil && isAgentTab(d.Tab) {
			if err := m.store.DeleteTab(id); err != nil {
				slog.Error("remove lost agent tab failed", "code", CodeInternal, "tab", id, "err", err)
			}
		}
	}
}

// Use records an action on the tab, which restarts its expiry clock and its popups'. For an
// agent tab the actions are a helper run's start and end (a working run holds the clock) and
// Ankur's input, navigation, prompt answer, or opening a view of it; nothing else counts.
func (m *Manager) Use(id string) {
	m.setState(id, TabUpdate{Activity: true})
	for _, t := range m.store.Tree().Tabs {
		if t.OpenedBy == id {
			m.setState(t.ID, TabUpdate{Activity: true})
		}
	}
}

// IsLive reports whether tab has a page in a running browser.
func (m *Manager) IsLive(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, live := m.live[id]
	return live
}

// SetDriving marks the tab as worked on by a helper (d), or no longer (nil).
func (m *Manager) SetDriving(id string, d *Driving) error { return m.store.SetDriving(id, d) }

// removeAgentTab closes an agent tab, and the popups it opened, and forgets them.
func (m *Manager) removeAgentTab(ctx context.Context, id, ws string) error {
	for _, t := range m.store.Tree().Tabs {
		if t.OpenedBy == id {
			if err := m.removeTab(ctx, t.ID, t.WorkspaceID); err != nil {
				return err
			}
		}
	}
	return m.removeTab(ctx, id, ws)
}

func to[T any](v T) *T { return &v }

// ensureHub returns the workspace's hub, starting its Chromium when none runs. permissions is
// the workspace's policy, applied before the first tab opens.
func (m *Manager) ensureHub(ctx context.Context, ws string, permissions map[string]string) (*Hub, error) {
	l := m.wsLock(ws)
	l.Lock()
	defer l.Unlock()
	if m.closing.Load() {
		return nil, Error{503, CodeWebUnavailable, "Nas is shutting down; no browser starts now"}
	}
	if m.store.Deleting(ws) {
		return nil, Error{409, CodeBusy, "workspace " + ws + " is being deleted"}
	}
	m.mu.Lock()
	h, restart := m.hubs[ws], m.crashed[ws]
	m.mu.Unlock()
	if h != nil {
		return h, nil
	}
	dir, err := m.store.profiles.Dir(ws)
	if err != nil {
		return nil, internal("profile folder of workspace %s: %v", ws, err)
	}
	proc, err := m.procs.Start(ctx, ws, dir)
	if err != nil {
		return nil, err
	}
	h, err = NewHub(ctx, ws, proc.CDPURL, m.dl, m)
	if err == nil {
		err = h.SetPermissions(ctx, permissions)
		if err != nil {
			h.Close()
		}
	}
	if err == nil {
		if cookieErr := m.restoreSessionCookies(ctx, h, ws, dir); cookieErr != nil {
			slog.Warn("restore web session cookies failed", "code", LogSessionCookies, "workspace", ws, "err", cookieErr)
		}
	}
	if err != nil {
		if stopErr := m.procs.Stop(ws); stopErr != nil {
			slog.Error("stop web profile after failed start failed", "code", CodeInternal, "workspace", ws, "err", stopErr)
		}
		return nil, profileUnavailable("workspace %s: %v", ws, err)
	}
	m.mu.Lock()
	m.hubs[ws] = h
	delete(m.crashed, ws)
	m.mu.Unlock()
	if restart {
		slog.Info("web profile restarted", "code", LogProfileRestarted, "workspace", ws)
	}
	return h, nil
}

// stopProcess closes the workspace's hub and stops its Chromium. The caller has already
// unregistered the workspace's live tabs.
func (m *Manager) stopProcess(ws string) error {
	l := m.wsLock(ws)
	l.Lock()
	defer l.Unlock()
	m.mu.Lock()
	h := m.hubs[ws]
	delete(m.hubs, ws)
	m.mu.Unlock()
	if h != nil {
		m.quitHub(h, ws)
	}
	return m.procs.Stop(ws)
}

// quitHub keeps the workspace's session cookies and then shuts its Chromium down.
func (m *Manager) quitHub(h *Hub, ws string) {
	ctx, cancel := context.WithTimeout(context.Background(), captureTimeout)
	m.saveSessionCookies(ctx, h, ws)
	cancel()
	h.Quit()
}

// stopIfIdle stops the workspace's Chromium when it has no live tab and none is opening.
func (m *Manager) stopIfIdle(ws string) {
	l := m.wsLock(ws)
	l.Lock()
	defer l.Unlock()
	if m.liveCount(ws) > 0 {
		return
	}
	m.mu.Lock()
	h := m.hubs[ws]
	delete(m.hubs, ws)
	m.mu.Unlock()
	if h != nil {
		m.quitHub(h, ws)
	}
	if err := m.procs.Stop(ws); err != nil {
		slog.Error("stop idle web profile failed", "code", CodeInternal, "workspace", ws, "err", err)
	}
}

// removeWorkspace is the store's hook for deleting a workspace: its Chromium stops before the
// profile folder goes, and what is kept for its tabs is discarded.
func (m *Manager) removeWorkspace(ws string, tabs []string) error {
	for _, lt := range m.takeLive(ws, errStreamClosed) {
		m.dropPrompts(lt.id, "")
	}
	if err := m.stopProcess(ws); err != nil {
		return err
	}
	for _, id := range tabs {
		if d, err := m.store.Tab(id); err == nil && d.Kind == KindTerminal && d.CreatedBy == "user" {
			if err := m.closeShellTab(d.Tab); err != nil {
				return err
			}
		}
		m.snaps.remove(id)
		m.dropPrompts(id, "")
	}
	m.mu.Lock()
	delete(m.crashed, ws)
	m.mu.Unlock()
	return nil
}

// abandonWorkspace gives up a workspace whose Chromium is lost or unresponsive: its process is
// stopped and every live tab becomes state, with crash as the reason when that is crashed.
func (m *Manager) abandonWorkspace(ws string, state TabState, crash string) {
	reason := errStreamCrashed
	if state == TabFrozen {
		reason = errStreamFrozen
	}
	lts := m.takeLive(ws, reason)
	if err := m.stopProcess(ws); err != nil {
		slog.Error("stop web profile failed", "code", CodeInternal, "workspace", ws, "err", err)
	}
	for _, lt := range lts {
		m.dropPrompts(lt.id, ClosedByFrozen)
		u := TabUpdate{State: &state, Loading: to(false)}
		if state == TabCrashed {
			u.CrashReason = &crash
		}
		m.report(lt, u)
	}
}

// CreateWorkspace creates a workspace and, when req carries a URL, opens its first tab. A
// workspace whose first tab cannot open is deleted again and the error returned.
func (m *Manager) CreateWorkspace(ctx context.Context, req WorkspaceCreate) (WorkspaceCreated, error) {
	created, err := m.store.CreateWorkspace(req)
	if err != nil || created.Tab == nil || created.Tab.Where == WhereLocal {
		return created, err
	}
	tab, err := m.openNew(ctx, created.Tab.ID)
	if err != nil {
		if delErr := m.store.DeleteWorkspace(created.Workspace.ID); delErr != nil {
			slog.Error("delete workspace whose first tab failed to open failed", "code", CodeInternal, "workspace", created.Workspace.ID, "err", delErr)
		}
		return WorkspaceCreated{}, err
	}
	created.Tab = &tab
	return created, nil
}

// CreateTab adds a tab to a workspace and opens it, starting the workspace's Chromium when none
// runs. A tab that cannot open is removed again and the error returned.
func (m *Manager) CreateTab(ctx context.Context, workspace string, req TabCreate) (Tab, error) {
	return m.CreateTabBy(ctx, workspace, req, "user")
}

// CreateTabBy is CreateTab for a tab made by createdBy: user or agent:<id>.
func (m *Manager) CreateTabBy(ctx context.Context, workspace string, req TabCreate, createdBy string) (Tab, error) {
	tab, _, err := m.CreateTabOnce(ctx, workspace, req, createdBy)
	return tab, err
}

// CreateTabOnce is CreateTabBy that also says whether the tab was made now: a create repeated with the same client id returns the existing tab and opens nothing.
func (m *Manager) CreateTabOnce(ctx context.Context, workspace string, req TabCreate, createdBy string) (Tab, bool, error) {
	switch req.Kind {
	case KindTerminal:
		return m.createTerminal(workspace, req, createdBy)
	}
	tab, made, err := m.store.CreateTabOnce(workspace, req, createdBy)
	if err != nil || !made || tab.Where == WhereLocal || !isWebTab(tab) {
		return tab, made, err
	}
	opened, err := m.openNew(ctx, tab.ID)
	return opened, made, err
}

func (m *Manager) openNew(ctx context.Context, id string) (Tab, error) {
	tab, err := m.wakeTab(ctx, id)
	if err != nil {
		if delErr := m.store.DeleteTab(id); delErr != nil {
			slog.Error("remove web tab that failed to open failed", "code", CodeInternal, "tab", id, "err", delErr)
		}
		return Tab{}, err
	}
	return tab, nil
}

// RemoveAgentWorkspace deletes an agent's workspace: every helper task of the agent is stopped
// first, its tabs and shells closed, so none is left working in a profile that goes away; then
// the workspace, its tabs and its profile folder go.
func (m *Manager) RemoveAgentWorkspace(agent string) (AgentWorkspaceRemoval, error) {
	if _, ok := m.store.AgentWorkspace(agent); !ok {
		return AgentWorkspaceRemoval{}, nil
	}
	if m.retireAgent != nil {
		m.retireAgent(agent)
	}
	return m.store.RemoveAgentWorkspace(agent)
}

// UpdateWorkspace changes a workspace and applies a new permission policy to its running
// Chromium.
func (m *Manager) UpdateWorkspace(ctx context.Context, id string, req WorkspacePatch) (Workspace, error) {
	ws, err := m.store.UpdateWorkspace(id, req)
	if err != nil || req.Permissions == nil {
		return ws, err
	}
	if h, ok := m.Hub(id); ok {
		if err := h.SetPermissions(ctx, ws.Permissions); err != nil {
			return Workspace{}, internal("apply permissions to workspace %s: %v", id, err)
		}
	}
	return ws, nil
}

// Tab returns a tab and its open prompts.
func (m *Manager) Tab(id string) (TabDetail, error) {
	d, err := m.store.Tab(id)
	if err != nil {
		return d, err
	}
	m.mu.Lock()
	for _, p := range m.prompts[id] {
		d.Prompts = append(d.Prompts, p.Prompt)
	}
	m.mu.Unlock()
	return d, nil
}

// Wake opens a frozen or crashed tab in a new page on its last URL: it is waking while the
// workspace's Chromium starts and the page loads, then live. A live tab is returned as is.
func (m *Manager) Wake(ctx context.Context, id string) (Tab, error) {
	if err := m.refuseLocal(id); err != nil {
		return Tab{}, err
	}
	if err := m.refuseAgentTab(id); err != nil {
		return Tab{}, err
	}
	return m.wakeTab(ctx, id)
}

// notWeb is tab_not_web: the route needs a page and the tab is another kind.
func notWeb(d Tab) error {
	return Error{409, CodeTabNotWeb, "tab " + d.ID + " is a " + d.Kind + " tab, not a web tab"}
}

// refusePage is the refusal of a page route for a tab with no page on the box: one that is not a web tab
// (tab_not_web) or a local pointer (tab_not_on_box).
func refusePage(d Tab) error {
	switch {
	case !isWebTab(d):
		return notWeb(d)
	case d.Where == WhereLocal:
		return notOnBox(d.ID)
	}
	return nil
}

func notOnBox(id string) error {
	return Error{409, CodeTabNotOnBox, "tab " + id + " is a local tab: its page runs on a device, not on the box"}
}

// refuseLocal is tab_not_on_box for a local tab; a missing tab is left for the call to report.
func (m *Manager) refuseLocal(id string) error {
	if d, err := m.store.Tab(id); err == nil {
		return refusePage(d.Tab)
	}
	return nil
}

// refuseAgentTab is the user API's answer to freezing or waking an agent's tab: those tabs are
// never frozen.
func (m *Manager) refuseAgentTab(id string) error {
	if d, err := m.store.Tab(id); err == nil && isAgentTab(d.Tab) {
		return systemOwned("tab " + id)
	}
	return nil
}

func (m *Manager) wakeTab(ctx context.Context, id string) (Tab, error) {
	l := m.tabLock(id)
	l.Lock()
	defer l.Unlock()
	return m.wake(ctx, id)
}

func (m *Manager) wake(ctx context.Context, id string) (_ Tab, err error) {
	detail, err := m.store.Tab(id)
	if err != nil {
		return Tab{}, err
	}
	if err := refusePage(detail.Tab); err != nil {
		return Tab{}, err
	}
	tab := detail.Tab
	switch tab.State {
	case TabLive:
		return tab, nil
	case TabWaking:
		return Tab{}, Error{409, CodeBusy, fmt.Sprintf("tab %s is already waking", id)}
	}
	ws := tab.WorkspaceID
	workspace, _ := m.store.Workspace(ws)
	prev := tab.State
	m.mu.Lock()
	m.opening[ws]++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.opening[ws]--
		m.mu.Unlock()
		if err != nil {
			slog.Warn("wake web tab failed", "code", LogTabWakeFailed, "tab", id, "workspace", ws, "err", err)
			m.setState(id, TabUpdate{State: &prev})
			m.stopIfIdle(ws)
		}
	}()
	m.setState(id, TabUpdate{State: to(TabWaking), Loading: to(false), Activity: true})
	ctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	_, running := m.Hub(ws)
	if err := m.admit(ctx, ws, !running, id); err != nil {
		return Tab{}, err
	}
	h, err := m.ensureHub(ctx, ws, workspace.Permissions)
	if err != nil {
		return Tab{}, err
	}
	target, err := h.OpenTab(ctx, tab.URL)
	if err != nil {
		return Tab{}, profileUnavailable("open tab %s: %v", id, err)
	}
	lt := &liveTab{id: id, workspace: ws, target: target, blankOK: tab.URL == "about:blank", content: tab.content}
	m.register(lt)
	if scroll := m.snaps.page(id); !scroll.zero() {
		m.restoreScroll(h, target, scroll)
	}
	s, _ := h.State(target)
	u := m.stateUpdate(lt, s)
	u.State = to(TabLive)
	u.Activity = true
	m.setState(id, u)
	m.noteIcon(lt, h, s)
	out, err := m.store.Tab(id)
	return out.Tab, err
}

// restoreScroll scrolls the page back once it has loaded, best effort. It tries when it is
// registered and after each load of the page's main frame until the page is past its blank
// start, so a load that finished before the registration is not missed.
func (m *Manager) restoreScroll(h *Hub, target string, p frozenPage) {
	innerJSON, err := json.Marshal(append([]innerScroll{}, p.Inner...))
	if err != nil {
		slog.Warn("restore scroll skipped", "code", CodeInternal, "target", target, "err", err)
		return
	}
	inner := string(innerJSON)
	var done atomic.Bool
	var cancel func()
	var armed sync.WaitGroup
	armed.Add(1)
	attempt := func() {
		if done.Load() {
			return
		}
		ctx, stop := context.WithTimeout(context.Background(), commandTimeout)
		defer stop()
		expr := fmt.Sprintf("(()=>{if(location.href==='about:blank')return false;window.scrollTo(%v,%v);for(const s of %s){let n=document.documentElement;for(const i of s.p)n=n&&n.children[i];if(n){n.scrollLeft=s.x;n.scrollTop=s.y}}return true})()", p.ScrollX, p.ScrollY, inner)
		var out struct {
			Result struct {
				Value bool `json:"value"`
			} `json:"result"`
		}
		if err := h.Call(ctx, target, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}, &out); err == nil && out.Result.Value && done.CompareAndSwap(false, true) {
			armed.Wait()
			cancel()
		}
	}
	cancel, err = h.Listen(target, func(method string, _ json.RawMessage) {
		if method == "Page.frameStoppedLoading" {
			go attempt()
		}
	})
	armed.Done()
	if err != nil {
		slog.Warn("restore scroll skipped", "code", CodeInternal, "target", target, "err", err)
		return
	}
	go attempt()
}

// stateUpdate turns a page state into a tab update. The blank page a tab opens on and
// Chromium's error pages never replace the tab's real URL and title.
func (m *Manager) stateUpdate(lt *liveTab, s TargetState) TabUpdate {
	u := TabUpdate{Loading: &s.Loading, CanBack: &s.CanBack, CanForward: &s.CanForward}
	if s.URL != "" && !strings.HasPrefix(s.URL, "chrome-error:") && (s.URL != "about:blank" || lt.blankOK) {
		u.URL, u.Title = &s.URL, &s.Title
	}
	return u
}

// Navigate loads a URL in a live tab or runs a history action. A tab that is not live is
// frozen: the caller wakes it first.
func (m *Manager) Navigate(ctx context.Context, id string, req TabNavigate) error {
	if (req.URL == "") == (req.Action == "") {
		return invalid("give exactly one of url and action")
	}
	if req.URL != "" {
		if _, err := cleanURL(req.URL); err != nil {
			return err
		}
	}
	h, target, err := m.requireLive(id)
	if err != nil {
		return err
	}
	m.drive(id)
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	switch req.Action {
	case "":
		err = m.navigateCall(ctx, id, h, target, "Page.navigate", map[string]any{"url": req.URL})
	case NavReload:
		err = m.navigateCall(ctx, id, h, target, "Page.reload", nil)
	case NavStop:
		err = h.Call(ctx, target, "Page.stopLoading", nil, nil)
	case NavBack, NavForward:
		err = m.step(ctx, h, target, req.Action == NavForward)
	default:
		return invalid("action must be back, forward, reload or stop")
	}
	if err != nil {
		var e Error
		if errors.As(err, &e) {
			return err
		}
		return internal("navigate tab %s: %v", id, err)
	}
	m.setState(id, TabUpdate{Activity: true})
	return nil
}

// navigationPending bounds how long a navigation command may wait for its answer in the
// background after the request that issued it has returned.
const navigationPending = 5 * time.Minute

// navigateCall issues a navigation command. Chromium answers it when the navigation commits,
// which a page waiting on a prompt, such as credentials, does not do until it is answered, so a
// prompt raised while the command is pending counts as the navigation having started; the command
// is left to finish on its own.
func (m *Manager) navigateCall(ctx context.Context, id string, h *Hub, target, method string, params any) error {
	res := make(chan error, 1)
	go func() {
		bg, cancel := context.WithTimeout(context.Background(), navigationPending)
		defer cancel()
		res <- h.Call(bg, target, method, params, nil)
	}()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-res:
			return err
		case <-tick.C:
			m.mu.Lock()
			prompted := len(m.prompts[id]) > 0
			m.mu.Unlock()
			if prompted {
				return nil
			}
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", method, ctx.Err())
		}
	}
}

func (m *Manager) step(ctx context.Context, h *Hub, target string, forward bool) error {
	var hist struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			ID int `json:"id"`
		} `json:"entries"`
	}
	if err := h.Call(ctx, target, "Page.getNavigationHistory", nil, &hist); err != nil {
		return err
	}
	i := hist.CurrentIndex - 1
	if forward {
		i = hist.CurrentIndex + 1
	}
	if i < 0 || i >= len(hist.Entries) {
		return invalid("the tab has no page to go %s to", map[bool]string{false: "back", true: "forward"}[forward])
	}
	return h.Call(ctx, target, "Page.navigateToHistoryEntry", map[string]any{"entryId": hist.Entries[i].ID}, nil)
}

func (m *Manager) requireLive(id string) (*Hub, string, error) {
	d, err := m.store.Tab(id)
	if err != nil {
		return nil, "", err
	}
	if err := refusePage(d.Tab); err != nil {
		return nil, "", err
	}
	h, target, ok := m.Target(id)
	if !ok {
		return nil, "", Error{409, CodeFrozen, fmt.Sprintf("tab %s is %s; wake it first", id, d.State)}
	}
	return h, target, nil
}

// Close closes a tab the way a user does: the page's beforeunload runs. It reports whether
// the tab closed; a page that objects raises a beforeunload prompt and stays open until the
// prompt is answered. A tab with no page is simply removed.
func (m *Manager) Close(ctx context.Context, id string) (closed bool, err error) {
	if err := m.refuseLocal(id); err != nil {
		return false, err
	}
	l := m.tabLock(id)
	l.Lock()
	defer l.Unlock()
	d, err := m.store.Tab(id)
	if err != nil {
		return false, err
	}
	lt, h := m.liveOf(id)
	if lt == nil {
		return true, m.removeTab(ctx, id, d.WorkspaceID)
	}
	if h == nil {
		return false, Error{409, CodeFrozen, fmt.Sprintf("tab %s lost its browser", id)}
	}
	if err := h.ClosePage(ctx, lt.target); err != nil {
		return false, internal("close tab %s: %v", id, err)
	}
	deadline := time.Now().Add(closeWait)
	for time.Now().Before(deadline) {
		if cur, _ := m.liveOf(id); cur == nil {
			return true, nil
		}
		m.mu.Lock()
		pending := len(m.prompts[id]) > 0
		m.mu.Unlock()
		if pending {
			return false, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false, nil
}

// ForceClose closes a tab's page without running beforeunload and removes the tab. A page
// that does not close within five seconds is hung: the workspace's other live tabs are frozen
// and its Chromium restarted.
func (m *Manager) ForceClose(ctx context.Context, id string) error {
	l := m.tabLock(id)
	l.Lock()
	defer l.Unlock()
	d, err := m.store.Tab(id)
	if err != nil {
		return err
	}
	if err := m.closeShellTab(d.Tab); err != nil {
		return err
	}
	return m.removeTab(ctx, id, d.WorkspaceID)
}

func (m *Manager) removeTab(ctx context.Context, id, ws string) error {
	m.discardPage(ctx, id)
	if err := m.store.DeleteTab(id); err != nil {
		return err
	}
	m.stopIfIdle(ws)
	return nil
}

// discardPage closes the tab's page by force and forgets its snapshot and prompts; the record
// is the caller's to remove.
func (m *Manager) discardPage(ctx context.Context, id string) {
	if lt, h := m.liveOf(id); lt != nil {
		m.unregister(lt, errStreamClosed)
		m.closePage(ctx, lt, h)
	}
	m.dropPrompts(id, "")
	m.snaps.remove(id)
}

// closePage closes the page of lt, a live tab already unregistered, by force. A page that does not
// close is hung: its workspace's other live tabs are frozen and its Chromium restarted.
func (m *Manager) closePage(ctx context.Context, lt *liveTab, h *Hub) {
	if h == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, forcedCloseMax)
	err := h.CloseTarget(cctx, lt.target)
	cancel()
	if err != nil {
		slog.Warn("forced close failed, restarting the profile", "code", LogProfileRestarted, "workspace", lt.workspace, "tab", lt.id, "err", err)
		m.abandonWorkspace(lt.workspace, TabFrozen, "")
	}
}

// setAside stops what lt's page reports from reaching its tab, without closing the page or its
// stream: takeBack undoes it, unregister and closePage finish it.
func (m *Manager) setAside(lt *liveTab) {
	m.mu.Lock()
	delete(m.live, lt.id)
	delete(m.target, targetKey(lt.workspace, lt.target))
	m.mu.Unlock()
}

// takeBack registers a live tab that was set aside and brings its record up to what the page is
// now; a page that closed meanwhile takes its tab with it, as it does at any other time.
func (m *Manager) takeBack(lt *liveTab, h *Hub) {
	m.register(lt)
	if h == nil {
		return
	}
	if s, ok := h.State(lt.target); ok {
		m.report(lt, m.stateUpdate(lt, s))
		return
	}
	m.targetClosed(h, lt.target)
}

// PatchTab pins, reorders or moves a tab; a moved tab's page in the old workspace is closed.
func (m *Manager) PatchTab(ctx context.Context, id string, req TabPatch) (TabPatched, error) {
	old, err := m.store.Tab(id)
	if err != nil {
		return TabPatched{}, err
	}
	if req.Home != nil {
		return m.returnHome(old.Tab, req)
	}
	if req.Cwd != nil {
		return m.changeDir(old.Tab, req)
	}
	out, err := m.store.PatchTab(id, req)
	if err != nil || !out.Reopened {
		return out, err
	}
	l := m.tabLock(id)
	l.Lock()
	defer l.Unlock()
	m.discardPage(ctx, id)
	m.stopIfIdle(old.WorkspaceID)
	return out, nil
}

// Sweep expires idle unpinned tabs and closes their pages.
func (m *Manager) Sweep(ctx context.Context) error {
	terminals := map[string]Tab{}
	for _, tab := range m.store.ShellTabs() {
		terminals[tab.ID] = tab
	}
	ids, err := m.store.Sweep()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if tab, ok := terminals[id]; ok {
			if sh, err := m.shellOf(); err == nil {
				m.dropShellTab(sh, tab)
			}
		}
		ws := ""
		if lt, _ := m.liveOf(id); lt != nil {
			ws = lt.workspace
		}
		m.discardPage(ctx, id)
		if ws != "" {
			m.stopIfIdle(ws)
		}
	}
	return nil
}

// RunSweeper sweeps every interval until stop closes.
func (m *Manager) RunSweeper(stop <-chan struct{}, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if err := m.Sweep(context.Background()); err != nil {
				slog.Error("web tab sweep failed", "code", CodeInternal, "err", err)
			}
		}
	}
}

// Freeze snapshots a live tab, closes its page and records it frozen; the workspace's Chromium
// stops when no live tab is left. A frozen tab is returned as is. A terminal tab is unloaded
// instead (unloadTerminal): its shell ends and the tab stays.
func (m *Manager) Freeze(ctx context.Context, id string) (Tab, error) {
	if d, err := m.store.Tab(id); err == nil && d.Kind == KindTerminal {
		return m.unloadTerminal(id)
	}
	if err := m.refuseLocal(id); err != nil {
		return Tab{}, err
	}
	if err := m.refuseAgentTab(id); err != nil {
		return Tab{}, err
	}
	l := m.tabLock(id)
	l.Lock()
	defer l.Unlock()
	return m.freeze(ctx, id, "user")
}

func (m *Manager) freeze(ctx context.Context, id, reason string) (Tab, error) {
	d, err := m.store.Tab(id)
	if err != nil {
		return Tab{}, err
	}
	lt, h := m.liveOf(id)
	if lt != nil && h == nil {
		version := m.keepLastFrame(id)
		m.unregister(lt, errStreamCrashed)
		m.setState(id, TabUpdate{State: to(TabCrashed), Loading: to(false), CrashReason: to("process_exit"), SnapshotVersion: version})
		lt = nil
		d.State = TabCrashed
	}
	if lt == nil {
		if d.State == TabWaking {
			return Tab{}, Error{409, CodeBusy, fmt.Sprintf("tab %s is waking", id)}
		}
		return d.Tab, nil
	}
	ctx, cancel := context.WithTimeout(ctx, freezeTimeout)
	defer cancel()
	version := d.SnapshotVersion
	img, page, err := m.snapshotImage(ctx, id, h, lt.target)
	if err == nil {
		page.Inner = m.innerScrolls(ctx, h, lt.target)
		err = m.snaps.write(id, img, page)
	}
	if err != nil {
		slog.Warn("web snapshot failed", "code", LogSnapshotFailed, "tab", id, "err", err)
	} else {
		version++
	}
	m.unregister(lt, errStreamFrozen)
	closeErr := h.CloseTarget(ctx, lt.target)
	m.dropPrompts(id, ClosedByFrozen)
	m.setState(id, TabUpdate{State: to(TabFrozen), Loading: to(false), SnapshotVersion: &version})
	slog.Info("web tab frozen", "code", LogTabFrozen, "tab", id, "workspace", lt.workspace, "reason", reason)
	if closeErr != nil {
		slog.Warn("freeze could not close the page, restarting the profile", "code", LogProfileRestarted, "workspace", lt.workspace, "err", closeErr)
		m.abandonWorkspace(lt.workspace, TabFrozen, "")
	} else {
		m.stopIfIdle(lt.workspace)
	}
	out, err := m.store.Tab(id)
	return out.Tab, err
}

// capture takes the page's picture and scroll position.
func (m *Manager) capture(ctx context.Context, h *Hub, target string) ([]byte, frozenPage, error) {
	ctx, cancel := context.WithTimeout(ctx, captureTimeout)
	defer cancel()
	var shot struct {
		Data string `json:"data"`
	}
	if err := h.Call(ctx, target, "Page.captureScreenshot", map[string]any{"format": "jpeg", "quality": 70}, &shot); err != nil {
		return nil, frozenPage{}, err
	}
	img, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		return nil, frozenPage{}, fmt.Errorf("decode screenshot: %w", err)
	}
	var scroll struct {
		Result struct {
			Value []float64 `json:"value"`
		} `json:"result"`
	}
	var page frozenPage
	if err := h.Call(ctx, target, "Runtime.evaluate", map[string]any{"expression": "[window.scrollX, window.scrollY]", "returnByValue": true}, &scroll); err == nil && len(scroll.Result.Value) == 2 {
		page = frozenPage{ScrollX: scroll.Result.Value[0], ScrollY: scroll.Result.Value[1]}
	}
	return img, page, nil
}

// innerScrollScript lists the scrolled elements of the page, reading at most 20000 elements
// and keeping at most 20 of them.
const innerScrollScript = `(()=>{const out=[];const w=document.createTreeWalker(document.documentElement,NodeFilter.SHOW_ELEMENT);let seen=0;for(let n=w.nextNode();n&&seen++<20000&&out.length<20;n=w.nextNode()){if(n.scrollTop||n.scrollLeft){const p=[];for(let e=n;e&&e!==document.documentElement;e=e.parentElement)p.unshift(Array.prototype.indexOf.call(e.parentElement.children,e));out.push({p:p,x:n.scrollLeft,y:n.scrollTop})}}return out})()`

// innerScrolls reads where the page's scrolled containers are. A page that cannot answer has
// none recorded (logged), and the tab is frozen without them.
func (m *Manager) innerScrolls(ctx context.Context, h *Hub, target string) []innerScroll {
	ctx, cancel := context.WithTimeout(ctx, captureTimeout)
	defer cancel()
	var out struct {
		Result struct {
			Value []innerScroll `json:"value"`
		} `json:"result"`
	}
	if err := h.Call(ctx, target, "Runtime.evaluate", map[string]any{"expression": innerScrollScript, "returnByValue": true}, &out); err != nil {
		slog.Warn("read inner scroll failed", "code", LogSnapshotFailed, "target", target, "err", err)
		return nil
	}
	return out.Result.Value
}

// Snapshot returns the picture of a frozen tab and its version.
func (m *Manager) Snapshot(id string) ([]byte, int, error) {
	d, err := m.store.Tab(id)
	if err != nil {
		return nil, 0, err
	}
	if err := refusePage(d.Tab); err != nil {
		return nil, 0, err
	}
	if d.SnapshotVersion == 0 {
		return nil, 0, missing("snapshot of tab", id)
	}
	img, err := m.snaps.image(id)
	if err != nil {
		return nil, 0, missing("snapshot of tab", id)
	}
	return img, d.SnapshotVersion, nil
}

// Retain marks a tab as being viewed until the returned release is called; the governor does not
// freeze a retained tab.
func (m *Manager) Retain(id string) (release func()) {
	m.mu.Lock()
	m.viewers[id]++
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if m.viewers[id]--; m.viewers[id] <= 0 {
				delete(m.viewers, id)
			}
			m.mu.Unlock()
		})
	}
}

// AnswerPrompt answers a prompt by its kind (see PromptAnswer). The first answer wins; later
// ones, and answers to a prompt the page already closed, are prompt_closed. A prompt answered
// on a tab is a takeover.
func (m *Manager) AnswerPrompt(ctx context.Context, tab, prompt string, ans PromptAnswer) error {
	if err := m.refuseLocal(tab); err != nil {
		return err
	}
	if err := m.answerPrompt(ctx, tab, prompt, ans); err != nil {
		return err
	}
	m.sink.Publish(TabPromptClosedEvent{Type: EventTabPromptClosed, Tab: tab, ID: prompt, By: ClosedByUser})
	m.drive(tab)
	m.setState(tab, TabUpdate{Activity: true})
	return nil
}

func (m *Manager) answerPrompt(ctx context.Context, tab, prompt string, ans PromptAnswer) error {
	if _, err := m.store.Tab(tab); err != nil {
		return err
	}
	m.mu.Lock()
	var rec *promptRec
	for i := range m.prompts[tab] {
		if m.prompts[tab][i].ID == prompt {
			r := m.prompts[tab][i]
			rec = &r
			break
		}
	}
	m.mu.Unlock()
	if rec == nil {
		return Error{409, CodePromptClosed, fmt.Sprintf("prompt %s is already closed", prompt)}
	}
	calls, err := m.answerCalls(rec, ans)
	if err != nil {
		return err
	}
	m.mu.Lock()
	list, found := m.prompts[tab], false
	for i := range list {
		if list[i].ID == prompt {
			m.prompts[tab] = append(append([]promptRec{}, list[:i]...), list[i+1:]...)
			found = true
			break
		}
	}
	m.mu.Unlock()
	if !found {
		return Error{409, CodePromptClosed, fmt.Sprintf("prompt %s is already closed", prompt)}
	}
	h, target, ok := m.Target(tab)
	if !ok {
		return Error{409, CodePromptClosed, fmt.Sprintf("prompt %s is already closed", prompt)}
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	for _, c := range calls {
		if err := h.Call(ctx, target, c.Method, c.Params, nil); err != nil {
			return Error{409, CodePromptClosed, fmt.Sprintf("prompt %s is already closed: %v", prompt, err)}
		}
	}
	return nil
}

// TaskHandled forgets the tab's open prompts of the given kinds because a helper task answered
// them through its own session, and tells clients the task closed them. It is not a takeover.
func (m *Manager) TaskHandled(tab string, kinds ...string) {
	m.mu.Lock()
	var closed []string
	kept := m.prompts[tab][:0:0]
	for _, p := range m.prompts[tab] {
		if slices.Contains(kinds, p.Kind) {
			closed = append(closed, p.ID)
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		delete(m.prompts, tab)
	} else {
		m.prompts[tab] = kept
	}
	m.mu.Unlock()
	for _, id := range closed {
		m.sink.Publish(TabPromptClosedEvent{Type: EventTabPromptClosed, Tab: tab, ID: id, By: ClosedByTask})
	}
}

// answerCalls checks that ans fits the prompt and returns the protocol commands that deliver it.
func (m *Manager) answerCalls(rec *promptRec, ans PromptAnswer) ([]Command, error) {
	foreign := func(fields ...bool) error {
		for _, f := range fields {
			if f {
				return invalid("the answer has fields a %s prompt does not take", rec.Kind)
			}
		}
		return nil
	}
	hasCreds := ans.Username != nil || ans.Password != nil
	switch rec.Kind {
	case PromptDialog, PromptBeforeUnload:
		if err := foreign(hasCreds, len(ans.Paths) > 0, ans.Cancel); err != nil {
			return nil, err
		}
		params := map[string]any{"accept": ans.Accept}
		if ans.Text != "" {
			params["promptText"] = ans.Text
		}
		return []Command{{"Page.handleJavaScriptDialog", params}}, nil
	case PromptAuth:
		if err := foreign(ans.Accept, ans.Text != "", len(ans.Paths) > 0); err != nil {
			return nil, err
		}
		if ans.Cancel {
			if hasCreds {
				return nil, invalid("cancel and credentials are exclusive")
			}
			return []Command{{"Fetch.continueWithAuth", map[string]any{"requestId": rec.request, "authChallengeResponse": map[string]any{"response": "CancelAuth"}}}}, nil
		}
		if ans.Username == nil || ans.Password == nil {
			return nil, invalid("an auth answer needs username and password, or cancel")
		}
		return []Command{{"Fetch.continueWithAuth", map[string]any{"requestId": rec.request,
			"authChallengeResponse": map[string]any{"response": "ProvideCredentials", "username": *ans.Username, "password": *ans.Password}}}}, nil
	case PromptFileChooser:
		if err := foreign(ans.Accept, ans.Text != "", hasCreds); err != nil {
			return nil, err
		}
		if ans.Cancel {
			if len(ans.Paths) > 0 {
				return nil, invalid("cancel and paths are exclusive")
			}
			return []Command{{"DOM.setFileInputFiles", map[string]any{"files": []string{}, "backendNodeId": rec.node}}}, nil
		}
		if len(ans.Paths) == 0 {
			return nil, invalid("a file_chooser answer needs paths, or cancel")
		}
		var payload FileChooserPayload
		if err := json.Unmarshal(rec.Payload, &payload); err != nil {
			return nil, internal("prompt payload: %v", err)
		}
		if len(ans.Paths) > 1 && !payload.Multiple {
			return nil, invalid("the page takes one file; %d were given", len(ans.Paths))
		}
		files := make([]string, len(ans.Paths))
		for i, p := range ans.Paths {
			resolved, err := m.resolve(p)
			if err != nil {
				return nil, invalid("%s: %v", p, err)
			}
			files[i] = resolved
		}
		return []Command{{"DOM.setFileInputFiles", map[string]any{"files": files, "backendNodeId": rec.node}}}, nil
	}
	return nil, invalid("a %s prompt cannot be answered here", rec.Kind)
}

// dropPrompts forgets a tab's prompts and, when by is set, tells clients they closed.
func (m *Manager) dropPrompts(tab, by string) {
	m.mu.Lock()
	list := m.prompts[tab]
	delete(m.prompts, tab)
	m.mu.Unlock()
	if by == "" {
		return
	}
	for _, p := range list {
		m.sink.Publish(TabPromptClosedEvent{Type: EventTabPromptClosed, Tab: tab, ID: p.ID, By: by})
	}
}

// Shutdown freezes every live tab, so their snapshots are on disk, and stops every Chromium.
// No Chromium starts once it begins. It stops waiting when ctx ends: the tabs not yet frozen stay
// as the tree last recorded them (frozen at the next start) and each remaining Chromium is
// killed without the graceful quit that saves its session cookies.
func (m *Manager) Shutdown(ctx context.Context) {
	m.closing.Store(true)
	m.closeSessions(ClosedShutdown)
	m.mu.Lock()
	ids := make([]string, 0, len(m.live))
	for id := range m.live {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		l := m.tabLock(id)
		l.Lock()
		if _, err := m.freeze(ctx, id, "shutdown"); err != nil {
			slog.Error("freeze web tab at shutdown failed", "code", CodeInternal, "tab", id, "err", err)
		}
		l.Unlock()
	}
	for _, ws := range m.procs.Running() {
		var err error
		if ctx.Err() != nil {
			err = m.procs.Stop(ws)
		} else {
			err = m.stopProcess(ws)
		}
		if err != nil {
			slog.Error("stop web profile at shutdown failed", "code", CodeInternal, "workspace", ws, "err", err)
		}
	}
}
