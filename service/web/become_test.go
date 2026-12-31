package web

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func (s *shellAPI) become(id, body string) Tab {
	s.t.Helper()
	var tab Tab
	if rec := s.call("POST", "/web/tabs/"+id+"/become", body, &tab); rec.Code != 200 {
		s.t.Fatalf("become %s: %d %s", body, rec.Code, rec.Body)
	}
	return tab
}

func (s *shellAPI) killed() []string {
	s.terms.mu.Lock()
	defer s.terms.mu.Unlock()
	return slices.Clone(s.terms.killed)
}

func (s *shellAPI) sessions() int {
	s.terms.mu.Lock()
	defer s.terms.mu.Unlock()
	return len(s.terms.sessions)
}

// sameContent reports whether two tabs differ only in what a tab keeps when it becomes another kind,
// its clocks and the session the box chose.
func sameContent(a, b Tab) bool {
	for _, t := range []*Tab{&a, &b} {
		t.ID, t.Order, t.TerminalID, t.FaviconURL = "", 0, "", ""
		t.CreatedAt, t.LastUsedAt, t.LastOpenedAt, t.ExpiresAt = a.CreatedAt, a.LastUsedAt, nil, nil
	}
	return reflect.DeepEqual(a, b)
}

func TestATabBecomesEveryOtherKindInItsPlaceAndEndsWhatItShowed(t *testing.T) {
	s := newShellAPI(t)
	dir := t.TempDir()
	kinds := []struct {
		name, kind, body string
	}{
		{"local page", KindWeb, `{"kind":"web","url":"https://a.example/x","where":"local","title":"A"}`},
		{"box page", KindWeb, `{"kind":"web","url":"https://a.example/box"}`},
		{"file", KindFile, `{"kind":"file","path":"file:///a/b/"}`},
		{"terminal", KindTerminal, fmt.Sprintf(`{"kind":"terminal","cwd":%q}`, dir)},
	}
	for _, from := range kinds {
		for _, to := range kinds {
			if from.kind == to.kind {
				continue
			}
			name := from.name + " to " + to.name
			ws := s.h.workspace(t, "w")
			tabs := "/web/workspaces/" + ws.ID + "/tabs"
			var first, old, last, made Tab
			s.call("POST", tabs, `{"kind":"file","path":"/first"}`, &first)
			if rec := s.call("POST", tabs, from.body, &old); rec.Code != 201 {
				t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
			}
			s.call("POST", tabs, `{"kind":"file","path":"/last"}`, &last)
			s.h.sink.mu.Lock()
			s.h.sink.events = nil
			s.h.sink.mu.Unlock()
			killed := s.killed()

			now := s.become(old.ID, to.body)
			if now.ID != old.ID || now.Order != old.Order || now.Order != 1 || now.WorkspaceID != ws.ID || !now.CreatedAt.Equal(old.CreatedAt) || now.CreatedBy != "user" {
				t.Errorf("%s moved the tab: %+v, was %+v", name, now, old)
			}
			if rec := s.call("POST", tabs, to.body, &made); rec.Code != 201 {
				t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
			}
			if stored := s.tab(old.ID); !sameContent(stored, s.tab(made.ID)) || !sameContent(now, made) {
				t.Errorf("%s is not the tab a create makes:\n%+v\n%+v", name, stored, s.tab(made.ID))
			}
			var upsert *TabUpsertEvent
			s.h.sink.mu.Lock()
			for _, e := range s.h.sink.events {
				if u, ok := e.(*TabUpsertEvent); ok && u.Tab.ID == old.ID && upsert == nil {
					upsert = u
				}
			}
			s.h.sink.mu.Unlock()
			if upsert == nil || upsert.Tab.Kind != to.kind || upsert.Tab.URL != now.URL || upsert.Tab.Path != now.Path || upsert.Tab.TerminalID != now.TerminalID {
				t.Errorf("%s: the commit published %+v", name, upsert)
			}

			ended := s.killed()[len(killed):]
			switch from.name {
			case "terminal":
				if len(ended) != 1 || ended[0] != old.TerminalID || !slices.Contains(s.terms.forgotten, old.ID) {
					t.Errorf("%s: killed %v, forgot %v, want session %s", name, ended, s.terms.forgotten, old.TerminalID)
				}
			default:
				if len(ended) != 0 {
					t.Errorf("%s killed %v", name, ended)
				}
			}
			if from.name == "box page" {
				if s.h.IsLive(old.ID) || s.h.procs.Alive(ws.ID) {
					t.Errorf("%s left its page open: live %v, chromium %v", name, s.h.IsLive(old.ID), s.h.procs.Alive(ws.ID))
				}
				if _, _, err := s.h.Snapshot(old.ID); err == nil {
					t.Errorf("%s kept a snapshot", name)
				}
			}
			if to.name == "box page" && (now.State != TabLive || !s.h.IsLive(old.ID)) {
				t.Errorf("%s did not open its page: %+v", name, now)
			}
		}
	}
	if err := validateTree(s.h.store.Tree()); err != nil {
		t.Error(err)
	}
}

func TestBecomeMakesTheNewContentBeforeItEndsTheOld(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tabs := "/web/workspaces/" + ws.ID + "/tabs"
	var page Tab
	if rec := s.call("POST", tabs, `{"url":"https://a.example/"}`, &page); rec.Code != 201 || page.State != TabLive {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	f := s.h.procs.chromium(ws.ID)
	var steps []string
	s.terms.hook = func(op, id string) {
		d, _ := s.h.store.Tab(page.ID)
		steps = append(steps, fmt.Sprintf("%s %s while %s live=%v", op, id, d.Kind, s.h.IsLive(page.ID)))
	}

	for _, body := range []string{`{"kind":"terminal","cwd":"/no/such/dir"}`, `{"kind":"terminal","path":"/a"}`, `{"kind":"file"}`, `{"kind":"file","path":"relative"}`} {
		rev := s.h.store.Tree().Rev
		s.expectError("POST", "/web/tabs/"+page.ID+"/become", body, 400, CodeInvalidRequest)
		if d := s.tab(page.ID); !reflect.DeepEqual(d, page) || !s.h.IsLive(page.ID) || f.pages() != 1 || s.sessions() != 0 || s.h.store.Tree().Rev != rev {
			t.Fatalf("%s changed the tab: %+v, live %v, pages %d, sessions %d", body, d, s.h.IsLive(page.ID), f.pages(), s.sessions())
		}
	}
	steps = nil

	term := s.become(page.ID, `{"kind":"terminal"}`)
	if want := []string{"create " + page.ID + " while web live=true"}; !reflect.DeepEqual(steps, want) {
		t.Fatalf("steps %v, want %v", steps, want)
	}
	if s.h.IsLive(page.ID) || s.h.procs.Alive(ws.ID) || term.TerminalID == "" {
		t.Fatalf("the page outlived its tab: %+v", term)
	}

	steps = nil
	rev := s.h.store.Tree().Rev
	s.expectError("POST", "/web/tabs/"+page.ID+"/become", `{"kind":"file"}`, 400, CodeInvalidRequest)
	s.expectError("POST", "/web/tabs/"+page.ID+"/become", `{"kind":"web","url":"nope"}`, 400, CodeInvalidRequest)
	if d := s.tab(page.ID); d.TerminalID != term.TerminalID || d.Kind != KindTerminal || s.sessions() != 1 || len(steps) != 0 || s.h.store.Tree().Rev != rev {
		t.Fatalf("a refusal touched the terminal: %+v %v", d, steps)
	}
	s.become(page.ID, `{"kind":"file","path":"/a"}`)
	if want := []string{"kill " + term.TerminalID + " while file live=false"}; !reflect.DeepEqual(steps, want) {
		t.Fatalf("steps %v, want %v", steps, want)
	}
}

func TestBecomeRefusesATerminalThatIsRunningUnlessToldToEndIt(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	busy := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.h.ReconcileShell()
	s.terms.set(busy.TerminalID, TerminalState{Busy: true, Command: "make", Cwd: s.home})
	if d := s.tab(busy.ID); d.Terminal == nil || d.Terminal.Busy {
		t.Fatalf("the tab already knows: %+v", d.Terminal)
	}
	at := "/web/tabs/" + busy.ID + "/become"
	rev := s.h.store.Tree().Rev
	for _, body := range []string{`{"kind":"file","path":"/a"}`, `{"kind":"web","url":"https://a.example/","where":"local"}`, `{"kind":"file","path":"/a","end_running":false}`} {
		s.expectError("POST", at, body, 409, CodeTerminalBusy)
	}
	if d := s.tab(busy.ID); d.Kind != KindTerminal || d.TerminalID != busy.TerminalID || len(s.killed()) != 0 || s.h.store.Tree().Rev != rev {
		t.Fatalf("a refusal changed the tab: %+v, killed %v", d, s.killed())
	}
	if got := s.become(busy.ID, `{"kind":"file","path":"/a","end_running":true}`); got.Kind != KindFile || got.Terminal != nil || got.TerminalID != "" {
		t.Fatalf("%+v", got)
	}
	if k := s.killed(); len(k) != 1 || k[0] != busy.TerminalID {
		t.Fatalf("killed %v", k)
	}

	idle := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.terms.set(idle.TerminalID, TerminalState{Busy: true, Command: "make", Cwd: s.home})
	s.h.ReconcileShell()
	s.terms.set(idle.TerminalID, TerminalState{Cwd: s.home})
	if d := s.tab(idle.ID); d.Terminal == nil || !d.Terminal.Busy {
		t.Fatalf("the tab should still say busy: %+v", d.Terminal)
	}
	if got := s.become(idle.ID, `{"kind":"file","path":"/a"}`); got.Kind != KindFile || got.State != TabFrozen {
		t.Fatalf("%+v", got)
	}
	if k := s.killed(); len(k) != 2 || k[1] != idle.TerminalID {
		t.Fatalf("killed %v", k)
	}

	gone := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.terms.mu.Lock()
	delete(s.terms.sessions, gone.TerminalID)
	s.terms.sessions["stranger"] = TerminalState{Busy: true}
	s.terms.mu.Unlock()
	s.h.ReconcileShell()
	if d := s.tab(gone.ID); d.State != TabGone {
		t.Fatalf("%+v", d)
	}
	if got := s.become(gone.ID, `{"kind":"file","path":"/a"}`); got.Kind != KindFile || got.State != TabFrozen {
		t.Fatalf("%+v", got)
	}
	if k := s.killed(); len(k) != 2 {
		t.Fatalf("a session already gone was killed: %v", k)
	}
	if err := validateTree(s.h.store.Tree()); err != nil {
		t.Error(err)
	}
}

func TestAPinnedTabThatBecomesAnotherKindKeepsItsPlaceAndIsPinnedToItsNewContent(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	folder, _, err := s.h.store.CreateFolder(ws.ID, FolderCreate{Name: "f"})
	if err != nil {
		t.Fatal(err)
	}
	tabs := "/web/workspaces/" + ws.ID + "/tabs"
	dir := t.TempDir()
	var first, tab, last Tab
	s.call("POST", tabs, fmt.Sprintf(`{"kind":"file","path":"/first","folder_id":%q}`, folder.ID), &first)
	if rec := s.call("POST", tabs, fmt.Sprintf(`{"url":"https://a.example/","where":"local","folder_id":%q}`, folder.ID), &tab); rec.Code != 201 || tab.PinnedURL != "https://a.example/" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s.call("POST", tabs, fmt.Sprintf(`{"kind":"file","path":"/last","folder_id":%q}`, folder.ID), &last)
	for _, c := range []struct {
		body             string
		url, path, cwd   string
		kind, terminalAt string
	}{
		{`{"kind":"file","path":"file:///a/b.md"}`, "", "file:///a/b.md", "", KindFile, ""},
		{fmt.Sprintf(`{"kind":"terminal","cwd":"file://%s"}`, dir), "", "", dir, KindTerminal, dir},
		{`{"kind":"web","url":"https://b.example/"}`, "https://b.example/", "", "", KindWeb, ""},
		{`{"kind":"terminal"}`, "", "", s.home, KindTerminal, ""},
		{`{"kind":"web","url":"https://c.example/","where":"local"}`, "https://c.example/", "", "", KindWeb, ""},
		{`{"kind":"file","path":"/a/"}`, "", "/a/", "", KindFile, ""},
	} {
		got := s.become(tab.ID, c.body)
		if got.Kind != c.kind || got.PinnedURL != c.url || got.PinnedPath != c.path || got.PinnedCwd != c.cwd {
			t.Errorf("%s: pinned to url %q path %q cwd %q", c.body, got.PinnedURL, got.PinnedPath, got.PinnedCwd)
		}
		if !got.Pinned || got.FolderID != folder.ID || got.Order != 1 || got.ExpiresAt != nil || !got.CreatedAt.Equal(tab.CreatedAt) {
			t.Errorf("%s moved or unpinned the tab: %+v", c.body, got)
		}
		if c.kind == KindTerminal && s.terms.cwds[len(s.terms.cwds)-1] != c.terminalAt {
			t.Errorf("%s started its shell in %q", c.body, s.terms.cwds[len(s.terms.cwds)-1])
		}
		if err := validateTree(s.h.store.Tree()); err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
	}
	if a, b := s.tab(first.ID), s.tab(last.ID); a.Order != 0 || b.Order != 2 {
		t.Errorf("the neighbours moved: %d %d", a.Order, b.Order)
	}
	if k := s.killed(); len(k) != 2 || s.sessions() != 0 {
		t.Errorf("killed %v, %d sessions left", k, s.sessions())
	}
}

func TestBecomeRefusesAnAgentsTabAndReturnsATabOfTheAskedKindAsItIs(t *testing.T) {
	s := newShellAPI(t)
	helper := agentTerminalTab(t, s, "researcher", "t-0000abcd", "t5")
	agentWS, _ := s.h.store.AgentWorkspace("researcher")
	page, err := s.h.CreateTabBy(context.Background(), agentWS, TabCreate{URL: "https://a.example/"}, "agent:researcher")
	if err != nil {
		t.Fatal(err)
	}
	rev := s.h.store.Tree().Rev
	for _, c := range []struct{ tab, body string }{
		{helper.ID, `{"kind":"file","path":"/a"}`},
		{helper.ID, `{"kind":"file","path":"/a","end_running":true}`},
		{helper.ID, `{"kind":"terminal"}`},
		{page.ID, `{"kind":"file","path":"/a"}`},
		{page.ID, `{"kind":"terminal"}`},
		{page.ID, `{"kind":"web","url":"https://b.example/"}`},
	} {
		s.expectError("POST", "/web/tabs/"+c.tab+"/become", c.body, 403, CodeSystemOwned)
	}
	if d, p := s.tab(helper.ID), s.tab(page.ID); d.Kind != KindTerminal || d.TerminalID != "t5" || p.Kind != KindWeb || !s.h.IsLive(page.ID) ||
		len(s.killed()) != 0 || len(s.terms.cwds) != 0 || s.h.store.Tree().Rev != rev {
		t.Fatalf("a refusal changed an agent's tab: %+v %+v", d, p)
	}

	ws := s.h.workspace(t, "w")
	tabs := "/web/workspaces/" + ws.ID + "/tabs"
	for _, c := range []struct{ create, again string }{
		{`{"kind":"file","path":"/a"}`, `{"kind":"file","path":"/other"}`},
		{`{"kind":"terminal"}`, `{"kind":"terminal","cwd":"/no/such/dir","end_running":true}`},
		{`{"url":"https://a.example/","where":"local"}`, `{"kind":"web","url":"https://b.example/"}`},
		{`{"url":"https://a.example/"}`, `{"kind":"web","url":"https://b.example/","where":"local"}`},
	} {
		var made Tab
		if rec := s.call("POST", tabs, c.create, &made); rec.Code != 201 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		rev, sessions := s.h.store.Tree().Rev, len(s.terms.cwds)
		// A box page's icon arrives by itself, at any moment between the two reads.
		got, stored := s.become(made.ID, c.again), s.tab(made.ID)
		got.FaviconURL, stored.FaviconURL = "", ""
		if !reflect.DeepEqual(got, stored) || got.URL != made.URL || got.Path != made.Path || got.TerminalID != made.TerminalID || got.Where != made.Where {
			t.Errorf("%s then %s: %+v", c.create, c.again, got)
		}
		if s.h.store.Tree().Rev != rev || len(s.terms.cwds) != sessions || len(s.killed()) != 0 {
			t.Errorf("%s then %s changed something", c.create, c.again)
		}
	}
	s.expectError("POST", "/web/tabs/t-99999999/become", `{"kind":"file","path":"/a"}`, 404, CodeNotFound)
}

func TestATabThatBecameAnotherKindIsStoredAsThatKind(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tabs := "/web/workspaces/" + ws.ID + "/tabs"
	var page, local, file, term Tab
	s.call("POST", tabs, `{"url":"https://a.example/","pinned":true}`, &page)
	s.call("POST", tabs, `{"url":"https://l.example/","where":"local","title":"L","history":[{"url":"https://l.example/"}],"history_index":0,"scroll":{"x":0,"y":9}}`, &local)
	s.call("POST", tabs, `{"kind":"file","path":"/a","view_state":{"mode":"edit"}}`, &file)
	term = s.createTerminal(ws.ID, `{"kind":"terminal","pinned":true,"cwd":"`+s.home+`"}`)
	s.h.ReconcileShell()
	want := map[string]Tab{
		page.ID:  s.become(page.ID, `{"kind":"file","path":"file:///a/"}`),
		local.ID: s.become(local.ID, `{"kind":"terminal"}`),
		file.ID:  s.become(file.ID, `{"kind":"web","url":"https://f.example/","where":"local","title":"F"}`),
		term.ID:  s.become(term.ID, `{"kind":"web","url":"https://t.example/"}`),
	}
	if got := want[local.ID]; got.Scroll != nil || got.History != nil || got.HistoryIndex != nil || got.URL != "" || got.Title != "" {
		t.Errorf("a terminal kept a page: %+v", got)
	}
	if got := want[file.ID]; got.ViewState != nil || got.Path != "" || got.LastOpenedAt == nil {
		t.Errorf("a page kept a file: %+v", got)
	}
	if got := want[term.ID]; got.Terminal != nil || got.TerminalID != "" || got.PinnedCwd != "" || got.PinnedURL != "https://t.example/" || got.LastOpenedAt != nil {
		t.Errorf("a page kept a terminal: %+v", got)
	}

	raw, _, _, err := readTree(filepath.Join(s.h.dir, "tree.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tab := range raw.Tabs {
		w := want[tab.ID]
		if w.Kind == KindWeb && w.Where == WhereBox {
			w.Title = tab.Title
		}
		if tab.Kind != w.Kind || tab.URL != w.URL || tab.Path != w.Path || tab.TerminalID != w.TerminalID || tab.Where != w.Where || tab.Pinned != w.Pinned ||
			tab.PinnedURL != w.PinnedURL || tab.PinnedPath != w.PinnedPath || tab.PinnedCwd != w.PinnedCwd || tab.Order != w.Order || tab.Title != w.Title {
			t.Errorf("stored %+v, answered %+v", tab, w)
		}
	}
	reopened, err := Open(Options{Dir: s.h.dir, Profiles: NewDirProfiles(filepath.Join(s.h.dir, "profiles")), Sink: &recordingSink{}, Now: s.h.clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := reopened.Tree().Tabs; len(got) != 4 {
		t.Fatalf("%d tabs after a restart", len(got))
	}
	for _, tab := range reopened.Tree().Tabs {
		w := want[tab.ID]
		if w.Kind == KindWeb && w.Where == WhereBox {
			w.State, w.Loading, w.Title, w.CanBack, w.CanForward, w.FaviconURL = tab.State, tab.Loading, tab.Title, tab.CanBack, tab.CanForward, tab.FaviconURL
		}
		if w.Kind == KindTerminal {
			w.State = tab.State
		}
		w.LastUsedAt, w.ExpiresAt = tab.LastUsedAt, tab.ExpiresAt
		if !reflect.DeepEqual(tab, w) {
			t.Errorf("after a restart:\n%+v\nwant\n%+v", tab, w)
		}
	}
}

func TestViewersOfATerminalThatBecomesAnotherKindAreToldItEnded(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tab := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	srv := httptest.NewServer(s.mux)
	defer srv.Close()
	viewers := []*websocket.Conn{dialPTY(t, srv, tab.ID, ""), dialPTY(t, srv, tab.ID, "")}
	for _, v := range viewers {
		readFrame(t, v)
	}
	conn := s.terms.conn(tab.TerminalID)

	s.become(tab.ID, `{"kind":"file","path":"/a"}`)
	for _, v := range viewers {
		if kind, data := readFrame(t, v); kind != websocket.TextMessage || !strings.Contains(data, `"closed"`) || !strings.Contains(data, "terminal_ended") {
			t.Fatalf("%d %q", kind, data)
		}
		if _, _, err := v.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
			t.Fatalf("the stream stayed open: %v", err)
		}
	}
	if !conn.isClosed() {
		t.Fatal("the connection to the session stayed open")
	}
	s.h.shell.mu.Lock()
	hubs := len(s.h.shell.ptys)
	s.h.shell.mu.Unlock()
	if hubs != 0 {
		t.Fatalf("%d terminal streams left", hubs)
	}
	s.expectError("GET", "/web/tabs/"+tab.ID+"/pty", "", 409, CodeTabNotTerminal)

	again := s.become(tab.ID, `{"kind":"terminal"}`)
	fresh := dialPTY(t, srv, tab.ID, "")
	if kind, data := readFrame(t, fresh); kind != websocket.BinaryMessage || data != "replay" || s.terms.conn(again.TerminalID) == conn {
		t.Fatalf("the tab's new terminal does not stream: %d %q", kind, data)
	}
}

func TestATabThatBecomesAPageThatDoesNotOpenStaysFrozenOnItsAddress(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	term := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.h.procs.mu.Lock()
	s.h.procs.failure = fmt.Errorf("no display")
	s.h.procs.mu.Unlock()
	if rec := s.call("POST", "/web/tabs/"+term.ID+"/become", `{"kind":"web","url":"https://a.example/"}`, nil); rec.Code < 500 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if d := s.tab(term.ID); d.Kind != KindWeb || d.State != TabFrozen || d.URL != "https://a.example/" || d.TerminalID != "" {
		t.Fatalf("%+v", d)
	}
	if k := s.killed(); len(k) != 1 || k[0] != term.TerminalID {
		t.Fatalf("killed %v", k)
	}
}

func TestBecomeRefusesATerminalItCannotReadOrThatHoldsAJob(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	missing := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.terms.mu.Lock()
	delete(s.terms.sessions, missing.TerminalID)
	s.terms.mu.Unlock()
	s.expectError("POST", "/web/tabs/"+missing.ID+"/become", `{"kind":"file","path":"/a"}`, 409, CodeTerminalBusy)

	job := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.terms.mu.Lock()
	s.terms.jobs[job.TerminalID] = true
	s.terms.mu.Unlock()
	s.expectError("POST", "/web/tabs/"+job.ID+"/become", `{"kind":"file","path":"/a"}`, 409, CodeTerminalBusy)
	if len(s.killed()) != 0 {
		t.Fatalf("killed %v", s.killed())
	}
	for _, id := range []string{missing.ID, job.ID} {
		if got := s.become(id, `{"kind":"file","path":"/a","end_running":true}`); got.Kind != KindFile {
			t.Fatalf("%+v", got)
		}
	}
}

func TestOpeningAGoneShellWhileItsTabBecomesAnotherKindLeavesNoSession(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tab := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.terms.mu.Lock()
	delete(s.terms.sessions, tab.TerminalID)
	s.terms.mu.Unlock()
	s.h.ReconcileShell()

	starting, release := make(chan struct{}), make(chan struct{})
	s.terms.hook = func(op, _ string) {
		if op == "create" {
			close(starting)
			<-release
		}
	}
	opened, became := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := s.h.MarkOpened(tab.ID)
		opened <- err
	}()
	<-starting
	go func() {
		_, err := s.h.Become(context.Background(), tab.ID, TabBecome{Kind: KindFile, Path: "/a"})
		became <- err
	}()
	select {
	case err := <-became:
		became <- err
		t.Error("the tab became a file while its shell was starting")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-opened
	if err := <-became; err != nil {
		t.Fatal(err)
	}
	if n := s.sessions(); n != 0 {
		t.Fatalf("%d sessions left with no tab", n)
	}
}

// A page's report can be held up for as long as its browser likes. One that arrives after its tab
// became a terminal and then a page again finds a page under its tab's id, but not its own.
func TestWhatAPageReportsAfterItsTabBecameAPageAgainIsDropped(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	var page Tab
	if rec := s.call("POST", "/web/workspaces/"+ws.ID+"/tabs", `{"url":"https://a.example/first"}`, &page); rec.Code != 201 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	first, _ := s.h.liveOf(page.ID)
	if first == nil {
		t.Fatal("the first page is not live")
	}
	s.become(page.ID, `{"kind":"terminal"}`)
	s.become(page.ID, `{"kind":"web","url":"https://b.example/second"}`)
	second, _ := s.h.liveOf(page.ID)
	if second == nil || second == first || second.content == first.content {
		t.Fatalf("the second page is %+v, the first %+v", second, first)
	}
	want := s.tab(page.ID)

	url, title, icon, reason, version := "https://a.example/late", "Late", "/web/tabs/"+page.ID+"/favicon?v=1", "process_exit", 3
	s.h.report(first, TabUpdate{URL: &url, Title: &title, Loading: to(true), CanBack: to(true)})
	s.h.report(first, TabUpdate{FaviconURL: &icon})
	s.h.report(first, TabUpdate{State: to(TabCrashed), Loading: to(false), CrashReason: &reason, SnapshotVersion: &version})
	if got := s.tab(page.ID); !sameContent(got, want) || got.State != TabLive || got.URL != want.URL || got.Title != want.Title || got.FaviconURL != want.FaviconURL || got.CrashReason != "" || got.SnapshotVersion != want.SnapshotVersion {
		t.Errorf("the second page's tab took the first page's report:\n%+v\n%+v", got, want)
	}
	before := s.tab(page.ID).LastUsedAt
	s.h.report(first, TabUpdate{Activity: true, URL: &url})
	if got := s.tab(page.ID); got.URL != want.URL || got.LastUsedAt.Before(before) {
		t.Errorf("a use with the first page's report wrote %+v", got)
	}

	// The page that is there still reports.
	s.h.report(second, TabUpdate{Title: &title})
	if got := s.tab(page.ID); got.Title != title {
		t.Errorf("the second page's own report was dropped: %+v", got)
	}
	if err := validateTree(s.h.store.Tree()); err != nil {
		t.Error(err)
	}
}

// A kill that fails after the tab was rewritten cannot be refused any more: the session is ended at a
// later reconcile, and a new session that took its id meanwhile is left alone.
func TestASessionThatCouldNotBeEndedWhenItsTabBecameAnotherKindIsEndedLater(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tab := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.terms.mu.Lock()
	s.terms.killErr = errors.New("tmux did not answer")
	s.terms.mu.Unlock()
	if got := s.become(tab.ID, `{"kind":"file","path":"/a"}`); got.Kind != KindFile || got.TerminalID != "" {
		t.Fatalf("%+v", got)
	}
	s.h.ReconcileShell()
	if n := s.sessions(); n != 1 {
		t.Fatalf("%d sessions while the kill fails, want the one that is left", n)
	}
	s.terms.mu.Lock()
	s.terms.killErr = nil
	s.terms.mu.Unlock()
	s.h.ReconcileShell()
	if n, killed := s.sessions(), s.killed(); n != 0 || !slices.Equal(killed, []string{tab.TerminalID}) {
		t.Fatalf("%d sessions left, killed %v", n, killed)
	}
	s.h.ReconcileShell()
	if killed := s.killed(); len(killed) != 1 {
		t.Fatalf("a session that is gone was killed again: %v", killed)
	}

	// The session ends on its own after its kill failed, and a new tab's session gets its id.
	second := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.terms.mu.Lock()
	s.terms.killErr = errors.New("tmux did not answer")
	s.terms.mu.Unlock()
	s.become(second.ID, `{"kind":"file","path":"/b"}`)
	s.terms.mu.Lock()
	s.terms.killErr = nil
	delete(s.terms.sessions, second.TerminalID)
	s.terms.next--
	s.terms.mu.Unlock()
	third := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	if third.TerminalID != second.TerminalID {
		t.Fatalf("the new session is %s, want the id %s again", third.TerminalID, second.TerminalID)
	}
	s.h.ReconcileShell()
	if n, got := s.sessions(), s.tab(third.ID); n != 1 || got.State != TabLive {
		t.Fatalf("the session of a new tab was ended for an older one of its id: %d sessions, %+v", n, got)
	}
}

func TestWhatAPageReportsAfterItsTabBecameAnotherKindIsDropped(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tabs := "/web/workspaces/" + ws.ID + "/tabs"
	for _, kind := range []string{`{"kind":"terminal"}`, `{"kind":"file","path":"/a"}`} {
		var page Tab
		if rec := s.call("POST", tabs, `{"url":"https://a.example/box"}`, &page); rec.Code != 201 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		s.become(page.ID, kind)
		want := s.tab(page.ID)
		// What the page's navigation, icon, crash and close write, arriving after the commit.
		url, title, icon, reason, version := "https://a.example/late", "Late", "/web/tabs/"+page.ID+"/favicon?v=1", "process_exit", 3
		s.h.setState(page.ID, TabUpdate{URL: &url, Title: &title, Loading: to(true), CanBack: to(true), CanForward: to(true)})
		s.h.setState(page.ID, TabUpdate{FaviconURL: &icon})
		s.h.setState(page.ID, TabUpdate{State: to(TabCrashed), Loading: to(false), CrashReason: &reason, SnapshotVersion: &version})
		s.h.setState(page.ID, TabUpdate{State: to(TabFrozen), Loading: to(false), SnapshotVersion: &version})
		if got := s.tab(page.ID); !sameContent(got, want) || got.State != want.State || got.URL != "" || got.Title != want.Title || got.FaviconURL != "" || got.Loading || got.CanBack || got.CrashReason != "" || got.SnapshotVersion != 0 {
			t.Errorf("%s took a page's report:\n%+v\n%+v", kind, got, want)
		}
		before := s.tab(page.ID).LastUsedAt
		s.h.setState(page.ID, TabUpdate{Activity: true, URL: &url})
		if got := s.tab(page.ID); got.URL != "" || got.LastUsedAt.Before(before) {
			t.Errorf("%s: a use with a report wrote %+v", kind, got)
		}
	}
	if err := validateTree(s.h.store.Tree()); err != nil {
		t.Error(err)
	}
}
