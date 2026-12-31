package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/web"
)

func TestUnescapeOutputUndoesTmuxControlModeEscaping(t *testing.T) {
	for in, want := range map[string]string{
		`plain`:                 "plain",
		`a\015\012b`:            "a\r\nb",
		`back\134slash`:         `back\slash`,
		`é ok`:                  "é ok",
		`short\01`:              `short\01`,
		`\033[1mx\033[0m`:       "\x1b[1mx\x1b[0m",
		`tail\`:                 `tail\`,
		`not\octal \999 digits`: `not\octal \999 digits`,
	} {
		if got := string(unescapeOutput(in)); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func readUntil(t *testing.T, c web.TerminalConn, want string) string {
	t.Helper()
	var seen strings.Builder
	deadline := time.After(10 * time.Second)
	for {
		select {
		case data, ok := <-c.Output():
			if !ok {
				t.Fatalf("output closed before %q; saw %q", want, seen.String())
			}
			seen.Write(data)
			if strings.Contains(seen.String(), want) {
				return seen.String()
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q; saw %q", want, seen.String())
		}
	}
}

func TestTmuxConnStreamsInputOutputResizeAndReplay(t *testing.T) {
	th, _ := testTerminalEnv(t)
	runner, err := helpers.NewRunner(t.TempDir(), "http://unused", helpers.Workspace{Cache: t.TempDir(), AsDadi: func(fn func() error) error { return fn() }}, nil, func(helpers.Report) {})
	if err != nil {
		t.Fatal(err)
	}
	st := shellTerminals{user: newUserTerminalHost(th.host, time.Second), helpers: th, runner: runner}
	id, _, err := st.Create("", "")
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.List()
	if state, ok := list[id]; err != nil || !ok || state.Busy {
		t.Fatalf("%v %v", list, err)
	}
	conn, err := st.Attach(id, 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write([]byte("echo hello-$((6*7))\r")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "hello-42")

	if err := conn.Resize(70, 20); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, err := st.user.tmuxOutput("display-message", "-p", "-t", id, "#{window_width}x#{window_height}")
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out) == "70x20" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("window size %q", out)
		}
		time.Sleep(20 * time.Millisecond)
	}
	replay, err := conn.Replay()
	if err != nil || !bytes.Contains(replay, []byte("hello-42")) || !bytes.HasSuffix(replay, []byte("H")) {
		t.Fatalf("%q %v", replay, err)
	}

	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, open := <-conn.Output():
		for open {
			_, open = <-conn.Output()
		}
	case <-time.After(5 * time.Second):
		t.Fatal("output did not close after Close")
	}
	if !st.user.hasSession(id) {
		t.Fatal("closing a viewer ended the session")
	}

	conn, err = st.Attach(id, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Kill(id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-func() chan struct{} {
		done := make(chan struct{})
		go func() {
			for range conn.Output() {
			}
			close(done)
		}()
		return done
	}():
	case <-time.After(5 * time.Second):
		t.Fatal("output did not close when the session ended")
	}
	if _, err := st.Attach(id, 80, 24); !errors.Is(err, web.ErrTerminalGone) {
		t.Fatalf("%v", err)
	}
	if err := st.Kill(id); err != nil {
		t.Fatalf("killing twice: %v", err)
	}
}

// TestASessionWithSeveralClientsIsSizedToTheSmallest attaches two clients to one session, as a tab's
// stream and a tmux attached over SSH are: the window is the smaller client's whichever attached or
// typed last, so neither is shown a screen larger than its own, and it grows back when that one leaves.
func TestASessionWithSeveralClientsIsSizedToTheSmallest(t *testing.T) {
	th, _ := testTerminalEnv(t)
	runner, err := helpers.NewRunner(t.TempDir(), "http://unused", helpers.Workspace{Cache: t.TempDir(), AsDadi: func(fn func() error) error { return fn() }}, nil, func(helpers.Report) {})
	if err != nil {
		t.Fatal(err)
	}
	st := shellTerminals{user: newUserTerminalHost(th.host, time.Second), helpers: th, runner: runner}
	id, _, err := st.Create("", "")
	if err != nil {
		t.Fatal(err)
	}
	size := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			out, err := st.user.tmuxOutput("display-message", "-p", "-t", id, "#{window_width}x#{window_height}")
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(out) == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("window size %q, want %s", strings.TrimSpace(out), want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	small, err := st.Attach(id, 60, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	size("60x20")
	large, err := st.Attach(id, 120, 40)
	if err != nil {
		t.Fatal(err)
	}
	defer large.Close()
	if err := large.Write([]byte("echo large-$((6*7))\r")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, large, "large-42")
	time.Sleep(200 * time.Millisecond)
	size("60x20")
	if err := small.Close(); err != nil {
		t.Fatal(err)
	}
	size("120x40")
}

type sinkCloser struct{ bytes.Buffer }

func (*sinkCloser) Close() error { return nil }

func TestTypingIntoAShellSendsItsBytesAndPausesNothing(t *testing.T) {
	var sent sinkCloser
	c := &tmuxConn{id: "t3", stdin: &sent}
	if err := c.Write([]byte("ls")); err != nil {
		t.Fatal(err)
	}
	if sent.String() != "send-keys -t t3 -H 6c 73\n" {
		t.Fatalf("sent %q", sent.String())
	}
}

func TestUserTabsAndHelpersRunOnSeparateTmuxServers(t *testing.T) {
	// No UTF-8 locale, as under CI and a bare systemd unit: tmux must still print List's tabs.
	t.Setenv("LANG", "")
	t.Setenv("LC_ALL", "C")
	th, mux := testTerminalEnv(t)
	runner, err := helpers.NewRunner(t.TempDir(), "http://unused", helpers.Workspace{Cache: t.TempDir(), AsDadi: func(fn func() error) error { return fn() }}, nil, func(helpers.Report) {})
	if err != nil {
		t.Fatal(err)
	}
	st := shellTerminals{user: newUserTerminalHost(th.host, time.Second), helpers: th, runner: runner}
	tab, _, err := st.Create("", "")
	if err != nil {
		t.Fatal(err)
	}
	if tab != "u1" {
		t.Fatalf("user tab session %q, want u1", tab)
	}
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK || !strings.Contains(string(body), `"id":"t1"`) {
		t.Fatalf("helper terminal: %d %s", code, body)
	}
	if code, body := doJSON(t, mux, http.MethodGet, "/terminals", nil); code != http.StatusOK || strings.Contains(string(body), tab) {
		t.Fatalf("the helpers' API lists the user's tab: %d %s", code, body)
	}
	if code, _ := doJSON(t, mux, http.MethodPost, "/terminals/"+tab+"/exec", map[string]any{"command": "id"}); code != http.StatusNotFound {
		t.Fatalf("a helper could exec in the user's tab: %d", code)
	}
	list, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := list[tab]; !ok {
		t.Fatalf("user tab missing from the tab list: %v", list)
	}
	if _, ok := list["t1"]; !ok {
		t.Fatalf("helper shell missing from the tab list: %v", list)
	}
	if err := st.Kill(tab); err != nil {
		t.Fatal(err)
	}
	if !th.hasSession("t1") {
		t.Fatal("killing the user tab ended the helper's shell")
	}
	if st.user.socket == th.socket {
		t.Fatal("the two servers share a socket")
	}
}

func TestChangeDirTypesOnlyCdIntoAnIdlePrompt(t *testing.T) {
	th, _ := testTerminalEnv(t)
	runner, err := helpers.NewRunner(t.TempDir(), "http://unused", helpers.Workspace{Cache: t.TempDir(), AsDadi: func(fn func() error) error { return fn() }}, nil, func(helpers.Report) {})
	if err != nil {
		t.Fatal(err)
	}
	st := shellTerminals{user: newUserTerminalHost(th.host, time.Second), helpers: th, runner: runner}
	id, _, err := st.Create("", "")
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(root, "ran")
	arrives := func(dir string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			at, err := st.Cwd(id)
			if err != nil {
				t.Fatal(err)
			}
			if at == dir {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the shell is in %q, not %q", at, dir)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	unran := func(what string) {
		t.Helper()
		if names, _ := filepath.Glob(ran + "*"); len(names) != 0 {
			t.Fatalf("%s ran a command: %v", what, names)
		}
	}

	// What a shell would expand or end a quote with is typed as the folder's name.
	odd := filepath.Join(root, "it's $(touch "+ran+"-sub) `touch "+ran+"-tick`; touch "+ran+"-semi")
	if err := os.MkdirAll(odd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.ChangeDir(id, odd); err != nil {
		t.Fatal(err)
	}
	arrives(odd)
	unran("a folder's name")

	// A command left half typed at the prompt is not run with `cd` on its end.
	if err := st.user.tmuxCmd("send-keys", "-t", id, "-l", "--", "touch "+ran+"-half ").Run(); err != nil {
		t.Fatal(err)
	}
	if err := st.ChangeDir(id, root); err != nil {
		t.Fatal(err)
	}
	arrives(root)
	unran("a half-typed line")

	// A name that would edit the line is never typed.
	for _, name := range []string{"a\x15touch " + ran + "-ctl;", "a\rb", "a\x1b[Ab", "a\tb", "a\x7fb"} {
		var refused web.Error
		if err := st.ChangeDir(id, filepath.Join(root, name)); !errors.As(err, &refused) || refused.Status != http.StatusBadRequest || refused.Code != CodeInvalidRequest {
			t.Fatalf("%q: %v", name, err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if at, err := st.Cwd(id); err != nil || at != root {
		t.Fatalf("a refused cd moved the shell to %q: %v", at, err)
	}
	unran("a refused name")
}

func TestAShellWithABackgroundOrStoppedJobOrABusySplitIsNotIdle(t *testing.T) {
	th, _ := testTerminalEnv(t)
	runner, err := helpers.NewRunner(t.TempDir(), "http://unused", helpers.Workspace{Cache: t.TempDir(), AsDadi: func(fn func() error) error { return fn() }}, nil, func(helpers.Report) {})
	if err != nil {
		t.Fatal(err)
	}
	st := shellTerminals{user: newUserTerminalHost(th.host, time.Second), helpers: th, runner: runner}
	eventually := func(what string, ok func() (bool, error)) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			done, err := ok()
			if err != nil {
				t.Fatal(err)
			}
			if done {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	session := func() string {
		t.Helper()
		id, _, err := st.Create("", "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Kill(id) })
		eventually("a fresh shell is idle", func() (bool, error) { return st.Idle(id) })
		return id
	}
	send := func(target string, keys ...string) {
		t.Helper()
		if err := st.user.tmuxCmd(append([]string{"send-keys", "-t", target}, keys...)...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	busy := func(id string) bool {
		t.Helper()
		list, err := st.List()
		if err != nil {
			t.Fatal(err)
		}
		return list[id].Busy
	}
	notIdle := func(id string) func() (bool, error) {
		return func() (bool, error) {
			idle, err := st.Idle(id)
			return !idle, err
		}
	}

	background := session()
	send(background, "sleep 60 &", "Enter")
	eventually("a background job", notIdle(background))
	eventually("the shell is back at its prompt", func() (bool, error) { return !busy(background), nil })

	stopped := session()
	send(stopped, "sleep 60", "Enter")
	// The job itself, not a command the shell's own startup still had in the foreground: a C-z sent
	// before sleep is there stops nothing.
	eventually("the job runs", func() (bool, error) {
		list, err := st.List()
		return list[stopped].Busy && strings.Contains(list[stopped].Command, "sleep"), err
	})
	send(stopped, "C-z")
	eventually("the job is stopped", func() (bool, error) { return !busy(stopped), nil })
	if idle, err := st.Idle(stopped); err != nil || idle {
		t.Fatalf("a stopped job: idle %v, %v", idle, err)
	}

	split := session()
	first, err := st.user.tmuxOutput("display-message", "-p", "-t", split, "#{pane_id}")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.user.tmuxCmd("split-window", "-t", split).Run(); err != nil {
		t.Fatal(err)
	}
	send(strings.TrimSpace(first), "sleep 60", "Enter")
	eventually("a job in the first of two panes", notIdle(split))
	eventually("the session is busy for its first pane", func() (bool, error) { return busy(split), nil })

	if _, err := st.Idle("u99"); !errors.Is(err, web.ErrTerminalGone) {
		t.Fatalf("a session that is not there: %v", err)
	}
}
