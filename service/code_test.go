package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestFakeLanguageServer is not a test: started by the tests below as a child (DADI_FAKE_LSP
// names its log), it is a language server that answers a hover with the word at the position
// in the text it was last shown, the document's version and the setting it asked its client for.
func TestFakeLanguageServer(t *testing.T) {
	logPath := os.Getenv("DADI_FAKE_LSP")
	if logPath == "" {
		return
	}
	logFile, _ := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	note := func(format string, args ...any) { fmt.Fprintf(logFile, format+"\n", args...) }
	in := bufio.NewReader(os.Stdin)
	send := func(msg map[string]any) {
		msg["jsonrpc"] = "2.0"
		raw, _ := json.Marshal(msg)
		fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(raw), raw)
	}
	type doc struct {
		text    string
		version int
	}
	docs := map[string]doc{}
	setting := "unasked"
	// A hover that arrives before the client's settings waits for them, so the answer never depends on which came first.
	var waiting []func()
	hover := func(id *int, uri string, at codePosition) {
		d, ok := docs[uri]
		lines := strings.Split(d.text, "\n")
		if !ok || at.Line >= len(lines) {
			send(map[string]any{"id": id, "error": map[string]any{"code": -32602, "message": "no such position"}})
			return
		}
		line := lines[at.Line]
		from, to := min(at.Character, len(line)), min(at.Character, len(line))
		for from > 0 && line[from-1] != ' ' {
			from--
		}
		for to < len(line) && line[to] != ' ' {
			to++
		}
		if from == to {
			send(map[string]any{"id": id, "result": nil})
			return
		}
		send(map[string]any{"id": id, "result": map[string]any{
			"contents": map[string]any{"kind": "markdown", "value": fmt.Sprintf("**%s** v%d %s", line[from:to], d.version, setting)},
			"range":    codeRange{Start: codePosition{at.Line, from}, End: codePosition{at.Line, to}},
		}})
	}
	cwd, _ := os.Getwd()
	note("start %s %s", os.Getenv("FAKE_NAME"), cwd)
	for {
		length := 0
		for {
			line, err := in.ReadString('\n')
			if err != nil {
				note("eof")
				os.Exit(0)
			}
			if line = strings.TrimSpace(line); line == "" {
				break
			}
			if _, value, ok := strings.Cut(line, ":"); ok {
				length, _ = strconv.Atoi(strings.TrimSpace(value))
			}
		}
		raw := make([]byte, length)
		if _, err := io.ReadFull(in, raw); err != nil {
			os.Exit(0)
		}
		var msg struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Params struct {
				TextDocument struct {
					URI     string `json:"uri"`
					Text    string `json:"text"`
					Version int    `json:"version"`
				} `json:"textDocument"`
				ContentChanges []struct {
					Text string `json:"text"`
				} `json:"contentChanges"`
				Position codePosition `json:"position"`
				Changes  []struct {
					URI  string `json:"uri"`
					Type int    `json:"type"`
				} `json:"changes"`
			} `json:"params"`
		}
		_ = json.Unmarshal(raw, &msg)
		p := msg.Params
		switch msg.Method {
		case "":
			// The client's answer to workspace/configuration.
			var got []map[string]any
			setting = "none"
			if json.Unmarshal(msg.Result, &got) == nil && len(got) == 1 && got[0] != nil {
				setting = fmt.Sprint(got[0]["pythonPath"])
			}
			for _, hover := range waiting {
				hover()
			}
			waiting = nil
		case "initialize":
			send(map[string]any{"id": msg.ID, "result": map[string]any{"capabilities": map[string]any{"hoverProvider": true}}})
		case "initialized":
			send(map[string]any{"id": 7000, "method": "workspace/configuration", "params": map[string]any{"items": []any{map[string]any{"section": "python"}}}})
		case "textDocument/didOpen":
			docs[p.TextDocument.URI] = doc{p.TextDocument.Text, p.TextDocument.Version}
			note("open %s", p.TextDocument.URI)
		case "textDocument/didChange":
			docs[p.TextDocument.URI] = doc{p.ContentChanges[0].Text, p.TextDocument.Version}
		case "textDocument/didClose":
			delete(docs, p.TextDocument.URI)
			note("close %s", p.TextDocument.URI)
		case "workspace/didChangeWatchedFiles":
			note("watched %s %d", p.Changes[0].URI, p.Changes[0].Type)
		case "textDocument/hover":
			id, uri, at := msg.ID, p.TextDocument.URI, p.Position
			if setting == "unasked" {
				waiting = append(waiting, func() { hover(id, uri, at) })
				continue
			}
			hover(id, uri, at)
		case "shutdown":
			note("shutdown")
			send(map[string]any{"id": msg.ID, "result": nil})
		case "exit":
			note("exit")
			os.Exit(0)
		}
	}
}

// testCode is a hover API whose every language is the fake server, with its log.
func testCode(t *testing.T) (*codeHost, *http.ServeMux, string, func() string) {
	t.Helper()
	fh, _, home := testFSEnv(t)
	logPath := filepath.Join(t.TempDir(), "servers.log")
	c := newCodeHost(fh)
	c.command = func(lang codeLanguage, root, unit string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFakeLanguageServer$")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "DADI_FAKE_LSP="+logPath, "FAKE_NAME="+lang.id)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return cmd
	}
	t.Cleanup(func() { c.reap(time.Now().Add(24 * time.Hour)) })
	mux := http.NewServeMux()
	c.register(mux)
	return c, mux, home, func() string {
		raw, _ := os.ReadFile(logPath)
		return string(raw)
	}
}

func writeAt(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hoverAt(t *testing.T, mux *http.ServeMux, path string, line, character int) (int, codeHoverResponse, string) {
	t.Helper()
	var out codeHoverResponse
	code, raw := doJSON(t, mux, http.MethodPost, "/code/hover", codeHoverRequest{Path: path, Line: line, Character: character})
	if code == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("hover: %v %s", err, raw)
		}
	}
	var e errorResponse
	_ = json.Unmarshal(raw, &e)
	return code, out, e.Error.Type
}

func TestCodeHoverAnswersFromTheFileOnDisk(t *testing.T) {
	c, mux, home, log := testCode(t)
	app := filepath.Join(home, "app")
	file := filepath.Join(app, "src", "a.ts")
	writeAt(t, filepath.Join(app, "package.json"), "{}")
	writeAt(t, file, "const total = add\nsecond line\n")

	code, got, _ := hoverAt(t, mux, file, 0, 7)
	want := codeHoverResponse{Language: "typescript", Contents: "**total** v1 none", Range: &codeRange{Start: codePosition{0, 6}, End: codePosition{0, 11}}}
	if code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("hover = %d %+v, want %+v", code, got, want)
	}
	if !strings.Contains(log(), "start typescript "+mustReal(t, app)+"\n") {
		t.Errorf("the server did not start at the project's root:\n%s", log())
	}

	// The same file again is not shown again; changed on disk, it is shown as a new version.
	if _, got, _ = hoverAt(t, mux, file, 1, 1); got.Contents != "**second** v1 none" {
		t.Errorf("second hover = %q", got.Contents)
	}
	writeAt(t, file, "const sum = add and more\n")
	if _, got, _ = hoverAt(t, mux, file, 0, 7); got.Contents != "**sum** v2 none" {
		t.Errorf("hover after a change = %q", got.Contents)
	}
	if n := strings.Count(log(), "open "); n != 1 {
		t.Errorf("the file was opened %d times", n)
	}

	// Nothing at the position, and a position the server refuses, are both an empty answer.
	for _, at := range [][2]int{{0, 5}, {40, 0}} {
		code, got, _ = hoverAt(t, mux, file, at[0], at[1])
		if at[0] == 0 {
			writeAt(t, file, "const  sum\n")
			code, got, _ = hoverAt(t, mux, file, 0, 6)
		}
		if code != http.StatusOK || got.Contents != "" || got.Range != nil || got.Language != "typescript" {
			t.Errorf("hover at %v = %d %+v, want an empty answer", at, code, got)
		}
	}
	if got := c.running(); !reflect.DeepEqual(got, []string{"typescript " + mustReal(t, app)}) {
		t.Errorf("running = %q", got)
	}
}

// mustReal is path with its symlinks resolved, as Nas names paths.
func mustReal(t *testing.T, path string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestCodeHoverRefusesWhatItCannotAnswer(t *testing.T) {
	c, mux, home, _ := testCode(t)
	writeAt(t, filepath.Join(home, "notes.md"), "# notes\n")
	writeAt(t, filepath.Join(home, "big.py"), strings.Repeat("x = 1\n", codeMaxFile/6+1))
	writeAt(t, filepath.Join(home, "bin.go"), "\xff\xfe\x00")
	outside := filepath.Join(t.TempDir(), "a.go")
	writeAt(t, outside, "package a\n")
	for name, tc := range map[string]struct {
		path   string
		line   int
		status int
		code   string
	}{
		"no server for the kind": {filepath.Join(home, "notes.md"), 0, http.StatusBadRequest, CodeInvalidRequest},
		"negative position":      {filepath.Join(home, "big.py"), -1, http.StatusBadRequest, CodeInvalidRequest},
		"too large":              {filepath.Join(home, "big.py"), 0, http.StatusRequestEntityTooLarge, CodePayloadTooLarge},
		"not text":               {filepath.Join(home, "bin.go"), 0, http.StatusUnprocessableEntity, CodeBinaryFile},
		"outside the home":       {outside, 0, http.StatusForbidden, CodeForbidden},
		"missing":                {filepath.Join(home, "gone.go"), 0, http.StatusNotFound, CodeNotFound},
		"a folder":               {home + "/", 0, http.StatusBadRequest, CodeInvalidRequest},
	} {
		if status, _, code := hoverAt(t, mux, tc.path, tc.line, 0); status != tc.status || code != tc.code {
			t.Errorf("%s: %d %s, want %d %s", name, status, code, tc.status, tc.code)
		}
	}
	if got := c.running(); len(got) != 0 {
		t.Errorf("a refused hover started %q", got)
	}

	// A server that cannot be started is said so, and is not kept.
	c.command = func(codeLanguage, string, string) *exec.Cmd {
		return exec.Command(filepath.Join(home, "no-such-server"))
	}
	writeAt(t, filepath.Join(home, "a.go"), "package a\n")
	if status, _, code := hoverAt(t, mux, filepath.Join(home, "a.go"), 0, 1); status != http.StatusServiceUnavailable || code != CodeLanguageUnavailable {
		t.Errorf("unstartable server: %d %s", status, code)
	}
	if got := c.running(); len(got) != 0 {
		t.Errorf("a server that did not start is kept: %q", got)
	}
}

func TestCodeServersAreFewAndStopWhenIdle(t *testing.T) {
	c, mux, home, log := testCode(t)
	real := mustReal(t, home)
	files := []string{filepath.Join(home, "web", "a.ts"), filepath.Join(home, "tool", "a.py"), filepath.Join(home, "svc", "cmd", "a.go")}
	writeAt(t, filepath.Join(home, "svc", "go.mod"), "module svc\n")
	for _, file := range files {
		writeAt(t, file, "word here\n")
		// Only pyright is told an interpreter, and it is the image's.
		want := "**word** v1 none"
		if strings.HasSuffix(file, ".py") {
			want = "**word** v1 /usr/bin/python3"
		}
		if code, got, _ := hoverAt(t, mux, file, 0, 1); code != http.StatusOK || got.Contents != want {
			t.Fatalf("%s: %d %+v, want %q", file, code, got, want)
		}
	}
	// Two at most: the third stopped the one asked longest ago. A project without a marker or a repository is the file's folder.
	if got, want := c.running(), []string{"go " + real + "/svc", "python " + real + "/tool"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("running = %q, want %q", got, want)
	}

	// A file Nas saw change is told to the server of its project, and to no other.
	c.fileChanged(filepath.Join(real, "svc", "b.go"), false)
	c.fileChanged(filepath.Join(real, "svc", "old.go"), true)
	c.fileChanged(filepath.Join(real, "web", "b.ts"), false)
	// A tree that changed wholesale stops its servers; the idle ones stop when reaped.
	c.treeChanged(filepath.Join(real, "tool"))
	c.reap(time.Now().Add(c.idleAfter - time.Minute))
	if got := c.running(); !reflect.DeepEqual(got, []string{"go " + real + "/svc"}) {
		t.Fatalf("running after a tree change = %q", got)
	}
	c.reap(time.Now().Add(c.idleAfter + time.Minute))
	if got := c.running(); len(got) != 0 {
		t.Fatalf("running after the idle stop = %q", got)
	}
	// reap waits for each server it stops; the other two were stopped in the background.
	var seen string
	for range 100 {
		if seen = log(); strings.Count(seen, "exit\n")+strings.Count(seen, "eof\n") >= 3 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := strings.Count(seen, "shutdown\n"); n != 3 {
		t.Errorf("%d of 3 servers were asked to shut down:\n%s", n, seen)
	}
	for _, want := range []string{"watched file://" + real + "/svc/b.go 2\n", "watched file://" + real + "/svc/old.go 3\n"} {
		if !strings.Contains(seen, want) {
			t.Errorf("log lacks %q:\n%s", want, seen)
		}
	}
	if strings.Contains(seen, "b.ts") {
		t.Errorf("a stopped project's server heard of a change:\n%s", seen)
	}

	// Asked again, a stopped server starts again.
	if code, got, _ := hoverAt(t, mux, files[0], 0, 1); code != http.StatusOK || got.Contents == "" {
		t.Errorf("hover after the stop: %d %+v", code, got)
	}
}

func TestLanguageServersRunAsTheAgentInASandbox(t *testing.T) {
	fh, _, _ := testFSEnv(t)
	fh.host.switchUser = true
	fh.host.agent = account{name: "dadi"}
	c := &codeHost{fs: fh, languages: codeLanguages()}
	for _, lang := range c.languages {
		cmd := c.sandboxed(lang, "/var/home/ankur/Projects/app", "dadi-language-1-1.service")
		line := strings.Join(cmd.Args, " ")
		for _, want := range []string{
			"systemd-run --pipe", "--slice=dadi-language.slice", "--unit=dadi-language-1-1.service", "--working-directory=/var/home/ankur/Projects/app",
			"-p User=dadi", "-p PrivateNetwork=yes", "-p ProtectSystem=strict", "-p ProtectHome=read-only", "-p PrivateTmp=yes", "-p NoNewPrivileges=yes", "-p CacheDirectory=dadi-language",
			"--setenv=HOME=/var/cache/dadi-language", "--setenv=PATH=", " -- " + strings.Join(lang.argv, " "),
		} {
			if !strings.Contains(line, want) {
				t.Errorf("%s: command lacks %q:\n%s", lang.id, want, line)
			}
		}
		if !strings.HasPrefix(lang.argv[0], languageDir+"/") {
			t.Errorf("%s runs %s, which the image does not pin", lang.id, lang.argv[0])
		}
		if cmd.Env != nil || cmd.SysProcAttr != nil {
			t.Errorf("%s: the environment and ids are systemd's to set, not Nas's", lang.id)
		}
	}
	goEnv := strings.Join(c.languages[2].env, " ")
	for _, want := range []string{"GOTOOLCHAIN=local", "GOPROXY=off", "CGO_ENABLED=0"} {
		if !strings.Contains(goEnv, want) {
			t.Errorf("gopls's go may fetch or run what a workspace names: env lacks %s", want)
		}
	}
	if got := c.languages[1].settings["python"].(map[string]any)["pythonPath"]; got != "/usr/bin/python3" {
		t.Errorf("pyright would run the interpreter %v", got)
	}
}

func TestReadHoverTakesEveryShape(t *testing.T) {
	for raw, want := range map[string]string{
		`null`:                       "",
		`{"contents":""}`:            "",
		`{"contents":"plain words"}`: "plain words",
		`{"contents":{"kind":"markdown","value":"**bold**\n"}}`:                                            "**bold**",
		`{"contents":{"language":"go","value":"func F()"}}`:                                                "```go\nfunc F()\n```",
		`{"contents":[{"language":"python","value":"def f()"},"Does f.",{"kind":"plaintext","value":""}]}`: "```python\ndef f()\n```\n\nDoes f.",
	} {
		if got := readHover(json.RawMessage(raw)); got.Contents != want {
			t.Errorf("%s = %q, want %q", raw, got.Contents, want)
		}
	}
}

func TestCodeContractFixturesRoundTrip(t *testing.T) {
	for name, into := range map[string]func() any{
		"hover_request.json": func() any { return &codeHoverRequest{} },
		"hover.json":         func() any { return &codeHoverResponse{} },
		"hover_nothing.json": func() any { return &codeHoverResponse{} },
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", "code", name))
		if err != nil {
			t.Fatal(err)
		}
		v := into()
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		again, _ := json.Marshal(v)
		var a, b any
		_ = json.Unmarshal(raw, &a)
		_ = json.Unmarshal(again, &b)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s round trip:\n%s\n%s", name, raw, again)
		}
	}
}
