package browser

import (
	"context"
	"encoding/json"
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
	return New(h.m, NewAgents(h.m), func(fn func() error) error { return fn() }, "", h.home, testSites(t))
}

func call(t *testing.T, k *Kit, tab, tool, input string) string {
	t.Helper()
	out, _, err := k.Call(context.Background(), tab, "run1", tool, json.RawMessage(input))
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

func TestDriveShowsTheRunOnTheTabAndUseRestartsItsHour(t *testing.T) {
	h := newTree(t, chromiumBin(t))
	k := kitOn(t, h)
	tab, err := k.Open(context.Background(), "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	before, _ := h.store.Tab(tab)
	since := time.Now().UTC()
	k.Drive(tab, &helpers.Driving{Task: "task/browser/x", Since: since, Instruction: "log in"})
	d, _ := h.store.Tab(tab)
	if d.Driving == nil || d.Driving.Task != "task/browser/x" || d.Driving.Instruction != "log in" {
		t.Fatalf("%+v", d.Driving)
	}
	k.Drive(tab, nil)
	k.Use(tab)
	d, _ = h.store.Tab(tab)
	if d.Driving != nil || !d.LastUsedAt.After(before.LastUsedAt) {
		t.Fatalf("%+v", d)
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
	if _, _, err := k.Call(context.Background(), tab, "r", "look", json.RawMessage(`{}`)); err == nil {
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
