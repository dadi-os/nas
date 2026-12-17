package web

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestHubSharesTheSessionsOfFramesInOtherProcesses(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	h, target, _ := g.Target(tab.ID)
	sid, ok := h.Session(target)
	if !ok {
		t.Fatal("a live page has a session")
	}
	var mu sync.Mutex
	heard := map[string][]string{}
	cancel, err := h.ListenSessions(target, func(from, method string, _ json.RawMessage) {
		mu.Lock()
		defer mu.Unlock()
		heard[from] = append(heard[from], method)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	f := g.chromium(ws.ID)
	f.mu.Lock()
	f.children = map[string]bool{"CHILD1": true}
	f.mu.Unlock()
	f.event(sid, "Target.attachedToTarget", map[string]any{"sessionId": "CHILD1", "targetInfo": map[string]any{"targetId": "frame1", "type": "iframe"}})
	f.event("CHILD1", "Runtime.executionContextCreated", map[string]any{})
	eventually(t, "the frame's event", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(heard["CHILD1"]) == 1 && len(heard[sid]) == 1
	})
	ctx := context.Background()
	if err := h.Send(ctx, "CHILD1", "DOM.enable", nil, nil); err != nil {
		t.Fatalf("send to the frame's session: %v", err)
	}
	if err := h.Send(ctx, sid, "Page.enable", nil, nil); err != nil {
		t.Fatalf("send to the page's session: %v", err)
	}
	if err := h.Send(ctx, "OTHER", "DOM.enable", nil, nil); err == nil {
		t.Fatal("a session the page does not own was reachable")
	}
	if err := h.Send(ctx, "", "Browser.close", nil, nil); err == nil {
		t.Fatal("the browser itself was reachable")
	}
	f.event(sid, "Target.detachedFromTarget", map[string]any{"sessionId": "CHILD1"})
	eventually(t, "the frame's session gone", func() bool { return h.Send(ctx, "CHILD1", "DOM.enable", nil, nil) != nil })
}

func TestTaskHandledClosesPromptsAsTheTaskNotTheUser(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	f := g.chromium(ws.ID)
	f.raiseDialog(f.targetBySession("SESSION2"), "confirm", "sure?")
	eventually(t, "prompt", func() bool { return len(g.get(t, tab.ID).Prompts) == 1 })
	g.TaskHandled(tab.ID, PromptDialog)
	if len(g.get(t, tab.ID).Prompts) != 0 {
		t.Fatal("the prompt the task handled must be gone")
	}
	g.sink.mu.Lock()
	var by []string
	for _, e := range g.sink.events {
		if ev, ok := e.(TabPromptClosedEvent); ok {
			by = append(by, ev.By)
		}
	}
	g.sink.mu.Unlock()
	if !slices.Equal(by, []string{ClosedByTask}) {
		t.Fatalf("closed by %v", by)
	}
}

func TestInputCountsAsUseButAPointerMoveDoesNot(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab, err := g.CreateTabBy(context.Background(), ws.ID, TabCreate{URL: "https://a.example/"}, "agent:researcher")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	used := g.get(t, tab.ID).LastUsedAt
	g.clock.advance(10 * time.Minute)
	if _, err := g.Input(ctx, tab.ID, []InputEvent{{T: InputMove, Seq: 1, X: 0.5, Y: 0.5, Button: "none"}}); err != nil {
		t.Fatal(err)
	}
	if !g.get(t, tab.ID).LastUsedAt.Equal(used) {
		t.Fatal("a pointer move is not use")
	}
	if _, err := g.Input(ctx, tab.ID, []InputEvent{{T: InputDown, Seq: 2, X: 0.5, Y: 0.5, Button: "left", ClickCount: 1}}); err != nil {
		t.Fatal(err)
	}
	got := g.get(t, tab.ID)
	if !got.LastUsedAt.Equal(used.Add(10*time.Minute)) || got.ExpiresAt == nil || !got.ExpiresAt.Equal(got.LastUsedAt.Add(time.Hour)) {
		t.Fatalf("a click is use and an agent tab expires an hour after it: %+v", got.Tab)
	}
}

func TestCreateTabByRecordsWhoMadeTheTab(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab, err := g.CreateTabBy(context.Background(), ws.ID, TabCreate{URL: "https://a.example/"}, "agent:researcher")
	if err != nil || tab.CreatedBy != "agent:researcher" {
		t.Fatalf("%+v %v", tab, err)
	}
}

func TestAgentTabsExpireAnHourAfterUseAndUserTabsAfter36Hours(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	ctx := context.Background()
	agent, err := g.CreateTabBy(ctx, ws.ID, TabCreate{URL: "https://a.example/"}, "agent:researcher")
	if err != nil {
		t.Fatal(err)
	}
	busy, err := g.CreateTabBy(ctx, ws.ID, TabCreate{URL: "https://b.example/"}, "agent:researcher")
	if err != nil {
		t.Fatal(err)
	}
	user := g.tab(t, ws.ID, "https://c.example/")
	if err := g.SetDriving(busy.ID, &Driving{Task: "task/browser/1", Since: g.clock.now(), Instruction: "x"}); err != nil {
		t.Fatal(err)
	}
	g.clock.advance(59 * time.Minute)
	if err := g.Sweep(ctx); err != nil || len(g.store.Tree().Tabs) != 3 {
		t.Fatalf("nothing expires inside the hour: %v", err)
	}
	g.clock.advance(2 * time.Minute)
	if err := g.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, tab := range g.store.Tree().Tabs {
		ids[tab.ID] = true
	}
	if ids[agent.ID] || !ids[busy.ID] || !ids[user.ID] {
		t.Fatalf("the idle agent tab goes, the one a helper works on and the user's stay: %v", ids)
	}
	if err := g.SetDriving(busy.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := g.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if len(g.store.Tree().Tabs) != 1 {
		t.Fatal("once the helper ends, the tab's own clock decides")
	}
	g.clock.advance(36 * time.Hour)
	if err := g.Sweep(ctx); err != nil || len(g.store.Tree().Tabs) != 0 {
		t.Fatalf("a user tab lasts 36 hours: %v", err)
	}
}

func TestFullPoolClosesTheLeastRecentlyUsedAgentTabWithNoHelperAndNeverFreezesOne(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	ctx := context.Background()
	open := func(url string) Tab {
		tab, err := g.CreateTabBy(ctx, ws.ID, TabCreate{URL: url}, "agent:researcher")
		if err != nil {
			t.Fatal(err)
		}
		g.clock.advance(time.Minute)
		return tab
	}
	oldest, newer, working := open("https://a.example/"), open("https://b.example/"), open("https://c.example/")
	if err := g.SetDriving(working.ID, &Driving{Task: "task/browser/1", Since: g.clock.now(), Instruction: "x"}); err != nil {
		t.Fatal(err)
	}
	g.mem.limit = profileBase + 3*tabReserve + 1
	fourth, err := g.CreateTabBy(ctx, ws.ID, TabCreate{URL: "https://d.example/"}, "agent:researcher")
	if err != nil || fourth.State != TabLive {
		t.Fatalf("%+v %v", fourth, err)
	}
	if _, err := g.store.Tab(oldest.ID); err == nil {
		t.Fatal("the least recently used agent tab is closed to make room")
	}
	for _, id := range []string{newer.ID, working.ID} {
		if d, err := g.store.Tab(id); err != nil || d.State != TabLive {
			t.Fatalf("tab %s must stay live, never frozen: %+v %v", id, d.Tab, err)
		}
	}
	if err := g.SetDriving(newer.ID, &Driving{Task: "task/browser/2", Since: g.clock.now(), Instruction: "y"}); err != nil {
		t.Fatal(err)
	}
	if err := g.SetDriving(fourth.ID, &Driving{Task: "task/browser/3", Since: g.clock.now(), Instruction: "z"}); err != nil {
		t.Fatal(err)
	}
	_, err = g.CreateTabBy(ctx, ws.ID, TabCreate{URL: "https://e.example/"}, "agent:researcher")
	var e Error
	if !errors.As(err, &e) || e.Code != CodeBusy || e.Message != "browser is full" {
		t.Fatalf("with every tab working the steer gets an ordinary error: %v", err)
	}
}

func TestAgentTabsRefuseFreezeAndWakeFromTheUserAPI(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab, err := g.CreateTabBy(context.Background(), ws.ID, TabCreate{URL: "https://a.example/"}, "agent:researcher")
	if err != nil {
		t.Fatal(err)
	}
	var e Error
	if _, err := g.Freeze(context.Background(), tab.ID); !errors.As(err, &e) || e.Code != CodeSystemOwned {
		t.Fatalf("freeze: %v", err)
	}
	if _, err := g.Wake(context.Background(), tab.ID); !errors.As(err, &e) || e.Code != CodeSystemOwned {
		t.Fatalf("wake: %v", err)
	}
}

func TestACrashedAgentTabIsGoneNotCrashed(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab, err := g.CreateTabBy(context.Background(), ws.ID, TabCreate{URL: "https://a.example/"}, "agent:researcher")
	if err != nil {
		t.Fatal(err)
	}
	g.setState(tab.ID, TabUpdate{State: to(TabCrashed), CrashReason: to("oom")})
	if _, err := g.store.Tab(tab.ID); err == nil {
		t.Fatal("an agent tab that crashed is removed")
	}
}

func TestAPopupOfAWorkingHelperIsNeitherSweptNorEvicted(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	ctx := context.Background()
	primary, err := g.CreateTabBy(ctx, ws.ID, TabCreate{URL: "https://a.example/"}, "agent:researcher")
	if err != nil {
		t.Fatal(err)
	}
	popup, err := g.store.AdoptTab(ws.ID, TabSeed{URL: "https://login.example/", CreatedBy: "agent:researcher", OpenedBy: primary.ID, State: TabLive}, primary.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.SetDriving(primary.ID, &Driving{Task: "task/browser/1", Since: g.clock.now(), Instruction: "x"}); err != nil {
		t.Fatal(err)
	}
	g.clock.advance(2 * time.Hour)
	if err := g.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.Tab(popup.ID); err != nil {
		t.Fatalf("the popup of a working helper outlives the hour: %v", err)
	}
	if !jobDriven(g.store.Tree().Tabs, popup) {
		t.Fatal("a popup counts as driven through its job's tab")
	}
	g.Use(primary.ID)
	if d, _ := g.store.Tab(popup.ID); !d.LastUsedAt.After(popup.LastUsedAt) {
		t.Fatal("use of the job restarts the popup's clock too")
	}
}

func TestAgentTabsDoNotSurviveAStartAndAnAbandonedBrowserDropsThem(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	ctx := context.Background()
	agent, err := g.CreateTabBy(ctx, ws.ID, TabCreate{URL: "https://a.example/"}, "agent:researcher")
	if err != nil {
		t.Fatal(err)
	}
	user := g.tab(t, ws.ID, "https://b.example/")
	g.abandonWorkspace(ws.ID, TabFrozen, "")
	if _, err := g.store.Tab(agent.ID); err == nil {
		t.Fatal("an agent tab whose browser was abandoned is gone, not frozen")
	}
	if d, err := g.store.Tab(user.ID); err != nil || d.State != TabFrozen {
		t.Fatalf("a user tab freezes: %+v %v", d.Tab, err)
	}
}
