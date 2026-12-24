package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const treeWithFavorites = `{"schema":3,"rev":7,"workspaces":[{"id":"w-00000001","name":"Home","order":0,"created_at":"2026-12-16T12:00:00Z"}],"favorites":["t-00000002"],` +
	`"tabs":[` +
	`{"id":"t-00000001","workspace_id":"w-00000001","order":0,"pinned":false,"favorite":false,"where":"box","state":"frozen","loading":false,"url":"https://a.example/","title":"A","snapshot_version":0,"can_back":false,"can_forward":false,"created_by":"user","created_at":"2026-12-16T12:00:00Z","last_used_at":"2026-12-16T12:00:00Z"},` +
	`{"id":"t-00000002","workspace_id":"w-00000001","order":0,"pinned":true,"favorite":true,"where":"box","state":"frozen","loading":false,"url":"https://b.example/","title":"B","snapshot_version":0,"can_back":false,"can_forward":false,"created_by":"user","created_at":"2026-12-16T12:00:00Z","last_used_at":"2026-12-16T12:00:00Z"}]}`

func TestATreeWithFavoritesLoadsKeepsItsBackupAndDropsThem(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tree.json"), []byte(treeWithFavorites), 0o600); err != nil {
		t.Fatal(err)
	}
	h := openHarness(t, dir, &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)})
	pinned := map[string]bool{}
	for _, tab := range h.Tree().Tabs {
		pinned[tab.ID] = tab.Pinned
	}
	if len(pinned) != 2 || !pinned["t-00000002"] || pinned["t-00000001"] {
		t.Fatalf("a favorite stays a pinned tab, the others stay as they were: %v", pinned)
	}
	if kept, err := os.ReadFile(filepath.Join(dir, favoritesBackupName)); err != nil || string(kept) != treeWithFavorites {
		t.Fatalf("the tree with favorites is kept untouched for a rollback: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "tree.json"))
	if err != nil || strings.Contains(string(raw), "favorite") || !strings.Contains(string(raw), `"schema": 4`) {
		t.Fatalf("tree.json is rewritten without the favorites keys, still schema 3 so an older Nas reads it: %v %s", err, raw)
	}
}

func TestDroppingFavoritesIsIdempotentAndNeverReplacesTheBackup(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tree.json"), []byte(treeWithFavorites), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	first := openHarness(t, dir, clock)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	written, _ := os.ReadFile(filepath.Join(dir, "tree.json"))
	if _, _, had, err := readTree(filepath.Join(dir, "tree.json")); err != nil || had {
		t.Fatalf("a rewritten tree has nothing left to drop: %v %v", err, had)
	}
	// A second start finds nothing to do, and a stale copy already in place is not replaced.
	if err := os.WriteFile(filepath.Join(dir, favoritesBackupName), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := openHarness(t, dir, clock)
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if kept, _ := os.ReadFile(filepath.Join(dir, favoritesBackupName)); string(kept) != "first" {
		t.Fatalf("backup was replaced: %q", kept)
	}
	if again, _ := os.ReadFile(filepath.Join(dir, "tree.json")); string(again) != string(written) {
		t.Fatalf("a second start rewrote the tree:\n%s\n%s", written, again)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func TestDropFavoritesLeavesAnUnreadableFileForTheStrictDecode(t *testing.T) {
	raw := []byte(`{"schema":3,`)
	if out, had := dropFavorites(raw); had || string(out) != string(raw) {
		t.Fatalf("%q %v", out, had)
	}
	clean := []byte(`{"schema":3,"rev":0,"workspaces":[],"tabs":[]}`)
	if out, had := dropFavorites(clean); had || string(out) != string(clean) {
		t.Fatalf("%q %v", out, had)
	}
}

func TestFavoritesCannotBeSet(t *testing.T) {
	a := newAPI(t)
	var ws WorkspaceCreated
	a.call("POST", "/web/workspaces", `{"name":"W","url":"https://a.example"}`, &ws)
	rev := a.h.store.Tree().Rev
	for _, body := range []string{`{"favorite":true}`, `{"favorite":false}`, `{"pinned":true,"favorite":true}`, `{"favorite_after":null}`, `{"favorite":true,"favorite_after":"t-00000000"}`} {
		rec := a.call("PATCH", "/web/tabs/"+ws.Tab.ID, body, nil)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), CodeInvalidRequest) {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if got := a.h.store.Tree().Rev; got != rev {
		t.Fatalf("a refused patch changed the tree: rev %d, was %d", got, rev)
	}
	var tree map[string]any
	a.call("GET", "/web/tree", "", &tree)
	if _, has := tree["favorites"]; has {
		t.Fatalf("the tree still lists favorites: %v", tree)
	}
	if tabs, _ := tree["tabs"].([]any); len(tabs) != 1 {
		t.Fatalf("tabs %v", tree["tabs"])
	} else if _, has := tabs[0].(map[string]any)["favorite"]; has {
		t.Fatalf("a tab still carries favorite: %v", tabs[0])
	}
}

func TestWorkspaceIdentity(t *testing.T) {
	h := newHarness(t)
	created, err := h.CreateWorkspace(WorkspaceCreate{Name: "w", Icon: "🧪", Color: "green"})
	if err != nil || created.Workspace.Icon != "🧪" || created.Workspace.Color != "green" {
		t.Fatalf("%+v %v", created, err)
	}
	plain := h.workspace(t, "plain")
	if plain.Icon != "" || plain.Color != "" {
		t.Fatalf("no default is invented: %+v", plain)
	}
	ws, err := h.UpdateWorkspace(plain.ID, WorkspacePatch{Icon: ptr("flask"), Color: ptr("teal")})
	if err != nil || ws.Icon != "flask" || ws.Color != "teal" {
		t.Fatalf("%+v %v", ws, err)
	}
	ws, err = h.UpdateWorkspace(plain.ID, WorkspacePatch{Icon: ptr("")})
	if err != nil || ws.Icon != "" || ws.Color != "teal" {
		t.Fatalf("icon cleared, color kept: %+v %v", ws, err)
	}
	for _, icon := range []string{"Flask", "a b", "1", "🧪🧪🧪🧪🧪🧪🧪🧪🧪", "x🧪", "-a", "a\n"} {
		if _, err := h.CreateWorkspace(WorkspaceCreate{Name: "bad", Icon: icon}); err == nil {
			t.Errorf("icon %q must be rejected", icon)
		}
	}
	for _, color := range []string{"chartreuse", "#ff0000", "Blue"} {
		if _, err := h.CreateWorkspace(WorkspaceCreate{Name: "bad", Color: color}); err == nil {
			t.Errorf("color %q must be rejected", color)
		}
		_, err := h.UpdateWorkspace(plain.ID, WorkspacePatch{Color: ptr(color)})
		wantCode(t, err, 400, CodeInvalidRequest)
	}
	for _, icon := range []string{"👨‍👩‍👧", "🧪", "★", "flask-2"} {
		if _, err := cleanIcon(icon); err != nil {
			t.Errorf("icon %q rejected: %v", icon, err)
		}
	}
}
