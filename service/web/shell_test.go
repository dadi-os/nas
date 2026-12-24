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
	mu       sync.Mutex
	home     string
	next     int
	sessions map[string]TerminalState
	cwds     []string
	killed   []string
	helpers  map[string]string
	conns    map[string]*fakeConn
	attaches int
}

func newFakeTerminals(home string) *fakeTerminals {
	return &fakeTerminals{home: home, sessions: map[string]TerminalState{}, helpers: map[string]string{}, conns: map[string]*fakeConn{}}
}

func (f *fakeTerminals) Home() string { return f.home }
func (f *fakeTerminals) Create(cwd string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cwd != "" && !isDir(cwd) {
		return "", "", Error{400, CodeInvalidRequest, "cwd must be an existing directory"}
	}
	f.next++
	id := fmt.Sprintf("t%d", f.next)
	f.cwds = append(f.cwds, cwd)
	f.sessions[id] = TerminalState{Cwd: cwd}
	return id, cwd, nil
}
func (f *fakeTerminals) Kill(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = append(f.killed, id)
	delete(f.sessions, id)
	if c := f.conns[id]; c != nil {
		_ = c.Close()
	}
	return nil
}
func (f *fakeTerminals) List() (map[string]TerminalState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]TerminalState{}
	for k, v := range f.sessions {
		out[k] = v
	}
	return out, nil
}
func (f *fakeTerminals) Helper(id string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	status, ok := f.helpers[id]
	return status, ok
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

type fakeTasks struct {
	mu    sync.Mutex
	tasks map[string]TaskInfo
}

func (f *fakeTasks) Task(kind, id string) (TaskInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.tasks[kind+"/"+id]; ok {
		return t, nil
	}
	return TaskInfo{}, ErrTaskNotFound
}
func (f *fakeTasks) set(key string, t *TaskInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t == nil {
		delete(f.tasks, key)
		return
	}
	f.tasks[key] = *t
}

type shellAPI struct {
	*api
	terms *fakeTerminals
	tasks *fakeTasks
	home  string
}

func newShellAPI(t *testing.T) *shellAPI {
	a := newAPI(t)
	s := &shellAPI{api: a, terms: newFakeTerminals(t.TempDir()), tasks: &fakeTasks{tasks: map[string]TaskInfo{}}}
	s.home = s.terms.home
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	if err := a.h.StartShell(ShellConfig{Terminals: s.terms, Tasks: s.tasks, Every: time.Hour}, stop); err != nil {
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
	project := filepath.Join(t.TempDir(), "proj")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	folder, _, err := s.h.store.CreateFolder(ws.ID, FolderCreate{Name: "p", Path: project})
	if err != nil {
		t.Fatal(err)
	}
	tab := s.createTerminal(ws.ID, fmt.Sprintf(`{"id":"t-00000001","kind":"terminal","folder_id":%q}`, folder.ID))
	if tab.Kind != KindTerminal || tab.TerminalID != "t1" || tab.State != TabLive || tab.FolderID != folder.ID {
		t.Fatalf("%+v", tab)
	}
	if s.terms.cwds[0] != project {
		t.Fatalf("the folder's bound path was not the cwd: %q", s.terms.cwds[0])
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

	var patched TabPatched
	if rec := s.call("PATCH", "/web/tabs/"+tab.ID, `{"title":"build"}`, &patched); rec.Code != 200 || patched.Tab.Title != "build" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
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

func TestTerminalCwdFromFileURLHomeAndUnresolvableFolder(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	if err := os.Mkdir(filepath.Join(s.home, "Projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	box, _, _ := s.h.store.CreateFolder(ws.ID, FolderCreate{Name: "b", Path: "file://" + filepath.Join(s.home, "Projects")})
	missing, _, _ := s.h.store.CreateFolder(ws.ID, FolderCreate{Name: "m", Path: "file://" + filepath.Join(s.home, "Nope")})
	s.createTerminal(ws.ID, `{"kind":"terminal","folder_id":"`+box.ID+`"}`)
	s.createTerminal(ws.ID, `{"kind":"terminal","folder_id":"`+missing.ID+`"}`)
	s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.createTerminal(ws.ID, `{"kind":"terminal","cwd":"file://`+filepath.Join(s.home, "Projects")+`"}`)
	want := []string{filepath.Join(s.home, "Projects"), "", "", filepath.Join(s.home, "Projects")}
	for i, w := range want {
		if s.terms.cwds[i] != w {
			t.Fatalf("cwds %q, want %q", s.terms.cwds, want)
		}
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

	s.terms.set(tab.TerminalID, TerminalState{Busy: true, Cwd: "/work"})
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
	if rec := s.call("DELETE", "/web/tabs/"+tab.ID, "", nil); rec.Code != 204 {
		t.Fatalf("closing a gone tab: %d %s", rec.Code, rec.Body)
	}
}

func TestSessionTabMirrorsItsTaskAndGoesGoneWhenForgotten(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	folder, _, _ := s.h.store.CreateFolder(ws.ID, FolderCreate{Name: "f"})
	s.tasks.set("terminal/abc", &TaskInfo{Status: "working", ReportSeq: 3})
	body := fmt.Sprintf(`{"id":"t-00000002","kind":"session","folder_id":%q,"task_kind":"terminal","task_id":"abc"}`, folder.ID)

	s.expectError("POST", "/web/workspaces/"+ws.ID+"/tabs", fmt.Sprintf(`{"kind":"session","folder_id":%q,"task_kind":"terminal","task_id":"zzz"}`, folder.ID), 404, CodeTaskNotFound)
	s.expectError("POST", "/web/workspaces/"+ws.ID+"/tabs", `{"kind":"session","task_kind":"terminal","task_id":"abc"}`, 400, CodeInvalidRequest)
	tab := s.createTerminal(ws.ID, body)
	if tab.Kind != KindSession || tab.State != TabLive {
		t.Fatalf("%+v", tab)
	}
	s.h.ReconcileShell()
	eventually(t, "mirrored status", func() bool {
		e, ok := lastState(s, tab.ID)
		return ok && e.Session != nil && e.Session.Status == "working" && e.Session.ReportSeq == 3
	})
	s.tasks.set("terminal/abc", &TaskInfo{Status: "asking", ReportSeq: 4})
	s.h.ReconcileShell()
	eventually(t, "new status", func() bool {
		e, _ := lastState(s, tab.ID)
		return e.Session != nil && e.Session.Status == "asking" && e.Session.ReportSeq == 4
	})
	if got := s.tab(tab.ID); got.Session == nil || got.Session.Status != "asking" {
		t.Fatalf("%+v", got)
	}

	s.tasks.set("terminal/abc", nil)
	s.h.ReconcileShell()
	eventually(t, "gone", func() bool {
		e, _ := lastState(s, tab.ID)
		return e.State == TabGone
	})
	if got := s.tab(tab.ID); got.Kind != KindSession || got.State != TabGone {
		t.Fatalf("the user's tab was not kept: %+v", got)
	}
	var again Tab
	if rec := s.call("POST", "/web/workspaces/"+ws.ID+"/tabs", body, &again); rec.Code != 200 || again.ID != tab.ID {
		t.Fatalf("a retried create for a forgotten task: %d %s", rec.Code, rec.Body)
	}
	if rec := s.call("DELETE", "/web/tabs/"+tab.ID, "", nil); rec.Code != 204 || len(s.terms.killed) != 0 {
		t.Fatalf("%d killed %v", rec.Code, s.terms.killed)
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
	if err := h.UpdateTab(tab.ID, TabUpdate{State: &gone}); err == nil || !strings.Contains(err.Error(), "terminal or session") {
		t.Fatalf("%v", err)
	}
}
