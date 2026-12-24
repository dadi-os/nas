package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/helpers/terminal"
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

func TestTaskFilesFixtureRoundTrips(t *testing.T) {
	raw, err := os.ReadFile("web/testdata/task_files.json")
	if err != nil {
		t.Fatal(err)
	}
	var files TouchedFiles
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&files); err != nil || len(files.Files) != 2 {
		t.Fatalf("%+v %v", files, err)
	}
	again, _ := json.Marshal(files)
	var want, got any
	_ = json.Unmarshal(raw, &want)
	_ = json.Unmarshal(again, &got)
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%s\n%s", raw, again)
	}
}

func TestFileFeedRecordsOnlyHelperWritesAndStaysBounded(t *testing.T) {
	bus := newChangeBus()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bus.publishFS(a, 1, "helper:abc")
	bus.publishFS(b, 1, "user")
	bus.publishFS(b, 1, "helper:abc")
	bus.publishFS(filepath.Join(dir, "gone.txt"), 0, "helper:abc")
	bus.publishFS(a, 1, "helper:other")
	files := bus.feed.files("abc")
	if len(files) != 3 || files[0].Path != filepath.Join(dir, "gone.txt") || !files[0].Gone || files[1].Path != b || files[1].Etag == "" || files[2].Path != a {
		t.Fatalf("%+v", files)
	}
	if got := bus.feed.files("nobody"); got == nil || len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	for i := 0; i < feedMaxPaths+20; i++ {
		bus.feed.record("many", filepath.Join(dir, string(rune('a'+i%26)), string(rune(i))), time.Unix(int64(i), 0))
	}
	if n := len(bus.feed.files("many")); n != feedMaxPaths {
		t.Fatalf("%d paths", n)
	}
	for i := 0; i < feedMaxTasks+5; i++ {
		bus.feed.record("task-"+string(rune('A'+i)), a, time.Unix(int64(1000+i), 0))
	}
	bus.feed.mu.Lock()
	n := len(bus.feed.tasks)
	bus.feed.mu.Unlock()
	if n != feedMaxTasks {
		t.Fatalf("%d tasks", n)
	}
}

func TestTaskFilesRouteNamesAnExistingTask(t *testing.T) {
	dir := t.TempDir()
	saved := `{"id":"abc","kind":"terminal","status":"idle","last_activity":"` + time.Now().UTC().Format(time.RFC3339) + `","memo":{},"history":[],"result_sizes":{},"result_order":[],"cleared":{}}`
	if err := os.WriteFile(filepath.Join(dir, "terminal-abc.json"), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	kit, err := terminal.New("http://127.0.0.1:1", "http://127.0.0.1:1", t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := helpers.NewRunner(dir, "http://unused", helpers.Workspace{Home: t.TempDir(), AsDadi: func(fn func() error) error { return fn() }}, []helpers.Kit{kit}, nil, func(helpers.Report) {})
	if err != nil {
		t.Fatal(err)
	}
	bus := newChangeBus()
	file := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(file, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	bus.publishFS(file, 1, "helper:abc")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tasks/{kind}/{id}/files", handleTaskFiles(bus.feed, runner))
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	if rec := get("/tasks/terminal/abc/files"); rec.Code != 200 || !strings.Contains(rec.Body.String(), file) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	for _, path := range []string{"/tasks/terminal/zzz/files", "/tasks/browser/zzz/files", "/tasks/nokind/abc/files"} {
		if rec := get(path); rec.Code != 404 || errorType(t, rec.Body.Bytes()) != "not_found" {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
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
