package web

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type orderProfiles struct {
	Profiles
	order *orderLog
}

func (o orderProfiles) Remove(id string) error {
	o.order.add("remove " + id)
	return o.Profiles.Remove(id)
}

type mgr struct {
	*Manager
	store *Store
	procs *fakeProcesses
	sink  *recordingSink
	order *orderLog
	mem   *fakeMemory
	dir   string
	clock *fakeClock
}

func newMgr(t *testing.T) *mgr {
	t.Helper()
	dir := t.TempDir()
	order := &orderLog{}
	clock := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	sink := &recordingSink{}
	store, err := Open(Options{Dir: dir, Profiles: orderProfiles{NewDirProfiles(filepath.Join(dir, "profiles")), order}, Sink: sink,
		Now: clock.now, TabStateInterval: time.Millisecond, FlushDelay: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	procs := newFakeProcesses(t, order)
	mem := &fakeMemory{procs: procs, limit: 64 << 30}
	m, err := NewManager(ManagerConfig{Store: store, Processes: procs, Memory: mem, Sink: sink,
		DownloadsDir: filepath.Join(dir, "Downloads"), SnapshotDir: filepath.Join(dir, "snapshots"), FaviconDir: filepath.Join(dir, "favicons"), Now: clock.now,
		ResolveFile: func(p string) (string, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	m.iconResolve = func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("93.184.216.34")}, nil }
	m.iconBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() {
		m.Shutdown(context.Background())
		procs.killAll()
		_ = store.Close()
	})
	return &mgr{Manager: m, store: store, procs: procs, sink: sink, order: order, mem: mem, dir: dir, clock: clock}
}

func eventually(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (g *mgr) workspace(t *testing.T, name string) Workspace {
	t.Helper()
	c, err := g.CreateWorkspace(context.Background(), WorkspaceCreate{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return c.Workspace
}

func (g *mgr) tab(t *testing.T, ws, url string) Tab {
	t.Helper()
	tab, err := g.CreateTab(context.Background(), ws, TabCreate{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

func (g *mgr) get(t *testing.T, id string) TabDetail {
	t.Helper()
	d, err := g.Tab(id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (g *mgr) chromium(ws string) *fakeChromium { return g.procs.chromium(ws) }

func TestCreateTabStartsWorkspaceAndSetsThePageUp(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "Math")
	if len(g.procs.Running()) != 0 {
		t.Fatal("a workspace without tabs runs no Chromium")
	}
	tab := g.tab(t, ws.ID, "https://school.example/")
	if tab.State != TabLive {
		t.Fatalf("state %s", tab.State)
	}
	f := g.chromium(ws.ID)
	eventually(t, "tab url", func() bool { return g.get(t, tab.ID).URL == "https://school.example/" })
	if f.pages() != 1 {
		t.Fatalf("the blank page Chromium starts with must be closed once our tab exists, got %d pages", f.pages())
	}
	sess := f.targetBySession("SESSION2")
	if sess == nil {
		t.Fatal("no session")
	}
	var order []string
	for _, c := range f.allCalls() {
		if c.Session == "SESSION2" {
			order = append(order, c.Method)
		}
	}
	want := []string{"Emulation.setFocusEmulationEnabled", "Emulation.setUserAgentOverride", "Emulation.setDeviceMetricsOverride",
		"Page.enable", "Network.enable", "Page.setInterceptFileChooserDialog", "Page.addScriptToEvaluateOnNewDocument", "Runtime.addBinding", "Fetch.enable",
		"Runtime.runIfWaitingForDebugger"}
	if len(order) < len(want) || strings.Join(order[:len(want)], ",") != strings.Join(want, ",") {
		t.Fatalf("page setup order %v, want prefix %v", order, want)
	}
	var ua struct {
		UserAgent         string         `json:"userAgent"`
		UserAgentMetadata map[string]any `json:"userAgentMetadata"`
	}
	if err := json.Unmarshal(f.called("Emulation.setUserAgentOverride")[0].Params, &ua); err != nil || strings.Contains(ua.UserAgent, "Headless") || ua.UserAgentMetadata["brands"] == nil {
		t.Fatalf("user agent override %+v %v", ua, err)
	}
	var dm map[string]any
	_ = json.Unmarshal(f.called("Emulation.setDeviceMetricsOverride")[0].Params, &dm)
	if dm["width"] != float64(1920) || dm["height"] != float64(1080) {
		t.Fatalf("metrics %v", dm)
	}
	if len(f.called("Browser.setDownloadBehavior")) != 1 {
		t.Fatal("downloads behaviour not set")
	}
	attaches := 0
	for _, c := range f.allCalls() {
		if c.Method == "Target.attachToTarget" {
			attaches++
		}
	}
	if attaches != 0 {
		t.Fatal("tabs get their one session from auto-attach, never a second attach")
	}
}

func TestFreezeKeepsInnerScrollContainersAndWakeRestoresThem(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	f := g.chromium(ws.ID)
	f.mu.Lock()
	f.innerScrolls = []map[string]any{{"p": []int{1, 0}, "x": 0, "y": 120}}
	f.mu.Unlock()
	if _, err := g.Freeze(context.Background(), tab.ID); err != nil {
		t.Fatal(err)
	}
	page := g.snaps.page(tab.ID)
	if len(page.Inner) != 1 || page.Inner[0].Y != 120 || len(page.Inner[0].Path) != 2 || page.ScrollY != 200 {
		t.Fatalf("stored page %+v", page)
	}
	if _, err := g.Wake(context.Background(), tab.ID); err != nil {
		t.Fatal(err)
	}
	f = g.chromium(ws.ID)
	eventually(t, "inner scroll restored", func() bool {
		for _, c := range f.called("Runtime.evaluate") {
			if strings.Contains(string(c.Params), `\"p\":[1,0]`) && strings.Contains(string(c.Params), "scrollTop") {
				return true
			}
		}
		return false
	})
}

func TestTabStateFollowsThePage(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	if err := g.Navigate(context.Background(), tab.ID, TabNavigate{URL: "https://b.example/"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "navigated state", func() bool {
		d := g.get(t, tab.ID)
		return d.URL == "https://b.example/" && !d.Loading && d.CanBack && !d.CanForward && d.FaviconURL != "" && d.Title != ""
	})
	if err := g.Navigate(context.Background(), tab.ID, TabNavigate{Action: NavBack}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "back", func() bool { d := g.get(t, tab.ID); return d.URL == "https://a.example/" && d.CanForward })
	if err := g.Navigate(context.Background(), tab.ID, TabNavigate{Action: NavBack}); err == nil {
		t.Fatal("back from the first page must fail")
	}
	for _, bad := range []TabNavigate{{}, {URL: "https://x.example", Action: NavReload}, {Action: "sideways"}, {URL: "javascript:1"}} {
		if err := g.Navigate(context.Background(), tab.ID, bad); err == nil {
			t.Fatalf("%+v must be rejected", bad)
		}
	}
	for _, act := range []string{NavReload, NavStop, NavForward} {
		if err := g.Navigate(context.Background(), tab.ID, TabNavigate{Action: act}); err != nil {
			t.Fatalf("%s: %v", act, err)
		}
	}
	if len(g.sink.tabStates()) == 0 {
		t.Fatal("no tab_state events")
	}
}

func TestPopupBecomesTabAfterItsOpener(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	first := g.tab(t, ws.ID, "https://a.example/")
	second := g.tab(t, ws.ID, "https://b.example/")
	f := g.chromium(ws.ID)
	f.openPopup("TARGET2", "https://popup.example/")
	eventually(t, "popup tab", func() bool { return len(g.store.Tree().Tabs) == 3 })
	tabs := g.store.Tree().Tabs
	if tabs[0].ID != first.ID || tabs[1].OpenedBy != first.ID || tabs[2].ID != second.ID {
		t.Fatalf("popup must sit right after its opener: %+v", tabs)
	}
	if tabs[1].State != TabLive || tabs[1].CreatedBy != "user" {
		t.Fatalf("popup %+v", tabs[1])
	}
}

func TestCloseRunsBeforeUnloadAndAnswerCloses(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	other := g.tab(t, ws.ID, "https://b.example/")
	f := g.chromium(ws.ID)
	f.beforeUnload["TARGET2"] = true
	closed, err := g.Close(context.Background(), tab.ID)
	if err != nil || closed {
		t.Fatalf("close with beforeunload: closed=%v err=%v", closed, err)
	}
	d := g.get(t, tab.ID)
	if len(d.Prompts) != 1 || d.Prompts[0].Kind != PromptBeforeUnload {
		t.Fatalf("prompts %+v", d.Prompts)
	}
	if len(f.called("Target.closeTarget")) != 1 {
		t.Fatal("close must go through Page.close, not closeTarget (the one call closed the unused start page)")
	}
	pid := d.Prompts[0].ID
	if err := g.AnswerPrompt(context.Background(), tab.ID, pid, PromptAnswer{Accept: true}); err != nil {
		t.Fatal(err)
	}
	var e Error
	if err := g.AnswerPrompt(context.Background(), tab.ID, pid, PromptAnswer{Accept: true}); !errors.As(err, &e) || (e.Code != CodePromptClosed && e.Code != CodeNotFound) {
		t.Fatalf("second answer: %v", err)
	}
	eventually(t, "tab removed", func() bool { _, err := g.Tab(tab.ID); return err != nil })
	if g.get(t, other.ID).State != TabLive {
		t.Fatal("the other tab stays live")
	}
	if closed, err := g.Close(context.Background(), other.ID); err != nil || !closed {
		t.Fatalf("plain close: %v %v", closed, err)
	}
	eventually(t, "idle workspace stopped", func() bool { return len(g.procs.Running()) == 0 })
}

func TestDialogPromptAnswers(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	f := g.chromium(ws.ID)
	f.raiseDialog(f.targetBySession("SESSION2"), "prompt", "name?")
	eventually(t, "prompt", func() bool { return len(g.get(t, tab.ID).Prompts) == 1 })
	p := g.get(t, tab.ID).Prompts[0]
	var payload DialogPayload
	if err := json.Unmarshal(p.Payload, &payload); err != nil || p.Kind != PromptDialog || payload.Type != "prompt" || payload.Default != "dflt" {
		t.Fatalf("prompt %+v %+v", p, payload)
	}
	if err := g.AnswerPrompt(context.Background(), tab.ID, p.ID, PromptAnswer{Accept: true, Text: "Ada"}); err != nil {
		t.Fatal(err)
	}
	var params map[string]any
	_ = json.Unmarshal(f.called("Page.handleJavaScriptDialog")[0].Params, &params)
	if params["promptText"] != "Ada" || params["accept"] != true {
		t.Fatalf("handleJavaScriptDialog %v", params)
	}
	if len(g.get(t, tab.ID).Prompts) != 0 {
		t.Fatal("answered prompt must be gone")
	}
}

func TestPageClosedDialogIsReportedClosedByPage(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	f := g.chromium(ws.ID)
	tg := f.targetBySession("SESSION2")
	f.raiseDialog(tg, "alert", "hi")
	eventually(t, "prompt", func() bool { return len(g.get(t, tab.ID).Prompts) == 1 })
	f.event(tg.sid, "Page.javascriptDialogClosed", map[string]any{"result": false})
	eventually(t, "prompt gone", func() bool { return len(g.get(t, tab.ID).Prompts) == 0 })
	g.sink.mu.Lock()
	defer g.sink.mu.Unlock()
	var by string
	for _, e := range g.sink.events {
		if ev, ok := e.(TabPromptClosedEvent); ok {
			by = ev.By
		}
	}
	if by != ClosedByPage {
		t.Fatalf("closed by %q", by)
	}
}

func TestFreezeStoresSnapshotAndWakeRestoresTheTab(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/page")
	eventually(t, "loaded", func() bool { return g.get(t, tab.ID).Title != "" })
	frozen, err := g.Freeze(context.Background(), tab.ID)
	if err != nil || frozen.State != TabFrozen || frozen.SnapshotVersion != 1 || frozen.URL != "https://a.example/page" {
		t.Fatalf("freeze: %+v %v", frozen, err)
	}
	img, version, err := g.Snapshot(tab.ID)
	if err != nil || string(img) != "jpeg:https://a.example/page" || version != 1 {
		t.Fatalf("snapshot %q %d %v", img, version, err)
	}
	if page := g.snaps.page(tab.ID); page.ScrollX != 10 || page.ScrollY != 200 {
		t.Fatalf("scroll %+v", page)
	}
	eventually(t, "process stops with the last live tab", func() bool { return len(g.procs.Running()) == 0 })
	if _, err := g.Freeze(context.Background(), tab.ID); err != nil {
		t.Fatalf("freezing a frozen tab: %v", err)
	}
	if err := g.Navigate(context.Background(), tab.ID, TabNavigate{URL: "https://b.example"}); err == nil {
		t.Fatal("navigating a frozen tab must fail")
	} else {
		var e Error
		if !errors.As(err, &e) || e.Code != CodeFrozen {
			t.Fatalf("want frozen, got %v", err)
		}
	}
	woken, err := g.Wake(context.Background(), tab.ID)
	if err != nil || woken.State != TabLive || g.procs.started[ws.ID] != 2 {
		t.Fatalf("wake: %+v %v starts=%d", woken, err, g.procs.started[ws.ID])
	}
	f := g.chromium(ws.ID)
	eventually(t, "scroll restored", func() bool {
		for _, c := range f.called("Runtime.evaluate") {
			if strings.Contains(string(c.Params), "scrollTo(10,200)") {
				return true
			}
		}
		return false
	})
	var opened []string
	for _, c := range f.called("Target.createTarget") {
		opened = append(opened, string(c.Params))
	}
	if len(opened) != 1 || !strings.Contains(opened[0], "https://a.example/page") {
		t.Fatalf("wake must open the last URL: %v", opened)
	}
}

func TestFreezeWithOtherLiveTabKeepsTheProcess(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	a := g.tab(t, ws.ID, "https://a.example/")
	g.tab(t, ws.ID, "https://b.example/")
	if _, err := g.Freeze(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	if len(g.procs.Running()) != 1 {
		t.Fatal("the workspace still has a live tab, so its Chromium keeps running")
	}
	g.sink.mu.Lock()
	defer g.sink.mu.Unlock()
}

func TestBrowserDeathFreezesLiveTabsAsCrashedAndWakeRestarts(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	a := g.tab(t, ws.ID, "https://a.example/")
	b := g.tab(t, ws.ID, "https://b.example/")
	g.chromium(ws.ID).kill()
	eventually(t, "crashed", func() bool {
		return g.get(t, a.ID).State == TabCrashed && g.get(t, b.ID).State == TabCrashed
	})
	if d := g.get(t, a.ID); d.CrashReason != "process_exit" || d.Loading {
		t.Fatalf("crash %+v", d)
	}
	eventually(t, "process cleaned up", func() bool { return len(g.procs.Running()) == 0 })
	woken, err := g.Wake(context.Background(), a.ID)
	if err != nil || woken.State != TabLive || woken.CrashReason != "" {
		t.Fatalf("wake after crash: %+v %v", woken, err)
	}
}

func TestRendererCrashMarksTheTabCrashed(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	a := g.tab(t, ws.ID, "https://a.example/")
	g.tab(t, ws.ID, "https://b.example/")
	g.chromium(ws.ID).event("", "Target.targetCrashed", map[string]any{"targetId": "TARGET2", "status": "oom"})
	eventually(t, "crashed", func() bool { return g.get(t, a.ID).State == TabCrashed })
	if d := g.get(t, a.ID); d.CrashReason != "oom" {
		t.Fatalf("reason %q", d.CrashReason)
	}
}

func TestForcedCloseDeletesTheTabAndItsPage(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	a := g.tab(t, ws.ID, "https://a.example/")
	b := g.tab(t, ws.ID, "https://b.example/")
	if err := g.ForceClose(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	f := g.chromium(ws.ID)
	if len(f.called("Target.closeTarget")) != 2 || len(f.called("Page.close")) != 0 {
		t.Fatal("forced close uses Target.closeTarget")
	}
	if _, err := g.Tab(a.ID); err == nil {
		t.Fatal("record must be gone")
	}
	if g.get(t, b.ID).State != TabLive {
		t.Fatal("other tab must stay live")
	}
}

func TestHungForcedCloseFreezesOthersAndRestartsTheProfile(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	a := g.tab(t, ws.ID, "https://a.example/")
	b := g.tab(t, ws.ID, "https://b.example/")
	g.chromium(ws.ID).hangClose = true
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	if err := g.ForceClose(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < forcedCloseMax-time.Second {
		t.Fatal("a hung close must be given its time")
	}
	if g.get(t, b.ID).State != TabFrozen || len(g.procs.Running()) != 0 {
		t.Fatalf("other tab must be frozen and the process stopped: %+v running=%v", g.get(t, b.ID).State, g.procs.Running())
	}
}

func TestSweepClosesPagesOfExpiredUnpinnedTabsOnly(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	a := g.tab(t, ws.ID, "https://a.example/")
	pinned, err := g.CreateTab(context.Background(), ws.ID, TabCreate{URL: "https://p.example/", Pinned: true})
	if err != nil {
		t.Fatal(err)
	}
	g.clock.advance(TabLifetime + time.Hour)
	if err := g.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Tab(a.ID); err == nil {
		t.Fatal("unpinned tab must expire")
	}
	if g.get(t, pinned.ID).State != TabLive || g.chromium(ws.ID) == nil {
		t.Fatal("a pinned tab and its page stay")
	}
	g.clock.advance(1000 * TabLifetime)
	if err := g.Sweep(context.Background()); err != nil || g.get(t, pinned.ID).State != TabLive {
		t.Fatalf("a pinned tab never expires: %v", err)
	}
	if _, ok := g.store.Workspace(ws.ID); !ok {
		t.Fatal("a workspace is never removed by expiry")
	}
}

func TestFailedStartRemovesTheTabAndReportsProfileUnavailable(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	g.procs.failure = profileUnavailable("chromium said no")
	_, err := g.CreateTab(context.Background(), ws.ID, TabCreate{URL: "https://a.example/"})
	var e Error
	if !errors.As(err, &e) || e.Code != CodeProfileUnavailable || e.Status != 502 {
		t.Fatalf("got %v", err)
	}
	if len(g.store.Tree().Tabs) != 0 {
		t.Fatal("the tab that could not open must not remain")
	}
	if _, err := g.CreateWorkspace(context.Background(), WorkspaceCreate{Name: "X", URL: "https://a.example/"}); err == nil {
		t.Fatal("workspace creation with an unopenable first tab must fail")
	}
	if len(g.store.Tree().Workspaces) != 1 {
		t.Fatal("the workspace that failed to open its tab must be removed")
	}
}

func TestPermissionPolicyAppliedAtStartAndOnChange(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	if _, err := g.UpdateWorkspace(context.Background(), ws.ID, WorkspacePatch{Permissions: &map[string]string{"geolocation": "granted", "notifications": "denied"}}); err != nil {
		t.Fatal(err)
	}
	g.tab(t, ws.ID, "https://a.example/")
	f := g.chromium(ws.ID)
	settings := func() map[string]string {
		out := map[string]string{}
		for _, c := range f.called("Browser.setPermission") {
			var p struct {
				Permission struct{ Name string } `json:"permission"`
				Setting    string                `json:"setting"`
			}
			_ = json.Unmarshal(c.Params, &p)
			out[p.Permission.Name] = p.Setting
		}
		return out
	}
	if s := settings(); s["geolocation"] != "granted" || s["notifications"] != "denied" {
		t.Fatalf("start policy %v", s)
	}
	if _, err := g.UpdateWorkspace(context.Background(), ws.ID, WorkspacePatch{Permissions: &map[string]string{"notifications": "granted"}}); err != nil {
		t.Fatal(err)
	}
	if s := settings(); s["notifications"] != "granted" || s["geolocation"] != "denied" {
		t.Fatalf("a permission dropped from the policy is denied again: %v", s)
	}
	for _, bad := range []map[string]string{{"teleport": "granted"}, {"geolocation": "maybe"}} {
		if _, err := g.UpdateWorkspace(context.Background(), ws.ID, WorkspacePatch{Permissions: &bad}); err == nil {
			t.Fatalf("%v must be rejected", bad)
		}
	}
}

func TestRetainedAndHeldTabsAreNotFrozenByTheGovernor(t *testing.T) {
	g := newMgr(t)
	w1, w2 := g.workspace(t, "one"), g.workspace(t, "two")
	a := g.tab(t, w1.ID, "https://a.example/")
	g.clock.advance(time.Minute)
	b := g.tab(t, w2.ID, "https://b.example/")
	g.mem.limit = 2*profileBase + 2*tabReserve + 10
	w3 := g.workspace(t, "three")
	release := g.Retain(a.ID)
	if err := g.store.SetAttached(b.ID, []Attachment{{Task: "k1", Status: "working"}}); err != nil {
		t.Fatal(err)
	}
	_, err := g.CreateTab(context.Background(), w3.ID, TabCreate{URL: "https://c.example/"})
	var e Error
	if !errors.As(err, &e) || e.Code != CodeBusy || e.Status != 409 {
		t.Fatalf("with nothing to take back the answer is busy, got %v", err)
	}
	release()
	if _, err := g.CreateTab(context.Background(), w3.ID, TabCreate{URL: "https://c.example/"}); err != nil {
		t.Fatal(err)
	}
	if g.get(t, a.ID).State != TabFrozen || g.get(t, b.ID).State != TabLive {
		t.Fatal("the released tab is frozen and the held tab is not")
	}
}

func TestGovernorFreezesLeastRecentlyActiveFirst(t *testing.T) {
	g := newMgr(t)
	w := g.workspace(t, "W")
	a := g.tab(t, w.ID, "https://a.example/")
	g.clock.advance(time.Minute)
	b := g.tab(t, w.ID, "https://b.example/")
	g.clock.advance(time.Minute)
	c := g.tab(t, w.ID, "https://c.example/")
	g.mem.limit = profileBase + 3*tabReserve + 1
	d, err := g.CreateTab(context.Background(), w.ID, TabCreate{URL: "https://d.example/"})
	if err != nil || d.State != TabLive {
		t.Fatalf("%+v %v", d, err)
	}
	if g.get(t, a.ID).State != TabFrozen || g.get(t, b.ID).State != TabLive || g.get(t, c.ID).State != TabLive {
		t.Fatalf("only the least recently active tab goes: %s %s %s", g.get(t, a.ID).State, g.get(t, b.ID).State, g.get(t, c.ID).State)
	}
}

func TestGovernorStopsAnIdleWorkspaceWhenNothingElseCanBeFrozen(t *testing.T) {
	g := newMgr(t)
	w1, w2 := g.workspace(t, "one"), g.workspace(t, "two")
	held := g.tab(t, w1.ID, "https://a.example/")
	if err := g.store.SetAttached(held.ID, []Attachment{{Task: "k", Status: "working"}}); err != nil {
		t.Fatal(err)
	}
	g.procs.running[w2.ID] = newFakeChromium(t)
	g.mem.limit = 2*profileBase + 3*tabReserve
	if g.admit(context.Background(), "w-99999999", true, "") != nil {
		t.Fatal("stopping the idle workspace makes room")
	}
	if g.procs.Alive(w2.ID) {
		t.Fatal("the workspace with no live tab must be stopped")
	}
	if !g.procs.Alive(w1.ID) {
		t.Fatal("a workspace with a live tab must be left alone while an idle one can go")
	}
}

func TestRunningWorkspaceCap(t *testing.T) {
	g := newMgr(t)
	var first Tab
	for i := 0; i < maxRunningWorkspaces; i++ {
		ws := g.workspace(t, "ws")
		g.clock.advance(time.Minute)
		tab := g.tab(t, ws.ID, "https://a.example/")
		if i == 0 {
			first = tab
		}
	}
	if len(g.procs.Running()) != maxRunningWorkspaces {
		t.Fatalf("running %d", len(g.procs.Running()))
	}
	ws := g.workspace(t, "one more")
	if _, err := g.CreateTab(context.Background(), ws.ID, TabCreate{URL: "https://z.example/"}); err != nil {
		t.Fatal(err)
	}
	if len(g.procs.Running()) != maxRunningWorkspaces {
		t.Fatalf("the cap holds: %d running", len(g.procs.Running()))
	}
	if g.get(t, first.ID).State != TabFrozen {
		t.Fatal("the least recently active workspace is evicted")
	}
}

func TestWatcherFreezesBelowTheLimit(t *testing.T) {
	g := newMgr(t)
	w := g.workspace(t, "W")
	a := g.tab(t, w.ID, "https://a.example/")
	g.clock.advance(time.Minute)
	b := g.tab(t, w.ID, "https://b.example/")
	g.mem.limit = (profileBase + 2*tabReserve) * 105 / 100
	g.relieve(context.Background())
	if g.get(t, a.ID).State != TabFrozen || g.get(t, b.ID).State != TabLive {
		t.Fatal("above 90 percent of the limit the oldest tab is frozen, before the limit is reached")
	}
	g.relieve(context.Background())
	if g.get(t, b.ID).State != TabLive {
		t.Fatal("once under pressure no more, nothing else is frozen")
	}
}

func TestDeleteWorkspaceStopsTheProcessBeforeRemovingTheFolder(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	if _, err := g.Freeze(context.Background(), tab.ID); err != nil {
		t.Fatal(err)
	}
	g.Wake(context.Background(), tab.ID)
	g.order.mu.Lock()
	g.order.events = nil
	g.order.mu.Unlock()
	if _, err := g.store.DeleteWorkspace(ws.ID); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(g.order.list(), ","); got != "stop "+ws.ID+",remove "+ws.ID {
		t.Fatalf("order %s", got)
	}
	if _, err := g.snaps.image(tab.ID); err == nil {
		t.Fatal("snapshots of a deleted workspace's tabs must go")
	}
	if len(g.procs.Running()) != 0 {
		t.Fatal("process must be stopped")
	}
}

func TestFailedStopKeepsTheWorkspaceAndItsFolder(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	g.tab(t, ws.ID, "https://a.example/")
	g.procs.stopErr[ws.ID] = errors.New("will not die")
	if _, err := g.store.DeleteWorkspace(ws.ID); err == nil {
		t.Fatal("a process that cannot be stopped stops the delete")
	}
	if _, ok := g.store.Workspace(ws.ID); !ok {
		t.Fatal("workspace must remain")
	}
	if _, err := os.Stat(filepath.Join(g.dir, "profiles", ws.ID)); err != nil {
		t.Fatal("the folder must remain")
	}
}

func TestMovedTabClosesItsPageInTheOldWorkspace(t *testing.T) {
	g := newMgr(t)
	w1, w2 := g.workspace(t, "one"), g.workspace(t, "two")
	tab := g.tab(t, w1.ID, "https://a.example/")
	out, err := g.PatchTab(context.Background(), tab.ID, TabPatch{WorkspaceID: &w2.ID})
	if err != nil || !out.Reopened || out.Tab.State != TabFrozen {
		t.Fatalf("%+v %v", out, err)
	}
	eventually(t, "old process stopped", func() bool { return !g.procs.Alive(w1.ID) })
}

func TestNewManagerRejectsUnreadableMemory(t *testing.T) {
	g := newMgr(t)
	_, err := NewManager(ManagerConfig{Store: g.store, Processes: g.procs, Memory: CgroupMemory(filepath.Join(g.dir, "missing")), Sink: g.sink,
		DownloadsDir: g.dir, SnapshotDir: g.dir, FaviconDir: g.dir})
	if err == nil {
		t.Fatal("a browsers cgroup that cannot be read must stop startup")
	}
}

func TestInputThatOpensADialogIsDeliveredAndInputAtTheDialogIsDropped(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	f := g.chromium(ws.ID)
	f.mu.Lock()
	f.dialogOnPress = "alert"
	f.mu.Unlock()
	press := []InputEvent{{T: InputDown, Seq: 1, X: 0.5, Y: 0.5, Button: "left", ClickCount: 1}}
	start := time.Now()
	if _, err := g.Input(context.Background(), tab.ID, press); err != nil {
		t.Fatalf("a click that opens a dialog must succeed: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("the click waited %v for the dialog to close", time.Since(start))
	}
	eventually(t, "dialog prompt", func() bool { return len(g.get(t, tab.ID).Prompts) == 1 })
	before := len(f.called("Input.dispatchMouseEvent"))
	if _, err := g.Input(context.Background(), tab.ID, press); err != nil {
		t.Fatalf("input at an open dialog: %v", err)
	}
	if after := len(f.called("Input.dispatchMouseEvent")); after != before {
		t.Fatalf("input at an open dialog reached Chromium: %d new commands", after-before)
	}
}

func TestViewportIsHeldWhenSomethingResizesThePage(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	f := g.chromium(ws.ID)
	if err := g.SetViewport(context.Background(), tab.ID, Viewport{Width: 700, Height: 500, DPR: 1}); err != nil {
		t.Fatal(err)
	}
	tg := f.targetBySession("SESSION2")
	sets := func() int { return len(f.called("Emulation.setDeviceMetricsOverride")) }
	before := sets()
	f.event(tg.sid, "Page.frameResized", map[string]any{})
	time.Sleep(150 * time.Millisecond)
	if sets() != before {
		t.Fatalf("a resize that left the page at its size must not set it again: %d", sets()-before)
	}
	f.mu.Lock()
	f.metrics[tg.id] = [2]float64{1920, 1080}
	f.mu.Unlock()
	f.event(tg.sid, "Page.frameResized", map[string]any{})
	eventually(t, "viewport held", func() bool { return sets() == before+1 })
	calls := f.called("Emulation.setDeviceMetricsOverride")
	var params map[string]any
	_ = json.Unmarshal(calls[len(calls)-1].Params, &params)
	if params["width"] != float64(700) || params["height"] != float64(500) {
		t.Fatalf("reapplied %v", params)
	}
}

func TestSessionCookiesSurviveTheProcessStopping(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	f := g.chromium(ws.ID)
	f.mu.Lock()
	f.cookies = []map[string]any{
		{"name": "sid", "value": "s3cret", "domain": "a.example", "path": "/", "session": true, "secure": true, "httpOnly": true, "size": 9},
		{"name": "keep", "value": "1", "domain": "a.example", "path": "/", "session": false, "expires": 2000000000.0},
	}
	f.mu.Unlock()
	if _, err := g.Freeze(context.Background(), tab.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "chromium stopped", func() bool { return len(g.procs.Running()) == 0 })
	if _, err := g.Wake(context.Background(), tab.ID); err != nil {
		t.Fatal(err)
	}
	calls := g.chromium(ws.ID).called("Storage.setCookies")
	if len(calls) != 1 {
		t.Fatalf("setCookies called %d times", len(calls))
	}
	var params struct {
		Cookies []map[string]any `json:"cookies"`
	}
	if err := json.Unmarshal(calls[0].Params, &params); err != nil {
		t.Fatal(err)
	}
	if len(params.Cookies) != 1 || params.Cookies[0]["name"] != "sid" || params.Cookies[0]["value"] != "s3cret" || params.Cookies[0]["httpOnly"] != true {
		t.Fatalf("restored %v", params.Cookies)
	}
	if _, ok := params.Cookies[0]["size"]; ok {
		t.Fatal("a field the protocol does not take was sent back")
	}
}

func TestNothingStartsAfterShutdownBeginsAndAnExpiredContextStillStopsEveryChromium(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	g.tab(t, ws.ID, "https://a.example/")
	if len(g.procs.Running()) != 1 {
		t.Fatal("setup: one Chromium runs")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g.Shutdown(ctx)
	if len(g.procs.Running()) != 0 {
		t.Fatal("an expired deadline still kills what runs")
	}
	_, err := g.ensureHub(context.Background(), ws.ID, nil)
	var e Error
	if !errors.As(err, &e) || e.Code != CodeWebUnavailable {
		t.Fatalf("no browser starts after Shutdown begins: %v", err)
	}
}

func TestRemovingAnAgentWorkspaceHaltsItsTasksBeforeTheProfileGoes(t *testing.T) {
	g := newMgr(t)
	ws, err := g.store.EnsureAgentWorkspace("finance", "finance")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.CreateTabBy(context.Background(), ws, TabCreate{URL: "https://a.example/"}, "agent:finance"); err != nil {
		t.Fatal(err)
	}
	var halted []string
	g.haltAgent = func(agent string) {
		halted = append(halted, agent)
		if _, ok := g.store.Workspace(ws); !ok {
			t.Error("tasks must be halted while the workspace still exists")
		}
	}
	if out, err := g.RemoveAgentWorkspace("nobody"); err != nil || out.Removed || len(halted) != 0 {
		t.Fatalf("an agent without a workspace halts nothing: %+v %v %v", out, err, halted)
	}
	out, err := g.RemoveAgentWorkspace("finance")
	if err != nil || !out.Removed || len(halted) != 1 || halted[0] != "finance" {
		t.Fatalf("%+v %v %v", out, err, halted)
	}
	if len(g.procs.Running()) != 0 || len(g.store.Tree().Tabs) != 0 {
		t.Fatal("its Chromium stops and its tabs go")
	}
}
