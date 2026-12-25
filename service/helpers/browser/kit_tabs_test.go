package browser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/web"
)

// kitOn is a browser kit over the harness's tree.
func kitOn(t *testing.T, h *harness) *Kit {
	t.Helper()
	return New(h.m, NewAgents(h.m), func(fn func() error) error { return fn() }, "", h.home, t.TempDir(), testSites(t))
}

func call(t *testing.T, k *Kit, tab, tool, input string) string {
	t.Helper()
	out, _, err := k.Call(context.Background(), &helpers.Task{ID: "run1", Resource: tab}, tool, json.RawMessage(input))
	if err != nil {
		t.Fatalf("%s %s: %v", tool, input, err)
	}
	return out
}

func TestOpenMakesABlankAgentTabInTheAgentsWorkspaceAndOnlyTheOwnerOwnsIt(t *testing.T) {
	h := newTree(t, chromiumBin(t))
	k := kitOn(t, h)
	ctx := context.Background()
	tab, err := k.Open(ctx, "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	d, err := h.store.Tab(tab)
	if err != nil || d.CreatedBy != "agent:agent-a" || d.URL != "about:blank" {
		t.Fatalf("%+v %v", d, err)
	}
	if !k.Owns("agent-a", tab) || k.Owns("agent-b", tab) || k.Owns("agent-a", "missing") || !k.Alive(tab) || k.Alive("missing") {
		t.Fatal("ownership")
	}
	if got := k.Tabs("agent-a"); len(got) != 1 || got[0].Tab != tab {
		t.Fatalf("%+v", got)
	}
	if got := k.Tabs("agent-b"); len(got) != 0 {
		t.Fatalf("another agent has no tabs: %+v", got)
	}
}

func TestDriveShowsTheLoopOnTheTabAndCountsAsUse(t *testing.T) {
	h := newTree(t, chromiumBin(t))
	k := kitOn(t, h)
	tab, err := k.Open(context.Background(), "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	before, _ := h.store.Tab(tab)
	task := &helpers.Task{ID: "x", Kind: helpers.BrowserKind, Owner: "agent-a", Resource: tab}
	since := time.Now().UTC()
	k.Drive(task, &helpers.Driving{Task: "task/browser/x", Since: since, Instruction: "log in"})
	d, _ := h.store.Tab(tab)
	if d.Driving == nil || d.Driving.Task != "task/browser/x" || d.Driving.Instruction != "log in" || !d.LastUsedAt.After(before.LastUsedAt) {
		t.Fatalf("%+v", d)
	}
	used := d.LastUsedAt
	k.Drive(task, nil)
	d, _ = h.store.Tab(tab)
	if d.Driving != nil || !d.LastUsedAt.After(used) {
		t.Fatalf("%+v", d)
	}
}

// TestWakeTakesTheNamedTabOrOpensOneAndCloseClosesIt is a browser task's resource: the named tab
// when it is the owner's, a refusal when it is another's or gone, a new tab otherwise, and Close
// closing it.
func TestWakeTakesTheNamedTabOrOpensOneAndCloseClosesIt(t *testing.T) {
	h := newTree(t, chromiumBin(t))
	k := kitOn(t, h)
	task := &helpers.Task{ID: "aa000001", Kind: helpers.BrowserKind, Owner: "agent-a"}
	if err := k.Wake(task, helpers.Where{}); err != nil {
		t.Fatal(err)
	}
	if task.Tab == "" || task.Resource != task.Tab || !k.Owns("agent-a", task.Tab) || k.Expired(task, 0) || !strings.Contains(k.State(task), task.Tab) {
		t.Fatalf("woken %+v, state %q", task, k.State(task))
	}
	other := &helpers.Task{ID: "bb000001", Kind: helpers.BrowserKind, Owner: "agent-b"}
	var e helpers.Error
	if err := k.Wake(other, helpers.Where{Tab: task.Tab}); !errors.As(err, &e) || e.Code != helpers.CodeNotYourTab {
		t.Fatalf("another agent's tab: %v", err)
	}
	if err := k.Wake(other, helpers.Where{Tab: "t-0000dead"}); !errors.As(err, &e) || e.Code != helpers.CodeTabGone {
		t.Fatalf("a gone tab: %v", err)
	}
	named := &helpers.Task{ID: "aa000002", Kind: helpers.BrowserKind, Owner: "agent-a"}
	if err := k.Wake(named, helpers.Where{Tab: task.Tab}); err != nil || named.Tab != task.Tab {
		t.Fatalf("the agent's own tab: %+v %v", named, err)
	}
	if err := k.Close(task); err != nil || task.Tab != "" || k.Alive(task.Resource) || !k.Expired(task, 0) {
		t.Fatalf("closed %+v %v", task, err)
	}
	gone := task.Resource
	if err := k.Wake(task, helpers.Where{}); err != nil || task.Tab == "" || task.Tab == gone {
		t.Fatalf("a task whose tab is gone wakes in a new one: %+v %v", task, err)
	}
}

func TestForgetClosesTheTabsBrowserAndACallOnAGoneTabIsAnError(t *testing.T) {
	h := newTree(t, chromiumBin(t))
	k := kitOn(t, h)
	tab, _ := k.Open(context.Background(), "agent-a")
	if _, err := k.session(tab); err != nil {
		t.Fatal(err)
	}
	k.Forget(tab)
	if len(k.sessions) != 0 {
		t.Fatal("session kept")
	}
	if _, err := h.m.Close(context.Background(), tab); err != nil {
		t.Fatal(err)
	}
	if _, _, err := k.Call(context.Background(), &helpers.Task{ID: "r", Resource: tab}, "look", json.RawMessage(`{}`)); err == nil {
		t.Fatal("a tab that is gone must fail the call")
	}
}

func TestAnAgentTabWithNoPageIsGoneToOwnsAndAlive(t *testing.T) {
	h := newTree(t, chromiumBin(t))
	k := kitOn(t, h)
	ws, err := k.agents.Workspace("agent-a")
	if err != nil {
		t.Fatal(err)
	}
	record, err := h.store.CreateTabBy(ws, web.TabCreate{URL: "about:blank"}, "agent:agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if k.Owns("agent-a", record.ID) || k.Alive(record.ID) {
		t.Fatal("a record whose page is not running is not a tab the agent can steer")
	}
}

// TestALongPollDoesNotHoldEveryActionForTheFullCap keeps a fetch open forever: the action settles
// once the request has outlived the long-poll age, well before the cap.
func TestALongPollDoesNotHoldEveryActionForTheFullCap(t *testing.T) {
	b, _ := newBrowser(t)
	ctx := testCtx(t)
	hang := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/poll", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<button onclick="window.n=1">Go</button><script>fetch('/poll')</script>`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(hang) })
	tab := openPage(t, ctx, b, srv.URL+"/")
	look, err := tab.Look(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	out, err := tab.Act(ctx, []Action{{Type: "click", Ref: refOn(t, look, "Go")}})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 6*time.Second || !strings.Contains(out, "settled after") {
		t.Fatalf("a long poll held the action for %s:\n%s", took, out)
	}
}

// TestToolsReachOnlyTheRunsTab pins the helper's world to its tab: no tool opens, lists,
// switches to or closes another tab, a window or the browser, and only look's page moves
// between the tab and its popups.
func TestToolsReachOnlyTheRunsTab(t *testing.T) {
	want := []string{"look", "act", "extract", "screenshot", "navigate", "vault_find", "vault_fill", "vault_save", "vault_trash", "download", toolNoteSite, "upload"}
	var got []string
	for _, tool := range (&Kit{}).Tools() {
		got = append(got, tool.Name)
		props, _ := tool.InputSchema["properties"].(map[string]any)
		for _, banned := range []string{"tab", "tabs", "open", "close", "switch", "window", "workspace"} {
			if _, ok := props[banned]; ok {
				t.Errorf("%s takes %s", tool.Name, banned)
			}
		}
		if _, ok := props["page"]; ok && tool.Name != "look" {
			t.Errorf("%s takes page; only look moves between the tab and its popups", tool.Name)
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tools %v, want %v", got, want)
	}
}

func TestAPopupIsPartOfTheTabsWorldAndNoOtherTabIs(t *testing.T) {
	h := newTree(t, chromiumBin(t))
	k := kitOn(t, h)
	ctx := testCtx(t)
	tab, err := k.Open(ctx, "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	other, err := k.Open(ctx, "agent-b")
	if err != nil {
		t.Fatal(err)
	}
	srv := serve(t, map[string]string{
		"/":      `<title>Main</title><button onclick="window.open('/popup')">Open</button>`,
		"/popup": `<title>Popup</title><p>popup page</p>`,
	})
	out := call(t, k, tab, "navigate", `{"url":"`+srv.URL+`/"}`)
	call(t, k, tab, "act", `{"actions":[{"type":"click","ref":"`+refOn(t, out, "Open")+`"}]}`)
	deadline := time.Now().Add(10 * time.Second)
	for out = call(t, k, tab, "look", `{}`); !strings.Contains(out, "title: Popup") && time.Now().Before(deadline); out = call(t, k, tab, "look", `{}`) {
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(out, "page: popup ") || !strings.Contains(out, "also open: tab") {
		t.Fatalf("the popup becomes the page acted on, and says so:\n%s", out)
	}
	out = call(t, k, tab, "look", `{"page":"tab"}`)
	if !strings.Contains(out, "title: Main") || !strings.Contains(out, "page: tab (also open: popup ") {
		t.Fatalf("page tab goes back to the tab while the popup stays open:\n%s", out)
	}
	if out = call(t, k, tab, "look", `{}`); !strings.Contains(out, "title: Main") {
		t.Fatalf("the tab stays the page acted on:\n%s", out)
	}
	if _, _, err := k.Call(ctx, &helpers.Task{ID: "run1", Resource: tab}, "look", json.RawMessage(`{"page":"`+other+`"}`)); err == nil || !strings.Contains(err.Error(), "not your tab") {
		t.Fatalf("another agent's tab is out of reach: %v", err)
	}
}
