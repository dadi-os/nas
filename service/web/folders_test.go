package web

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

func (h *harness) folder(t *testing.T, ws, name string) Folder {
	t.Helper()
	f, _, err := h.CreateFolder(ws, FolderCreate{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSchema3TreeMigratesToFoldersAndKindsWithABackup(t *testing.T) {
	dir := t.TempDir()
	old := `{"schema":3,"rev":7,"workspaces":[{"id":"w-00000001","name":"Home","order":0,"created_at":"2026-12-16T12:00:00Z"}],` +
		`"tabs":[{"id":"t-00000001","workspace_id":"w-00000001","order":0,"pinned":false,"where":"box","state":"frozen","loading":false,"url":"https://a.example/","title":"A","snapshot_version":0,"can_back":false,"can_forward":false,"created_by":"user","created_at":"2026-12-16T12:00:00Z","last_used_at":"2026-12-16T12:00:00Z"}]}`
	path := filepath.Join(dir, "tree.json")
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	h := openHarness(t, dir, &fakeClock{t: time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)})
	tree := h.Tree()
	if tree.Rev != 7 || len(tree.Folders) != 0 || tree.Tabs[0].Kind != KindWeb || tree.Tabs[0].FolderID != "" {
		t.Fatalf("%+v", tree)
	}
	if kept, err := os.ReadFile(filepath.Join(dir, "tree.schema3.json")); err != nil || string(kept) != old {
		t.Fatalf("backup %q %v", kept, err)
	}
	if raw, _ := os.ReadFile(path); !strings.Contains(string(raw), `"schema": 4`) || !strings.Contains(string(raw), `"folders": []`) {
		t.Fatalf("not rewritten as schema 4: %s", raw)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tree.schema3.json"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	openHarness(t, dir, &fakeClock{t: time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)})
	if kept, _ := os.ReadFile(filepath.Join(dir, "tree.schema3.json")); string(kept) != "kept" {
		t.Fatal("the schema 3 backup was replaced")
	}
}

func TestFolderCrudAndIdempotentCreate(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	other := h.workspace(t, "o")
	a, made, err := h.CreateFolder(ws.ID, FolderCreate{ID: "f-00000001", Name: "A"})
	if err != nil || !made || a.Order != 0 {
		t.Fatalf("%+v %v %v", a, made, err)
	}
	again, made, err := h.CreateFolder(ws.ID, FolderCreate{ID: "f-00000001", Name: "A"})
	if err != nil || made || again != a {
		t.Fatalf("%+v %v %v", again, made, err)
	}
	if _, _, err := h.CreateFolder(other.ID, FolderCreate{ID: "f-00000001", Name: "A"}); err == nil {
		t.Fatal("same id in another workspace")
	} else {
		wantCode(t, err, http.StatusConflict, CodeFolderIDConflict)
	}
	b := h.folder(t, ws.ID, "B")
	first, _, _ := h.CreateFolder(ws.ID, FolderCreate{Name: "C", After: new(string)})
	if tree := h.Tree(); tree.Folders[0].ID != first.ID || tree.Folders[1].ID != a.ID || tree.Folders[2].ID != b.ID {
		t.Fatalf("%+v", tree.Folders)
	}
	order := 0
	if _, err := h.UpdateFolder(b.ID, FolderPatch{Order: &order}); err != nil {
		t.Fatal(err)
	}
	if tree := h.Tree(); tree.Folders[0].ID != b.ID {
		t.Fatalf("%+v", tree.Folders)
	}
	for _, bad := range []FolderCreate{{Name: ""}, {ID: "f-xyz", Name: "x"}} {
		if _, _, err := h.CreateFolder(ws.ID, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if err := h.DeleteFolder(b.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.DeleteFolder(b.ID); err == nil {
		t.Fatal("deleted twice")
	}
}

func TestNoOpFolderAndTabPatchesDoNotBumpRev(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	f := h.folder(t, ws.ID, "A")
	tab := h.tab(t, ws.ID, "https://a.example")
	rev := h.Tree().Rev
	name, zero := "A", 0
	if _, err := h.UpdateFolder(f.ID, FolderPatch{Name: &name, Order: &zero}); err != nil {
		t.Fatal(err)
	}
	empty := ""
	if _, err := h.PatchTab(tab.ID, TabPatch{FolderID: &empty}); err != nil {
		t.Fatal(err)
	}
	if got := h.Tree().Rev; got != rev {
		t.Fatalf("rev %d, want %d", got, rev)
	}
	if _, err := h.PatchTab(tab.ID, TabPatch{FolderID: &f.ID}); err != nil || h.Tree().Rev != rev+1 {
		t.Fatalf("move did not commit: %v", err)
	}
}

func TestTabsMoveBetweenFoldersAndOrderIsPerFolder(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	f1, f2 := h.folder(t, ws.ID, "one"), h.folder(t, ws.ID, "two")
	root := h.tab(t, ws.ID, "https://r.example")
	a, err := h.CreateTab(ws.ID, TabCreate{URL: "https://a.example", FolderID: f1.ID})
	if err != nil || a.FolderID != f1.ID || a.Order != 0 {
		t.Fatalf("%+v %v", a, err)
	}
	b, _ := h.CreateTab(ws.ID, TabCreate{URL: "https://b.example", FolderID: f1.ID})
	if b.Order != 1 || root.Order != 2 {
		t.Fatalf("orders %d %d", b.Order, root.Order)
	}
	moved, err := h.PatchTab(a.ID, TabPatch{FolderID: &f2.ID})
	if err != nil || moved.Tab.FolderID != f2.ID || moved.Tab.Order != 0 {
		t.Fatalf("%+v %v", moved, err)
	}
	for _, tab := range h.Tree().Tabs {
		if tab.ID == b.ID && tab.Order != 0 {
			t.Fatalf("old folder not renumbered: %+v", tab)
		}
	}
	if _, err := h.PatchTab(a.ID, TabPatch{FolderID: new(string)}); err != nil {
		t.Fatal(err)
	}
	ghost := "f-ffffffff"
	if _, err := h.PatchTab(a.ID, TabPatch{FolderID: &ghost}); err == nil {
		t.Fatal("moved into a folder that does not exist")
	}
	other := h.workspace(t, "o")
	foreign := h.folder(t, other.ID, "x")
	if _, err := h.PatchTab(a.ID, TabPatch{FolderID: &foreign.ID}); err == nil {
		t.Fatal("moved into another workspace's folder")
	}
	if _, err := h.CreateTab(ws.ID, TabCreate{URL: "https://c.example", FolderID: foreign.ID}); err == nil {
		t.Fatal("created in another workspace's folder")
	}
	err = h.DeleteFolder(f1.ID)
	wantCode(t, err, http.StatusConflict, CodeFolderNotEmpty)
	if len(h.Tree().Folders) != 3 {
		t.Fatal("a refused delete changed the tree")
	}
}

func TestTabKindValidation(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	f := h.folder(t, ws.ID, "f")
	file, err := h.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "file:///var/home/dadi/Projects/a.md", FolderID: f.ID, Title: "a.md",
		ViewState: &FileViewState{Mode: ModeEdit, Cursor: &Cursor{Line: 2, Col: 1}}})
	if err != nil || file.Kind != KindFile || file.Where != WhereBox || file.ExpiresAt == nil || file.LastOpenedAt == nil || file.URL != "" {
		t.Fatalf("%+v %v", file, err)
	}
	if _, err := h.CreateTab(ws.ID, TabCreate{Kind: KindTerminal, TerminalID: "term-1"}); err != nil {
		t.Fatal(err)
	}
	bad := map[string]TabCreate{
		"session kind removed":  {Kind: "session", FolderID: f.ID},
		"file needs path":       {Kind: KindFile},
		"file with url":         {Kind: KindFile, Path: "/a", URL: "https://a.example"},
		"file local":            {Kind: KindFile, Path: "/a", Where: WhereLocal},
		"file with terminal id": {Kind: KindFile, Path: "/a", TerminalID: "t"},
		"relative path":         {Kind: KindFile, Path: "a.md"},
		"bad mode":              {Kind: KindFile, Path: "/a", ViewState: &FileViewState{Mode: "x"}},
		"terminal needs id":     {Kind: KindTerminal},
		"unknown kind":          {Kind: "tv"},
		"web with path":         {URL: "https://a.example", Path: "/a"},
		"web needs url":         {Kind: KindWeb},
	}
	for name, req := range bad {
		if _, err := h.CreateTab(ws.ID, req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	agentWS, err := h.EnsureAgentWorkspace("x", "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.CreateTab(agentWS, TabCreate{Kind: KindFile, Path: "/a"}); err == nil {
		t.Error("a file tab in an agent workspace")
	}
	if _, _, err := h.CreateFolder(agentWS, FolderCreate{Name: "n"}); err == nil {
		t.Error("a folder in an agent workspace")
	}
	// No non-web tab changes workspace.
	dest := h.workspace(t, "d").ID
	if _, err := h.PatchTab(file.ID, TabPatch{WorkspaceID: &dest}); err == nil {
		t.Error("file tab changed workspace")
	}
	// The same client id returns the tab that exists.
	req := TabCreate{ID: "t-0000abcd", Kind: KindFile, Path: "/b"}
	first, made, err := h.CreateTabOnce(ws.ID, req, "user")
	again, madeAgain, err2 := h.CreateTabOnce(ws.ID, req, "user")
	if err != nil || err2 != nil || !made || madeAgain || first.ID != again.ID {
		t.Fatalf("%v %v %v %v", err, err2, made, madeAgain)
	}
}

func TestPointerTabsSurviveARestartAndExpireLikeLocalTabs(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	ws := h.workspace(t, "w")
	f := h.folder(t, ws.ID, "f")
	if _, err := h.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/a", FolderID: f.ID}); err != nil {
		t.Fatal(err)
	}
	web := h.tab(t, ws.ID, "https://a.example")
	clock.t = clock.t.Add(40 * time.Hour)
	gone, err := h.Sweep()
	if err != nil || len(gone) != 2 {
		t.Fatalf("an unpinned file tab expires with the web tab: %v %v", gone, err)
	}
	_ = web
	pinned := true
	kept, err := h.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/b", Pinned: pinned, FolderID: f.ID})
	if err != nil || kept.PinnedPath != "/b" {
		t.Fatalf("%+v %v", kept, err)
	}
	clock.t = clock.t.Add(400 * time.Hour)
	if gone, _ := h.Sweep(); len(gone) != 0 {
		t.Fatalf("a pinned file tab expired: %v", gone)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h2 := openHarness(t, dir, clock)
	if tree := h2.Tree(); len(tree.Tabs) != 1 || tree.Tabs[0].Kind != KindFile || tree.Tabs[0].FolderID != f.ID || tree.Tabs[0].PinnedPath != "/b" {
		t.Fatalf("%+v", tree)
	}
}

func TestDeletingAWorkspaceDropsItsFolders(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	h.folder(t, ws.ID, "f")
	if err := h.DeleteWorkspace(ws.ID); err != nil {
		t.Fatal(err)
	}
	if len(h.Tree().Folders) != 0 {
		t.Fatal("folders outlived their workspace")
	}
}

func TestFolderAndKindRoutes(t *testing.T) {
	a := newAPI(t)
	var created WorkspaceCreated
	a.call("POST", "/web/workspaces", `{"name":"W"}`, &created)
	ws := created.Workspace.ID
	var f Folder
	if rec := a.call("POST", "/web/workspaces/"+ws+"/folders", `{"id":"f-0000000a","name":"Code"}`, &f); rec.Code != 201 || f.Order != 0 {
		t.Fatalf("%d %+v", rec.Code, f)
	}
	if rec := a.call("POST", "/web/workspaces/"+ws+"/folders", `{"id":"f-0000000a","name":"Code"}`, &f); rec.Code != 200 {
		t.Fatalf("repeat create: %d", rec.Code)
	}
	a.expectError("POST", "/web/workspaces/"+ws+"/folders", `{"name":"x","parent_id":"f-0000000a"}`, 400, CodeInvalidRequest)
	var tab Tab
	if rec := a.call("POST", "/web/workspaces/"+ws+"/tabs", `{"kind":"file","path":"file:///var/home/dadi/Projects/a.go","folder_id":"f-0000000a"}`, &tab); rec.Code != 201 || tab.Kind != KindFile {
		t.Fatalf("%d %+v", rec.Code, tab)
	}
	a.expectError("POST", "/web/tabs/"+tab.ID+"/navigate", `{"url":"https://a.example/"}`, 409, CodeTabNotWeb)
	a.expectError("POST", "/web/tabs/"+tab.ID+"/freeze", ``, 409, CodeTabNotWeb)
	a.expectError("DELETE", "/web/folders/f-0000000a", ``, 409, CodeFolderNotEmpty)
	var patched TabPatched
	if rec := a.call("PATCH", "/web/tabs/"+tab.ID, `{"folder_id":""}`, &patched); rec.Code != 200 || patched.Tab.FolderID != "" {
		t.Fatalf("%d %+v", rec.Code, patched)
	}
	var got Folder
	if rec := a.call("PATCH", "/web/folders/f-0000000a", `{"name":"Src"}`, &got); rec.Code != 200 || got.Name != "Src" {
		t.Fatalf("%d %+v", rec.Code, got)
	}
	if rec := a.call("DELETE", "/web/folders/f-0000000a", ``, nil); rec.Code != 204 {
		t.Fatalf("%d", rec.Code)
	}
	a.expectError("PATCH", "/web/folders/f-0000000a", `{"name":"x"}`, 404, CodeNotFound)
	var agent WorkspaceCreated
	_ = agent
}

func TestDamagedSchema4TreesAreRefused(t *testing.T) {
	good := `"workspaces":[{"id":"w-00000001","name":"A","order":0,"created_at":"2026-12-16T12:00:00Z"}]`
	tab := func(extra string) string {
		return `{"id":"t-00000001","workspace_id":"w-00000001","order":0,"pinned":false,"where":"box","state":"frozen","loading":false,"url":"","title":"","snapshot_version":0,"can_back":false,"can_forward":false,"created_by":"user","created_at":"2026-12-16T12:00:00Z","last_used_at":"2026-12-16T12:00:00Z"` + extra + `}`
	}
	folder := `{"id":"f-00000001","workspace_id":"w-00000001","name":"F","order":0}`
	cases := map[string]string{
		"dangling folder":                    `{"schema":4,"rev":0,` + good + `,"folders":[],"tabs":[` + tab(`,"kind":"file","path":"/a","folder_id":"f-00000001"`) + `]}`,
		"removed session kind":               `{"schema":4,"rev":0,` + good + `,"folders":[],"tabs":[` + tab(`,"kind":"session"`) + `]}`,
		"duplicate folder order":             `{"schema":4,"rev":0,` + good + `,"folders":[` + folder + `,` + strings.Replace(strings.Replace(folder, "f-00000001", "f-00000002", 1), `"F"`, `"G"`, 1) + `],"tabs":[]}`,
		"folder and root tab share an order": `{"schema":4,"rev":0,` + good + `,"folders":[` + folder + `],"tabs":[` + tab("") + `]}`,
		"web with path":                      `{"schema":4,"rev":0,` + good + `,"folders":[],"tabs":[` + tab(`,"path":"/a"`) + `]}`,
		"unknown tab field":                  `{"schema":4,"rev":0,` + good + `,"folders":[],"tabs":[` + tab(`,"nope":1`) + `]}`,
		"unknown folder field":               `{"schema":4,"rev":0,` + good + `,"folders":[{"id":"f-00000001","workspace_id":"w-00000001","name":"F","order":0,"parent_id":"x"}],"tabs":[]}`,
	}
	for name, raw := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "tree.json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(Options{Dir: dir, Profiles: NewDirProfiles(filepath.Join(dir, "profiles")), Sink: &recordingSink{}, Now: time.Now}); err == nil {
			t.Errorf("%s: opened", name)
		}
		if after, _ := os.ReadFile(filepath.Join(dir, "tree.json")); string(after) != raw {
			t.Errorf("%s: damaged tree was rewritten", name)
		}
	}
}

func TestFailedWriteLeavesFoldersAsTheyWere(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	rev := h.Tree().Rev
	if err := os.Chmod(h.dir, 0o500); err != nil {
		t.Skip("cannot make the directory read-only")
	}
	defer os.Chmod(h.dir, 0o700)
	if f, err := os.CreateTemp(h.dir, "probe"); err == nil {
		f.Close()
		t.Skip("directory permissions are not enforced here")
	}
	_, _, err := h.CreateFolder(ws.ID, FolderCreate{Name: "f"})
	wantCode(t, err, http.StatusInternalServerError, CodeInternal)
	if tree := h.Tree(); tree.Rev != rev || len(tree.Folders) != 0 {
		t.Fatalf("%+v", tree)
	}
}

func order(t *testing.T, h *harness, ws string) []string {
	t.Helper()
	type entry struct {
		id     string
		pinned bool
		order  int
	}
	var all []entry
	tree := h.Tree()
	for _, f := range tree.Folders {
		if f.WorkspaceID == ws {
			all = append(all, entry{f.ID, f.Pinned, f.Order})
		}
	}
	for _, tab := range tree.Tabs {
		if tab.WorkspaceID == ws && tab.FolderID == "" {
			all = append(all, entry{tab.ID, tab.Pinned, tab.Order})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].pinned != all[j].pinned {
			return all[i].pinned
		}
		return all[i].order < all[j].order
	})
	var out []string
	for _, e := range all {
		out = append(out, e.id)
	}
	return out
}

func TestFoldersAndRootTabsShareOneOrderPerTier(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	a := h.tab(t, ws.ID, "https://a.example")
	f, _, err := h.CreateFolder(ws.ID, FolderCreate{Name: "f", After: &a.ID})
	if err != nil || f.Order != 1 || f.Pinned {
		t.Fatalf("%+v %v", f, err)
	}
	b, err := h.CreateTab(ws.ID, TabCreate{URL: "https://b.example", After: &f.ID})
	if err != nil || b.Order != 2 {
		t.Fatalf("a tab after a folder: %+v %v", b, err)
	}
	if got := order(t, h, ws.ID); !slices.Equal(got, []string{a.ID, f.ID, b.ID}) {
		t.Fatalf("order %v", got)
	}
	pf, _, err := h.CreateFolder(ws.ID, FolderCreate{Name: "p", Pinned: true})
	if err != nil || !pf.Pinned || pf.Order != 0 {
		t.Fatalf("%+v %v", pf, err)
	}
	pinned := true
	if _, err := h.UpdateFolder(f.ID, FolderPatch{Pinned: &pinned, After: &pf.ID}); err != nil {
		t.Fatal(err)
	}
	if got := order(t, h, ws.ID); !slices.Equal(got, []string{pf.ID, f.ID, a.ID, b.ID}) {
		t.Fatalf("pinning a folder after a pinned folder: %v", got)
	}
	if _, err := h.PatchTab(b.ID, TabPatch{Pinned: &pinned, After: &pf.ID}); err != nil {
		t.Fatal(err)
	}
	if got := order(t, h, ws.ID); !slices.Equal(got, []string{pf.ID, b.ID, f.ID, a.ID}) {
		t.Fatalf("pinning a tab after a pinned folder: %v", got)
	}
	unpinned := false
	if _, err := h.UpdateFolder(f.ID, FolderPatch{Pinned: &unpinned}); err != nil {
		t.Fatal(err)
	}
	if got := order(t, h, ws.ID); !slices.Equal(got, []string{pf.ID, b.ID, f.ID, a.ID}) {
		t.Fatalf("unpinning a folder puts it first among the unpinned: %v", got)
	}
	if _, err := h.UpdateFolder(f.ID, FolderPatch{After: &b.ID}); err != nil {
		wantCode(t, err, http.StatusBadRequest, CodeInvalidRequest)
	} else {
		t.Fatal("a pinned tab is not a sibling of an unpinned folder")
	}
	if _, err := h.UpdateFolder(f.ID, FolderPatch{After: &a.ID, Order: new(int)}); err == nil {
		t.Fatal("order and after together")
	}
}

func TestTabsInAFolderAreOneListWhateverTheirPinnedFlag(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	f := h.folder(t, ws.ID, "f")
	a, _ := h.CreateTab(ws.ID, TabCreate{URL: "https://a.example", FolderID: f.ID})
	b, _ := h.CreateTab(ws.ID, TabCreate{URL: "https://b.example", FolderID: f.ID})
	pinned := true
	got, err := h.PatchTab(b.ID, TabPatch{Pinned: &pinned})
	if err != nil || !got.Tab.Pinned || got.Tab.Order != 1 || got.Tab.PinnedURL == "" {
		t.Fatalf("pinning in a folder moves nothing: %+v %v", got, err)
	}
	if tab, _ := h.PatchTab(a.ID, TabPatch{After: &b.ID, FolderID: &f.ID}); tab.Tab.Order != 1 {
		t.Fatalf("a pinned tab in a folder is a sibling like any other: %+v", tab)
	}
	tree := h.Tree()
	var inFolder []string
	for _, tab := range tree.Tabs {
		if tab.FolderID == f.ID {
			inFolder = append(inFolder, tab.ID)
		}
	}
	if !slices.Equal(inFolder, []string{b.ID, a.ID}) {
		t.Fatalf("tree order inside a folder %v", inFolder)
	}
	out := ""
	if moved, err := h.PatchTab(b.ID, TabPatch{FolderID: &out}); err != nil || moved.Tab.Order != 0 || !moved.Tab.Pinned {
		t.Fatalf("a pinned tab leaving a folder lands in the pinned tier: %+v %v", moved, err)
	}
}
