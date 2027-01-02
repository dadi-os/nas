package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type fakeConn struct {
	out    chan []byte
	mu     sync.Mutex
	input  []byte
	sizes  [][2]int
	closed bool
}

func newFakeConn() *fakeConn { return &fakeConn{out: make(chan []byte, 1024)} }

func (c *fakeConn) Output() <-chan []byte { return c.out }
func (c *fakeConn) Write(p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.input = append(c.input, p...)
	return nil
}
func (c *fakeConn) Resize(cols, rows int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sizes = append(c.sizes, [2]int{cols, rows})
	return nil
}
func (c *fakeConn) Replay() ([]byte, error) { return []byte("replay"), nil }
func (c *fakeConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.out)
	}
	return nil
}
func (c *fakeConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}
func (c *fakeConn) lastSize() [2]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.sizes) == 0 {
		return [2]int{}
	}
	return c.sizes[len(c.sizes)-1]
}
func (c *fakeConn) typed() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.input)
}

type fakeTerminals struct {
	mu        sync.Mutex
	home      string
	next      int
	sessions  map[string]TerminalState
	cwds      []string
	killed    []string
	changed   []string
	histories []string
	forgotten []string
	helpers   map[string]string
	// jobs marks sessions that are not idle though List does not call them busy.
	jobs     map[string]bool
	conns    map[string]*fakeConn
	attaches int
	// lists counts List calls; stuck keeps a shell where it is when ChangeDir sends it elsewhere.
	lists int
	stuck bool
	// refuse is what ChangeDir answers an idle shell with, nil to send it.
	refuse error
	// hook, when set, is called before a session is created ("create", the tab) or killed ("kill",
	// the session).
	hook func(op, id string)
	// killErr is what Kill answers, leaving the session, nil to end it.
	killErr error
}

func newFakeTerminals(home string) *fakeTerminals {
	return &fakeTerminals{home: home, sessions: map[string]TerminalState{}, helpers: map[string]string{}, jobs: map[string]bool{}, conns: map[string]*fakeConn{}}
}

func (f *fakeTerminals) Home() string { return f.home }
func (f *fakeTerminals) Create(cwd, history string) (string, string, error) {
	if f.hook != nil {
		f.hook("create", history)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.histories = append(f.histories, history)
	if cwd != "" && !isDir(cwd) {
		return "", "", Error{400, CodeInvalidRequest, "cwd must be an existing directory"}
	}
	f.next++
	id := fmt.Sprintf("t%d", f.next)
	f.cwds = append(f.cwds, cwd)
	dir := cwd
	if dir == "" {
		dir = f.home
	}
	f.sessions[id] = TerminalState{Cwd: dir}
	return id, dir, nil
}
func (f *fakeTerminals) Kill(id string) error {
	if f.hook != nil {
		f.hook("kill", id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killErr != nil {
		return f.killErr
	}
	f.killed = append(f.killed, id)
	delete(f.sessions, id)
	if c := f.conns[id]; c != nil {
		_ = c.Close()
	}
	return nil
}
func (f *fakeTerminals) Forget(history string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forgotten = append(f.forgotten, history)
	return nil
}
func (f *fakeTerminals) List() (map[string]TerminalState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	out := map[string]TerminalState{}
	for k, v := range f.sessions {
		out[k] = v
	}
	return out, nil
}
func (f *fakeTerminals) Idle(id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[id]
	if !ok {
		return false, ErrTerminalGone
	}
	return !s.Busy && !f.jobs[id], nil
}
func (f *fakeTerminals) ChangeDir(id, dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessions[id].Busy {
		return ErrTerminalBusy
	}
	if f.refuse != nil {
		return f.refuse
	}
	f.changed = append(f.changed, id+" "+dir)
	if s, ok := f.sessions[id]; ok && !f.stuck {
		s.Cwd = dir
		f.sessions[id] = s
	}
	return nil
}
func (f *fakeTerminals) Dir(dir string) (string, error) {
	if !isDir(dir) {
		return "", Error{400, CodeInvalidRequest, "cwd must be an existing directory"}
	}
	return filepath.Clean(dir), nil
}
func (f *fakeTerminals) Cwd(id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[id]
	if !ok {
		return "", ErrTerminalGone
	}
	return s.Cwd, nil
}
func (f *fakeTerminals) listed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}
func (f *fakeTerminals) Helper(id string) (HelperState, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	status, ok := f.helpers[id]
	state := HelperState{Status: status}
	if status == "working" {
		state.Driving = &Driving{Task: "task/terminal/" + id, Since: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), Instruction: "job"}
	}
	return state, ok
}
func (f *fakeTerminals) Attach(id string, cols, rows int) (TerminalConn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sessions[id]; !ok {
		return nil, ErrTerminalGone
	}
	f.attaches++
	c := newFakeConn()
	f.conns[id] = c
	return c, nil
}
func (f *fakeTerminals) conn(id string) *fakeConn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conns[id]
}
func (f *fakeTerminals) set(id string, s TerminalState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[id] = s
}

type shellAPI struct {
	*api
	terms *fakeTerminals
	home  string
}

func newShellAPI(t *testing.T) *shellAPI {
	a := newAPI(t)
	s := &shellAPI{api: a, terms: newFakeTerminals(t.TempDir())}
	s.home = s.terms.home
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	if err := a.h.StartShell(ShellConfig{Terminals: s.terms, Every: time.Hour}, stop); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *shellAPI) createTerminal(ws, body string) Tab {
	s.t.Helper()
	var tab Tab
	if rec := s.call("POST", "/web/workspaces/"+ws+"/tabs", body, &tab); rec.Code != 201 && rec.Code != 200 {
		s.t.Fatalf("create terminal: %d %s", rec.Code, rec.Body)
	}
	return tab
}

func (s *shellAPI) tab(id string) Tab {
	s.t.Helper()
	var d TabDetail
	if rec := s.call("GET", "/web/tabs/"+id, "", &d); rec.Code != 200 {
		s.t.Fatalf("get tab: %d %s", rec.Code, rec.Body)
	}
	return d.Tab
}

func lastState(s *shellAPI, id string) (TabStateEvent, bool) {
	events := s.h.sink.tabStates()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Tab == id {
			return events[i], true
		}
	}
	return TabStateEvent{}, false
}

func TestTerminalTabLifecycleIsIdempotentAndKillsItsSession(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	folder, _, err := s.h.store.CreateFolder(ws.ID, FolderCreate{Name: "p"})
	if err != nil {
		t.Fatal(err)
	}
	tab := s.createTerminal(ws.ID, fmt.Sprintf(`{"id":"t-00000001","kind":"terminal","folder_id":%q}`, folder.ID))
	if tab.Kind != KindTerminal || tab.TerminalID != "t1" || tab.State != TabLive || tab.FolderID != folder.ID {
		t.Fatalf("%+v", tab)
	}
	if s.terms.cwds[0] != "" {
		t.Fatalf("a folder changed the cwd: %q", s.terms.cwds[0])
	}

	var again Tab
	if rec := s.call("POST", "/web/workspaces/"+ws.ID+"/tabs", `{"id":"t-00000001","kind":"terminal"}`, &again); rec.Code != 200 || again.TerminalID != "t1" {
		t.Fatalf("%d %+v", rec.Code, again)
	}
	if len(s.terms.cwds) != 1 {
		t.Fatalf("a repeated create started another session: %v", s.terms.cwds)
	}
	other := s.h.workspace(t, "o")
	s.expectError("POST", "/web/workspaces/"+other.ID+"/tabs", `{"id":"t-00000001","kind":"terminal"}`, 409, CodeTabIDConflict)
	s.expectError("POST", "/web/workspaces/"+ws.ID+"/tabs", `{"kind":"terminal","terminal_id":"t7"}`, 400, CodeInvalidRequest)
	s.expectError("POST", "/web/workspaces/"+ws.ID+"/tabs", `{"kind":"terminal","cwd":"/no/such/dir"}`, 400, CodeInvalidRequest)
	if len(s.terms.sessions) != 1 {
		t.Fatalf("a refused create left a session: %v", s.terms.sessions)
	}

	s.expectError("PATCH", "/web/tabs/"+tab.ID, `{"title":"build"}`, 400, CodeInvalidRequest)
	s.expectError("POST", "/web/tabs/"+tab.ID+"/navigate", `{"action":"reload"}`, 409, CodeTabNotWeb)
	web := s.createTerminal(ws.ID, `{"url":"https://a.example/"}`)
	s.expectError("PATCH", "/web/tabs/"+web.ID, `{"title":"x"}`, 400, CodeInvalidRequest)

	if rec := s.call("DELETE", "/web/tabs/"+tab.ID, "", nil); rec.Code != 204 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(s.terms.killed) != 1 || s.terms.killed[0] != "t1" {
		t.Fatalf("killed %v", s.terms.killed)
	}
	s.expectError("GET", "/web/tabs/"+tab.ID, "", 404, CodeNotFound)
}

func TestTerminalCwdFromFileURLOrHome(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	if err := os.Mkdir(filepath.Join(s.home, "Projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.createTerminal(ws.ID, `{"kind":"terminal","cwd":"file://`+filepath.Join(s.home, "Projects")+`"}`)
	want := []string{"", filepath.Join(s.home, "Projects")}
	for i, w := range want {
		if s.terms.cwds[i] != w {
			t.Fatalf("cwds %q, want %q", s.terms.cwds, want)
		}
	}
}

func TestFreezeUnloadsATerminalTabAndOpeningItStartsAShellWhereItWasWithItsHistory(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tab := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	work := t.TempDir()
	s.terms.set(tab.TerminalID, TerminalState{Busy: true, Command: "npm run dev", Cwd: work})

	var unloaded Tab
	if rec := s.call("POST", "/web/tabs/"+tab.ID+"/freeze", "", &unloaded); rec.Code != 200 {
		t.Fatalf("unload: %d %s", rec.Code, rec.Body)
	}
	if unloaded.State != TabGone || unloaded.Terminal == nil || unloaded.Terminal.Alive || unloaded.Terminal.Busy || unloaded.Terminal.Command != "" || unloaded.Terminal.Cwd != work {
		t.Fatalf("%+v %+v", unloaded, unloaded.Terminal)
	}
	if len(s.terms.killed) != 1 || s.terms.killed[0] != tab.TerminalID || len(s.terms.forgotten) != 0 {
		t.Fatalf("killed %v forgotten %v", s.terms.killed, s.terms.forgotten)
	}
	if e, ok := lastState(s, tab.ID); !ok || e.State != TabGone {
		t.Fatalf("no gone event: %+v", e)
	}
	// Again changes nothing, and a reconcile leaves it unloaded where it was.
	if rec := s.call("POST", "/web/tabs/"+tab.ID+"/freeze", "", &unloaded); rec.Code != 200 || len(s.terms.killed) != 1 {
		t.Fatalf("again: %d killed %v", rec.Code, s.terms.killed)
	}
	s.h.ReconcileShell()
	if got := s.tab(tab.ID); got.State != TabGone || got.Terminal == nil || got.Terminal.Cwd != work {
		t.Fatalf("after reconcile: %+v %+v", got, got.Terminal)
	}

	var opened Tab
	if rec := s.call("POST", "/web/tabs/"+tab.ID+"/opened", "", &opened); rec.Code != 200 {
		t.Fatalf("open: %d %s", rec.Code, rec.Body)
	}
	if got := s.tab(tab.ID); got.State != TabLive || got.TerminalID == tab.TerminalID {
		t.Fatalf("not started again: %+v", got)
	}
	if n := len(s.terms.cwds); s.terms.cwds[n-1] != work || s.terms.histories[n-1] != tab.ID {
		t.Fatalf("started in %q with history %q", s.terms.cwds[n-1], s.terms.histories[n-1])
	}
}

func TestFreezeStillRefusesAFileTabAndAnAgentsTerminal(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	var file Tab
	if rec := s.call("POST", "/web/workspaces/"+ws.ID+"/tabs", fmt.Sprintf(`{"kind":"file","path":%q}`, s.home), &file); rec.Code != 201 {
		t.Fatalf("file tab: %d %s", rec.Code, rec.Body)
	}
	if rec := s.call("POST", "/web/tabs/"+file.ID+"/freeze", "", nil); rec.Code != 409 || !strings.Contains(rec.Body.String(), CodeTabNotWeb) {
		t.Fatalf("file tab: %d %s", rec.Code, rec.Body)
	}
}

func TestReconcileMarksVanishedTerminalsGoneAndReportsStrangersOnce(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tab := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	rev := s.h.store.Tree().Rev

	s.terms.set(tab.TerminalID, TerminalState{Busy: true, Command: "npm run dev", Cwd: "/work"})
	s.h.ReconcileShell()
	eventually(t, "busy state", func() bool {
		e, ok := lastState(s, tab.ID)
		return ok && e.Terminal != nil && e.Terminal.Busy && e.Terminal.Cwd == "/work" && e.State == TabLive
	})

	s.terms.set("t8", TerminalState{})
	s.terms.set("t9", TerminalState{})
	s.terms.helpers["t9"] = "idle"
	s.h.ReconcileShell()
	s.h.ReconcileShell()
	s.h.ReconcileShell()
	if n := strings.Count(logs.String(), LogTerminalOrphan); n != 1 || !strings.Contains(logs.String(), "terminal=t8") || strings.Contains(logs.String(), "terminal=t9") {
		t.Fatalf("orphan reports: %s", logs.String())
	}
	if _, ok := s.terms.sessions["t8"]; !ok || len(s.terms.killed) != 0 {
		t.Fatal("a stray session was adopted or killed")
	}

	s.terms.mu.Lock()
	delete(s.terms.sessions, tab.TerminalID)
	s.terms.mu.Unlock()
	s.h.ReconcileShell()
	eventually(t, "gone state", func() bool {
		e, ok := lastState(s, tab.ID)
		return ok && e.State == TabGone && e.Terminal != nil && !e.Terminal.Alive
	})
	if got := s.tab(tab.ID); got.State != TabGone {
		t.Fatalf("%+v", got)
	}
	if s.h.store.Tree().Rev != rev {
		t.Fatal("a live-state change bumped rev")
	}
	s.expectError("GET", "/web/tabs/"+tab.ID+"/pty", "", 409, CodeTerminalGone)

	s.terms.set(tab.TerminalID, TerminalState{Cwd: "/someone-else"})
	s.h.ReconcileShell()
	if got := s.tab(tab.ID); got.State != TabGone {
		t.Fatalf("a later session with the gone tab's id revived it: %+v", got)
	}
	if rec := s.call("DELETE", "/web/tabs/"+tab.ID, "", nil); rec.Code != 204 {
		t.Fatalf("closing a gone tab: %d %s", rec.Code, rec.Body)
	}
	for _, id := range s.terms.killed {
		if id == tab.TerminalID {
			t.Fatal("closing a gone tab killed the session that now has its old id")
		}
	}
}

func TestShellRoutesAnswerUnavailableBeforeStart(t *testing.T) {
	a := newAPI(t)
	ws := a.h.workspace(t, "w")
	a.expectError("POST", "/web/workspaces/"+ws.ID+"/tabs", `{"kind":"terminal"}`, 503, CodeWebUnavailable)
}

func dialPTY(t *testing.T, srv *httptest.Server, tab, query string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/web/tabs/" + tab + "/pty" + query
	ws, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		body := ""
		if resp != nil {
			body = resp.Status
		}
		t.Fatalf("dial: %v %s", err, body)
	}
	t.Cleanup(func() { ws.Close() })
	return ws
}

func readFrame(t *testing.T, ws *websocket.Conn) (int, string) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	kind, data, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return kind, string(data)
}

func TestPTYStreamsOutputToEveryViewerTakesInputAndResizesToTheSmallest(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tab := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	srv := httptest.NewServer(s.mux)
	defer srv.Close()

	a := dialPTY(t, srv, tab.ID, "?cols=120&rows=40")
	if kind, data := readFrame(t, a); kind != websocket.BinaryMessage || data != "replay" {
		t.Fatalf("first frame %d %q", kind, data)
	}
	b := dialPTY(t, srv, tab.ID, "?cols=100&rows=50")
	readFrame(t, b)
	conn := s.terms.conn(tab.TerminalID)
	if s.terms.attaches != 1 {
		t.Fatalf("a second viewer opened a second connection: %d", s.terms.attaches)
	}
	eventually(t, "smallest size", func() bool { return conn.lastSize() == [2]int{100, 40} })

	conn.out <- []byte("hello")
	for _, v := range []*websocket.Conn{a, b} {
		if kind, data := readFrame(t, v); kind != websocket.BinaryMessage || data != "hello" {
			t.Fatalf("%d %q", kind, data)
		}
	}
	if err := b.WriteMessage(websocket.BinaryMessage, []byte("ls\r")); err != nil {
		t.Fatal(err)
	}
	if err := a.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":60,"rows":20}`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "input", func() bool { return conn.typed() == "ls\r" })
	eventually(t, "resize", func() bool { return conn.lastSize() == [2]int{60, 20} })

	b.Close()
	eventually(t, "size after a viewer left", func() bool { return conn.lastSize() == [2]int{60, 20} })
	if conn.isClosed() {
		t.Fatal("the connection closed with a viewer left")
	}
	a.Close()
	eventually(t, "last viewer frees the connection", func() bool { return conn.isClosed() })
	eventually(t, "hub forgotten", func() bool {
		s.h.shell.mu.Lock()
		defer s.h.shell.mu.Unlock()
		return len(s.h.shell.ptys) == 0
	})
}

func TestPTYRefusesBadRequestsAndEndsWhenTheTerminalEnds(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tab := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	web := s.createTerminal(ws.ID, `{"url":"https://a.example/"}`)
	s.expectError("GET", "/web/tabs/"+web.ID+"/pty", "", 409, CodeTabNotTerminal)
	s.expectError("GET", "/web/tabs/"+tab.ID+"/pty?cols=0", "", 400, CodeInvalidRequest)
	s.expectError("GET", "/web/tabs/t-ffffffff/pty", "", 404, CodeNotFound)

	srv := httptest.NewServer(s.mux)
	defer srv.Close()
	v := dialPTY(t, srv, tab.ID, "")
	readFrame(t, v)
	if err := v.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":0,"rows":5}`)); err != nil {
		t.Fatal(err)
	}
	_ = v.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := v.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseUnsupportedData) {
		t.Fatalf("a bad resize frame: %v", err)
	}

	v = dialPTY(t, srv, tab.ID, "")
	readFrame(t, v)
	conn := s.terms.conn(tab.TerminalID)
	conn.out <- []byte("bye")
	readFrame(t, v)
	if err := s.terms.Kill(tab.TerminalID); err != nil {
		t.Fatal(err)
	}
	kind, data := readFrame(t, v)
	var notice ptyNotice
	if kind != websocket.TextMessage || json.Unmarshal([]byte(data), &notice) != nil || notice.Type != "closed" {
		t.Fatalf("%d %q", kind, data)
	}
}

func TestPTYDropsAViewerThatFallsBehind(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tab := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	sh, _ := s.h.shellOf()
	slow, hub, err := s.h.joinPTY(sh, s.tab(tab.ID), 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	fast, _, err := s.h.joinPTY(sh, s.tab(tab.ID), 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	conn := s.terms.conn(tab.TerminalID)
	seen := 0
	for i := 0; i < ptyViewerBuffer+10; i++ {
		conn.out <- []byte("x")
		select {
		case <-fast.frames:
			seen++
		case <-time.After(5 * time.Second):
			t.Fatalf("the fast viewer starved after %d frames", seen)
		}
	}
	eventually(t, "slow viewer dropped", func() bool {
		sh.mu.Lock()
		defer sh.mu.Unlock()
		_, in := hub.viewers[slow]
		return !in && len(hub.viewers) == 1
	})
	s.h.leavePTY(sh, hub, fast)
	if seen != ptyViewerBuffer+10 {
		t.Fatalf("the fast viewer saw %d frames", seen)
	}
	eventually(t, "connection freed", func() bool { return conn.isClosed() })
}

func TestTabGoneIsRefusedOnWebTabs(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	tab, err := h.CreateTab(ws.ID, TabCreate{URL: "https://a.example/"})
	if err != nil {
		t.Fatal(err)
	}
	gone := TabGone
	if err := h.UpdateTab(tab.ID, TabUpdate{State: &gone}); err == nil || !strings.Contains(err.Error(), "only a terminal tab") {
		t.Fatalf("%v", err)
	}
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
