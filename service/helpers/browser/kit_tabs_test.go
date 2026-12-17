package browser

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/helpers"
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
