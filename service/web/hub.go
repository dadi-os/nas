package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// commandTimeout bounds one CDP command issued by the hub on its own account.
const commandTimeout = 10 * time.Second

// quitWait is how long Chromium gets to write its profile and exit.
const quitWait = 5 * time.Second

// DefaultViewport is the size a tab renders at until a viewer sets another.
var DefaultViewport = Viewport{Width: defaultWidth, Height: defaultHeight, DPR: 1}

// TargetState is what the hub knows of a tab's page: the fields of a tab_state event that
// come from Chromium.
type TargetState struct {
	URL        string
	Title      string
	Loading    bool
	CanBack    bool
	CanForward bool
	FaviconURL string
	// IconProbed is true once the page itself has been asked for its declared icon, so an empty
	// FaviconURL means none is declared and not that nobody looked yet. A new load clears it.
	IconProbed bool
}

// DialogEvent is a JavaScript dialog a page opened. Type is alert, confirm, prompt or
// beforeunload.
type DialogEvent struct {
	Type    string
	Message string
	Default string
}

// hubHandler receives what the hub learns. Calls come from goroutines the hub owns and never
// hold a hub lock, so a handler may call back into the hub.
type hubHandler interface {
	// targetUpdated reports the new state of a claimed tab.
	targetUpdated(h *Hub, target string, s TargetState)
	// targetOpened reports a popup: a page opened by opener, already attached and claimed.
	targetOpened(h *Hub, target, opener string, s TargetState)
	// targetClosed reports that a claimed tab's page is gone.
	targetClosed(h *Hub, target string)
	// targetCrashed reports that a claimed tab's renderer died; reason is oom or process_exit.
	targetCrashed(h *Hub, target, reason string)
	dialogOpened(h *Hub, target string, d DialogEvent)
	dialogClosed(h *Hub, target string)
	// authRequired reports an HTTP authentication challenge; the request stays paused until
	// the hub is told how to answer it.
	authRequired(h *Hub, target string, a AuthEvent)
	// fileChooserOpened reports a page asking for files; no dialog is shown.
	fileChooserOpened(h *Hub, target string, f FileChooserEvent)
	// cursorChanged reports the CSS cursor under the pointer of a claimed tab.
	cursorChanged(h *Hub, target, cursor string)
	// hubClosed reports the DevTools connection ended without Close being called.
	hubClosed(h *Hub)
}

// AuthEvent is an HTTP authentication challenge. RequestID names the paused request.
type AuthEvent struct {
	RequestID string
	Origin    string
	Scheme    string
	Realm     string
	Proxy     bool
}

// FileChooserEvent is a page asking for files: the file input behind it, and whether it takes
// several.
type FileChooserEvent struct {
	Node     int64
	Multiple bool
}

type tabReady struct {
	done chan struct{}
	err  error
}

// hubTab is one page with its single kept session.
type hubTab struct {
	target    string
	sid       string
	opener    string
	done      chan struct{}
	refresh   chan struct{}
	mu        sync.Mutex
	state     TargetState
	claimed   bool
	viewport  Viewport
	cursor    string
	listeners map[int]func(method string, params json.RawMessage)
	// sessionListeners also hear the frames of the page that run in other processes, which
	// Chromium gives sessions of their own under the page's.
	sessionListeners map[int]func(sessionID, method string, params json.RawMessage)
}

// Hub is the one DevTools websocket of a running workspace. Every page gets exactly one
// flattened session, opened when the page appears and kept until it goes: Chromium turns a
// page's WebAuthn authenticator off when a second session on it detaches, so consumers
// register listeners and send through the hub instead of attaching.
type Hub struct {
	workspace    string
	c            *conn
	handler      hubHandler
	downloadsDir string
	ua           uaOverride
	closing      atomic.Bool
	nextListener atomic.Int64

	openMu    sync.Mutex
	mu        sync.Mutex
	tabs      map[string]*hubTab
	bySession map[string]*hubTab
	// children maps the session of a frame in another process to the page it belongs to.
	children  map[string]*hubTab
	ready     map[string]*tabReady
	unclaimed []string
	granted   map[string]string
	browserLs map[int]func(method string, params json.RawMessage)
}

type uaOverride struct {
	UserAgent         string         `json:"userAgent"`
	UserAgentMetadata map[string]any `json:"userAgentMetadata"`
}

// NewHub connects to the workspace Chromium at cdpURL, sends downloads to downloadsDir and
// attaches to every page, present and future.
func NewHub(ctx context.Context, workspace, cdpURL, downloadsDir string, handler hubHandler) (*Hub, error) {
	h := &Hub{workspace: workspace, handler: handler, downloadsDir: downloadsDir,
		tabs: map[string]*hubTab{}, bySession: map[string]*hubTab{}, children: map[string]*hubTab{}, ready: map[string]*tabReady{},
		granted: map[string]string{}, browserLs: map[int]func(string, json.RawMessage){}}
	c, err := dialCDP(cdpURL, h.onEvent)
	if err != nil {
		return nil, err
	}
	h.c = c
	if err := h.start(ctx); err != nil {
		_ = c.close()
		return nil, err
	}
	go func() {
		<-c.done
		h.mu.Lock()
		for _, t := range h.tabs {
			t.close()
		}
		h.mu.Unlock()
		if !h.closing.Load() {
			handler.hubClosed(h)
		}
	}()
	return h, nil
}

func (t *hubTab) close() {
	select {
	case <-t.done:
	default:
		close(t.done)
	}
}

func (h *Hub) start(ctx context.Context) error {
	var v struct {
		Product   string `json:"product"`
		UserAgent string `json:"userAgent"`
	}
	if err := h.browser(ctx, "Browser.getVersion", nil, &v); err != nil {
		return err
	}
	h.ua = userAgentFor(v.Product, v.UserAgent)
	if err := h.browser(ctx, "Browser.setDownloadBehavior", map[string]any{"behavior": "allowAndName", "downloadPath": h.downloadsDir, "eventsEnabled": true}, nil); err != nil {
		return err
	}
	if err := h.browser(ctx, "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true,
		"filter": []map[string]any{{"type": "page"}, {"exclude": true}}}, nil); err != nil {
		return err
	}
	if err := h.browser(ctx, "Target.setDiscoverTargets", map[string]any{"discover": true}, nil); err != nil {
		return err
	}
	var existing struct {
		TargetInfos []targetInfo `json:"targetInfos"`
	}
	if err := h.browser(ctx, "Target.getTargets", nil, &existing); err != nil {
		return err
	}
	for _, info := range existing.TargetInfos {
		if info.Type != "page" {
			continue
		}
		r := h.readyFor(info.TargetID)
		select {
		case <-r.done:
			if r.err != nil {
				return r.err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// userAgentFor is the user agent and client hints to present: the browser's own with the
// HeadlessChrome token replaced by Chrome.
func userAgentFor(product, ua string) uaOverride {
	full := "0.0.0.0"
	if i := strings.Index(product, "/"); i >= 0 {
		full = product[i+1:]
	}
	major := strings.SplitN(full, ".", 2)[0]
	platform, version, arch := "Linux", "", "x86"
	switch runtime.GOOS {
	case "darwin":
		platform, version = "macOS", "15.0.0"
	case "windows":
		platform, version = "Windows", "10.0.0"
	}
	if runtime.GOARCH == "arm64" {
		arch = "arm"
	}
	grease := map[string]string{"brand": "Not.A/Brand", "version": "99"}
	return uaOverride{
		UserAgent: strings.Replace(ua, "HeadlessChrome", "Chrome", 1),
		UserAgentMetadata: map[string]any{
			"brands":          []map[string]string{{"brand": "Chromium", "version": major}, grease},
			"fullVersionList": []map[string]string{{"brand": "Chromium", "version": full}, {"brand": "Not.A/Brand", "version": "99.0.0.0"}},
			"platform":        platform, "platformVersion": version, "architecture": arch, "bitness": "64",
			"model": "", "mobile": false,
		},
	}
}

func (h *Hub) browser(ctx context.Context, method string, params, out any) error {
	return h.c.send(ctx, "", method, params, out)
}

// Close ends the connection without reporting it as a loss.
func (h *Hub) Close() {
	h.closing.Store(true)
	_ = h.c.close()
}

// Quit asks Chromium to shut down, which writes cookies and other profile state to disk, waits
// for it to hang up, and then closes the connection. Nobody is told it was a loss.
func (h *Hub) Quit() {
	h.closing.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), quitWait)
	defer cancel()
	_ = h.browser(ctx, "Browser.close", nil, nil)
	select {
	case <-h.c.done:
	case <-ctx.Done():
	}
	_ = h.c.close()
}

// Workspace is the workspace this hub serves.
func (h *Hub) Workspace() string { return h.workspace }

// Call runs a protocol command in the kept session of a page.
func (h *Hub) Call(ctx context.Context, target, method string, params, out any) error {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return fmt.Errorf("target %s is not attached", target)
	}
	return h.c.send(ctx, t.sid, method, params, out)
}

// Listen registers fn for every protocol event of a page's session and returns its cancel. fn
// runs on the connection's read loop and must not wait for a command.
func (h *Hub) Listen(target string, fn func(method string, params json.RawMessage)) (cancel func(), err error) {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return nil, fmt.Errorf("target %s is not attached", target)
	}
	id := int(h.nextListener.Add(1))
	t.mu.Lock()
	if t.listeners == nil {
		t.listeners = map[int]func(string, json.RawMessage){}
	}
	t.listeners[id] = fn
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		delete(t.listeners, id)
		t.mu.Unlock()
	}, nil
}

// ListenSessions registers fn for every protocol event of a page's session and of the sessions
// Chromium opens under it for frames in other processes, with the session each came from. fn
// runs on the connection's read loop and must not wait for a command.
func (h *Hub) ListenSessions(target string, fn func(sessionID, method string, params json.RawMessage)) (cancel func(), err error) {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return nil, fmt.Errorf("target %s is not attached", target)
	}
	id := int(h.nextListener.Add(1))
	t.mu.Lock()
	if t.sessionListeners == nil {
		t.sessionListeners = map[int]func(string, string, json.RawMessage){}
	}
	t.sessionListeners[id] = fn
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		delete(t.sessionListeners, id)
		t.mu.Unlock()
	}, nil
}

// Session is the id of the kept session of a page, which commands sent with Send address.
func (h *Hub) Session(target string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.tabs[target]
	if t == nil {
		return "", false
	}
	return t.sid, true
}

// Send runs a protocol command in a session of a page: its kept session, or one Chromium opened
// under it for a frame in another process. The browser itself is not addressable here.
func (h *Hub) Send(ctx context.Context, sessionID, method string, params, out any) error {
	h.mu.Lock()
	known := h.bySession[sessionID] != nil || h.children[sessionID] != nil
	h.mu.Unlock()
	if !known {
		return fmt.Errorf("session %s is not attached", sessionID)
	}
	return h.c.send(ctx, sessionID, method, params, out)
}

// ListenBrowser registers fn for the browser-level events (downloads, target changes).
func (h *Hub) ListenBrowser(fn func(method string, params json.RawMessage)) (cancel func()) {
	id := int(h.nextListener.Add(1))
	h.mu.Lock()
	h.browserLs[id] = fn
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		delete(h.browserLs, id)
		h.mu.Unlock()
	}
}

// State returns the page state the hub holds for target.
func (h *Hub) State(target string) (TargetState, bool) {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return TargetState{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state, true
}

// Targets lists the pages that are attached and claimed.
func (h *Hub) Targets() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for id, t := range h.tabs {
		t.mu.Lock()
		if t.claimed {
			out = append(out, id)
		}
		t.mu.Unlock()
	}
	return out
}

func (h *Hub) readyFor(target string) *tabReady {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.ready[target]
	if r == nil {
		r = &tabReady{done: make(chan struct{})}
		h.ready[target] = r
	}
	return r
}

// OpenTab opens url in a page of its own window. Chromium holds the new page at start until
// it is set up, so the headless fixes are in force before its first request.
func (h *Hub) OpenTab(ctx context.Context, url string) (string, error) {
	h.openMu.Lock()
	defer h.openMu.Unlock()
	if url == "" {
		url = "about:blank"
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := h.browser(ctx, "Target.createTarget", map[string]any{"url": url, "newWindow": true}, &created); err != nil {
		return "", err
	}
	target := created.TargetID
	r := h.readyFor(target)
	select {
	case <-r.done:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if r.err != nil {
		return "", r.err
	}
	h.dropUnclaimed(target)
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return "", fmt.Errorf("page %s went away while opening", target)
	}
	t.mu.Lock()
	t.claimed = true
	t.mu.Unlock()
	h.requestRefresh(t)
	h.closeSpares(ctx)
	return target, nil
}

// closeSpares closes the pages Chromium opened on its own that no tab claimed, such as the blank
// or new-tab page it starts with. It runs after a tab of ours exists, so the browser is never
// left without a page.
func (h *Hub) closeSpares(ctx context.Context) {
	h.mu.Lock()
	spares := append([]string{}, h.unclaimed...)
	h.unclaimed = nil
	h.mu.Unlock()
	for _, id := range spares {
		if err := h.CloseTarget(ctx, id); err != nil {
			slog.Warn("close unused page failed", "code", CodeInternal, "workspace", h.workspace, "target", id, "err", err)
		}
	}
}

func (h *Hub) dropUnclaimed(target string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, id := range h.unclaimed {
		if id == target {
			h.unclaimed = append(h.unclaimed[:i], h.unclaimed[i+1:]...)
			return
		}
	}
}

// ClosePage asks the page to close the way a user does: beforeunload runs, and a page that
// objects raises a dialog and stays open.
func (h *Hub) ClosePage(ctx context.Context, target string) error {
	return h.Call(ctx, target, "Page.close", nil, nil)
}

// CloseTarget closes the page at once without running beforeunload.
func (h *Hub) CloseTarget(ctx context.Context, target string) error {
	return h.browser(ctx, "Target.closeTarget", map[string]any{"targetId": target}, nil)
}

// SetViewport resizes a page's emulated viewport. The size is recorded before it is sent so that
// a document committing meanwhile reapplies this size and not the previous one.
func (h *Hub) SetViewport(ctx context.Context, target string, vp Viewport) error {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return fmt.Errorf("target %s is not attached", target)
	}
	t.mu.Lock()
	previous := t.viewport
	t.viewport = vp
	t.mu.Unlock()
	if err := h.Call(ctx, target, "Emulation.setDeviceMetricsOverride", metrics(vp), nil); err != nil {
		t.mu.Lock()
		if t.viewport == vp {
			t.viewport = previous
		}
		t.mu.Unlock()
		return err
	}
	return nil
}

// CallBatch runs commands in a page's kept session back to back, in order, and waits for all
// the answers.
func (h *Hub) CallBatch(ctx context.Context, target string, calls []Command) error {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return fmt.Errorf("target %s is not attached", target)
	}
	return h.c.sendBatch(ctx, t.sid, calls)
}

// Viewport is the size a page is emulated at.
func (h *Hub) Viewport(target string) (Viewport, bool) {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return Viewport{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.viewport, true
}

// Cursor is the CSS cursor the page last reported under the pointer, auto until it reports one.
func (h *Hub) Cursor(target string) string {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return "auto"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cursor == "" {
		return "auto"
	}
	return t.cursor
}

// holdViewport puts a page back to the emulated size it was given when something resized it. A new
// window is sized to the browser's default a moment after its page opens, which undid a size set
// by a viewer that arrived just after the tab was opened or woken and left the page at 1920x1080,
// drawn squashed into the modal. At most five corrections in a row, so a page that fights the
// override cannot start a loop.
func (h *Hub) holdViewport(t *hubTab) {
	for range 5 {
		t.mu.Lock()
		vp := t.viewport
		t.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		var lm struct {
			Visual struct {
				ClientWidth  float64 `json:"clientWidth"`
				ClientHeight float64 `json:"clientHeight"`
			} `json:"cssVisualViewport"`
		}
		err := h.c.send(ctx, t.sid, "Page.getLayoutMetrics", nil, &lm)
		if err == nil && (math.Abs(lm.Visual.ClientWidth-float64(vp.Width)) > 1 || math.Abs(lm.Visual.ClientHeight-float64(vp.Height)) > 1) {
			err = h.c.send(ctx, t.sid, "Emulation.setDeviceMetricsOverride", metrics(vp), nil)
			cancel()
			if err != nil {
				slog.Warn("hold web viewport failed", "code", CodeInternal, "workspace", h.workspace, "target", t.target, "err", err)
				return
			}
			continue
		}
		cancel()
		return
	}
}

func metrics(vp Viewport) map[string]any {
	return map[string]any{"width": vp.Width, "height": vp.Height, "deviceScaleFactor": vp.DPR, "mobile": false}
}

// SetPermissions makes policy the permissions of every page in the workspace: the listed names
// are granted or denied, and a name dropped since the last call is denied again. It applies to
// the profile's one browser context, so every present and future tab is covered.
func (h *Hub) SetPermissions(ctx context.Context, policy map[string]string) error {
	h.mu.Lock()
	old := h.granted
	h.mu.Unlock()
	next := map[string]string{}
	for name := range old {
		next[name] = PermissionDenied
	}
	for name, setting := range policy {
		next[name] = setting
	}
	for name, setting := range next {
		if err := h.browser(ctx, "Browser.setPermission", map[string]any{"permission": map[string]any{"name": name}, "setting": setting}, nil); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.granted = map[string]string{}
	for name, setting := range policy {
		h.granted[name] = setting
	}
	h.mu.Unlock()
	return nil
}

func (h *Hub) onEvent(sid, method string, raw json.RawMessage) {
	if sid == "" {
		h.onBrowserEvent(method, raw)
		return
	}
	h.mu.Lock()
	t, own := h.bySession[sid], true
	if t == nil {
		t, own = h.children[sid], false
	}
	if t != nil {
		h.trackChildren(t, method, raw)
	}
	h.mu.Unlock()
	if t == nil {
		return
	}
	t.mu.Lock()
	var ls []func(string, json.RawMessage)
	if own {
		ls = make([]func(string, json.RawMessage), 0, len(t.listeners))
		for _, fn := range t.listeners {
			ls = append(ls, fn)
		}
	}
	sls := make([]func(string, string, json.RawMessage), 0, len(t.sessionListeners))
	for _, fn := range t.sessionListeners {
		sls = append(sls, fn)
	}
	t.mu.Unlock()
	for _, fn := range ls {
		fn(method, raw)
	}
	for _, fn := range sls {
		fn(sid, method, raw)
	}
	if own {
		h.onPageEvent(t, method, raw)
	}
}

// trackChildren follows the sessions Chromium opens under a page's for frames in other
// processes, so their events and commands reach the page's consumers. The caller holds h.mu.
func (h *Hub) trackChildren(t *hubTab, method string, raw json.RawMessage) {
	switch method {
	case "Target.attachedToTarget":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(raw, &p) == nil && p.SessionID != "" {
			h.children[p.SessionID] = t
		}
	case "Target.detachedFromTarget":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(raw, &p) == nil {
			delete(h.children, p.SessionID)
		}
	}
}

type targetInfo struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	URL      string `json:"url"`
	Title    string `json:"title"`
	OpenerID string `json:"openerId"`
}

func (h *Hub) onBrowserEvent(method string, raw json.RawMessage) {
	h.mu.Lock()
	ls := make([]func(string, json.RawMessage), 0, len(h.browserLs))
	for _, fn := range h.browserLs {
		ls = append(ls, fn)
	}
	h.mu.Unlock()
	for _, fn := range ls {
		fn(method, raw)
	}
	switch method {
	case "Target.attachedToTarget":
		var p struct {
			SessionID  string     `json:"sessionId"`
			TargetInfo targetInfo `json:"targetInfo"`
		}
		if json.Unmarshal(raw, &p) == nil && p.TargetInfo.Type == "page" {
			go h.initTab(h.register(p.SessionID, p.TargetInfo), p.TargetInfo)
		}
	case "Target.targetInfoChanged":
		var p struct {
			TargetInfo targetInfo `json:"targetInfo"`
		}
		if json.Unmarshal(raw, &p) == nil {
			h.mu.Lock()
			t := h.tabs[p.TargetInfo.TargetID]
			h.mu.Unlock()
			if t != nil {
				h.update(t, func(s *TargetState) { s.URL, s.Title = p.TargetInfo.URL, p.TargetInfo.Title })
			}
		}
	case "Target.targetDestroyed":
		var p struct {
			TargetID string `json:"targetId"`
		}
		if json.Unmarshal(raw, &p) == nil {
			go h.gone(p.TargetID)
		}
	case "Target.targetCrashed":
		var p struct {
			TargetID string `json:"targetId"`
			Status   string `json:"status"`
		}
		if json.Unmarshal(raw, &p) == nil {
			go h.crashed(p.TargetID, p.Status)
		}
	}
}

func (h *Hub) onPageEvent(t *hubTab, method string, raw json.RawMessage) {
	switch method {
	case "Page.frameStartedLoading", "Page.frameStoppedLoading":
		var p struct {
			FrameID string `json:"frameId"`
		}
		if json.Unmarshal(raw, &p) == nil && p.FrameID == t.target {
			loading := method == "Page.frameStartedLoading"
			h.update(t, func(s *TargetState) {
				s.Loading = loading
				if loading {
					s.IconProbed = false
				}
			})
			if !loading {
				h.requestRefresh(t)
			}
		}
	case "Page.frameNavigated", "Page.navigatedWithinDocument":
		h.requestRefresh(t)
	case "Page.frameResized":
		go h.holdViewport(t)
	case "Page.javascriptDialogOpening":
		var p struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Default string `json:"defaultPrompt"`
		}
		if json.Unmarshal(raw, &p) == nil && h.isClaimed(t) {
			go h.handler.dialogOpened(h, t.target, DialogEvent{Type: p.Type, Message: p.Message, Default: p.Default})
		}
	case "Page.javascriptDialogClosed":
		if h.isClaimed(t) {
			go h.handler.dialogClosed(h, t.target)
		}
	case "Fetch.requestPaused":
		var p struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(raw, &p) == nil {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
				defer cancel()
				if err := h.c.send(ctx, t.sid, "Fetch.continueRequest", map[string]any{"requestId": p.RequestID}, nil); err != nil {
					slog.Warn("continue paused request failed", "code", CodeInternal, "workspace", h.workspace, "target", t.target, "err", err)
				}
			}()
		}
	case "Fetch.authRequired":
		var p struct {
			RequestID     string `json:"requestId"`
			AuthChallenge struct {
				Source string `json:"source"`
				Origin string `json:"origin"`
				Scheme string `json:"scheme"`
				Realm  string `json:"realm"`
			} `json:"authChallenge"`
		}
		if json.Unmarshal(raw, &p) == nil && h.isClaimed(t) {
			c := p.AuthChallenge
			go h.handler.authRequired(h, t.target, AuthEvent{RequestID: p.RequestID, Origin: c.Origin, Scheme: c.Scheme, Realm: c.Realm, Proxy: c.Source == "Proxy"})
		}
	case "Page.fileChooserOpened":
		var p struct {
			Mode          string `json:"mode"`
			BackendNodeID int64  `json:"backendNodeId"`
		}
		if json.Unmarshal(raw, &p) == nil && h.isClaimed(t) {
			go h.handler.fileChooserOpened(h, t.target, FileChooserEvent{Node: p.BackendNodeID, Multiple: p.Mode == "selectMultiple"})
		}
	case "Runtime.bindingCalled":
		var p struct {
			Name    string `json:"name"`
			Payload string `json:"payload"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Name == metaBinding {
			if p.Payload == "title:" {
				h.requestRefresh(t)
				return
			}
			t.mu.Lock()
			changed := t.cursor != p.Payload
			t.cursor = p.Payload
			t.mu.Unlock()
			if changed && h.isClaimed(t) {
				go h.handler.cursorChanged(h, t.target, p.Payload)
			}
		}
	}
}

func (h *Hub) isClaimed(t *hubTab) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.claimed
}

// update applies fn to the page state and tells the handler when it changed.
func (h *Hub) update(t *hubTab, fn func(*TargetState)) {
	t.mu.Lock()
	before := t.state
	fn(&t.state)
	after, claimed := t.state, t.claimed
	t.mu.Unlock()
	if claimed && after != before {
		h.handler.targetUpdated(h, t.target, after)
	}
}

func (h *Hub) requestRefresh(t *hubTab) {
	select {
	case t.refresh <- struct{}{}:
	default:
	}
}

// register records a page and its session at once, so no event for it is missed while it is
// set up.
func (h *Hub) register(sid string, info targetInfo) *hubTab {
	t := &hubTab{target: info.TargetID, sid: sid, opener: info.OpenerID, done: make(chan struct{}),
		refresh: make(chan struct{}, 1), viewport: DefaultViewport,
		state: TargetState{URL: info.URL, Title: info.Title}}
	h.mu.Lock()
	h.tabs[t.target] = t
	h.bySession[sid] = t
	h.mu.Unlock()
	return t
}

// initTab sets a page up inside its session while Chromium holds it at start, then lets it run.
func (h *Hub) initTab(t *hubTab, info targetInfo) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	err := h.setupPage(ctx, t)
	r := h.readyFor(t.target)
	if err != nil {
		slog.Error("web tab setup failed", "code", CodeInternal, "workspace", h.workspace, "target", t.target, "err", err)
		h.forget(t)
		r.err = fmt.Errorf("set up page %s: %w", t.target, err)
		close(r.done)
		return
	}
	go h.refreshLoop(t)
	h.mu.Lock()
	opener := h.tabs[info.OpenerID]
	if opener == nil || info.OpenerID == "" {
		h.unclaimed = append(h.unclaimed, t.target)
	}
	h.mu.Unlock()
	close(r.done)
	if opener != nil && info.OpenerID != "" {
		t.mu.Lock()
		t.claimed = true
		s := t.state
		t.mu.Unlock()
		h.handler.targetOpened(h, t.target, info.OpenerID, s)
		h.requestRefresh(t)
	}
}

// setupPage sets a page up and lets it run, as one batch ending in the resume. A page opened by
// another page (a popup) is held by Chromium until it is resumed and answers no command before
// that, so commands waited for one at a time would never be answered; sent together they are
// handled in order as soon as the page is let go, and a page opened by Nas is set up before its
// first request all the same.
func (h *Hub) setupPage(ctx context.Context, t *hubTab) error {
	calls := []Command{
		{"Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}},
		{"Emulation.setUserAgentOverride", h.ua},
		{"Emulation.setDeviceMetricsOverride", metrics(t.viewport)},
		{"Page.enable", nil},
		{"Network.enable", nil},
		{"Page.setInterceptFileChooserDialog", map[string]any{"enabled": true}},
		{"Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": cursorScript, "worldName": metaWorld}},
		{"Runtime.addBinding", map[string]any{"name": metaBinding, "executionContextName": metaWorld}},
		{"Fetch.enable", map[string]any{"handleAuthRequests": true, "patterns": []map[string]any{authPattern}}},
		{"Runtime.runIfWaitingForDebugger", nil},
	}
	return h.c.sendBatch(ctx, t.sid, calls)
}

// ReportCursor turns on the page's cursor reports for as long as the page lives. Chromium
// delivers the isolated world's binding calls only to a session that has the Runtime domain
// enabled, and only from worlds created after that, so this enables it and runs the script in a
// fresh world of the current document; later documents get the script as they are created. The
// Runtime domain is left on: it is a signal pages can detect, so it is enabled for tabs someone
// watches and for no others.
func (h *Hub) ReportCursor(ctx context.Context, target string) error {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil {
		return fmt.Errorf("target %s is not attached", target)
	}
	if err := h.c.send(ctx, t.sid, "Runtime.enable", nil, nil); err != nil {
		return err
	}
	var world struct {
		ExecutionContextID int `json:"executionContextId"`
	}
	if err := h.c.send(ctx, t.sid, "Page.createIsolatedWorld", map[string]any{"frameId": t.target, "worldName": metaWorld}, &world); err != nil {
		return err
	}
	return h.c.send(ctx, t.sid, "Runtime.evaluate", map[string]any{"contextId": world.ExecutionContextID, "expression": cursorScript}, nil)
}

func (h *Hub) forget(t *hubTab) {
	h.mu.Lock()
	delete(h.tabs, t.target)
	delete(h.bySession, t.sid)
	for sid, owner := range h.children {
		if owner == t {
			delete(h.children, sid)
		}
	}
	h.mu.Unlock()
	t.close()
}

func (h *Hub) gone(target string) {
	h.mu.Lock()
	t := h.tabs[target]
	delete(h.ready, target)
	h.mu.Unlock()
	if t == nil {
		return
	}
	claimed := h.isClaimed(t)
	h.forget(t)
	h.dropUnclaimed(target)
	if claimed {
		h.handler.targetClosed(h, target)
	}
}

func (h *Hub) crashed(target, status string) {
	h.mu.Lock()
	t := h.tabs[target]
	h.mu.Unlock()
	if t == nil || !h.isClaimed(t) {
		return
	}
	reason := "process_exit"
	if strings.Contains(strings.ToLower(status), "oom") {
		reason = "oom"
	}
	h.handler.targetCrashed(h, target, reason)
}

// refreshLoop reads what only a command can tell, the history position and the favicon, each
// time the page reports a navigation. Requests arriving while it works collapse into one.
func (h *Hub) refreshLoop(t *hubTab) {
	for {
		select {
		case <-t.done:
			return
		case <-t.refresh:
		}
		ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		var hist struct {
			CurrentIndex int `json:"currentIndex"`
			Entries      []struct {
				URL string `json:"url"`
			} `json:"entries"`
		}
		histErr := h.c.send(ctx, t.sid, "Page.getNavigationHistory", nil, &hist)
		var eval struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		iconErr := h.c.send(ctx, t.sid, "Runtime.evaluate", map[string]any{"expression": pageScript, "returnByValue": true}, &eval)
		var page struct {
			URL   string `json:"url"`
			Title string `json:"title"`
			Icon  string `json:"icon"`
		}
		if iconErr == nil {
			iconErr = json.Unmarshal([]byte(eval.Result.Value), &page)
		}
		cancel()
		if errors.Is(histErr, context.DeadlineExceeded) || errors.Is(iconErr, context.DeadlineExceeded) {
			continue
		}
		h.update(t, func(s *TargetState) {
			if histErr == nil {
				s.CanBack, s.CanForward = hist.CurrentIndex > 0, hist.CurrentIndex < len(hist.Entries)-1
			}
			if iconErr == nil {
				s.URL, s.Title, s.FaviconURL, s.IconProbed = page.URL, page.Title, page.Icon, true
			}
		})
	}
}

// pageScript reads what the page itself knows: its address, title and declared icon.
const pageScript = `(()=>{const l=document.querySelector('link[rel~="icon"],link[rel="shortcut icon"]');return JSON.stringify({url:location.href,title:document.title,icon:l&&l.href?l.href:""})})()`
