package browser

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/web"
)

// kitOn is a browser kit over the harness's tree with a workspace for agent-a.
func kitOn(t *testing.T, h *harness) *Kit {
	t.Helper()
	agents := NewAgents(h.m, h.dir+"/agents.json")
	return New(h.m, agents, func(fn func() error) error { return fn() }, "", h.home, testSites(t))
}

func call(t *testing.T, k *Kit, task *helpers.Task, tool, input string) string {
	t.Helper()
	out, err := k.Call(task, tool, json.RawMessage(input))
	if err != nil {
		t.Fatalf("%s %s: %v", tool, input, err)
	}
	return out
}

func TestTaskSeesAndClosesOnlyWhatItHoldsAndOpened(t *testing.T) {
	h := newHarness(t)
	ctx := testCtx(t)
	mine, err := h.m.CreateTab(ctx, h.ws, web.TabCreate{URL: "about:blank"})
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := h.m.CreateTab(ctx, h.ws, web.TabCreate{URL: "about:blank"})
	if err != nil {
		t.Fatal(err)
	}
	b := h.browser(t, "task/browser/scope")
	if err := b.Hold(mine.ID, "working"); err != nil {
		t.Fatal(err)
	}
	tabs, err := b.Tabs(ctx)
	if err != nil || len(tabs) != 1 || tabs[0].ID != mine.ID {
		t.Fatalf("a task sees the tabs it holds, not the rest of the workspace: %+v %v", tabs, err)
	}
	if _, err := b.OtherTab(ctx, theirs.ID); err == nil {
		t.Fatal("a tab the task does not hold was reachable")
	}
	if err := b.CloseTab(ctx, mine.ID); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("closing a held tab the task did not open: %v", err)
	}
	opened, err := b.NewTab(ctx, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.CloseTab(ctx, opened.ID()); err != nil {
		t.Fatalf("closing a tab the task opened: %v", err)
	}
	if got, err := b.Tab(ctx, ""); err != nil || got.ID() != mine.ID {
		t.Fatalf("with its own front tab closed the task falls back to the tab it holds: %v", err)
	}
	if err := h.m.ForceClose(ctx, mine.ID); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.front = mine.ID
	b.mu.Unlock()
	if _, err := b.Tab(ctx, ""); err == nil || !strings.Contains(err.Error(), "was closed") {
		t.Fatalf("a front tab closed by someone else is reported, not replaced: %v", err)
	}
}

func TestHaltClosesOnlyUnpinnedUntouchedTabsTheTaskOpened(t *testing.T) {
	h := newHarness(t)
	ctx := testCtx(t)
	k := kitOn(t, h)
	task := newTask("halt1", "agent-a", "halting")
	if err := k.Wake(task); err != nil {
		t.Fatal(err)
	}
	s, _ := k.session(task)
	plain, err := s.b.NewTab(ctx, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := s.b.NewTab(ctx, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	touched, err := s.b.NewTab(ctx, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := h.m.PatchTab(ctx, pinned.ID(), web.TabPatch{Pinned: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.Input(ctx, touched.ID(), []web.InputEvent{{T: web.InputDown, Seq: 1, X: 0.5, Y: 0.5, Button: "left", ClickCount: 1}}); err != nil {
		t.Fatal(err)
	}
	k.noteCreated(task, s.b)
	if err := k.Halt(task); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{plain.ID(): false, pinned.ID(): true, touched.ID(): true} {
		_, err := h.store.Tab(id)
		if (err == nil) != want {
			t.Fatalf("tab %s present=%v, want %v", id, err == nil, want)
		}
	}
	if k.Holds(task, pinned.ID()) && len(h.store.TabsOf(label(task))) == 0 {
		t.Fatal("inconsistent holds")
	}
}

func TestParkedTabsFreezeAndTheNextCallWakesThem(t *testing.T) {
	h := newHarness(t)
	k := kitOn(t, h)
	srv := serve(t, map[string]string{"/": `<title>Parked</title><p>hello again</p>`})
	task := newTask("park1", "agent-a", "parking")
	call(t, k, task, "navigate", `{"url":`+string(mustJSON(srv.URL))+`}`)
	held := h.store.TabsOf(label(task))
	if len(held) != 1 {
		t.Fatalf("held %+v", held)
	}
	if err := k.Park(task); err != nil {
		t.Fatal(err)
	}
	if d, err := h.store.Tab(held[0].ID); err != nil || d.State != web.TabFrozen {
		t.Fatalf("a parked task's tab is frozen: %+v %v", d.State, err)
	}
	out := call(t, k, task, "look", `{}`)
	if !strings.Contains(out, "hello again") {
		t.Fatalf("look after the wake: %s", out)
	}
	if d, _ := h.store.Tab(held[0].ID); d.State != web.TabLive {
		t.Fatalf("the call woke the tab: %v", d.State)
	}
}

func TestTwoTasksHoldDifferentTabsOfOneWorkspace(t *testing.T) {
	h := newHarness(t)
	k := kitOn(t, h)
	one, two := newTask("one1", "agent-a", "one"), newTask("two2", "agent-a", "two")
	if err := k.Wake(one); err != nil {
		t.Fatal(err)
	}
	if err := k.Wake(two); err != nil {
		t.Fatal(err)
	}
	if one.Resource == "" || one.Resource == two.Resource {
		t.Fatalf("each task holds its own tab: %q %q", one.Resource, two.Resource)
	}
	if !k.Holds(one, one.Resource) || k.Holds(one, two.Resource) || !k.Holds(two, two.Resource) {
		t.Fatal("Holds is keyed by tab")
	}
	if len(k.Tabs(one)) != 1 || len(k.Tabs(two)) != 1 {
		t.Fatalf("task views list their own tabs: %+v %+v", k.Tabs(one), k.Tabs(two))
	}
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func TestATaskMayNotAttachToAnotherOwnersOrTheUsersWorkspace(t *testing.T) {
	h := newTree(t, "unused")
	k := kitOn(t, h)
	ctx := context.Background()
	user, err := h.m.CreateWorkspace(ctx, web.WorkspaceCreate{Name: "mine"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := k.agents.Workspace(ctx, "agent-b")
	if err != nil {
		t.Fatal(err)
	}
	otherTab, err := h.store.CreateTabBy(other, web.TabCreate{URL: "about:blank"}, "agent:agent-b")
	if err != nil {
		t.Fatal(err)
	}
	userTab, err := h.store.CreateTab(user.Workspace.ID, web.TabCreate{URL: "about:blank"})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*helpers.Task){
		"users workspace":  func(t *helpers.Task) { t.Workspace = user.Workspace.ID },
		"others workspace": func(t *helpers.Task) { t.Workspace = other },
		"others tab":       func(t *helpers.Task) { t.Tab = otherTab.ID },
		"users tab":        func(t *helpers.Task) { t.Tab = userTab.ID },
	}
	for name, set := range cases {
		task := newTask("t-"+strings.ReplaceAll(name, " ", ""), "agent-a", "x")
		set(task)
		err := k.Wake(task)
		var e helpers.Error
		if !errors.As(err, &e) || e.Code != "forbidden" || strings.Contains(strings.ToLower(e.Message), "ankur") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
