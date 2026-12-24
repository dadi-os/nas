package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func agentTerminalTab(t *testing.T, s *shellAPI, agent, id, session string) Tab {
	t.Helper()
	s.terms.set(session, TerminalState{})
	got, err := s.h.OpenAgentTerminal(agent, id, "Reconcile the statement", session)
	if err != nil || got != id {
		t.Fatalf("open: %q %v", got, err)
	}
	d, err := s.h.store.Tab(id)
	if err != nil {
		t.Fatal(err)
	}
	return d.Tab
}

func TestAgentTerminalTabIsMadeOnceInTheAgentsWorkspaceAndStartsNoSession(t *testing.T) {
	s := newShellAPI(t)
	tab := agentTerminalTab(t, s, "researcher", "t-0000abcd", "t5")
	ws, ok := s.h.store.AgentWorkspace("researcher")
	if !ok || tab.WorkspaceID != ws || tab.Kind != KindTerminal || tab.CreatedBy != "agent:researcher" ||
		tab.TerminalID != "t5" || tab.Title != "Reconcile the statement" || tab.State != TabLive || tab.FolderID != "" || tab.ExpiresAt != nil {
		t.Fatalf("%+v", tab)
	}
	if len(s.terms.cwds) != 0 {
		t.Fatalf("a second tmux session was started: %v", s.terms.cwds)
	}
	if again, err := s.h.OpenAgentTerminal("researcher", "t-0000abcd", "other", "t5"); err != nil || again != tab.ID {
		t.Fatalf("a re-wake made another tab: %q %v", again, err)
	}
	if n := len(s.h.store.Tree().Tabs); n != 1 {
		t.Fatalf("%d tabs", n)
	}
	if _, err := s.h.OpenAgentTerminal("researcher", "t-0000abcd", "x", "t6"); err == nil {
		t.Fatal("a tab that shows another session was reused")
	}
	var tree Tree
	if rec := s.call("GET", "/web/tree?v=4", "", &tree); rec.Code != 200 || len(tree.Tabs) != 1 || tree.Tabs[0].Kind != KindTerminal {
		t.Fatalf("%d %+v", rec.Code, tree.Tabs)
	}
	for _, w := range tree.Workspaces {
		if w.Owner != nil && (w.Live == nil || !*w.Live) {
			t.Fatalf("the agent workspace with a terminal tab is not live: %+v", w)
		}
	}
}

func TestUserCannotMakeTerminalOrFileTabsInAnAgentWorkspace(t *testing.T) {
	s := newShellAPI(t)
	agentTerminalTab(t, s, "researcher", "t-0000abcd", "t5")
	ws, _ := s.h.store.AgentWorkspace("researcher")
	s.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"kind":"terminal"}`, 403, CodeSystemOwned)
	s.expectError("POST", "/web/workspaces/"+ws+"/tabs", `{"kind":"file","path":"/home/dadi/a.txt"}`, 403, CodeSystemOwned)
	if len(s.terms.cwds) != 0 {
		t.Fatalf("a refused create started a session: %v", s.terms.cwds)
	}
	user := s.h.workspace(t, "mine")
	if _, err := s.h.store.CreateTabBy(user.ID, TabCreate{Kind: KindTerminal, TerminalID: "t9"}, "agent:researcher"); err == nil {
		t.Fatal("an agent made a terminal tab in a user workspace")
	}
	if _, err := s.h.store.CreateTabBy(ws, TabCreate{Kind: KindFile, Path: "/home/dadi/a.txt"}, "agent:researcher"); err == nil {
		t.Fatal("an agent made a file tab")
	}
}

func TestAgentTerminalTabValidation(t *testing.T) {
	agentWS := Workspace{ID: "w-00000001", Name: "a", Owner: &Owner{Kind: OwnerAgent, AgentID: "x"}}
	userWS := Workspace{ID: "w-00000002", Name: "u"}
	base := Tab{ID: "t-00000001", WorkspaceID: agentWS.ID, Kind: KindTerminal, TerminalID: "t1", State: TabLive, Where: WhereBox, CreatedBy: "agent:x"}
	check := func(name string, tab Tab, ok bool) {
		t.Helper()
		err := validateTree(Tree{Workspaces: []Workspace{agentWS, userWS}, Tabs: []Tab{tab}})
		if (err == nil) != ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	check("agent terminal in its workspace", base, true)
	user := base
	user.CreatedBy = "user"
	check("user terminal in an agent workspace", user, false)
	elsewhere := base
	elsewhere.WorkspaceID = userWS.ID
	check("agent terminal in a user workspace", elsewhere, false)
}

func TestAgentTerminalTabCloseRemovesOnlyTheTabAndIsRepeatable(t *testing.T) {
	s := newShellAPI(t)
	agentTerminalTab(t, s, "researcher", "t-0000abcd", "t5")
	revs := len(s.h.sink.changed)
	if err := s.h.CloseAgentTerminal("t-0000abcd"); err != nil {
		t.Fatal(err)
	}
	if err := s.h.CloseAgentTerminal("t-0000abcd"); err != nil {
		t.Fatalf("closing a tab that is gone: %v", err)
	}
	if len(s.terms.killed) != 0 || len(s.h.store.Tree().Tabs) != 0 {
		t.Fatalf("killed %v, tabs %d", s.terms.killed, len(s.h.store.Tree().Tabs))
	}
	if len(s.h.sink.changed) <= revs {
		t.Fatal("closing the tab published no web_changed")
	}
	if _, ok := s.h.store.AgentWorkspace("researcher"); !ok {
		t.Fatal("the agent's workspace went with its last tab")
	}
}

func TestClosingAnAgentTerminalTabEndsItsShell(t *testing.T) {
	s := newShellAPI(t)
	agentTerminalTab(t, s, "researcher", "t-0000abcd", "t5")
	if rec := s.call("DELETE", "/web/tabs/t-0000abcd", "", nil); rec.Code != 204 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(s.terms.killed) != 1 || s.terms.killed[0] != "t5" {
		t.Fatalf("killed %v", s.terms.killed)
	}
}

func TestAgentTerminalTabShowsTheHelpersStatusAndEvents(t *testing.T) {
	s := newShellAPI(t)
	tab := agentTerminalTab(t, s, "researcher", "t-0000abcd", "t5")
	for _, status := range []string{"working", "idle", "asking"} {
		s.terms.mu.Lock()
		s.terms.helpers["t5"] = status
		s.terms.mu.Unlock()
		s.h.ReconcileShell()
		eventually(t, status, func() bool {
			e, ok := lastState(s, tab.ID)
			return ok && e.Terminal != nil && e.Terminal.Helper == status && e.Terminal.Alive && (e.Driving != nil) == (status == "working")
		})
		if status == "working" {
			if e, _ := lastState(s, tab.ID); e.Driving.Task != "task/terminal/t5" || e.Driving.Instruction != "job" {
				t.Fatalf("driving %+v", e.Driving)
			}
		}
	}
	s.terms.set("t5", TerminalState{Busy: true})
	s.h.ReconcileShell()
	eventually(t, "busy", func() bool {
		e, _ := lastState(s, tab.ID)
		return e.Terminal != nil && e.Terminal.Busy && e.Terminal.Helper == "asking"
	})
	s.terms.mu.Lock()
	delete(s.terms.sessions, "t5")
	s.terms.mu.Unlock()
	s.h.ReconcileShell()
	eventually(t, "gone", func() bool {
		e, _ := lastState(s, tab.ID)
		return e.State == TabGone && e.Terminal != nil && e.Terminal.Helper == ""
	})
}

func TestAgentTerminalTabsAreNeverWrittenToTheTreeFile(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	ws, err := h.EnsureAgentWorkspace("researcher", "researcher")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.CreateTabOnce(ws, TabCreate{ID: "t-0000abcd", Kind: KindTerminal, TerminalID: "t5"}, "agent:researcher"); err != nil {
		t.Fatal(err)
	}
	user := h.workspace(t, "mine")
	if _, err := h.CreateTab(user.ID, TabCreate{Kind: KindTerminal, TerminalID: "t6"}); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "tree.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "t-0000abcd") || !strings.Contains(string(raw), `"terminal_id": "t6"`) {
		t.Fatalf("an agent terminal tab was written, or a user's was not:\n%s", raw)
	}
	reopened := openHarness(t, dir, clock)
	if _, err := reopened.Tab("t-0000abcd"); err == nil {
		t.Fatal("an agent terminal tab survived a restart")
	}
}
