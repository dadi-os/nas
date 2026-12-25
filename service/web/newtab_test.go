package web

import (
	"fmt"
	"testing"
	"time"
)

func TestANewTabBecomesEachKindInItsPlace(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tabs := "/web/workspaces/" + ws.ID + "/tabs"
	dir := t.TempDir()
	for i, c := range []struct {
		body  string
		check func(Tab) bool
	}{
		{`{"kind":"web","url":"https://a.example/x","where":"local","title":"A"}`, func(d Tab) bool {
			return d.Kind == KindWeb && d.Where == WhereLocal && d.URL == "https://a.example/x" && d.Title == "A" && d.State == TabFrozen
		}},
		{`{"kind":"web","url":"https://a.example/box"}`, func(d Tab) bool { return d.Kind == KindWeb && d.Where == WhereBox && d.State == TabLive }},
		{`{"kind":"file","path":"/a/b.go"}`, func(d Tab) bool { return d.Kind == KindFile && d.Path == "/a/b.go" && d.Where == WhereBox }},
		{`{"kind":"file","path":"file:///a/b/"}`, func(d Tab) bool { return d.Kind == KindFile && d.Path == "file:///a/b/" && d.Where == WhereBox }},
		{fmt.Sprintf(`{"kind":"terminal","cwd":%q}`, dir), func(d Tab) bool {
			return d.Kind == KindTerminal && d.TerminalID != "" && d.State == TabLive && s.terms.cwds[len(s.terms.cwds)-1] == dir
		}},
	} {
		var before, after, made, now, again Tab
		id := fmt.Sprintf("t-0000000%d", i)
		s.call("POST", tabs, `{"kind":"file","path":"/first"}`, &before)
		s.call("POST", tabs, `{"kind":"file","path":"/last"}`, &after)
		if rec := s.call("POST", tabs, fmt.Sprintf(`{"id":%q,"kind":"new","after":%q}`, id, before.ID), &made); rec.Code != 201 || made.Kind != KindNew || made.ExpiresAt == nil {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if rec := s.call("POST", "/web/tabs/"+id+"/become", c.body, &now); rec.Code != 200 || !c.check(now) {
			t.Fatalf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
		if now.ID != id || now.Order != made.Order || !now.CreatedAt.Equal(made.CreatedAt) {
			t.Errorf("%s moved the tab: %+v, was %+v", c.body, now, made)
		}
		sessions := len(s.terms.cwds)
		if rec := s.call("POST", "/web/tabs/"+id+"/become", c.body, &again); rec.Code != 200 || again.TerminalID != now.TerminalID || len(s.terms.cwds) != sessions {
			t.Errorf("%s repeated: %d %s", c.body, rec.Code, rec.Body)
		}
	}
	if err := validateTree(s.h.store.Tree()); err != nil {
		t.Error(err)
	}
}

func TestANewTabRefusesWhatItCannotBe(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	other := s.h.workspace(t, "o")
	folder, _, err := s.h.store.CreateFolder(ws.ID, FolderCreate{Name: "f"})
	if err != nil {
		t.Fatal(err)
	}
	tabs := "/web/workspaces/" + ws.ID + "/tabs"
	for _, body := range []string{`{"kind":"new","pinned":true}`, `{"kind":"new","url":"https://a.example/"}`, `{"kind":"new","path":"/a"}`, `{"kind":"new","title":"x"}`,
		`{"kind":"new","where":"local"}`, fmt.Sprintf(`{"kind":"new","folder_id":%q}`, folder.ID)} {
		s.expectError("POST", tabs, body, 400, CodeInvalidRequest)
	}
	var tab, file Tab
	s.call("POST", tabs, `{"kind":"new"}`, &tab)
	s.call("POST", tabs, `{"kind":"file","path":"/a"}`, &file)
	for _, body := range []string{`{"pinned":true}`, `{"title":"x"}`, fmt.Sprintf(`{"folder_id":%q}`, folder.ID), fmt.Sprintf(`{"workspace_id":%q}`, other.ID), `{"path":"/a"}`, `{"home":true}`} {
		s.expectError("PATCH", "/web/tabs/"+tab.ID, body, 400, CodeInvalidRequest)
	}
	become := "/web/tabs/" + tab.ID + "/become"
	for _, body := range []string{`{"kind":"new"}`, `{}`, `{"kind":"file"}`, `{"kind":"web","url":"nope"}`, `{"kind":"web","url":"https://a.example/","path":"/a"}`,
		`{"kind":"file","path":"/a","cwd":"/a"}`, `{"kind":"file","path":"/a","where":"local"}`, `{"kind":"terminal","cwd":"/no/such/dir"}`, `{"kind":"terminal","path":"/a"}`} {
		s.expectError("POST", become, body, 400, CodeInvalidRequest)
	}
	if len(s.terms.sessions) != 0 {
		t.Errorf("a refused terminal left a session: %v", s.terms.sessions)
	}
	if d, _ := s.h.store.Tab(tab.ID); d.Kind != KindNew {
		t.Errorf("a refusal changed the tab: %+v", d.Tab)
	}
	s.expectError("POST", "/web/tabs/"+tab.ID+"/navigate", `{"action":"reload"}`, 409, CodeTabNotWeb)
	s.expectError("POST", "/web/tabs/"+file.ID+"/become", `{"kind":"terminal"}`, 409, CodeTabNotNew)
	s.expectError("POST", "/web/tabs/t-99999999/become", `{"kind":"terminal"}`, 404, CodeNotFound)
	if old := s.h.store.Tree().Schema3(); len(old.Tabs) != 0 {
		t.Errorf("schema 3 shows %+v", old.Tabs)
	}
}

func TestANewTabExpires(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	h := openHarness(t, t.TempDir(), clock)
	ws := h.workspace(t, "w")
	if _, err := h.CreateTab(ws.ID, TabCreate{Kind: KindNew}); err != nil {
		t.Fatal(err)
	}
	clock.t = clock.t.Add(UserTabLifetime + time.Hour)
	if gone, err := h.Sweep(); err != nil || len(gone) != 1 {
		t.Fatalf("%v %v", gone, err)
	}
}

// A folder is the same file tab with a trailing slash, in every request that names one.
func TestAFileTabHoldsAFolder(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	var tab Tab
	if rec := s.call("POST", "/web/workspaces/"+ws.ID+"/tabs", `{"kind":"file","path":"file:///a/"}`, &tab); rec.Code != 201 || tab.Path != "file:///a/" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	at := "/web/tabs/" + tab.ID
	for _, body := range []string{`{"pinned":true}`, `{"path":"file:///a/b.md"}`, `{"path":"file:///a/c/"}`, `{"path":"file:///"}`, `{"pinned_path":"file:///a/c/"}`, `{"home":true}`} {
		if rec := s.call("PATCH", at, body, nil); rec.Code != 200 {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	d, err := s.h.store.Tab(tab.ID)
	if err != nil || !d.Pinned || d.Path != "file:///a/c/" || d.PinnedPath != "file:///a/c/" {
		t.Errorf("%+v %v", d.Tab, err)
	}
	for _, body := range []string{`{"path":"file:////"}`, `{"path":"file:///a//"}`, `{"path":"file:///a/../"}`, `{"path":"a/"}`} {
		s.expectError("PATCH", at, body, 400, CodeInvalidRequest)
	}
	if err := validateTree(s.h.store.Tree()); err != nil {
		t.Error(err)
	}
}
