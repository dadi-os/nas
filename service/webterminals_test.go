package main

import (
	"bytes"
	"errors"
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
	runner, err := helpers.NewRunner(t.TempDir(), "http://unused", helpers.Workspace{Home: t.TempDir(), AsDadi: func(fn func() error) error { return fn() }}, nil, nil, func(helpers.Report) {})
	if err != nil {
		t.Fatal(err)
	}
	st := shellTerminals{t: th, runner: runner, bus: newChangeBus()}
	id, _, err := st.Create("")
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.List()
	if err != nil || list[id].Busy {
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
		out, err := th.tmuxOutput("display-message", "-p", "-t", id, "#{window_width}x#{window_height}")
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
	if !th.hasSession(id) {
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

type sinkCloser struct{ bytes.Buffer }

func (*sinkCloser) Close() error { return nil }

func TestTypingIntoAShellIsTakeoverInputOnce(t *testing.T) {
	var typed []string
	var sent sinkCloser
	c := &tmuxConn{id: "t3", typed: func(id string) { typed = append(typed, id) }, stdin: &sent}
	if err := c.Write([]byte("ls")); err != nil {
		t.Fatal(err)
	}
	if len(typed) != 1 || typed[0] != "t3" || sent.String() != "send-keys -t t3 -H 6c 73\n" {
		t.Fatalf("typed %v, sent %q", typed, sent.String())
	}
}
