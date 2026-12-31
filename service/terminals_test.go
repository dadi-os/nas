package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func requireTmux(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not on PATH")
	}
}

func testTerminalEnv(t *testing.T) (*terminalHost, *http.ServeMux) {
	t.Helper()
	requireTmux(t)
	dir := t.TempDir()
	state := stateConfig{dir: dir, runtime: "compose"}
	host, err := newHostRuntime(state, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host.runDir = filepath.Join(os.TempDir(), fmt.Sprintf("nas-t-%d-%d", os.Getpid(), time.Now().UnixNano()%1_000_000))
	host.tmuxSocket = filepath.Join(host.runDir, "tmux.sock")
	host.userTmuxSocket = filepath.Join(host.runDir, "user", "tmux.sock")
	if err := os.MkdirAll(host.runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	th := newTerminalHost(host, 30*time.Second)
	mux := http.NewServeMux()
	th.register(mux)
	t.Cleanup(func() {
		for _, server := range []*terminalHost{th, newUserTerminalHost(host, time.Second)} {
			names, _ := server.listSessionNames()
			for id := range names {
				_ = server.tmuxCmd("kill-session", "-t", id).Run()
			}
		}
		_ = os.RemoveAll(host.runDir)
	})
	return th, mux
}

func doJSON(t *testing.T, mux *http.ServeMux, method, path string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func TestTerminalsCreateListKillReuse(t *testing.T) {
	_, mux := testTerminalEnv(t)

	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create1 status %d body %s", code, body)
	}
	var t1 createTerminalResponse
	if err := json.Unmarshal(body, &t1); err != nil {
		t.Fatal(err)
	}
	if t1.ID != "t1" {
		t.Fatalf("want t1 got %s", t1.ID)
	}

	code, body = doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create2 status %d body %s", code, body)
	}
	var t2 createTerminalResponse
	if err := json.Unmarshal(body, &t2); err != nil {
		t.Fatal(err)
	}
	if t2.ID != "t2" {
		t.Fatalf("want t2 got %s", t2.ID)
	}

	code, body = doJSON(t, mux, http.MethodGet, "/terminals", nil)
	if code != http.StatusOK {
		t.Fatalf("list status %d", code)
	}
	var list []terminalInfo
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("list len %d", len(list))
	}

	code, _ = doJSON(t, mux, http.MethodDelete, "/terminals/t1", nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete status %d", code)
	}

	code, body = doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("recreate status %d body %s", code, body)
	}
	var tReuse createTerminalResponse
	if err := json.Unmarshal(body, &tReuse); err != nil {
		t.Fatal(err)
	}
	if tReuse.ID != "t1" {
		t.Fatalf("want reuse t1 got %s", tReuse.ID)
	}
}

func TestTerminalsCreateByID(t *testing.T) {
	_, mux := testTerminalEnv(t)

	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{"id": "t3"})
	if code != http.StatusOK {
		t.Fatalf("create t3 %d %s", code, body)
	}
	var created createTerminalResponse
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.ID != "t3" {
		t.Fatalf("want t3 got %s", created.ID)
	}

	code, body = doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("fresh %d %s", code, body)
	}
	var fresh createTerminalResponse
	if err := json.Unmarshal(body, &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.ID != "t1" {
		t.Fatalf("want lowest vacant t1 got %s", fresh.ID)
	}

	code, body = doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{"id": "t3"})
	if code != http.StatusConflict {
		t.Fatalf("running id status %d %s", code, body)
	}
	var conflict errorResponse
	if err := json.Unmarshal(body, &conflict); err != nil {
		t.Fatal(err)
	}
	if conflict.Error.Type != CodeConflict {
		t.Fatalf("conflict type %s", conflict.Error.Type)
	}

	code, body = doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{"id": "term"})
	if code != http.StatusBadRequest {
		t.Fatalf("bad id status %d %s", code, body)
	}
}

func TestTerminalsExecExitAndOutput(t *testing.T) {
	_, mux := testTerminalEnv(t)
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	var created createTerminalResponse
	_ = json.Unmarshal(body, &created)

	code, body = doJSON(t, mux, http.MethodPost, "/terminals/"+created.ID+"/exec", map[string]any{
		"command":         "printf 'a\\nb\\nc\\n'; (exit 42)",
		"timeout_seconds": 30,
	})
	if code != http.StatusOK {
		t.Fatalf("exec %d %s", code, body)
	}
	var resp execResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.TimedOut {
		t.Fatal("unexpected timeout")
	}
	if resp.ExitCode == nil || *resp.ExitCode != 42 {
		t.Fatalf("exit_code %+v", resp.ExitCode)
	}
	if !strings.Contains(resp.Output, "a") || !strings.Contains(resp.Output, "b") || !strings.Contains(resp.Output, "c") {
		t.Fatalf("output %q", resp.Output)
	}
}

func TestTerminalsExecCannotEndSession(t *testing.T) {
	_, mux := testTerminalEnv(t)
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	var created createTerminalResponse
	_ = json.Unmarshal(body, &created)

	for _, tc := range []struct {
		command string
		exit    int
	}{
		{"set -e\nfalse\necho unreachable", 1},
		{"exit 7", 7},
		{"cd / && exec true", 0},
		{"pwd # trailing comment", 0},
	} {
		code, body = doJSON(t, mux, http.MethodPost, "/terminals/"+created.ID+"/exec", map[string]any{
			"command":         tc.command,
			"timeout_seconds": 30,
		})
		if code != http.StatusOK {
			t.Fatalf("exec %q %d %s", tc.command, code, body)
		}
		var resp execResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatal(err)
		}
		if resp.TimedOut || resp.ExitCode == nil || *resp.ExitCode != tc.exit {
			t.Fatalf("exec %q: timed_out %v exit_code %+v output %q", tc.command, resp.TimedOut, resp.ExitCode, resp.Output)
		}
		if strings.Contains(resp.Output, "unreachable") {
			t.Fatalf("exec %q kept going after set -e: %q", tc.command, resp.Output)
		}
		if tc.command == "pwd # trailing comment" && strings.TrimSpace(resp.Output) == "/" {
			t.Fatalf("cd from an earlier exec leaked into the session: %q", resp.Output)
		}
	}
}

// paneTextLines returns how many non-blank lines terminal id's pane shows.
func paneTextLines(t *testing.T, mux *http.ServeMux, id string) int {
	t.Helper()
	code, body := doJSON(t, mux, http.MethodGet, "/terminals/"+id+"/capture?lines=50", nil)
	if code != http.StatusOK {
		t.Fatalf("capture %d %s", code, body)
	}
	var resp captureResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ln := range strings.Split(resp.Output, "\n") {
		if strings.TrimSpace(ln) != "" {
			n++
		}
	}
	return n
}

func TestTerminalsExecTimeoutThenKeys(t *testing.T) {
	_, mux := testTerminalEnv(t)
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	var created createTerminalResponse
	_ = json.Unmarshal(body, &created)
	settle(t, mux, created.ID)

	code, body = doJSON(t, mux, http.MethodPost, "/terminals/"+created.ID+"/exec", map[string]any{
		"command":         "sleep 5",
		"timeout_seconds": 1,
	})
	if code != http.StatusOK {
		t.Fatalf("exec %d %s", code, body)
	}
	var resp execResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.TimedOut {
		t.Fatalf("expected timed_out: %s", body)
	}
	if resp.ExitCode != nil {
		t.Fatalf("exit_code should be null: %+v", resp.ExitCode)
	}

	before := paneTextLines(t, mux, created.ID)
	code, body = doJSON(t, mux, http.MethodPost, "/terminals/"+created.ID+"/keys", map[string]any{
		"keys": []string{"C-c"},
	})
	if code != http.StatusOK {
		t.Fatalf("keys %d %s", code, body)
	}
	// The pty processes C-c asynchronously and drops whatever input is queued behind it, so
	// the shell must have answered the interrupt, which is a fresh prompt, before anything
	// else is typed to it.
	deadline := time.Now().Add(5 * time.Second)
	for paneTextLines(t, mux, created.ID) <= before {
		if time.Now().After(deadline) {
			t.Fatal("the shell never answered C-c with a new prompt")
		}
		time.Sleep(50 * time.Millisecond)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		code, body = doJSON(t, mux, http.MethodPost, "/terminals/"+created.ID+"/exec", map[string]any{
			"command":         "echo recovered",
			"timeout_seconds": 10,
		})
		if code == http.StatusOK {
			break
		}
		if code == http.StatusConflict && time.Now().Before(deadline) {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		t.Fatalf("follow-up exec %d %s", code, body)
	}
	var follow execResponse
	if err := json.Unmarshal(body, &follow); err != nil {
		t.Fatal(err)
	}
	if follow.TimedOut || follow.ExitCode == nil || *follow.ExitCode != 0 {
		t.Fatalf("follow-up %+v body %s", follow, body)
	}
	if !strings.Contains(follow.Output, "recovered") {
		t.Fatalf("output %q", follow.Output)
	}
}

func TestTerminalsExecBusy(t *testing.T) {
	_, mux := testTerminalEnv(t)
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	var created createTerminalResponse
	_ = json.Unmarshal(body, &created)

	done := make(chan int, 1)
	go func() {
		c, _ := doJSON(t, mux, http.MethodPost, "/terminals/"+created.ID+"/exec", map[string]any{
			"command":         "sleep 2",
			"timeout_seconds": 5,
		})
		done <- c
	}()
	time.Sleep(300 * time.Millisecond)
	code, body = doJSON(t, mux, http.MethodPost, "/terminals/"+created.ID+"/exec", map[string]any{
		"command": "echo no",
	})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 got %d %s", code, body)
	}
	var errBody errorResponse
	if err := json.Unmarshal(body, &errBody); err != nil {
		t.Fatal(err)
	}
	if errBody.Error.Type != CodeBusy {
		t.Fatalf("code %s", errBody.Error.Type)
	}
	if c := <-done; c != http.StatusOK {
		t.Fatalf("first exec status %d", c)
	}
}

func TestTruncateHeadTail(t *testing.T) {
	s := strings.Repeat("a", 100) + strings.Repeat("b", 100)
	out, trunc := truncateHeadTail(s, 50)
	if !trunc {
		t.Fatal("expected truncated")
	}
	if !strings.Contains(out, "bytes elided") {
		t.Fatalf("missing note: %q", out)
	}
	if !strings.HasPrefix(out, "aaa") || !strings.HasSuffix(out, "bbb") {
		t.Fatalf("head/tail: %q", out)
	}
	if len(out) > 50 {
		t.Fatalf("len %d", len(out))
	}
}

func TestTerminalsExecTruncation(t *testing.T) {
	_, mux := testTerminalEnv(t)
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	var created createTerminalResponse
	_ = json.Unmarshal(body, &created)

	code, body = doJSON(t, mux, http.MethodPost, "/terminals/"+created.ID+"/exec", map[string]any{
		"command":         "awk 'BEGIN{for(i=0;i<2000;i++)printf \"X\"; print \"\"}'",
		"timeout_seconds": 30,
		"max_bytes":       200,
	})
	if code != http.StatusOK {
		t.Fatalf("exec %d %s", code, body)
	}
	var resp execResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Truncated {
		t.Fatalf("expected truncated: %s", body)
	}
	if !strings.Contains(resp.Output, "bytes elided") {
		t.Fatalf("missing elision note: %q", resp.Output)
	}
}

func TestParseExecCaptureReadsBetweenTheNonceLinesWhateverTheEchoLooksLike(t *testing.T) {
	older := "[dadi@os ~]$ printf '\\n" + execBegin + "%s\\n' 'old'; ( eval 'head f.csv' ); printf '\\n" + execMarker + "%s %d\\n' 'old' $?"
	for name, capture := range map[string]string{
		"echo wrapped in lines": older + "\n\n" + execBegin + "old\nSTATION,DATE\n\n" + execMarker + "old 0\n" +
			"[dadi@os ~]$ printf '\\n" + execBegin + "\n%s\\n' 'new'; ( eval 'awk f.csv' );\n" + "\n" + execBegin + "new\n12-18,43.5\n\n" + execMarker + "new 0\n",
		"echo as wide as the pane joins the begin line": older + "\n\n" + execBegin + "old\nSTATION,DATE\n\n" + execMarker + "old 0\n" +
			"[dadi@os ~]$ printf ... 'new' $?" + execBegin + "new\n12-18,43.5\n\n" + execMarker + "new 0\n",
	} {
		code, out, ok := parseExecCapture(capture, "new")
		if !ok || code != 0 || out != "12-18,43.5\n" {
			t.Errorf("%s: ok=%v code=%d out=%q", name, ok, code, out)
		}
	}
}

func TestParseExecCaptureWaitsForTheExitLineAndReadsPartialOutput(t *testing.T) {
	echo := "$ printf '\\n" + execBegin + "%s\\n' 'n'; ( eval 'x' ); printf '\\n" + execMarker + "%s %d\\n' 'n' $?\n"
	running := echo + "\n" + execBegin + "n\nso far\n"
	if _, _, ok := parseExecCapture(running, "n"); ok {
		t.Fatal("the echo is not the exit line")
	}
	if got := partialExecOutput(running, "n"); got != "so far" {
		t.Fatalf("partial %q", got)
	}
	if got := partialExecOutput(echo, "n"); got != "" {
		t.Fatalf("nothing printed yet: %q", got)
	}
	code, out, ok := parseExecCapture(running+"\n"+execMarker+"n 130\n", "n")
	if !ok || code != 130 || out != "so far\n" {
		t.Fatalf("ok=%v code=%d out=%q", ok, code, out)
	}
	if _, out, _ := parseExecCapture(echo+"\n"+execBegin+"n\n\n"+execMarker+"n 0\n", "n"); out != "" {
		t.Fatalf("a command with no output: %q", out)
	}
}

func TestTerminalsDeleteIdempotent(t *testing.T) {
	_, mux := testTerminalEnv(t)
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	var created createTerminalResponse
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	code, _ = doJSON(t, mux, http.MethodDelete, "/terminals/"+created.ID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete %d", code)
	}
	code, _ = doJSON(t, mux, http.MethodDelete, "/terminals/"+created.ID, nil)
	if code != http.StatusNoContent {
		t.Fatalf("second delete %d", code)
	}
}

func TestTerminalKeysLiteralTypesTextAndKeepsKeyNamesOtherwise(t *testing.T) {
	_, mux := testTerminalEnv(t)
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	var created createTerminalResponse
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	keys := "/terminals/" + created.ID + "/keys"
	if code, body = doJSON(t, mux, http.MethodPost, keys, map[string]any{"keys": []string{"echo Enter -la"}, "literal": true}); code != http.StatusOK {
		t.Fatalf("literal keys %d %s", code, body)
	}
	if code, body = doJSON(t, mux, http.MethodPost, keys, map[string]any{"keys": []string{"Enter"}}); code != http.StatusOK {
		t.Fatalf("named key %d %s", code, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, body = doJSON(t, mux, http.MethodGet, "/terminals/"+created.ID+"/capture?lines=20", nil)
		if code != http.StatusOK {
			t.Fatalf("capture %d %s", code, body)
		}
		if strings.Count(string(body), "Enter -la") >= 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the typed text did not run as a command and print itself: %s", body)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestTmuxCmdSlice checks that on the appliance only new-session, which can start the tmux
// server, runs in dadi-terminals.slice, that it and an attach's control client go through runuser
// while every other command is tmux itself started with the account's ids (no login session per
// call), and that elsewhere tmux runs directly.
func TestTmuxCmdSlice(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	mine, err := lookupAccount(me.Username)
	if err != nil {
		t.Fatal(err)
	}
	host := &hostRuntime{tmuxSocket: "/run/dadi/tmux.sock", switchUser: true, agent: account{name: dadiUsername, uid: 971, gid: 972, groups: []int{972, 1000}}}
	th := newTerminalHost(host, 30*time.Second)
	create := strings.Join(th.tmuxCmd("new-session", "-d", "-s", "t1").Args, " ")
	if !strings.HasPrefix(create, "systemd-run --scope") || !strings.Contains(create, "--slice=dadi-terminals.slice") || !strings.Contains(create, "runuser -u dadi -- tmux -u -S /run/dadi/tmux.sock new-session") {
		t.Fatalf("new-session argv: %s", create)
	}
	if attach := strings.Join(th.tmuxCmd("-C", "attach-session", "-t", "t1").Args, " "); attach != "runuser -u dadi -- tmux -u -S /run/dadi/tmux.sock -C attach-session -t t1" {
		t.Fatalf("attach argv: %s", attach)
	}
	list := th.tmuxCmd("list-panes", "-a")
	if got := strings.Join(list.Args, " "); got != "tmux -u -S /run/dadi/tmux.sock list-panes -a" {
		t.Fatalf("list-panes argv: %s", got)
	}
	if list.Err != nil || list.SysProcAttr == nil || list.SysProcAttr.Credential == nil {
		t.Fatalf("list-panes carries no account: err %v, attr %+v", list.Err, list.SysProcAttr)
	}
	if c := list.SysProcAttr.Credential; c.Uid != 971 || c.Gid != 972 || !slices.Equal(c.Groups, []uint32{972, 1000}) || c.NoSetGroups {
		t.Fatalf("list-panes runs as %+v, want dadi's ids and groups", c)
	}
	host.switchUser = false
	if got := th.tmuxCmd("new-session"); strings.Join(got.Args, " ") != "tmux -u -S /run/dadi/tmux.sock new-session" || got.SysProcAttr != nil {
		t.Fatalf("dev command: %v, attr %+v", got.Args, got.SysProcAttr)
	}
	if got := th.tmuxCmd("ls"); strings.Join(got.Args, " ") != "tmux -u -S /run/dadi/tmux.sock ls" || got.SysProcAttr != nil {
		t.Fatalf("dev command: %v, attr %+v", got.Args, got.SysProcAttr)
	}

	host.switchUser = true
	host.userTmuxSocket, host.owner = "/run/dadi/user/tmux.sock", me.Username
	owner := newUserTerminalHost(host, time.Second)
	user := strings.Join(owner.tmuxCmd("new-session").Args, " ")
	if !strings.Contains(user, "--slice=dadi-terminals.slice") || !strings.Contains(user, "runuser -u "+me.Username+" -- tmux -u -S /run/dadi/user/tmux.sock new-session") {
		t.Fatalf("user new-session argv: %s", user)
	}
	ls := owner.tmuxCmd("ls")
	if ls.Err != nil || ls.SysProcAttr == nil || ls.SysProcAttr.Credential == nil || int(ls.SysProcAttr.Credential.Uid) != mine.uid || int(ls.SysProcAttr.Credential.Gid) != mine.gid {
		t.Fatalf("the owner's ls: err %v, attr %+v, want uid %d gid %d", ls.Err, ls.SysProcAttr, mine.uid, mine.gid)
	}

	// An owner that does not exist yet fails the command, as runuser did, and starts nothing as root.
	host.owner = "no-such-account-dadi-test"
	missing := newUserTerminalHost(host, time.Second).tmuxCmd("ls")
	if err := missing.Run(); err == nil || missing.Process != nil {
		t.Fatalf("ls for a missing owner: err %v, process %v", err, missing.Process)
	}
}

// execJSON runs command in terminal id through the exec route and returns its response.
// settle waits until terminal id's shell has started and answers, so a short exec timeout in the
// test is spent on the command and not on the shell's start-up.
func settle(t *testing.T, mux *http.ServeMux, id string) {
	t.Helper()
	if r := execJSON(t, mux, id, "true", 60); r.TimedOut || r.ExitCode == nil || *r.ExitCode != 0 {
		t.Fatalf("shell did not start: %+v", r)
	}
}

func execJSON(t *testing.T, mux *http.ServeMux, id, command string, timeout int) execResponse {
	t.Helper()
	code, body := doJSON(t, mux, http.MethodPost, "/terminals/"+id+"/exec", map[string]any{"command": command, "timeout_seconds": timeout})
	if code != http.StatusOK {
		t.Fatalf("exec %q: %d %s", command, code, body)
	}
	var resp execResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func createTerminal(t *testing.T, mux *http.ServeMux) string {
	t.Helper()
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	var created createTerminalResponse
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	return created.ID
}

// TestExecTimeoutKillsTheCommandAndLeavesAUsableShell checks that a command outliving its
// timeout is killed rather than left holding the pane, so the next exec is not queued behind it.
func TestExecTimeoutKillsTheCommandAndLeavesAUsableShell(t *testing.T) {
	_, mux := testTerminalEnv(t)
	id := createTerminal(t, mux)
	settle(t, mux, id)

	started := time.Now()
	hung := execJSON(t, mux, id, "sleep 120", 1)
	if !hung.TimedOut || !hung.Killed || hung.ShellEnded || hung.ExitCode != nil {
		t.Fatalf("hung exec: %+v", hung)
	}
	if time.Since(started) > 60*time.Second {
		t.Fatalf("a 1s timeout took %s", time.Since(started))
	}
	next := execJSON(t, mux, id, "echo alive", 10)
	if next.TimedOut || next.ExitCode == nil || *next.ExitCode != 0 || !strings.Contains(next.Output, "alive") {
		t.Fatalf("shell unusable after the kill: %+v", next)
	}
}

// TestExecClosesStdinSoACommandCannotSwallowTheNextLine checks that a command reading stdin
// sees end of file instead of consuming the exec marker typed after it.
func TestExecClosesStdinSoACommandCannotSwallowTheNextLine(t *testing.T) {
	_, mux := testTerminalEnv(t)
	id := createTerminal(t, mux)
	resp := execJSON(t, mux, id, "cat; echo after-cat", 10)
	if resp.TimedOut || resp.ExitCode == nil || *resp.ExitCode != 0 || !strings.Contains(resp.Output, "after-cat") {
		t.Fatalf("cat blocked on the terminal: %+v", resp)
	}
}

// TestPkillMatchingTheCommandTextDoesNotKillTheShell checks that a command naming its own text
// in pkill -f does not end the shell: the command text is not in any process's argv.
func TestPkillMatchingTheCommandTextDoesNotKillTheShell(t *testing.T) {
	_, mux := testTerminalEnv(t)
	id := createTerminal(t, mux)
	execJSON(t, mux, id, "pkill -f no_such_fetch_script_9917.py; true", 10)
	next := execJSON(t, mux, id, "echo alive", 10)
	if next.ExitCode == nil || !strings.Contains(next.Output, "alive") {
		t.Fatalf("shell dead after pkill -f: %+v", next)
	}
}

// TestDeleteWithTreeKillsBackgroundJobsThatSurviveAClosedSession checks that tree=true kills
// the process a nohup'd job started, and that a plain delete leaves it running.
func TestDeleteWithTreeKillsBackgroundJobsThatSurviveAClosedSession(t *testing.T) {
	_, mux := testTerminalEnv(t)
	alive := func(marker string) bool {
		return exec.Command("pgrep", "-f", marker).Run() == nil
	}
	plain, tree := "sleep 30511", "sleep 30512"
	t.Cleanup(func() {
		_ = exec.Command("pkill", "-f", plain).Run()
		_ = exec.Command("pkill", "-f", tree).Run()
	})

	for _, tc := range []struct {
		command string
		tree    bool
	}{{plain, false}, {tree, true}} {
		id := createTerminal(t, mux)
		execJSON(t, mux, id, "nohup "+tc.command+" >/dev/null 2>&1 &", 10)
		path := "/terminals/" + id
		if tc.tree {
			path += "?tree=true"
		}
		if code, body := doJSON(t, mux, http.MethodDelete, path, nil); code != http.StatusNoContent {
			t.Fatalf("delete %d %s", code, body)
		}
	}
	time.Sleep(500 * time.Millisecond)
	if !alive(plain) {
		t.Fatal("a plain delete killed the nohup job")
	}
	if alive(tree) {
		t.Fatal("tree=true left the job running")
	}
}

func TestWriteTmuxErrorMapsAGonePaneTo404AndOthersTo500(t *testing.T) {
	gone := fmt.Errorf("tmux capture-pane -p -t t9: exit status 1 (can't find pane: t9)")
	other := fmt.Errorf("tmux capture-pane -p -t t9: exit status 1 (server exited unexpectedly)")
	for _, tc := range []struct {
		err    error
		status int
	}{{gone, http.StatusNotFound}, {other, http.StatusInternalServerError}} {
		rec := httptest.NewRecorder()
		writeTmuxError(rec, httptest.NewRequest(http.MethodGet, "/terminals/t9/capture", nil), "t9", tc.err)
		if rec.Code != tc.status {
			t.Errorf("%v: status %d, want %d", tc.err, rec.Code, tc.status)
		}
	}
}

func TestClientGoneIsTrueOnlyOnceTheRequestContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	if clientGone(r) {
		t.Fatal("clientGone before cancel")
	}
	cancel()
	if !clientGone(r) {
		t.Fatal("clientGone false after cancel")
	}
}

func newTerminalID(t *testing.T, mux *http.ServeMux) string {
	t.Helper()
	code, body := doJSON(t, mux, http.MethodPost, "/terminals", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("create %d %s", code, body)
	}
	var created createTerminalResponse
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	return created.ID
}

func TestInterruptEndsARunningExecAndLeavesTheShellUsable(t *testing.T) {
	th, mux := testTerminalEnv(t)
	id := newTerminalID(t, mux)
	settle(t, mux, id)
	type result struct {
		code int
		body []byte
	}
	done := make(chan result, 1)
	go func() {
		code, body := doJSON(t, mux, http.MethodPost, "/terminals/"+id+"/exec", map[string]any{"command": "sleep 60", "timeout_seconds": 60})
		done <- result{code, body}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		th.mu.Lock()
		_, running := th.busy[id]
		th.mu.Unlock()
		if running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the exec never started")
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(time.Second)
	code, body := doJSON(t, mux, http.MethodPost, "/terminals/"+id+"/interrupt", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"interrupted":true`) {
		t.Fatalf("interrupt %d %s", code, body)
	}
	res := <-done
	var resp execResponse
	if err := json.Unmarshal(res.body, &resp); err != nil || res.code != http.StatusOK {
		t.Fatalf("exec %d %s %v", res.code, res.body, err)
	}
	if !resp.Interrupted || resp.TimedOut || !resp.Killed || resp.ShellEnded {
		t.Fatalf("exec after interrupt %+v", resp)
	}
	code, body = doJSON(t, mux, http.MethodPost, "/terminals/"+id+"/exec", map[string]any{"command": "echo alive", "timeout_seconds": 30})
	if code != http.StatusOK || !strings.Contains(string(body), "alive") {
		t.Fatalf("shell after interrupt %d %s", code, body)
	}
}

func TestInterruptSendsCtrlCToATypedCommandAndIsQuietWhenIdle(t *testing.T) {
	th, mux := testTerminalEnv(t)
	id := newTerminalID(t, mux)
	settle(t, mux, id)
	code, body := doJSON(t, mux, http.MethodPost, "/terminals/"+id+"/interrupt", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"interrupted":false`) {
		t.Fatalf("idle interrupt %d %s", code, body)
	}
	keys := "/terminals/" + id + "/keys"
	doJSON(t, mux, http.MethodPost, keys, map[string]any{"keys": []string{"sleep 60"}, "literal": true})
	doJSON(t, mux, http.MethodPost, keys, map[string]any{"keys": []string{"Enter"}})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if busy, _ := th.isPaneBusy(id); busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the typed command never started")
		}
		time.Sleep(50 * time.Millisecond)
	}
	code, body = doJSON(t, mux, http.MethodPost, "/terminals/"+id+"/interrupt", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"interrupted":true`) || !strings.Contains(string(body), `"killed":false`) {
		t.Fatalf("interrupt %d %s", code, body)
	}
	if busy, _ := th.isPaneBusy(id); busy {
		t.Fatal("the command survived Ctrl-C")
	}
	if code, _ = doJSON(t, mux, http.MethodPost, "/terminals/t999/interrupt", nil); code != http.StatusNotFound {
		t.Fatalf("unknown terminal %d", code)
	}
}

func TestInterruptKillsTheProcessGroupOfACommandThatIgnoresCtrlC(t *testing.T) {
	th, mux := testTerminalEnv(t)
	th.killGrace = time.Second
	id := newTerminalID(t, mux)
	settle(t, mux, id)
	keys := "/terminals/" + id + "/keys"
	doJSON(t, mux, http.MethodPost, keys, map[string]any{"keys": []string{"trap '' INT; sleep 60"}, "literal": true})
	doJSON(t, mux, http.MethodPost, keys, map[string]any{"keys": []string{"Enter"}})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if busy, _ := th.isPaneBusy(id); busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never started")
		}
		time.Sleep(50 * time.Millisecond)
	}
	code, body := doJSON(t, mux, http.MethodPost, "/terminals/"+id+"/interrupt", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"killed":true`) {
		t.Fatalf("interrupt %d %s", code, body)
	}
	time.Sleep(500 * time.Millisecond)
	if busy, _ := th.isPaneBusy(id); busy {
		t.Fatal("the command survived the kill")
	}
}

func TestShellHistorySurvivesAKilledShellAndIsPerTab(t *testing.T) {
	bash := modernBash(t)
	t.Setenv("SHELL", bash)
	th, _ := testTerminalEnv(t)
	dir := t.TempDir()
	first, err := th.create("", dir, "t-aaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	if err := th.tmuxCmd("send-keys", "-t", first.ID, "-l", "echo kept-marker").Run(); err != nil {
		t.Fatal(err)
	}
	if err := th.tmuxCmd("send-keys", "-t", first.ID, "Enter").Run(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(th.historyDir(), "t-aaaaaaaa")
	pollUntil(t, func() bool {
		b, _ := os.ReadFile(file)
		return strings.Contains(string(b), "echo kept-marker")
	})
	if err := th.kill(first.ID, true); err != nil {
		t.Fatal(err)
	}
	second, err := th.create("", dir, "t-aaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	other, err := th.create("", dir, "t-bbbbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{second.ID: true, other.ID: false} {
		if err := th.tmuxCmd("send-keys", "-t", id, "-l", "history; echo end-$((6*7))").Run(); err != nil {
			t.Fatal(err)
		}
		if err := th.tmuxCmd("send-keys", "-t", id, "Enter").Run(); err != nil {
			t.Fatal(err)
		}
		pollUntil(t, func() bool {
			out, _ := th.tmuxOutput("capture-pane", "-p", "-t", id)
			return strings.Contains(out, "end-42")
		})
		out, _ := th.tmuxOutput("capture-pane", "-p", "-t", id)
		if got := strings.Contains(out, "echo kept-marker"); got != want {
			t.Fatalf("%s sees the tab's earlier command: %v, want %v\n%s", id, got, want, out)
		}
	}
	if err := th.forgetHistory("t-aaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	if err := th.forgetHistory("t-aaaaaaaa"); err != nil {
		t.Fatalf("forgetting twice: %v", err)
	}
}

func pollUntil(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("condition not reached in 10s")
}

// modernBash is a bash 4 or newer, the shell of the appliance; the bash 3.2 macOS ships does not
// append history from PROMPT_COMMAND.
func modernBash(t *testing.T) string {
	t.Helper()
	for _, c := range []string{"bash", "/opt/homebrew/bin/bash", "/usr/local/bin/bash"} {
		path, err := exec.LookPath(c)
		if err != nil {
			continue
		}
		out, err := exec.Command(path, "-c", "echo ${BASH_VERSINFO[0]}").Output()
		if v, convErr := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && convErr == nil && v >= 4 {
			return path
		}
	}
	t.Skip("needs bash 4 or newer")
	return ""
}

func TestTerminalsExecKeepsItsOutputWhateverWidthTheEchoFills(t *testing.T) {
	_, mux := testTerminalEnv(t)
	id := createTerminal(t, mux)
	settle(t, mux, id)
	for pad := 0; pad < 90; pad++ {
		r := execJSON(t, mux, id, "echo recovered #"+strings.Repeat("x", pad), 10)
		if r.ExitCode == nil || *r.ExitCode != 0 || r.Output != "recovered\n" {
			t.Fatalf("pad %d: %+v", pad, r)
		}
	}
}

func TestInterruptSeesACommandRunByAShellNamedLikeTheIdleShell(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("needs bash")
	}
	t.Setenv("SHELL", bash)
	th, mux := testTerminalEnv(t)
	id := newTerminalID(t, mux)
	settle(t, mux, id)
	if busy, err := th.isPaneBusy(id); err != nil || busy {
		t.Fatalf("an idle prompt is not busy: %v %v", busy, err)
	}
	if code, body := doJSON(t, mux, http.MethodPost, "/terminals/"+id+"/interrupt", nil); code != http.StatusOK || !strings.Contains(string(body), `"interrupted":false`) {
		t.Fatalf("nothing to interrupt %d %s", code, body)
	}
	keys := "/terminals/" + id + "/keys"
	doJSON(t, mux, http.MethodPost, keys, map[string]any{"keys": []string{"bash -c 'sleep 60; true'"}, "literal": true})
	doJSON(t, mux, http.MethodPost, keys, map[string]any{"keys": []string{"Enter"}})
	pollUntil(t, func() bool { busy, _ := th.isPaneBusy(id); return busy })
	if code, body := doJSON(t, mux, http.MethodPost, "/terminals/"+id+"/interrupt", nil); code != http.StatusOK || !strings.Contains(string(body), `"interrupted":true`) {
		t.Fatalf("a script run by bash is a running command: %d %s", code, body)
	}
	pollUntil(t, func() bool { busy, _ := th.isPaneBusy(id); return !busy })
}

// TestGroupCommand checks the running command as a tab is named by it: the program without its
// directory, one line, bounded, and nothing for a process that has ended.
func TestGroupCommand(t *testing.T) {
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("/bin/sh", append([]string{"-c", "read _", "name"}, args...)...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		got, err := groupCommand(cmd.Process.Pid)
		_ = stdin.Close()
		_ = cmd.Wait()
		if err != nil {
			t.Fatal(err)
		}
		if after, err := groupCommand(cmd.Process.Pid); err != nil || after != "" {
			t.Fatalf("an ended process reads %q, %v", after, err)
		}
		return got
	}
	if got := run("one"); got != "sh -c read _ name one" {
		t.Fatalf("got %q", got)
	}
	if got := []rune(run(strings.Repeat("x", 200))); len(got) != maxCommandRunes || got[len(got)-1] != '…' {
		t.Fatalf("got %d runes: %q", len(got), string(got))
	}
}
