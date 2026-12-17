package web

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func (h *harness) favorite(t *testing.T, id string, after NullableString) TabPatched {
	t.Helper()
	p, err := h.PatchTab(id, TabPatch{Favorite: ptr(true), FavoriteAfter: after})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func favoriteIDs(h *harness) []string { return h.Tree().Favorites }

func after(id string) NullableString { return NullableString{Set: true, Value: &id} }

var first = NullableString{Set: true}

func TestFavoritesKeepDisplayOrderAcrossWorkspaces(t *testing.T) {
	h := newHarness(t)
	one, two := h.workspace(t, "one", nil), h.workspace(t, "two", nil)
	a, b, c, d := h.tab(t, one.ID, "https://a.example"), h.tab(t, one.ID, "https://b.example"),
		h.tab(t, two.ID, "https://c.example"), h.tab(t, two.ID, "https://d.example")
	h.favorite(t, a.ID, NullableString{})
	h.favorite(t, c.ID, NullableString{})
	h.favorite(t, b.ID, first)
	if got := favoriteIDs(h); !equalIDs(got, []string{b.ID, a.ID, c.ID}) {
		t.Fatalf("favorites %v", got)
	}
	h.favorite(t, d.ID, after(a.ID))
	if got := favoriteIDs(h); !equalIDs(got, []string{b.ID, a.ID, d.ID, c.ID}) {
		t.Fatalf("favorites %v", got)
	}
	if _, err := h.PatchTab(c.ID, TabPatch{FavoriteAfter: first}); err != nil {
		t.Fatal(err)
	}
	if got := favoriteIDs(h); !equalIDs(got, []string{c.ID, b.ID, a.ID, d.ID}) {
		t.Fatalf("moved favorite: %v", got)
	}
	for _, tab := range h.Tree().Tabs {
		if !tab.Favorite || !tab.Pinned || tab.ExpiresAt != nil || tab.Where != WhereBox {
			t.Fatalf("a favorite is pinned, never expires and runs on the box: %+v", tab)
		}
	}
}

func TestFavoriteRules(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w", nil)
	a, b := h.tab(t, ws.ID, "https://a.example"), h.tab(t, ws.ID, "https://b.example")
	_, err := h.PatchTab(a.ID, TabPatch{Favorite: ptr(true), Pinned: ptr(false)})
	wantCode(t, err, 400, CodeInvalidRequest)
	_, err = h.PatchTab(a.ID, TabPatch{FavoriteAfter: first})
	wantCode(t, err, 400, CodeInvalidRequest)
	_, err = h.PatchTab(a.ID, TabPatch{Favorite: ptr(false), FavoriteAfter: first})
	wantCode(t, err, 400, CodeInvalidRequest)
	h.favorite(t, a.ID, NullableString{})
	_, err = h.PatchTab(b.ID, TabPatch{Favorite: ptr(true), FavoriteAfter: after(b.ID)})
	wantCode(t, err, 400, CodeInvalidRequest)
	_, err = h.PatchTab(b.ID, TabPatch{Favorite: ptr(true), FavoriteAfter: after("t-deadbeef")})
	wantCode(t, err, 400, CodeInvalidRequest)
	if got := favoriteIDs(h); !equalIDs(got, []string{a.ID}) || h.Tree().Tabs[1].Pinned {
		t.Fatalf("failed patches must change nothing: %v", got)
	}
}

func TestFavoritingPinsAndUnpinningClearsIt(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w", nil)
	a := h.tab(t, ws.ID, "https://a.example")
	patched := h.favorite(t, a.ID, NullableString{})
	if !patched.Tab.Favorite || !patched.Tab.Pinned || patched.Tab.ExpiresAt != nil {
		t.Fatalf("%+v", patched.Tab)
	}
	patched, err := h.PatchTab(a.ID, TabPatch{Pinned: ptr(false)})
	if err != nil || patched.Tab.Favorite || patched.Tab.Pinned || patched.Tab.ExpiresAt == nil {
		t.Fatalf("%+v %v", patched, err)
	}
	if got := favoriteIDs(h); len(got) != 0 {
		t.Fatalf("favorites %v", got)
	}
}

func TestUnfavoriteReturnsToTheStoredPinnedPosition(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w", nil)
	a, b, c := h.tab(t, ws.ID, "https://a.example"), h.tab(t, ws.ID, "https://b.example"), h.tab(t, ws.ID, "https://c.example")
	for _, id := range []string{a.ID, b.ID, c.ID} {
		if _, err := h.PatchTab(id, TabPatch{Pinned: ptr(true)}); err != nil {
			t.Fatal(err)
		}
	}
	h.favorite(t, b.ID, NullableString{})
	if got := tabIDs(h.Tree(), ws.ID, true); !equalIDs(got, []string{a.ID, b.ID, c.ID}) {
		t.Fatalf("a favorite keeps its place among the pinned: %v", got)
	}
	patched, err := h.PatchTab(b.ID, TabPatch{Favorite: ptr(false)})
	if err != nil || patched.Tab.Favorite || !patched.Tab.Pinned {
		t.Fatalf("%+v %v", patched, err)
	}
	if got := tabIDs(h.Tree(), ws.ID, true); !equalIDs(got, []string{a.ID, b.ID, c.ID}) || len(favoriteIDs(h)) != 0 {
		t.Fatalf("pinned %v favorites %v", got, favoriteIDs(h))
	}
}

func TestFavoriteChangesCommitOnceAndNoOpsDoNot(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w", nil)
	a := h.tab(t, ws.ID, "https://a.example")
	rev := h.Tree().Rev
	h.favorite(t, a.ID, NullableString{})
	if h.Tree().Rev != rev+1 || len(h.sink.changed) == 0 || h.sink.changed[len(h.sink.changed)-1] != rev+1 {
		t.Fatalf("rev %d, want %d", h.Tree().Rev, rev+1)
	}
	if _, err := h.PatchTab(a.ID, TabPatch{Favorite: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if h.Tree().Rev != rev+1 {
		t.Fatal("favoriting a favorite changes nothing")
	}
}

func TestMovingAFavoriteKeepsItAndItsPlace(t *testing.T) {
	h := newHarness(t)
	one, two := h.workspace(t, "one", nil), h.workspace(t, "two", nil)
	a, b, c := h.tab(t, one.ID, "https://a.example"), h.tab(t, one.ID, "https://b.example"), h.tab(t, two.ID, "https://c.example")
	for _, id := range []string{a.ID, b.ID, c.ID} {
		h.favorite(t, id, NullableString{})
	}
	if err := h.UpdateTab(b.ID, TabUpdate{FaviconURL: ptr(faviconPath(b.ID, "0123456789abcdef"))}); err != nil {
		t.Fatal(err)
	}
	patched, err := h.PatchTab(b.ID, TabPatch{WorkspaceID: &two.ID})
	if err != nil || !patched.Reopened || !patched.Tab.Favorite || !patched.Tab.Pinned {
		t.Fatalf("%+v %v", patched, err)
	}
	if got := favoriteIDs(h); !equalIDs(got, []string{a.ID, patched.Tab.ID, c.ID}) {
		t.Fatalf("favorites %v", got)
	}
	if want := faviconPath(patched.Tab.ID, "0123456789abcdef"); patched.Tab.FaviconURL != want {
		t.Fatalf("favicon %q, want %q", patched.Tab.FaviconURL, want)
	}
	moved, err := h.PatchTab(a.ID, TabPatch{WorkspaceID: &two.ID, Pinned: ptr(false)})
	if err != nil || moved.Tab.Favorite {
		t.Fatalf("%+v %v", moved, err)
	}
	if got := favoriteIDs(h); !equalIDs(got, []string{patched.Tab.ID, c.ID}) {
		t.Fatalf("favorites %v", got)
	}
}

func TestDeletingAWorkspaceOrGroupRemovesAndCountsItsFavorites(t *testing.T) {
	h := newHarness(t)
	g, err := h.CreateGroup(GroupCreate{Name: "g"})
	if err != nil {
		t.Fatal(err)
	}
	in1, in2, out := h.workspace(t, "in1", &g.ID), h.workspace(t, "in2", &g.ID), h.workspace(t, "out", nil)
	a1, a2, b1, k := h.tab(t, in1.ID, "https://a1.example"), h.tab(t, in1.ID, "https://a2.example"),
		h.tab(t, in2.ID, "https://b1.example"), h.tab(t, out.ID, "https://k.example")
	h.tab(t, in1.ID, "https://plain.example")
	for _, id := range []string{a1.ID, k.ID, a2.ID, b1.ID} {
		h.favorite(t, id, NullableString{})
	}
	n, err := h.DeleteWorkspace(in1.ID)
	if err != nil || n != 2 {
		t.Fatalf("deleted %d favorites, %v", n, err)
	}
	if got := favoriteIDs(h); !equalIDs(got, []string{k.ID, b1.ID}) {
		t.Fatalf("favorites %v", got)
	}
	ev := h.sink.events[len(h.sink.events)-1].(WebDeletedEvent)
	if ev.Kind != "workspace" || ev.ID != in1.ID || ev.FavoritesRemoved != 2 || ev.Rev != h.Tree().Rev || ev.Type != EventWebDeleted {
		t.Fatalf("event %+v", ev)
	}
	if n, err = h.DeleteGroup(g.ID); err != nil || n != 1 {
		t.Fatalf("group deleted %d favorites, %v", n, err)
	}
	if got := favoriteIDs(h); !equalIDs(got, []string{k.ID}) {
		t.Fatalf("favorites %v", got)
	}
	if ev = h.sink.events[len(h.sink.events)-1].(WebDeletedEvent); ev.Kind != "group" || ev.FavoritesRemoved != 1 {
		t.Fatalf("event %+v", ev)
	}
}

func TestDeletingAFavoriteTabRemovesItFromTheList(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w", nil)
	a, b := h.tab(t, ws.ID, "https://a.example"), h.tab(t, ws.ID, "https://b.example")
	h.favorite(t, a.ID, NullableString{})
	h.favorite(t, b.ID, NullableString{})
	if err := h.DeleteTab(a.ID); err != nil {
		t.Fatal(err)
	}
	if got := favoriteIDs(h); !equalIDs(got, []string{b.ID}) {
		t.Fatalf("favorites %v", got)
	}
}

func TestFavoritesNeverExpire(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w", nil)
	fav, plain := h.tab(t, ws.ID, "https://fav.example"), h.tab(t, ws.ID, "https://plain.example")
	h.favorite(t, fav.ID, NullableString{})
	h.clock.advance(1000 * time.Hour)
	gone, err := h.Sweep()
	if err != nil || !equalIDs(gone, []string{plain.ID}) {
		t.Fatalf("swept %v %v", gone, err)
	}
	if got := favoriteIDs(h); !equalIDs(got, []string{fav.ID}) {
		t.Fatalf("favorites %v", got)
	}
}

func TestFavoritesSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	ws := h.workspace(t, "w", nil)
	a, b := h.tab(t, ws.ID, "https://a.example"), h.tab(t, ws.ID, "https://b.example")
	h.favorite(t, b.ID, NullableString{})
	h.favorite(t, a.ID, first)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	again := openHarness(t, dir, clock)
	if got := favoriteIDs(again); !equalIDs(got, []string{a.ID, b.ID}) {
		t.Fatalf("favorites %v", got)
	}
}

func TestTreeWhereTheListAndTheFlagsDisagreeIsRejected(t *testing.T) {
	dir := t.TempDir()
	h := openHarness(t, dir, &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)})
	ws := h.workspace(t, "w", nil)
	a := h.tab(t, ws.ID, "https://a.example")
	h.favorite(t, a.ID, NullableString{})
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	tree := h.Tree()
	tree.Favorites = []string{}
	if err := writeTree(filepath.Join(dir, "tree.json"), tree); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Options{Dir: dir, Profiles: NewDirProfiles(filepath.Join(dir, "profiles")), Sink: &recordingSink{}, Now: time.Now}); err == nil {
		t.Fatal("a favorite flag without a list entry must be rejected")
	}
	if err := os.WriteFile(filepath.Join(dir, "tree.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceIdentity(t *testing.T) {
	h := newHarness(t)
	created, err := h.CreateWorkspace(WorkspaceCreate{Name: "w", Icon: "🧪", Color: "green"})
	if err != nil || created.Workspace.Icon != "🧪" || created.Workspace.Color != "green" {
		t.Fatalf("%+v %v", created, err)
	}
	plain := h.workspace(t, "plain", nil)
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
