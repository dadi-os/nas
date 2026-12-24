package web

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTreeWithoutVersionIsTheSchema3ShapeAndV4IsFull(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	other := s.h.workspace(t, "x")
	folder, _, _ := s.h.store.CreateFolder(ws.ID, FolderCreate{Name: "f"})
	root, err := s.h.store.CreateTabBy(ws.ID, TabCreate{URL: "https://root.example/"}, "user")
	if err != nil {
		t.Fatal(err)
	}
	inFolder, err := s.h.store.CreateTabBy(ws.ID, TabCreate{URL: "https://folder.example/", FolderID: folder.ID}, "user")
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := s.h.store.CreateTabBy(ws.ID, TabCreate{URL: "https://pin.example/", Pinned: true}, "user")
	if err != nil {
		t.Fatal(err)
	}
	s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	if _, err := s.h.store.CreateTabBy(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a.md", FolderID: folder.ID}, "user"); err != nil {
		t.Fatal(err)
	}
	agentTerminalTab(t, s, "researcher", "t-0000abcd", "t5")

	var old map[string]json.RawMessage
	if rec := s.call("GET", "/web/tree", "", &old); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if _, ok := old["folders"]; ok {
		t.Fatal("the schema 3 tree has folders")
	}
	var tree TreeSchema3
	if rec := s.call("GET", "/web/tree", "", &tree); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	var ids []string
	for _, tab := range tree.Tabs {
		if tab.Kind != "" || tab.FolderID != "" || tab.TerminalID != "" || tab.Path != "" || tab.URL == "" {
			t.Fatalf("not a schema 3 tab: %+v", tab)
		}
		ids = append(ids, tab.ID)
	}
	if want := []string{pinned.ID, root.ID, inFolder.ID}; strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("tabs %v, want %v", ids, want)
	}
	if tree.Tabs[0].Order != 0 || tree.Tabs[1].Order != 0 || tree.Tabs[2].Order != 1 {
		t.Fatalf("orders %d %d %d", tree.Tabs[0].Order, tree.Tabs[1].Order, tree.Tabs[2].Order)
	}
	if len(tree.Workspaces) != 3 || tree.Workspaces[0].ID != ws.ID || tree.Workspaces[1].ID != other.ID {
		t.Fatalf("workspaces %+v", tree.Workspaces)
	}
	if agent := tree.Workspaces[2]; agent.Owner == nil || agent.Live == nil || *agent.Live {
		t.Fatalf("an agent workspace holding only a terminal is not live in the schema 3 tree: %+v", agent)
	}

	var full Tree
	if rec := s.call("GET", "/web/tree?v=4", "", &full); rec.Code != 200 || len(full.Folders) != 1 || len(full.Tabs) != 6 || full.Rev != tree.Rev {
		t.Fatalf("%d folders %d tabs %d rev %d/%d", rec.Code, len(full.Folders), len(full.Tabs), full.Rev, tree.Rev)
	}
	if !*full.Workspaces[2].Live {
		t.Fatal("v=4 changed live")
	}
	s.expectError("GET", "/web/tree?v=5", "", 400, CodeInvalidRequest)
}

func TestTabStateOfANonWebTabCarriesItsKind(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	term := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	web, err := s.h.store.CreateTabBy(ws.ID, TabCreate{URL: "https://a.example/"}, "user")
	if err != nil {
		t.Fatal(err)
	}
	s.h.ReconcileShell()
	eventually(t, "terminal state", func() bool {
		e, ok := lastState(s, term.ID)
		return ok && e.Kind == KindTerminal && V4Only(e)
	})
	title := "x"
	if err := s.h.store.UpdateTab(web.ID, TabUpdate{Title: &title}); err != nil {
		t.Fatal(err)
	}
	if e, ok := lastState(s, web.ID); !ok || e.Kind != "" || V4Only(e) {
		t.Fatalf("%+v", e)
	}
}

func TestFileTabViewStatePatchIsPublishedWithoutANewRev(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	file, err := s.h.store.CreateTabBy(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a.md"}, "user")
	if err != nil {
		t.Fatal(err)
	}
	web, err := s.h.store.CreateTabBy(ws.ID, TabCreate{URL: "https://a.example/"}, "user")
	if err != nil {
		t.Fatal(err)
	}
	rev := s.h.store.Tree().Rev
	body := `{"view_state":{"scroll":{"x":0,"y":480},"cursor":{"line":12,"col":4},"mode":"edit"}}`
	var patched TabPatched
	if rec := s.call("PATCH", "/web/tabs/"+file.ID, body, &patched); rec.Code != 200 || patched.Tab.ViewState == nil || patched.Tab.ViewState.Mode != ModeEdit || patched.Tab.ViewState.Cursor.Line != 12 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := s.h.store.Tree().Rev; got != rev {
		t.Fatalf("rev %d, was %d", got, rev)
	}
	if e, ok := lastState(s, file.ID); !ok || e.Kind != KindFile || e.ViewState == nil || e.ViewState.Scroll.Y != 480 {
		t.Fatalf("%+v", e)
	}
	if got := s.tab(file.ID); got.ViewState == nil || got.ViewState.Mode != ModeEdit {
		t.Fatalf("%+v", got)
	}
	s.expectError("PATCH", "/web/tabs/"+file.ID, `{"view_state":{"mode":"x"}}`, 400, CodeInvalidRequest)
	s.expectError("PATCH", "/web/tabs/"+file.ID, `{"view_state":{"mode":"view"},"title":"t"}`, 400, CodeInvalidRequest)
	s.expectError("PATCH", "/web/tabs/"+web.ID, body, 400, CodeInvalidRequest)
}

func TestSchema3RenumbersRootTabsThatShareAnOrderWithFolders(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	a := h.tab(t, ws.ID, "https://a.example")
	f, _, _ := h.CreateFolder(ws.ID, FolderCreate{Name: "f", After: &a.ID})
	b, _ := h.CreateTab(ws.ID, TabCreate{URL: "https://b.example", After: &f.ID})
	inside, _ := h.CreateTab(ws.ID, TabCreate{URL: "https://c.example", FolderID: f.ID})
	pf, _, _ := h.CreateFolder(ws.ID, FolderCreate{Name: "p", Pinned: true})
	pinned, _ := h.CreateTab(ws.ID, TabCreate{URL: "https://p.example", Pinned: true, After: &pf.ID})
	old := h.Tree().Schema3()
	got := map[string]int{}
	for _, tab := range old.Tabs {
		got[tab.ID] = tab.Order
	}
	want := map[string]int{pinned.ID: 0, a.ID: 0, b.ID: 1, inside.ID: 2}
	if len(got) != len(want) {
		t.Fatalf("tabs %v", got)
	}
	for id, order := range want {
		if got[id] != order {
			t.Fatalf("orders %v, want %v", got, want)
		}
	}
}
