package web

import (
	"reflect"
	"testing"
)

// patchClient applies patch events by the documented rule and says when it must refetch.
type patchClient struct {
	rev        int64
	part       int
	workspaces map[string]Workspace
	folders    map[string]Folder
	tabs       map[string]Tab
	refetch    bool
}

func newPatchClient(tree Tree) *patchClient {
	c := &patchClient{rev: tree.Rev, workspaces: map[string]Workspace{}, folders: map[string]Folder{}, tabs: map[string]Tab{}}
	for _, w := range tree.Workspaces {
		c.workspaces[w.ID] = w
	}
	for _, f := range tree.Folders {
		c.folders[f.ID] = f
	}
	for _, tab := range tree.Tabs {
		c.tabs[tab.ID] = tab
	}
	return c
}

func (c *patchClient) apply(e patchEvent) {
	h := e.header()
	next := (h.Part == 1 && h.Rev == c.rev+1) || (h.Part == c.part+1 && c.part > 0 && h.Rev == c.rev+1)
	if !next {
		c.refetch = true
		return
	}
	switch e := e.(type) {
	case *WorkspaceUpsertEvent:
		c.workspaces[e.Workspace.ID] = e.Workspace
	case *FolderUpsertEvent:
		c.folders[e.Folder.ID] = e.Folder
	case *TabUpsertEvent:
		c.tabs[e.Tab.ID] = e.Tab
	case *RemoveEvent:
		switch e.Type {
		case EventTabRemove:
			delete(c.tabs, e.ID)
		case EventFolderRemove:
			delete(c.folders, e.ID)
		case EventWorkspaceRemove:
			delete(c.workspaces, e.ID)
		}
	}
	c.part = h.Part
	if h.Part == h.Parts {
		c.rev, c.part = h.Rev, 0
	}
}

func (c *patchClient) matches(tree Tree) bool {
	want := newPatchClient(tree)
	return c.rev == tree.Rev && reflect.DeepEqual(c.workspaces, want.workspaces) && reflect.DeepEqual(c.folders, want.folders) && reflect.DeepEqual(c.tabs, want.tabs)
}

func (h *harness) patches() []patchEvent {
	h.sink.mu.Lock()
	defer h.sink.mu.Unlock()
	var out []patchEvent
	for _, e := range h.sink.events {
		if p, ok := e.(patchEvent); ok {
			out = append(out, p)
		}
	}
	return out
}

func TestPatchEventsReproduceEveryKindOfCommit(t *testing.T) {
	h := newHarness(t)
	client := newPatchClient(h.Tree())
	step := func(name string) {
		t.Helper()
		for _, e := range h.patches() {
			client.apply(e)
		}
		h.sink.events = nil
		if client.refetch || !client.matches(h.Tree()) {
			t.Fatalf("%s: client rev %d refetch %v, tree rev %d", name, client.rev, client.refetch, h.Tree().Rev)
		}
	}
	ws := h.workspace(t, "w")
	step("create workspace")
	f := h.folder(t, ws.ID, "f")
	step("create folder")
	a := h.tab(t, ws.ID, "https://a.example/")
	b := h.tab(t, ws.ID, "https://b.example/")
	c := h.tab(t, ws.ID, "https://c.example/")
	step("create tabs")
	if _, err := h.PatchTab(c.ID, TabPatch{After: new(string)}); err != nil {
		t.Fatal(err)
	}
	step("reorder")
	if _, err := h.PatchTab(a.ID, TabPatch{FolderID: &f.ID}); err != nil {
		t.Fatal(err)
	}
	step("move into a folder")
	if _, err := h.UpdateFolder(f.ID, FolderPatch{Name: strPtr("renamed")}); err != nil {
		t.Fatal(err)
	}
	step("rename folder")
	if _, err := h.UpdateWorkspace(ws.ID, WorkspacePatch{Name: strPtr("renamed")}); err != nil {
		t.Fatal(err)
	}
	step("rename workspace")
	if _, err := h.PatchTab(b.ID, TabPatch{Pinned: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	step("pin")
	if err := h.DeleteTab(a.ID); err != nil {
		t.Fatal(err)
	}
	step("delete tab")
	if err := h.DeleteFolder(f.ID); err != nil {
		t.Fatal(err)
	}
	step("delete folder")
	if err := h.DeleteWorkspace(ws.ID); err != nil {
		t.Fatal(err)
	}
	step("delete workspace")
}

func TestPatchEventsOfOneCommitAreNumberedInApplyOrder(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	f := h.folder(t, ws.ID, "f")
	if _, err := h.CreateTab(ws.ID, TabCreate{URL: "https://a.example/", Pinned: true}); err != nil {
		t.Fatal(err)
	}
	h.sink.events = nil
	if err := h.DeleteFolder(f.ID); err != nil {
		t.Fatal(err)
	}
	events := h.patches()
	if len(events) != 2 || events[0].header().Type != EventTabUpsert || events[1].header().Type != EventFolderRemove || events[1].header().Part != 2 || events[1].header().Parts != 2 || events[1].header().Rev != h.Tree().Rev {
		t.Fatalf("a removed folder renumbers the root tab behind it: %+v", events)
	}
	h.sink.events = nil
	if err := h.DeleteWorkspace(ws.ID); err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, e := range h.patches() {
		types = append(types, e.header().Type)
	}
	if !reflect.DeepEqual(types, []string{EventTabRemove, EventWorkspaceRemove}) {
		t.Fatalf("%v", types)
	}
}

func TestADroppedPatchMakesTheClientRefetch(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	client := newPatchClient(h.Tree())
	h.sink.events = nil
	h.tab(t, ws.ID, "https://a.example/")
	h.tab(t, ws.ID, "https://b.example/")
	events := h.patches()
	if len(events) < 2 {
		t.Fatalf("%d patches", len(events))
	}
	client.apply(events[1])
	if !client.refetch {
		t.Fatal("a client that missed the first commit applied the second")
	}
}

func TestACommitOfManyEntitiesSendsNoPatches(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	for i := 0; i < maxPatchEvents+1; i++ {
		h.tab(t, ws.ID, "https://a.example/")
	}
	h.sink.events = nil
	if err := h.DeleteWorkspace(ws.ID); err != nil {
		t.Fatal(err)
	}
	if got := h.patches(); len(got) != 0 {
		t.Fatalf("%d patches for a wide commit", len(got))
	}
	if len(h.sink.changed) == 0 || h.sink.changed[len(h.sink.changed)-1] != h.Tree().Rev {
		t.Fatal("web_changed is the only signal of a wide commit")
	}
}

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

func TestPinningByEnteringAFolderIsOneTabUpsert(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	f := h.folder(t, ws.ID, "f")
	tab := h.tab(t, ws.ID, "https://a.example/")
	h.sink.events = nil
	if _, err := h.PatchTab(tab.ID, TabPatch{FolderID: &f.ID}); err != nil {
		t.Fatal(err)
	}
	events := h.patches()
	if len(events) != 1 || events[0].header().Type != EventTabUpsert {
		t.Fatalf("%+v", events)
	}
	up, ok := events[0].(*TabUpsertEvent)
	if !ok || !up.Tab.Pinned || up.Tab.FolderID != f.ID || up.Tab.PinnedURL != "https://a.example/" {
		t.Fatalf("%+v", events[0])
	}
}
