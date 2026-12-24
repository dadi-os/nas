package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPinSetsTheBookmarkAndNavigationNeverMovesIt(t *testing.T) {
	a := newAPI(t)
	ws := a.workspace("Home")
	created := a.localTab(ws, `{"url":"https://a.example/","where":"local","pinned":true}`)
	if created.PinnedURL != "https://a.example/" {
		t.Fatalf("create pinned: %q", created.PinnedURL)
	}
	plain := a.localTab(ws, `{"url":"https://b.example/","where":"local"}`)
	if plain.PinnedURL != "" {
		t.Fatalf("an unpinned tab has no bookmark: %q", plain.PinnedURL)
	}
	var patched TabPatched
	a.call("PATCH", "/web/tabs/"+plain.ID+"/local", `{"url":"https://b.example/next"}`, nil)
	if rec := a.call("PATCH", "/web/tabs/"+plain.ID, `{"pinned":true}`, &patched); rec.Code != 200 || patched.Tab.PinnedURL != "https://b.example/next" {
		t.Fatalf("pin takes the current page: %d %+v", rec.Code, patched.Tab)
	}
	patched = TabPatched{}
	if rec := a.call("PATCH", "/web/tabs/"+plain.ID, `{"pinned":false}`, &patched); rec.Code != 200 || patched.Tab.PinnedURL != "" {
		t.Fatalf("unpin clears it: %d %+v", rec.Code, patched.Tab)
	}
	patched = TabPatched{}
	given := a.localTab(ws, `{"url":"https://c.example/","where":"local"}`)
	if rec := a.call("PATCH", "/web/tabs/"+given.ID, `{"pinned":true,"pinned_url":"https://c.example/home"}`, &patched); rec.Code != 200 || patched.Tab.PinnedURL != "https://c.example/home" || patched.Tab.URL != "https://c.example/" {
		t.Fatalf("pin with an address: %d %+v", rec.Code, patched.Tab)
	}

	var got Tab
	opened := created.LastOpenedAt
	a.h.clock.advance(time.Hour)
	a.call("PATCH", "/web/tabs/"+created.ID+"/local", `{"url":"https://a.example/deep","title":"Deep","history":[{"url":"https://a.example/"},{"url":"https://a.example/deep"}]}`, &got)
	if got.URL != "https://a.example/deep" || got.PinnedURL != "https://a.example/" {
		t.Fatalf("a device report moves url only: %+v", got)
	}
	a.call("POST", "/web/tabs/"+created.ID+"/opened", "", &got)
	if got.PinnedURL != "https://a.example/" || got.ExpiresAt != nil || got.LastOpenedAt.Equal(*opened) {
		t.Fatalf("opening leaves the bookmark; a pinned tab never expires: %+v", got)
	}
}

func TestPatchPinnedURLChangesOnlyTheBookmark(t *testing.T) {
	a := newAPI(t)
	ws := a.workspace("Home")
	tab := a.localTab(ws, `{"url":"https://a.example/","where":"local","pinned":true}`)
	a.call("PATCH", "/web/tabs/"+tab.ID+"/local", `{"url":"https://a.example/now"}`, nil)
	a.h.clock.advance(time.Hour)
	var patched TabPatched
	if rec := a.call("PATCH", "/web/tabs/"+tab.ID, `{"pinned_url":"https://a.example/now"}`, &patched); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if patched.Tab.PinnedURL != "https://a.example/now" || patched.Tab.URL != "https://a.example/now" || !patched.Tab.LastOpenedAt.Equal(*tab.LastOpenedAt) || patched.Reopened {
		t.Fatalf("only pinned_url changes: %+v", patched.Tab)
	}
	rev := a.h.store.Tree().Rev
	for _, body := range []string{`{"pinned_url":"javascript:alert(1)"}`, `{"pinned_url":"about:blank"}`, `{"pinned_url":""}`, `{"pinned_url":"https://a.example/` + strings.Repeat("x", maxURLBytes) + `"}`} {
		a.expectError("PATCH", "/web/tabs/"+tab.ID, body, 400, CodeInvalidURL)
	}
	plain := a.localTab(ws, `{"url":"https://b.example/","where":"local"}`)
	a.expectError("PATCH", "/web/tabs/"+plain.ID, `{"pinned_url":"https://b.example/x"}`, 409, CodeTabNotPinned)
	a.expectError("PATCH", "/web/tabs/"+tab.ID, `{"pinned":false,"pinned_url":"https://b.example/x"}`, 409, CodeTabNotPinned)
	if got := a.h.store.Tree().Rev; got != rev+1 { // only the plain tab's creation
		t.Fatalf("a refused patch changed the tree: %d, was %d", got, rev)
	}
	if got, _ := a.h.store.Tab(tab.ID); got.PinnedURL != "https://a.example/now" || got.Pinned == false {
		t.Fatalf("%+v", got)
	}
}

func TestTabStateCarriesThePinnedURL(t *testing.T) {
	a := newAPI(t)
	ws := a.workspace("Home")
	tab := a.localTab(ws, `{"url":"https://a.example/","where":"local","pinned":true}`)
	a.call("PATCH", "/web/tabs/"+tab.ID+"/local", `{"title":"T"}`, nil)
	events := a.h.sink.tabStates()
	if len(events) == 0 || events[len(events)-1].PinnedURL != "https://a.example/" {
		t.Fatalf("%+v", events)
	}
}

func TestAPinnedTabFromBeforeTheBookmarkGetsItsAddressOnLoad(t *testing.T) {
	dir := t.TempDir()
	old := `{"schema":4,"rev":7,"workspaces":[{"id":"w-00000001","name":"Home","order":0,"created_at":"2026-12-16T12:00:00Z"}],` +
		`"tabs":[{"id":"t-00000001","workspace_id":"w-00000001","order":0,"pinned":true,"where":"box","state":"frozen","loading":false,"url":"https://a.example/x","title":"A","snapshot_version":0,"can_back":false,"can_forward":false,"created_by":"user","created_at":"2026-12-16T12:00:00Z","last_used_at":"2026-12-16T12:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, "tree.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	h := openHarness(t, dir, &fakeClock{t: time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)})
	tabs := h.Tree().Tabs
	if len(tabs) != 1 || tabs[0].PinnedURL != "https://a.example/x" || tabs[0].ExpiresAt != nil {
		t.Fatalf("%+v", tabs)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "tree.json")); string(raw) != old {
		t.Fatal("loading must not rewrite the file")
	}
}
