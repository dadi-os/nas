package web

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPatchCwdSendsAnIdleTerminalToADirectoryAndAnswersWhereItIs(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	term := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	dir := filepath.Join(s.home, "Projects", "lumen")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	code, got := s.patch(term.ID, `{"cwd":"file://`+dir+`/","device":"desk-1"}`)
	if code != 200 || got.Terminal == nil || got.Terminal.Cwd != dir || got.Terminal.Busy {
		t.Fatalf("cd: %d %+v", code, got.Terminal)
	}
	if len(s.terms.changed) != 1 || s.terms.changed[0] != term.TerminalID+" "+dir {
		t.Fatalf("typed %v", s.terms.changed)
	}
	if ev, ok := lastState(s, term.ID); !ok || ev.Terminal == nil || ev.Terminal.Cwd != dir || !V4Only(ev) {
		t.Fatalf("tab_state does not carry the new directory: %+v", ev)
	}

	s.terms.set(term.TerminalID, TerminalState{Busy: true, Command: "make", Cwd: dir})
	s.expectError("PATCH", "/web/tabs/"+term.ID, `{"cwd":"`+s.home+`"}`, 409, CodeTerminalBusy)
	if len(s.terms.changed) != 1 {
		t.Fatalf("a busy shell was sent %v", s.terms.changed)
	}
}

func TestPatchCwdAnswersWhatIsTrueWhenTheShellHasNotMoved(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	term := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	dir := t.TempDir()
	s.h.shell.cdWait, s.h.shell.cdPoll = 30*time.Millisecond, 5*time.Millisecond
	s.terms.stuck = true
	if code, got := s.patch(term.ID, `{"cwd":"`+dir+`"}`); code != 200 || got.Terminal == nil || got.Terminal.Cwd != s.home || len(s.terms.changed) != 1 {
		t.Fatalf("%d %+v %v", code, got.Terminal, s.terms.changed)
	}
	s.terms.set(term.TerminalID, TerminalState{Cwd: dir})
	s.h.ReconcileShell()
	if got := s.tab(term.ID); got.Terminal.Cwd != dir {
		t.Fatalf("the timed reconcile did not catch up: %+v", got.Terminal)
	}
}

func TestPatchCwdRefusals(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	term := s.createTerminal(ws.ID, `{"kind":"terminal","pinned":true,"cwd":"`+s.home+`"}`)
	file, err := s.h.store.CreateTab(ws.ID, TabCreate{Kind: KindFile, Path: "/home/dadi/a"})
	if err != nil {
		t.Fatal(err)
	}
	helper := agentTerminalTab(t, s, "researcher", "t-0000abcd", "t5")
	s.terms.set("t5", TerminalState{Cwd: s.home})
	plain := filepath.Join(s.home, "notes.txt")
	if err := os.WriteFile(plain, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	gone := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.terms.mu.Lock()
	delete(s.terms.sessions, gone.TerminalID)
	s.terms.mu.Unlock()
	s.h.ReconcileShell()

	home := `{"cwd":"` + s.home + `"}`
	for _, c := range []struct {
		what, tab, body string
		status          int
		code            string
	}{
		{"a file tab", file.ID, home, 400, CodeInvalidRequest},
		{"a helper's tab", helper.ID, home, 403, CodeSystemOwned},
		{"a gone session", gone.ID, home, 409, CodeTerminalGone},
		{"a missing directory", term.ID, `{"cwd":"` + s.home + `/none"}`, 400, CodeInvalidRequest},
		{"a file", term.ID, `{"cwd":"` + plain + `"}`, 400, CodeInvalidRequest},
		{"a relative path", term.ID, `{"cwd":"Projects"}`, 400, CodeInvalidRequest},
		{"a path that is not canonical", term.ID, `{"cwd":"` + s.home + `/../x"}`, 400, CodeInvalidRequest},
		{"no path", term.ID, `{"cwd":""}`, 400, CodeInvalidRequest},
		{"another field", term.ID, `{"cwd":"` + s.home + `","pinned":true}`, 400, CodeInvalidRequest},
		{"home as well", term.ID, `{"cwd":"` + s.home + `","home":true}`, 400, CodeInvalidRequest},
		{"an unknown field", term.ID, `{"cwd":"` + s.home + `","force":true}`, 400, CodeInvalidRequest},
		{"no such tab", "t-ffffffff", home, 404, CodeNotFound},
	} {
		s.expectError("PATCH", "/web/tabs/"+c.tab, c.body, c.status, c.code)
		if len(s.terms.changed) != 0 {
			t.Fatalf("%s: a refused cd typed %v", c.what, s.terms.changed)
		}
	}
}

func TestEnterFromAViewerReconcilesTerminalTabsSoonAndOnceMoreLater(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	tab := s.createTerminal(ws.ID, `{"kind":"terminal"}`)
	s.h.shell.soonAfter, s.h.shell.laterAfter = 30*time.Millisecond, 150*time.Millisecond
	srv := httptest.NewServer(s.mux)
	defer srv.Close()
	viewer := dialPTY(t, srv, tab.ID, "")
	readFrame(t, viewer)
	conn := s.terms.conn(tab.TerminalID)
	send := func(text string) {
		t.Helper()
		if err := viewer.WriteMessage(websocket.BinaryMessage, []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	before := s.terms.listed()

	for _, key := range []string{"m", "a", "k", "e", "\x7f"} {
		send(key)
	}
	eventually(t, "keys to arrive", func() bool { return conn.typed() == "make\x7f" })
	time.Sleep(60 * time.Millisecond)
	if n := s.terms.listed() - before; n != 0 {
		t.Fatalf("typing without Enter reconciled %d times", n)
	}

	s.terms.set(tab.TerminalID, TerminalState{Busy: true, Command: "make", Cwd: s.home})
	for range 5 {
		send("\r")
	}
	eventually(t, "the tab to show the command", func() bool {
		ev, ok := lastState(s, tab.ID)
		return ok && ev.Terminal != nil && ev.Terminal.Busy && ev.Terminal.Command == "make"
	})
	s.terms.set(tab.TerminalID, TerminalState{Cwd: s.home})
	eventually(t, "the tab to show the prompt again", func() bool {
		ev, ok := lastState(s, tab.ID)
		return ok && ev.Terminal != nil && !ev.Terminal.Busy
	})
	time.Sleep(250 * time.Millisecond)
	if n := s.terms.listed() - before; n != 2 {
		t.Fatalf("five Enters reconciled %d times, want 2", n)
	}

	send("ls\n")
	eventually(t, "a line feed to reconcile", func() bool { return s.terms.listed()-before >= 3 })
}

func TestPatchCwdAndHomeAnswerARefusalOfTheTerminalsAsItIs(t *testing.T) {
	s := newShellAPI(t)
	ws := s.h.workspace(t, "w")
	term := s.createTerminal(ws.ID, `{"kind":"terminal","pinned":true,"cwd":"`+s.home+`"}`)
	s.terms.mu.Lock()
	s.terms.refuse = Error{400, CodeInvalidRequest, "cwd holds a control character, so it cannot be typed into a shell"}
	s.terms.mu.Unlock()
	s.expectError("PATCH", "/web/tabs/"+term.ID, `{"cwd":"`+s.home+`"}`, 400, CodeInvalidRequest)
	s.expectError("PATCH", "/web/tabs/"+term.ID, `{"home":true}`, 400, CodeInvalidRequest)
	if len(s.terms.changed) != 0 {
		t.Fatalf("a refused cd typed %v", s.terms.changed)
	}
}
