package web

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
)

type recordingDriver struct {
	mu   sync.Mutex
	tabs []string
}

func (d *recordingDriver) Drive(tab string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tabs = append(d.tabs, tab)
}

func (d *recordingDriver) driven() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.tabs)
}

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
	drive := &recordingDriver{}
	g.driver = drive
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
	if len(drive.driven()) != 0 {
		t.Fatal("a task answering is not a takeover")
	}
}

func TestPersonDrivingATabIsAnnouncedAndRecordedButWatchingIsNot(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	drive := &recordingDriver{}
	g.driver = drive
	ctx := context.Background()
	if _, err := g.Input(ctx, tab.ID, []InputEvent{{T: InputMove, Seq: 1, X: 0.5, Y: 0.5, Button: "none"}}); err != nil {
		t.Fatal(err)
	}
	if len(drive.driven()) != 0 || g.get(t, tab.ID).UserTouchedAt != nil {
		t.Fatal("a pointer move is not a takeover")
	}
	if err := g.Navigate(ctx, tab.ID, TabNavigate{URL: "https://b.example/"}); err != nil {
		t.Fatal(err)
	}
	if err := g.SetViewport(ctx, tab.ID, Viewport{Width: 800, Height: 600, DPR: 1}); err != nil {
		t.Fatal(err)
	}
	if got := drive.driven(); len(got) != 1 {
		t.Fatalf("a viewport change is watching, not driving: %v", got)
	}
	if _, err := g.Input(ctx, tab.ID, []InputEvent{{T: InputDown, Seq: 2, X: 0.5, Y: 0.5, Button: "left", ClickCount: 1}}); err != nil {
		t.Fatal(err)
	}
	if got := drive.driven(); !slices.Equal(got, []string{tab.ID, tab.ID}) {
		t.Fatalf("driven %v", got)
	}
	if g.get(t, tab.ID).UserTouchedAt == nil {
		t.Fatal("driving a tab must record when it was touched")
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

func TestAttachmentsRecordEachTasksStatusAndKeepTabsFromTheGovernor(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	one := g.tab(t, ws.ID, "https://a.example/")
	two := g.tab(t, ws.ID, "https://b.example/")
	for _, a := range []struct{ tab, task, status string }{
		{one.ID, "task/browser/a", "working"}, {one.ID, "task/browser/b", "idle"}, {two.ID, "task/browser/b", "idle"},
	} {
		if err := g.store.Attach(a.tab, Attachment{Task: a.task, Status: a.status}); err != nil {
			t.Fatal(err)
		}
	}
	if got := g.store.TabsOf("task/browser/b"); len(got) != 2 {
		t.Fatalf("tabs of b: %+v", got)
	}
	if !g.store.HeldBy("task/browser/a", one.ID) || g.store.HeldBy("task/browser/a", two.ID) {
		t.Fatal("HeldBy")
	}
	if err := g.store.SetTaskStatus("task/browser/b", "paused"); err != nil {
		t.Fatal(err)
	}
	for _, a := range g.get(t, two.ID).Attached {
		if a.Status != "paused" {
			t.Fatalf("status %+v", a)
		}
	}
	if err := g.store.SetTaskStatus("task/browser/b", "paused"); err != nil {
		t.Fatal(err)
	}
	rev := g.store.Tree().Rev
	if err := g.store.SetTaskStatus("task/browser/b", "paused"); err != nil || g.store.Tree().Rev != rev {
		t.Fatal("an unchanged status must not commit")
	}
	for _, tab := range g.eligible("") {
		if tab.ID == one.ID || tab.ID == two.ID {
			t.Fatalf("tab %s is held by a working or paused task and must not be freezable", tab.ID)
		}
	}
	if err := g.store.SetTaskStatus("task/browser/b", "idle"); err != nil {
		t.Fatal(err)
	}
	var eligible []string
	for _, tab := range g.eligible("") {
		eligible = append(eligible, tab.ID)
	}
	if !slices.Contains(eligible, two.ID) || slices.Contains(eligible, one.ID) {
		t.Fatalf("eligible %v: an idle task's tab may freeze, a working one's may not", eligible)
	}
	if err := g.store.SetTaskStatus("task/browser/b", ""); err != nil {
		t.Fatal(err)
	}
	if len(g.store.TabsOf("task/browser/b")) != 0 {
		t.Fatal("a forgotten task holds nothing")
	}
	if err := g.store.Detach("task/browser/a", one.ID); err != nil || len(g.get(t, one.ID).Attached) != 0 {
		t.Fatalf("detach: %v %+v", err, g.get(t, one.ID).Attached)
	}
}
