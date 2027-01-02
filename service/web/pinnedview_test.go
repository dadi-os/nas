package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAPinKeepsTheViewItsFileTabWasInAndHomeReturnsToIt(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	file, err := s.h.store.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/notes.md"})
	if err != nil {
		t.Fatal(err)
	}
	if file.PinnedView != "" {
		t.Fatalf("an unpinned tab has no pinned view: %+v", file)
	}
	if code, _ := s.patch(file.ID, `{"pinned_view":"view"}`); code != 409 {
		t.Fatalf("a pinned view on an unpinned tab: %d", code)
	}
	if code, _ := s.patch(file.ID, `{"view_state":{"mode":"view","scroll":{"x":0,"y":40}},"device":"d1"}`); code != 200 {
		t.Fatalf("view state: %d", code)
	}
	code, pinned := s.patch(file.ID, `{"pinned":true}`)
	if code != 200 || pinned.PinnedView != ModeView || pinned.PinnedPath != "/home/dadi/notes.md" {
		t.Fatalf("a pin takes the view the tab is in: %d %+v", code, pinned)
	}

	// Switching the view afterwards drifts the tab, not its pin.
	if code, drifted := s.patch(file.ID, `{"path":"/home/dadi/other.md","view_state":{"mode":"edit"},"device":"d1"}`); code != 200 || drifted.PinnedView != ModeView || drifted.ViewState.Mode != ModeEdit {
		t.Fatalf("drift: %d %+v", code, drifted)
	}
	code, home := s.patch(file.ID, `{"home":true,"device":"d1"}`)
	if code != 200 || home.Path != "/home/dadi/notes.md" || home.ViewState == nil || home.ViewState.Mode != ModeView || home.ViewState.Scroll != nil {
		t.Fatalf("home returns to the pinned view and nothing else of the view state: %d %+v %+v", code, home, home.ViewState)
	}

	// Update pinned tab: the bookmark moved with no view named takes the view the tab is in; a named one wins.
	if code, _ := s.patch(file.ID, `{"path":"/home/dadi/other.md","view_state":{"mode":"edit"},"device":"d1"}`); code != 200 {
		t.Fatal("drift again")
	}
	if code, re := s.patch(file.ID, `{"pinned_path":"/home/dadi/other.md"}`); code != 200 || re.PinnedView != ModeEdit {
		t.Fatalf("rebookmark takes the view: %d %+v", code, re)
	}
	if code, undone := s.patch(file.ID, `{"pinned_path":"/home/dadi/notes.md","pinned_view":"view"}`); code != 200 || undone.PinnedView != ModeView || undone.PinnedPath != "/home/dadi/notes.md" {
		t.Fatalf("a named view with the bookmark: %d %+v", code, undone)
	}
	if code, alone := s.patch(file.ID, `{"pinned_view":"edit"}`); code != 200 || alone.PinnedView != ModeEdit || alone.PinnedPath != "/home/dadi/notes.md" {
		t.Fatalf("the view alone: %d %+v", code, alone)
	}
	rev := s.h.store.Tree().Rev
	if code, _ := s.patch(file.ID, `{"pinned_view":"edit"}`); code != 200 || s.h.store.Tree().Rev != rev {
		t.Fatalf("the same view again changes nothing: %d rev %d -> %d", code, rev, s.h.store.Tree().Rev)
	}
	if code, home := s.patch(file.ID, `{"home":true}`); code != 200 || home.ViewState != nil {
		t.Fatalf("home in the text view clears the view state, as it always did: %d %+v", code, home.ViewState)
	}

	for _, bad := range []string{`{"pinned_view":"diff"}`, `{"pinned_view":""}`, `{"pinned_view":"view","view_state":{"mode":"view"}}`, `{"pinned_view":"view","home":true}`} {
		if code, _ := s.patch(file.ID, bad); code != 400 {
			t.Fatalf("%s: %d", bad, code)
		}
	}
	if code, un := s.patch(file.ID, `{"pinned":false}`); code != 200 || un.PinnedView != "" {
		t.Fatalf("unpin clears the pinned view: %d %+v", code, un)
	}
	if code, both := s.patch(file.ID, `{"pinned":true,"pinned_view":"view"}`); code != 200 || both.PinnedView != ModeView {
		t.Fatalf("pin with a named view: %d %+v", code, both)
	}

	web, err := s.h.store.CreateTab(ws.ID, TabCreate{URL: "https://a.example/", Pinned: true})
	if err != nil {
		t.Fatal(err)
	}
	if web.PinnedView != "" {
		t.Fatalf("a web tab has no pinned view: %+v", web)
	}
	if code, _ := s.patch(web.ID, `{"pinned_view":"view"}`); code != 400 {
		t.Fatalf("a pinned view on a web tab: %d", code)
	}
}

func TestPinnedViewSurvivesReloadAndAnOlderTreeReadsAsText(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	ws := h.workspace(t, "w")
	rendered, err := h.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a.md", Pinned: true, ViewState: &FileViewState{Mode: ModeView}})
	if err != nil || rendered.PinnedView != ModeView {
		t.Fatalf("a tab made pinned takes the view it is made in: %v %+v", err, rendered)
	}
	text, err := h.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/b.go", Pinned: true})
	if err != nil || text.PinnedView != ModeEdit {
		t.Fatalf("a pinned file tab always has a pinned view: %v %+v", err, text)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	// The tree as a Nas before pinned_view wrote it: the same tabs without the key.
	path := filepath.Join(dir, "tree.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), `"pinned_view"`) != 2 {
		t.Fatalf("the pinned views were not stored: %s", raw)
	}
	var older []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, `"pinned_view": "edit"`) {
			older = append(older, line)
		}
	}
	if strings.Count(strings.Join(older, "\n"), `"pinned_view"`) != 1 {
		t.Fatalf("the text pin's view was not taken out of the stored tree: %s", raw)
	}
	if err := os.WriteFile(path, []byte(strings.Join(older, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}

	h2 := openHarness(t, dir, clock)
	for _, tab := range h2.Tree().Tabs {
		switch tab.ID {
		case rendered.ID:
			if tab.PinnedView != ModeView {
				t.Fatalf("the rendered pin after a reload: %+v", tab)
			}
		case text.ID:
			if tab.PinnedView != ModeEdit {
				t.Fatalf("a pin from before pinned_view reads as text: %+v", tab)
			}
		}
	}
}
