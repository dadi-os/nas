package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dadi-os/nas/service/web"
)

const (
	// commandTimeout bounds one protocol command.
	commandTimeout = 30 * time.Second
	// navigationTimeout bounds a navigation and the wait for its page to load.
	navigationTimeout = 45 * time.Second
	// contextWait is how long a frame may take to get its first script context.
	contextWait = 3 * time.Second
)

// Browser is a helper task's view of the browser tree: the tabs it holds in one workspace,
// each reached through the hub's kept session on its page. It opens, switches and closes only
// within what the task holds, and ends every command still running when it is closed.
type Browser struct {
	m            *web.Manager
	label        string
	creator      string
	workspace    string
	downloadsDir string
	ctx          context.Context
	cancel       context.CancelFunc
	mu           sync.Mutex
	tabs         map[string]*Tab
	created      map[string]bool
	hub          *web.Hub
	unlisten     func()
	downloads    []*Download
	front        string
	closed       bool
	changed      chan struct{}
}

// Download is one file Chromium saved or is saving, named by the page that offered it.
type Download struct {
	GUID  string
	URL   string
	Name  string
	Path  string
	State string
}

// frame is one frame of a tab. sess is the session its default script context lives in,
// which is the tab's own unless the frame runs in another process.
type frame struct {
	id     string
	parent string
	url    string
	sess   string
	ctx    int64
}

// dialog is a JavaScript dialog a page has open.
type dialog struct {
	Type    string
	Message string
	Default string
}

// Tab is one page of the browser tree: the hub's kept session on it (shared with every other
// consumer of the page, so the WebAuthn virtual authenticator stays on), its frames and what it
// has reported.
type Tab struct {
	b        *Browser
	id       string
	target   string
	hub      *web.Hub
	sid      string
	unlisten func()
	mu       sync.Mutex
	frames   map[string]*frame
	main     string
	navs     int
	idles    int
	dlg      *dialog
	dlgCh    chan struct{}
	chooser  chan fileChooser
	authID   string
	nextRef  int
	last     map[string]int
	mouseX   float64
	mouseY   float64
}

type fileChooser struct {
	frameID string
	node    int64
}

// Open returns the browser of the task labelled label (task/browser/<id>) working in workspace
// for agent. Tabs the task already holds stay held; created are the ids of those it opened
// itself, which it alone may close. Downloads go to downloadsDir.
func Open(m *web.Manager, label, agent, workspace, downloadsDir string, created []string) *Browser {
	ctx, cancel := context.WithCancel(context.Background())
	b := &Browser{m: m, label: label, creator: "agent:" + agent, workspace: workspace, downloadsDir: downloadsDir,
		ctx: ctx, cancel: cancel, tabs: map[string]*Tab{}, created: map[string]bool{}, changed: make(chan struct{})}
	for _, id := range created {
		b.created[id] = true
	}
	return b
}

// Close lets go of the tabs: commands still running end, and the pages stay in the tree.
func (b *Browser) Close() error {
	b.mu.Lock()
	b.closed = true
	tabs := b.tabs
	b.tabs = map[string]*Tab{}
	stop := b.unlisten
	b.unlisten = nil
	b.mu.Unlock()
	b.cancel()
	for _, t := range tabs {
		t.unlisten()
	}
	if stop != nil {
		stop()
	}
	return nil
}

// Closed reports whether the browser was closed.
func (b *Browser) Closed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// Created lists the tabs the task opened itself, including popups they opened.
func (b *Browser) Created() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.created))
	for id := range b.created {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// bound is ctx that also ends when the browser is closed.
func (b *Browser) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(b.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// signal wakes everything waiting on a browser change (a download, a new tab).
func (b *Browser) signal() {
	b.mu.Lock()
	close(b.changed)
	b.changed = make(chan struct{})
	b.mu.Unlock()
}

// holds is the tab in the tree when the task holds it.
func (b *Browser) holds(id string) (web.Tab, bool) {
	for _, tab := range b.m.Store().TabsOf(b.label) {
		if tab.ID == id {
			return tab, true
		}
	}
	return web.Tab{}, false
}

// attach returns the tab's page, waking the tab first when it was frozen or its browser died.
// A page that was replaced since the last call gets a fresh Tab on the hub's session for it.
func (b *Browser) attach(ctx context.Context, id string) (*Tab, error) {
	if _, ok := b.holds(id); !ok {
		return nil, fmt.Errorf("the tab %s was closed", id)
	}
	h, target, ok := b.m.Target(id)
	if !ok {
		if _, err := b.m.Wake(ctx, id); err != nil {
			return nil, err
		}
		if h, target, ok = b.m.Target(id); !ok {
			return nil, fmt.Errorf("the tab %s was closed", id)
		}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errors.New("the task's browser is closed")
	}
	if t := b.tabs[id]; t != nil && t.target == target && t.hub == h {
		b.mu.Unlock()
		return t, nil
	}
	old := b.tabs[id]
	delete(b.tabs, id)
	if b.hub != h {
		if b.unlisten != nil {
			b.unlisten()
		}
		b.hub, b.unlisten = h, h.ListenBrowser(b.onBrowserEvent)
	}
	b.mu.Unlock()
	if old != nil {
		old.unlisten()
	}
	sid, ok := h.Session(target)
	if !ok {
		return nil, fmt.Errorf("the tab %s lost its page", id)
	}
	t := &Tab{b: b, id: id, target: target, hub: h, sid: sid, frames: map[string]*frame{}, dlgCh: make(chan struct{}), chooser: make(chan fileChooser, 1), last: map[string]int{}}
	unlisten, err := h.ListenSessions(target, t.handle)
	if err != nil {
		return nil, err
	}
	t.unlisten = unlisten
	if err := t.initSession(ctx, sid); err != nil {
		t.unlisten()
		return nil, err
	}
	var tree struct {
		FrameTree frameTree `json:"frameTree"`
	}
	if err := t.send(ctx, sid, "Page.getFrameTree", nil, &tree); err != nil {
		t.unlisten()
		return nil, err
	}
	t.mu.Lock()
	t.main = tree.FrameTree.Frame.ID
	t.mu.Unlock()
	t.seed(tree.FrameTree, sid)
	if detail, err := b.m.Tab(id); err == nil {
		for _, p := range detail.Prompts {
			if p.Kind == web.PromptDialog {
				var d web.DialogPayload
				if json.Unmarshal(p.Payload, &d) == nil {
					t.mu.Lock()
					t.dlg = &dialog{Type: d.Type, Message: d.Message, Default: d.Default}
					close(t.dlgCh)
					t.mu.Unlock()
				}
			}
		}
	}
	b.mu.Lock()
	b.tabs[id] = t
	b.mu.Unlock()
	b.signal()
	return t, nil
}

type frameTree struct {
	Frame struct {
		ID       string `json:"id"`
		ParentID string `json:"parentId"`
		URL      string `json:"url"`
	} `json:"frame"`
	ChildFrames []frameTree `json:"childFrames"`
}

// seed records the frames of tree as living in session sid unless already known.
func (t *Tab) seed(tree frameTree, sid string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var walk func(n frameTree)
	walk = func(n frameTree) {
		f := t.frames[n.Frame.ID]
		if f == nil {
			f = &frame{id: n.Frame.ID, sess: sid}
			t.frames[f.id] = f
		}
		if n.Frame.ParentID != "" {
			f.parent = n.Frame.ParentID
		}
		f.url = n.Frame.URL
		for _, c := range n.ChildFrames {
			walk(c)
		}
	}
	walk(tree)
}

// initSession enables the domains Nas reads in session sid and auto-attaches the frames
// that run in other processes.
func (t *Tab) initSession(ctx context.Context, sid string) error {
	for _, step := range []struct {
		method string
		params any
	}{
		{"Page.enable", nil},
		{"DOM.enable", nil},
		{"Runtime.enable", nil},
		{"Page.setLifecycleEventsEnabled", map[string]any{"enabled": true}},
		{"Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": false, "flatten": true}},
	} {
		if err := t.send(ctx, sid, step.method, step.params, nil); err != nil {
			return err
		}
	}
	return nil
}

// onBrowserEvent follows the downloads the task's pages start: Chromium saves each under its
// GUID in the downloads dir, and a finished one is renamed after the file the page offered.
func (b *Browser) onBrowserEvent(method string, raw json.RawMessage) {
	switch method {
	case "Browser.downloadWillBegin":
		var p struct {
			GUID    string `json:"guid"`
			FrameID string `json:"frameId"`
			URL     string `json:"url"`
			Name    string `json:"suggestedFilename"`
		}
		if json.Unmarshal(raw, &p) == nil && b.ownsFrame(p.FrameID) {
			b.mu.Lock()
			b.downloads = append(b.downloads, &Download{GUID: p.GUID, URL: p.URL, Name: p.Name, State: "inProgress"})
			b.mu.Unlock()
			b.signal()
		}
	case "Browser.downloadProgress":
		var p struct {
			GUID  string `json:"guid"`
			State string `json:"state"`
		}
		if json.Unmarshal(raw, &p) == nil && p.State != "inProgress" {
			b.finishDownload(p.GUID, p.State)
		}
	}
}

// ownsFrame reports whether a frame belongs to one of the task's pages.
func (b *Browser) ownsFrame(id string) bool {
	b.mu.Lock()
	tabs := make([]*Tab, 0, len(b.tabs))
	for _, t := range b.tabs {
		tabs = append(tabs, t)
	}
	b.mu.Unlock()
	for _, t := range tabs {
		if _, ok := t.frameByID(id); ok {
			return true
		}
	}
	return false
}

// finishDownload gives a finished download its own file name in the downloads dir (Chromium
// saves it under its GUID), or records that it was canceled.
func (b *Browser) finishDownload(guid, state string) {
	b.mu.Lock()
	var d *Download
	for _, c := range b.downloads {
		if c.GUID == guid {
			d = c
		}
	}
	b.mu.Unlock()
	if d == nil {
		return
	}
	path, err := "", error(nil)
	if state == "completed" {
		path, err = uniquePath(b.downloadsDir, d.Name)
		if err == nil {
			err = os.Rename(filepath.Join(b.downloadsDir, guid), path)
		}
		if err != nil {
			state = "failed: " + err.Error()
		}
	}
	b.mu.Lock()
	d.Path, d.State = path, state
	b.mu.Unlock()
	b.signal()
}

// uniquePath is dir/name, or dir/name with " (n)" before the extension when that exists.
func uniquePath(dir, name string) (string, error) {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "" || name == "." || name == "/" {
		name = "download"
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for n := 0; n < 1000; n++ {
		candidate := name
		if n > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", stem, n, ext)
		}
		path := filepath.Join(dir, candidate)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return path, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("no free file name for %s in %s", name, dir)
}

// handle applies one session event to the tab's frames and signals.
func (t *Tab) handle(sid, method string, raw json.RawMessage) {
	switch method {
	case "Page.frameAttached":
		var q struct {
			FrameID       string `json:"frameId"`
			ParentFrameID string `json:"parentFrameId"`
		}
		if json.Unmarshal(raw, &q) == nil {
			t.mu.Lock()
			f := t.frames[q.FrameID]
			if f == nil {
				f = &frame{id: q.FrameID, sess: sid}
				t.frames[q.FrameID] = f
			}
			f.parent = q.ParentFrameID
			t.mu.Unlock()
		}
	case "Page.frameNavigated":
		var p struct {
			Frame struct {
				ID       string `json:"id"`
				ParentID string `json:"parentId"`
				URL      string `json:"url"`
			} `json:"frame"`
		}
		if json.Unmarshal(raw, &p) == nil {
			t.mu.Lock()
			f := t.frames[p.Frame.ID]
			if f == nil {
				f = &frame{id: p.Frame.ID, sess: sid}
				t.frames[p.Frame.ID] = f
			}
			f.url = p.Frame.URL
			if p.Frame.ParentID != "" {
				f.parent = p.Frame.ParentID
			}
			if sid == t.sid && p.Frame.ParentID == "" {
				t.main = p.Frame.ID
				t.navs++
			}
			t.mu.Unlock()
		}
	case "Page.navigatedWithinDocument":
		var p struct {
			FrameID string `json:"frameId"`
			URL     string `json:"url"`
		}
		if json.Unmarshal(raw, &p) == nil {
			t.mu.Lock()
			if f := t.frames[p.FrameID]; f != nil {
				f.url = p.URL
				if p.FrameID == t.main {
					t.navs++
				}
			}
			t.mu.Unlock()
		}
	case "Page.frameDetached":
		var p struct {
			FrameID string `json:"frameId"`
			Reason  string `json:"reason"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Reason != "swap" {
			t.mu.Lock()
			delete(t.frames, p.FrameID)
			t.mu.Unlock()
		}
	case "Page.lifecycleEvent":
		var p struct {
			FrameID string `json:"frameId"`
			Name    string `json:"name"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Name == "networkIdle" {
			t.mu.Lock()
			if p.FrameID == t.main {
				t.idles++
			}
			t.mu.Unlock()
		}
	case "Runtime.executionContextCreated":
		var p struct {
			Context struct {
				ID      int64 `json:"id"`
				AuxData struct {
					FrameID   string `json:"frameId"`
					IsDefault bool   `json:"isDefault"`
				} `json:"auxData"`
			} `json:"context"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Context.AuxData.IsDefault {
			t.mu.Lock()
			f := t.frames[p.Context.AuxData.FrameID]
			if f == nil {
				f = &frame{id: p.Context.AuxData.FrameID}
				t.frames[f.id] = f
			}
			f.sess, f.ctx = sid, p.Context.ID
			t.mu.Unlock()
		}
	case "Runtime.executionContextDestroyed":
		var p struct {
			ID int64 `json:"executionContextId"`
		}
		if json.Unmarshal(raw, &p) == nil {
			t.mu.Lock()
			for _, f := range t.frames {
				if f.ctx == p.ID && f.sess == sid {
					f.ctx = 0
				}
			}
			t.mu.Unlock()
		}
	case "Runtime.executionContextsCleared":
		t.mu.Lock()
		for _, f := range t.frames {
			if f.sess == sid {
				f.ctx = 0
			}
		}
		t.mu.Unlock()
	case "Page.javascriptDialogOpening":
		var p struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Default string `json:"defaultPrompt"`
		}
		if json.Unmarshal(raw, &p) == nil {
			t.mu.Lock()
			t.dlg = &dialog{Type: p.Type, Message: p.Message, Default: p.Default}
			close(t.dlgCh)
			t.mu.Unlock()
		}
	case "Page.javascriptDialogClosed":
		t.mu.Lock()
		if t.dlg != nil {
			t.dlg = nil
			t.dlgCh = make(chan struct{})
		}
		t.mu.Unlock()
	case "Page.fileChooserOpened":
		var p struct {
			FrameID string `json:"frameId"`
			Node    int64  `json:"backendNodeId"`
		}
		if json.Unmarshal(raw, &p) == nil {
			select {
			case t.chooser <- fileChooser{p.FrameID, p.Node}:
			default:
			}
		}
	case "Target.attachedToTarget":
		var p struct {
			SessionID  string `json:"sessionId"`
			TargetInfo struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
				URL      string `json:"url"`
			} `json:"targetInfo"`
		}
		if json.Unmarshal(raw, &p) == nil && p.TargetInfo.Type == "iframe" {
			t.mu.Lock()
			if f := t.frames[p.TargetInfo.TargetID]; f == nil {
				t.frames[p.TargetInfo.TargetID] = &frame{id: p.TargetInfo.TargetID, sess: p.SessionID, url: p.TargetInfo.URL}
			}
			t.mu.Unlock()
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
				defer cancel()
				var tree struct {
					FrameTree frameTree `json:"frameTree"`
				}
				err := t.initSession(ctx, p.SessionID)
				if err == nil {
					err = t.send(ctx, p.SessionID, "Page.getFrameTree", nil, &tree)
				}
				if err != nil {
					slog.Error("browser frame session not set up", "code", "internal_error", "frame", p.TargetInfo.TargetID, "err", err)
					return
				}
				t.seed(tree.FrameTree, p.SessionID)
			}()
		}
	case "Target.detachedFromTarget":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(raw, &p) == nil {
			t.mu.Lock()
			for _, f := range t.frames {
				if f.sess == p.SessionID {
					f.ctx = 0
				}
			}
			t.mu.Unlock()
		}
	}
}

// Tabs is the tabs the task holds, in tree order, with their URL and title.
func (b *Browser) Tabs(ctx context.Context) ([]TabInfo, error) {
	store := b.m.Store()
	tabs := store.TabsOf(b.label)
	b.mu.Lock()
	front := b.front
	for _, tab := range store.Tree().Tabs {
		if b.created[tab.OpenedBy] && tab.OpenedBy != "" && !b.created[tab.ID] && heldBy(tab, b.label) {
			b.created[tab.ID] = true
		}
	}
	b.mu.Unlock()
	out := make([]TabInfo, 0, len(tabs))
	for _, tab := range tabs {
		info := TabInfo{ID: tab.ID, URL: tab.URL, Title: tab.Title, Front: tab.ID == front, State: string(tab.State)}
		if h, target, ok := b.m.Target(tab.ID); ok {
			if s, ok := h.State(target); ok {
				info.URL, info.Title = s.URL, s.Title
			}
		}
		out = append(out, info)
	}
	return out, nil
}

// heldBy reports whether the task labelled label holds tab.
func heldBy(tab web.Tab, label string) bool {
	for _, a := range tab.Attached {
		if a.Task == label {
			return true
		}
	}
	return false
}

// TabInfo is one tab the task holds as the helper lists it.
type TabInfo struct {
	ID    string
	URL   string
	Title string
	Front bool
	State string
}

// Tab is the tab with id (the one in front when id is empty, else the last one held, else a new
// blank one), made the tab being driven.
func (b *Browser) Tab(ctx context.Context, id string) (*Tab, error) {
	if id == "" {
		b.mu.Lock()
		id = b.front
		b.mu.Unlock()
		if _, ok := b.holds(id); id != "" && !ok {
			return nil, fmt.Errorf("the tab %s was closed; list the tabs and pick another", id)
		}
	}
	if id == "" {
		tabs, err := b.Tabs(ctx)
		if err != nil {
			return nil, err
		}
		if len(tabs) == 0 {
			return b.NewTab(ctx, "about:blank")
		}
		id = tabs[len(tabs)-1].ID
	}
	t, err := b.attach(ctx, id)
	if err != nil {
		return nil, err
	}
	t.Front()
	return t, nil
}

// OtherTab resolves a tab given by a full id or a unique prefix of at least 4 characters.
func (b *Browser) OtherTab(ctx context.Context, id string) (*Tab, error) {
	tabs, err := b.Tabs(ctx)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, t := range tabs {
		if t.ID == id || (len(id) >= 4 && strings.HasPrefix(t.ID, id)) {
			found = append(found, t.ID)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("tab %q matches %d open tabs; list them with tabs", id, len(found))
	}
	return b.Tab(ctx, found[0])
}

// NewTab opens url in a new tab of the task's workspace and makes it the front tab.
func (b *Browser) NewTab(ctx context.Context, url string) (*Tab, error) {
	ctx, cancel := b.bound(ctx)
	defer cancel()
	tab, err := b.m.CreateTabBy(ctx, b.workspace, web.TabCreate{URL: url}, b.creator)
	if err != nil {
		return nil, err
	}
	if err := b.m.Store().Attach(tab.ID, web.Attachment{Task: b.label, Status: "working"}); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.created[tab.ID] = true
	b.mu.Unlock()
	t, err := b.attach(ctx, tab.ID)
	if err != nil {
		return nil, err
	}
	t.Front()
	return t, nil
}

// Hold makes the tab one the task holds.
func (b *Browser) Hold(id, status string) error {
	return b.m.Store().Attach(id, web.Attachment{Task: b.label, Status: status})
}

// CloseTab closes a tab the task opened. A tab it did not open is forbidden.
func (b *Browser) CloseTab(ctx context.Context, id string) error {
	b.mu.Lock()
	own := b.created[id]
	b.mu.Unlock()
	if !own {
		return fmt.Errorf("forbidden: tab %s was not opened by this task, so it cannot be closed", id)
	}
	ctx, cancel := b.bound(ctx)
	defer cancel()
	if _, err := b.m.Close(ctx, id); err != nil {
		return err
	}
	b.mu.Lock()
	if b.front == id {
		b.front = ""
	}
	delete(b.created, id)
	if t := b.tabs[id]; t != nil {
		delete(b.tabs, id)
		defer t.unlisten()
	}
	b.mu.Unlock()
	return nil
}

// Front makes the tab the one being driven.
func (t *Tab) Front() {
	t.b.mu.Lock()
	t.b.front = t.id
	t.b.mu.Unlock()
}

// FrontID is the id of the tab last driven.
func (b *Browser) FrontID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.front
}

// ID is the tab's id.
func (t *Tab) ID() string { return t.id }

// send runs a command in a session of the tab: its own or that of a frame in another process.
// It ends when the command's context or the browser does.
func (t *Tab) send(ctx context.Context, sid, method string, params, out any) error {
	ctx, cancel := t.b.bound(ctx)
	defer cancel()
	return t.hub.Send(ctx, sid, method, params, out)
}

// framesInOrder is the tab's frames with a script context, the main frame first and each
// frame before its children, in the order they were attached.
func (t *Tab) framesInOrder(ctx context.Context) ([]*frame, error) {
	deadline := time.Now().Add(contextWait)
	for {
		t.mu.Lock()
		var out []*frame
		var walk func(id string)
		kids := map[string][]*frame{}
		for _, f := range t.frames {
			kids[f.parent] = append(kids[f.parent], f)
		}
		for _, list := range kids {
			sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
		}
		walk = func(id string) {
			if f := t.frames[id]; f != nil && f.ctx != 0 {
				cp := *f
				out = append(out, &cp)
			}
			for _, c := range kids[id] {
				walk(c.id)
			}
		}
		walk(t.main)
		mainReady := len(out) > 0 && out[0].id == t.main
		t.mu.Unlock()
		if mainReady {
			return out, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("the page has no script context yet; try again after it loads")
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// dialogNow is the dialog the page has open, or nil.
func (t *Tab) dialogNow() *dialog {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dlg
}

// dialogSignal is closed once the page opens a dialog.
func (t *Tab) dialogSignal() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dlgCh
}

// HandleDialog accepts or dismisses the open dialog, answering a prompt with text.
func (t *Tab) HandleDialog(ctx context.Context, accept bool, text string) error {
	if t.dialogNow() == nil {
		return errors.New("no dialog is open")
	}
	t.b.m.TaskHandled(t.id, web.PromptDialog, web.PromptBeforeUnload)
	return t.send(ctx, t.sid, "Page.handleJavaScriptDialog", map[string]any{"accept": accept, "promptText": text}, nil)
}

// sendOrDialog runs a command that a dialog opened by it would hold up (a click's mouse
// release): it returns when the command answers or when the page opens a dialog.
func (t *Tab) sendOrDialog(ctx context.Context, method string, params any) error {
	signal := t.dialogSignal()
	done := make(chan error, 1)
	go func() {
		cctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		defer cancel()
		done <- t.send(cctx, t.sid, method, params, nil)
	}()
	select {
	case err := <-done:
		return err
	case <-signal:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Downloads is a copy of the downloads Chromium has reported, oldest first.
func (b *Browser) Downloads() []Download {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Download, len(b.downloads))
	for i, d := range b.downloads {
		out[i] = *d
	}
	return out
}

// waitDownload returns the first download after index from, once it has finished or
// failed, or an error when none starts within wait.
func (b *Browser) waitDownload(ctx context.Context, from int, wait time.Duration) (Download, error) {
	deadline := time.Now().Add(wait)
	for {
		b.mu.Lock()
		if len(b.downloads) > from {
			d := *b.downloads[from]
			ch := b.changed
			b.mu.Unlock()
			if d.State != "inProgress" {
				return d, nil
			}
			select {
			case <-ch:
			case <-ctx.Done():
				return d, ctx.Err()
			case <-time.After(time.Until(deadline)):
				return d, fmt.Errorf("download %s did not finish within %s", d.Name, wait)
			}
			continue
		}
		ch := b.changed
		b.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return Download{}, ctx.Err()
		case <-time.After(time.Until(deadline)):
			return Download{}, errors.New("no download started")
		}
	}
}

// DownloadCount is how many downloads have started, for use as the from of waitDownload.
func (b *Browser) DownloadCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.downloads)
}
