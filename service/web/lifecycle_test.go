package web

import (
	"context"
	"strings"
	"testing"
	"time"
)

func (s *shellAPI) patch(id, body string) (int, Tab) {
	s.t.Helper()
	var out TabPatched
	rec := s.call("PATCH", "/web/tabs/"+id, body, &out)
	return rec.Code, out.Tab
}

func TestBookmarksOfEveryKindArePinnedHomesChangedOnlyByPatch(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	file, err := s.h.store.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a"})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := s.patch(file.ID, `{"pinned_path":"/home/dadi/b"}`); code != 409 {
		t.Fatalf("a bookmark on an unpinned tab: %d", code)
	}
	code, pinned := s.patch(file.ID, `{"pinned":true}`)
	if code != 200 || pinned.PinnedPath != "/home/dadi/a" || pinned.ExpiresAt != nil {
		t.Fatalf("pin: %d %+v", code, pinned)
	}
	if code, moved := s.patch(file.ID, `{"path":"/home/dadi/docs","device":"d1"}`); code != 200 || moved.Path != "/home/dadi/docs" || moved.PinnedPath != "/home/dadi/a" {
		t.Fatalf("navigating leaves the home: %d %+v", code, moved)
	}
	if code, re := s.patch(file.ID, `{"pinned_path":"/home/dadi"}`); code != 200 || re.PinnedPath != "/home/dadi" {
		t.Fatalf("rebookmark: %d %+v", code, re)
	}
	for _, bad := range []string{`{"pinned_path":"relative"}`, `{"pinned_cwd":"/x"}`, `{"pinned_url":"https://a.example"}`, `{"pinned_path":"/a","pinned_cwd":"/b"}`} {
		if code, _ := s.patch(file.ID, bad); code != 400 {
			t.Fatalf("%s: %d", bad, code)
		}
	}
	if code, un := s.patch(file.ID, `{"pinned":false}`); code != 200 || un.PinnedPath != "" || un.ExpiresAt == nil {
		t.Fatalf("unpin clears the bookmark and starts the clock: %d %+v", code, un)
	}

	term := s.createTerminal(ws.ID, `{"kind":"terminal","cwd":"`+s.home+`"}`)
	s.h.ReconcileShell()
	if code, _ := s.patch(term.ID, `{"pinned":true}`); code != 200 {
		t.Fatalf("pin a terminal: %d", code)
	}
	if got := s.tab(term.ID); got.PinnedCwd != s.home {
		t.Fatalf("home of a terminal is its shell's directory: %+v", got)
	}
	if code, _ := s.patch(term.ID, `{"pinned_cwd":"/tmp/elsewhere"}`); code != 200 {
		t.Fatal("rebookmark a terminal")
	}
	if code, _ := s.patch(term.ID, `{"pinned":false}`); code != 200 || s.tab(term.ID).PinnedCwd != "" {
		t.Fatal("unpin a terminal")
	}
}

func TestPinnedTerminalWithUnknownDirectoryNeedsPinnedCwdAndBookmarksSurviveReload(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	ws := h.workspace(t, "w")
	term, err := h.CreateTab(ws.ID, TabCreate{Kind: KindTerminal, TerminalID: "t9"})
	if err != nil {
		t.Fatal(err)
	}
	pin := true
	if _, err := h.PatchTab(term.ID, TabPatch{Pinned: &pin}); err == nil {
		t.Fatal("pinned a terminal whose directory is unknown")
	}
	cwd := "/home/dadi/Projects"
	if _, err := h.PatchTab(term.ID, TabPatch{Pinned: &pin, PinnedCwd: &cwd}); err != nil {
		t.Fatal(err)
	}
	file, _ := h.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a", Pinned: true})
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h2 := openHarness(t, dir, clock)
	for _, tab := range h2.Tree().Tabs {
		switch tab.ID {
		case term.ID:
			if !tab.Pinned || tab.PinnedCwd != cwd || tab.ExpiresAt != nil {
				t.Fatalf("%+v", tab)
			}
		case file.ID:
			if tab.PinnedPath != "/home/dadi/a" {
				t.Fatalf("%+v", tab)
			}
		}
	}
}

func TestFileTabLiveStateIsWrittenAtOnceAndEchoedWithItsWriter(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	file, _ := s.h.store.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a"})
	rev := s.h.store.Tree().Rev
	body := `{"path":"/home/dadi/docs/b.md","device":"thaali-1","view_state":{"mode":"edit","open_files":["/home/dadi/docs/b.md","/home/dadi/a"],"active":"/home/dadi/docs/b.md","expanded":["/home/dadi/docs"]}}`
	if code, got := s.patch(file.ID, body); code != 200 || got.Path != "/home/dadi/docs/b.md" || got.ViewState.Active != "/home/dadi/docs/b.md" {
		t.Fatalf("%d %+v", code, got)
	}
	if s.h.store.Tree().Rev != rev {
		t.Fatal("a live write bumped rev")
	}
	eventually(t, "echo with its writer", func() bool {
		e, ok := lastState(s, file.ID)
		return ok && e.Path == "/home/dadi/docs/b.md" && e.By == "thaali-1" && e.ViewState != nil && len(e.ViewState.OpenFiles) == 2
	})
	for _, bad := range []string{`{"path":"docs"}`, `{"view_state":{"open_files":["x"]}}`, `{"view_state":{"active":"/a"}}`, `{"path":"/a","pinned":true}`} {
		if code, _ := s.patch(file.ID, bad); code != 400 {
			t.Fatalf("%s: %d", bad, code)
		}
	}
}

func TestClosingIsDeviceSideAndReturningHomeIsAnExplicitPatch(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	file, _ := s.h.store.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a", Pinned: true})
	s.patch(file.ID, `{"path":"/home/dadi/elsewhere","view_state":{"mode":"edit"}}`)
	if rec := s.call("POST", "/web/tabs/"+file.ID+"/close", "", nil); rec.Code != 409 {
		t.Fatalf("Nas has no close for a file tab: %d", rec.Code)
	}
	if got := s.tab(file.ID); got.Path != "/home/dadi/elsewhere" || got.ViewState == nil {
		t.Fatalf("a refused close changed the tab: %+v", got)
	}
	if code, got := s.patch(file.ID, `{"home":true,"device":"thaali-1"}`); code != 200 || got.Path != "/home/dadi/a" || got.ViewState != nil {
		t.Fatalf("return home: %d %+v", code, got)
	}
	free, _ := s.h.store.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a"})
	if code, _ := s.patch(free.ID, `{"home":true}`); code != 409 {
		t.Fatalf("an unpinned tab has no home: %d", code)
	}
	if code, _ := s.patch(file.ID, `{"home":true,"path":"/x"}`); code != 400 {
		t.Fatalf("home with another field: %d", code)
	}
}

func TestTerminalReturnsHomeOnlyWhenIdleAndNothingKillsItButDeleteAndExpiry(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	term := s.createTerminal(ws.ID, `{"kind":"terminal","pinned":true,"cwd":"`+s.home+`"}`)
	if rec := s.call("POST", "/web/tabs/"+term.ID+"/close", "", nil); rec.Code != 409 || len(s.terms.killed) != 0 {
		t.Fatalf("close %d, killed %v", rec.Code, s.terms.killed)
	}
	if code, _ := s.patch(term.ID, `{"home":true}`); code != 200 || len(s.terms.changed) != 1 || s.terms.changed[0] != term.TerminalID+" "+s.home {
		t.Fatalf("%d %v", code, s.terms.changed)
	}
	s.terms.set(term.TerminalID, TerminalState{Busy: true, Cwd: "/drifted"})
	rec := s.call("PATCH", "/web/tabs/"+term.ID, `{"home":true}`, nil)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "terminal_busy") || len(s.terms.changed) != 1 {
		t.Fatalf("a busy shell is sent nothing: %d %s", rec.Code, rec.Body)
	}
}

func TestOpeningAGoneTerminalStartsAFreshShellAtItsHome(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	home := s.home
	term := s.createTerminal(ws.ID, `{"kind":"terminal","pinned":true,"cwd":"`+home+`"}`)
	old := term.TerminalID
	s.terms.mu.Lock()
	delete(s.terms.sessions, old)
	s.terms.mu.Unlock()
	s.h.ReconcileShell()
	if got := s.tab(term.ID); got.State != TabGone || got.PinnedCwd != home {
		t.Fatalf("a pinned terminal whose session ended stays: %+v", got)
	}
	if rec := s.call("POST", "/web/tabs/"+term.ID+"/opened", "", nil); rec.Code != 200 {
		t.Fatalf("opened %d %s", rec.Code, rec.Body)
	}
	got := s.tab(term.ID)
	if got.State != TabLive || got.TerminalID == old || got.LastOpenedAt == nil || s.terms.cwds[len(s.terms.cwds)-1] != home {
		t.Fatalf("opening starts a fresh shell at pinned_cwd: %+v %v", got, s.terms.cwds)
	}
}

func TestAnExpiredTerminalIsKilledEvenMidCommand(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	term := s.createTerminal(ws.ID, `{"kind":"terminal","cwd":"`+s.home+`"}`)
	s.terms.set(term.TerminalID, TerminalState{Busy: true, Cwd: s.home})
	s.h.ReconcileShell()
	s.h.clock.advance(37 * time.Hour)
	if err := s.h.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(s.terms.killed) != 1 || s.terms.killed[0] != term.TerminalID {
		t.Fatalf("killed %v", s.terms.killed)
	}
	if rec := s.call("GET", "/web/tabs/"+term.ID, "", nil); rec.Code != 404 || !strings.Contains(rec.Body.String(), "not_found") {
		t.Fatalf("the expired tab is gone: %d", rec.Code)
	}
}

func TestOpenedRestartsTheClockOfEveryPointerKind(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	file, _ := s.h.store.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a"})
	s.h.clock.advance(30 * time.Hour)
	var out Tab
	if rec := s.call("POST", "/web/tabs/"+file.ID+"/opened", "", &out); rec.Code != 200 || out.ExpiresAt == nil || !out.ExpiresAt.After(file.ExpiresAt.Add(29*time.Hour)) {
		t.Fatalf("%d %+v", rec.Code, out)
	}
	web, _ := s.h.store.CreateTab(ws.ID, TabCreate{URL: "https://a.example"})
	if rec := s.call("POST", "/web/tabs/"+web.ID+"/opened", "", nil); rec.Code != 409 {
		t.Fatalf("a box web tab is not opened by a device: %d", rec.Code)
	}
}

func TestATerminalTabKeepsOneHistoryAcrossShellsUntilTheTabIsDeletedOrExpires(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	a := s.createTerminal(ws.ID, `{"kind":"terminal","cwd":"`+s.home+`"}`)
	b := s.createTerminal(ws.ID, `{"kind":"terminal","pinned":true,"cwd":"`+s.home+`"}`)
	if got := s.terms.histories; len(got) != 2 || got[0] != a.ID || got[1] != b.ID || a.ID == b.ID {
		t.Fatalf("each shell keeps the history of its own tab: %v", got)
	}
	s.terms.mu.Lock()
	delete(s.terms.sessions, b.TerminalID)
	s.terms.mu.Unlock()
	s.h.ReconcileShell()
	if rec := s.call("POST", "/web/tabs/"+b.ID+"/opened", "", nil); rec.Code != 200 {
		t.Fatalf("opened %d %s", rec.Code, rec.Body)
	}
	if got := s.terms.histories; len(got) != 3 || got[2] != b.ID || len(s.terms.forgotten) != 0 {
		t.Fatalf("a restarted shell resumes its tab's history: %v forgot %v", got, s.terms.forgotten)
	}
	if rec := s.call("DELETE", "/web/tabs/"+b.ID, "", nil); rec.Code != 204 {
		t.Fatalf("delete %d %s", rec.Code, rec.Body)
	}
	if got := s.terms.forgotten; len(got) != 1 || got[0] != b.ID {
		t.Fatalf("deleting the tab resets its history: %v", got)
	}
	s.h.clock.advance(37 * time.Hour)
	if err := s.h.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := s.terms.forgotten; len(got) != 2 || got[1] != a.ID {
		t.Fatalf("an expired terminal's history goes with it: %v", got)
	}
}

func TestDeletingAWorkspaceEndsItsTerminalsAndTheirHistory(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	keep := s.h.workspace(t, "keep")
	a := s.createTerminal(ws.ID, `{"kind":"terminal","cwd":"`+s.home+`"}`)
	b := s.createTerminal(keep.ID, `{"kind":"terminal","cwd":"`+s.home+`"}`)
	if rec := s.call("DELETE", "/web/workspaces/"+ws.ID, "", nil); rec.Code != 200 {
		t.Fatalf("delete %d %s", rec.Code, rec.Body)
	}
	if len(s.terms.killed) != 1 || s.terms.killed[0] != a.TerminalID || len(s.terms.forgotten) != 1 || s.terms.forgotten[0] != a.ID {
		t.Fatalf("killed %v forgot %v; %s lives on", s.terms.killed, s.terms.forgotten, b.ID)
	}
}
