package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/web"
)

// fakeNas records the requests the kit makes to Nas's own API and Chaavi, answering exec with
// exec(command).
type fakeNas struct {
	mu       sync.Mutex
	requests []string
	bodies   []map[string]any
	by       []string
	exec     func(command string) map[string]any
}

// tool runs one tool of kit on task; no terminal tool takes a picture.
func tool(kit *Kit, task *helpers.Task, name string, input json.RawMessage) (string, error) {
	out, img, err := kit.Call(context.Background(), task, name, input)
	if img != nil {
		panic("a terminal tool took a picture")
	}
	return out, err
}

func (f *fakeNas) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.bodies = append(f.bodies, body)
		f.by = append(f.by, r.Header.Get("X-Dadi-By"))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/terminals" && r.Method == http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "t3", "cwd": "/var/home/dadi"})
		case strings.HasSuffix(r.URL.Path, "/exec"):
			_ = json.NewEncoder(w).Encode(f.exec(body["command"].(string)))
		case r.URL.Path == "/fs/read":
			_ = json.NewEncoder(w).Encode(map[string]any{"content": "120\tline\n", "total_lines": 500, "truncated": false})
		case r.URL.Path == "/fs/edit":
			_ = json.NewEncoder(w).Encode(map[string]bool{"replaced": true})
		case r.URL.Path == "/fs/write":
			_ = json.NewEncoder(w).Encode(map[string]int{"bytes": 5})
		case r.URL.Path == "/v1/folders":
			_, _ = w.Write([]byte(`{"folders":[{"id":"f1","name":"Finance"}]}`))
		case r.URL.Path == "/v1/items" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":"new","name":"Stripe"}`))
		case r.URL.Path == "/v1/items" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"items":[{"id":"c1","name":"Visa","type":"card","fields":[],"card":{"brand":"Visa","hasNumber":true,"hasCode":true}},{"id":"l1","name":"AWS","type":"login","fields":[],"login":{"username":"ankur","uris":[],"passkeys":[],"hasPassword":true,"hasTotp":true}}]}`))
		case strings.HasSuffix(r.URL.Path, "/reveal") && strings.HasPrefix(r.URL.Path, "/v1/items/"):
			_ = json.NewEncoder(w).Encode(map[string]string{"value": map[string]string{"/v1/items/c1/reveal": "4242424242424242", "/v1/items/l1/reveal": "hunter2"}[r.URL.Path]})
		case strings.HasSuffix(r.URL.Path, "/totp"):
			_, _ = w.Write([]byte(`{"code":"424242","period":30,"remaining":9}`))
		case strings.HasPrefix(r.URL.Path, "/v1/secrets/"):
			_ = json.NewEncoder(w).Encode(map[string]string{"value": "s3cr3t"})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestKit(t *testing.T, f *fakeNas) (*Kit, *helpers.Task) {
	t.Helper()
	srv := f.server(t)
	kit, err := New(srv.URL, srv.URL, "/var/home/dadi", "/var/lib/dadi-agent/.cache/dadi-helpers", nil)
	if err != nil {
		t.Fatal(err)
	}
	task := &helpers.Task{ID: "ab12cd34", Kind: "terminal", Memo: map[string]string{}}
	if err := kit.Wake(task, helpers.Where{}); err != nil {
		t.Fatal(err)
	}
	return kit, task
}

func TestCharterCarriesTheDoctrine(t *testing.T) {
	kit, err := New("http://nas", "http://chaavi", "/home", "/cache", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# Terminal helper", "# Coding Doctrine", "# System Doctrine", "feature/<x>"} {
		if !strings.Contains(kit.Charter(), want) {
			t.Errorf("charter lacks %q", want)
		}
	}
}

func TestCharterCarriesTheManagersRules(t *testing.T) {
	kit, err := New("http://nas", "http://chaavi", "/home", "/cache", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"You decide what to install", "known vulnerabilities", "Approve most of them", "a release under seven days old",
		"Commit as Ankur Desai with the identity", "desaia11@msu.edu", "git config --local",
	} {
		if !strings.Contains(kit.Charter(), want) {
			t.Errorf("charter lacks %q", want)
		}
	}
}

func TestRunKeepsFullOutputInALogAndReportsTheExitCode(t *testing.T) {
	f := &fakeNas{exec: func(string) map[string]any {
		return map[string]any{"exit_code": 2, "output": "boom", "timed_out": false}
	}}
	kit, task := newTestKit(t, f)
	if task.Resource != "t3" || task.Cwd != "/var/home/dadi" {
		t.Fatalf("woke %+v", task)
	}
	out, err := tool(kit, task, "run", json.RawMessage(`{"command":"make test","cwd":"/var/home/dadi/projects/x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "exit 2 (full output: /var/lib/dadi-agent/.cache/dadi-helpers/ab12cd34/") || !strings.HasSuffix(out, "boom") {
		t.Fatalf("result %q", out)
	}
	command := f.bodies[len(f.bodies)-1]["command"].(string)
	if !strings.Contains(command, "cd '/var/home/dadi/projects/x' && { make test") || !strings.Contains(command, "tail -c 16000") {
		t.Fatalf("command %q", command)
	}
}

func TestBackgroundJobsAreFollowedAndStopped(t *testing.T) {
	f := &fakeNas{exec: func(command string) map[string]any {
		if strings.Contains(command, "nohup") {
			return map[string]any{"exit_code": 0, "output": "4242\n"}
		}
		return map[string]any{"exit_code": 0, "output": "running\nlistening on :3000"}
	}}
	kit, task := newTestKit(t, f)
	out, err := tool(kit, task, "run", json.RawMessage(`{"command":"npm run dev","background":true}`))
	if err != nil || !strings.Contains(out, "handle 4242") {
		t.Fatalf("start %q %v", out, err)
	}
	if !strings.Contains(kit.State(task), "Background jobs: 4242") {
		t.Fatalf("state %q", kit.State(task))
	}
	if out, err := tool(kit, task, "job", json.RawMessage(`{"handle":"4242"}`)); err != nil || !strings.Contains(out, "listening") {
		t.Fatalf("read %q %v", out, err)
	}
	if _, err := tool(kit, task, "job", json.RawMessage(`{"handle":"4242","stop":true}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := tool(kit, task, "job", json.RawMessage(`{"handle":"4242"}`)); err == nil {
		t.Fatal("followed a stopped job")
	}
}

func TestSecretIsStagedLoadedAndScrubbed(t *testing.T) {
	f := &fakeNas{exec: func(string) map[string]any { return map[string]any{"exit_code": 0, "output": "token=s3cr3t ok"} }}
	kit, task := newTestKit(t, f)
	out, err := tool(kit, task, "secret", json.RawMessage(`{"name":"Stripe API key","env":"STRIPE_KEY","command":"curl -u $STRIPE_KEY: https://api"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "s3cr3t") || !strings.Contains(out, "token=*** ok") {
		t.Fatalf("output not scrubbed: %q", out)
	}
	command := f.bodies[len(f.bodies)-1]["command"].(string)
	if strings.Contains(command, "s3cr3t") || !strings.Contains(command, "export STRIPE_KEY=$(cat '/tmp/dadi-secret-ab12cd34-") || !strings.Contains(command, "rm -f") {
		t.Fatalf("command %q", command)
	}
}

func TestReadRangeAndEditsShowInTheState(t *testing.T) {
	f := &fakeNas{exec: func(string) map[string]any { return map[string]any{"exit_code": 0, "output": ""} }}
	kit, task := newTestKit(t, f)
	if _, err := tool(kit, task, "read", json.RawMessage(`{"path":"/a.go","range":"120-180"}`)); err != nil {
		t.Fatal(err)
	}
	body := f.bodies[len(f.bodies)-1]
	if body["offset"] != float64(120) || body["limit"] != float64(61) {
		t.Fatalf("read body %v", body)
	}
	if _, err := tool(kit, task, "read", json.RawMessage(`{"path":"/a.go","range":"9-3"}`)); err == nil {
		t.Fatal("accepted a backwards range")
	}
	if _, err := tool(kit, task, "edit", json.RawMessage(`{"path":"/a.go","old":"x","new":"y"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := tool(kit, task, "write", json.RawMessage(`{"path":"/b.go","content":"hello"}`)); err != nil {
		t.Fatal(err)
	}
	if state := kit.State(task); !strings.Contains(state, "Files touched: /a.go, /b.go") {
		t.Fatalf("state %q", state)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, req := range f.requests {
		if (req == "POST /fs/edit" || req == "POST /fs/write") && f.by[i] != "helper:ab12cd34" {
			t.Fatalf("%s sent X-Dadi-By %q", req, f.by[i])
		}
	}
}

func TestKilledCommandIsReportedWithItsTimeout(t *testing.T) {
	f := &fakeNas{exec: func(string) map[string]any {
		return map[string]any{"exit_code": nil, "output": "partial", "timed_out": true, "killed": true}
	}}
	kit, task := newTestKit(t, f)
	out, err := tool(kit, task, "run", json.RawMessage(`{"command":"sleep 999","timeout":5}`))
	if err != nil || !strings.HasPrefix(out, "killed: no completion within 5s") || !strings.HasSuffix(out, "partial") {
		t.Fatalf("result %q %v", out, err)
	}
}

func TestUnresponsiveShellIsReplacedAndSaidSo(t *testing.T) {
	f := &fakeNas{exec: func(string) map[string]any {
		return map[string]any{"exit_code": nil, "output": "", "timed_out": true, "shell_ended": true}
	}}
	kit, task := newTestKit(t, f)
	task.Note("job:4242", "/tmp/log")
	task.Resource = "t1"
	out, err := tool(kit, task, "run", json.RawMessage(`{"command":"sleep 999","timeout":5}`))
	if err != nil || !strings.HasPrefix(out, "shell unresponsive: no completion within 5s") {
		t.Fatalf("result %q %v", out, err)
	}
	if task.Resource != "t3" || strings.Contains(kit.State(task), "Background jobs") {
		t.Fatalf("shell not replaced or jobs kept: %+v %s", task, kit.State(task))
	}
}

func TestHaltKillsTheShellsProcessTree(t *testing.T) {
	f := &fakeNas{}
	kit, task := newTestKit(t, f)
	if err := kit.Close(task); err != nil {
		t.Fatal(err)
	}
	if got := f.requests[len(f.requests)-1]; got != "DELETE /terminals/t3" {
		t.Fatalf("last request %s", got)
	}
	task.Resource = ""
	before := len(f.requests)
	if err := kit.Close(task); err != nil || len(f.requests) != before {
		t.Fatalf("halt with no shell made a request: %v", err)
	}
}

func TestSecretTakesAnyFieldOfAnyItemAndSeveralAtOnce(t *testing.T) {
	f := &fakeNas{exec: func(string) map[string]any {
		return map[string]any{"exit_code": 0, "output": "card 4242 4242 4242 4242 pw hunter2 code 424242"}
	}}
	kit, task := newTestKit(t, f)
	out, err := tool(kit, task, "secret", json.RawMessage(`{"command":"run","secrets":[{"item":"Visa","field":"number","env":"CARD"},{"item":"AWS","env":"PW"},{"item":"AWS","field":"totp","env":"MFA"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "4242") || strings.Contains(out, "hunter2") || !strings.Contains(out, "card *** pw *** code ***") {
		t.Fatalf("output not scrubbed: %q", out)
	}
	command := f.bodies[len(f.bodies)-1]["command"].(string)
	for _, env := range []string{"export CARD=$(cat", "export PW=$(cat", "export MFA=$(cat"} {
		if !strings.Contains(command, env) {
			t.Errorf("command lacks %q: %q", env, command)
		}
	}
	if strings.Contains(command, "hunter2") || strings.Contains(command, "424242") {
		t.Fatalf("a secret is in the command: %q", command)
	}
}

func TestVaultFindShowsNamesAndNeverSecrets(t *testing.T) {
	kit, task := newTestKit(t, &fakeNas{exec: func(string) map[string]any { return nil }})
	out, err := tool(kit, task, "vault_find", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Visa (card") || !strings.Contains(out, "secret fields (never shown): code, number") || !strings.Contains(out, "password, totp") || strings.Contains(out, "4242") {
		t.Fatalf("listing: %q", out)
	}
}

func TestCharterGivesTheSteerAuthorityAndDoesNotContradictTheDoctrine(t *testing.T) {
	kit, err := New("http://nas", "http://chaavi", "/home", "/cache", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"carries his authority", "You verify no identity", "The newest steer governs",
		"`answer` opens with `declined`", "`ask` goes to the steering agent only",
		"Commit on a feature branch as the Git section",
	} {
		if !strings.Contains(kit.Charter(), want) {
			t.Errorf("charter lacks %q", want)
		}
	}
	for _, gone := range []string{"Never commit unless explicitly asked", "without being asked"} {
		if strings.Contains(kit.Charter(), gone) {
			t.Errorf("charter still carries %q", gone)
		}
	}
}

func TestVaultSaveReadsSecretsFromFilesAndCommandsAndNeverShowsThem(t *testing.T) {
	f := &fakeNas{exec: func(command string) map[string]any {
		return map[string]any{"exit_code": 0, "output": "sk_live_abcdef123456\n"}
	}}
	kit, task := newTestKit(t, f)
	out, err := tool(kit, task, "vault_save", json.RawMessage(`{"kind":"login","name":"Stripe","folder":"Finance","fields":[{"field":"username","value":"ankur"},{"field":"password","command":"printenv KEY"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "sk_live") || !strings.Contains(out, "password=stored") || !strings.Contains(out, "username=ankur") {
		t.Fatalf("result %q", out)
	}
	if _, err := tool(kit, task, "vault_save", json.RawMessage(`{"kind":"login","name":"Stripe","folder":"Finance","fields":[{"field":"password","value":"sk_live_abcdef123456"}]}`)); err == nil || strings.Contains(err.Error(), "sk_live") {
		t.Fatalf("a secret as text: %v", err)
	}
}

func TestVaultSaveCommandSourceTakesSecretsInItsEnvironmentOnly(t *testing.T) {
	var commands []string
	f := &fakeNas{exec: func(command string) map[string]any {
		commands = append(commands, command)
		return map[string]any{"exit_code": 0, "output": "  SU-998877\n"}
	}}
	kit, task := newTestKit(t, f)
	call := `{"kind":"login","name":"Basin WorkForce (dev)","folder":"Finance","fields":[
 {"field":"username","value":"ankur.dev"},
 {"field":"custom:Super User ID","type":"hidden","command":"python3 imap_pick.py","secrets":[{"name":"Gmail App Password","env":"IMAP_PW"}]},
 {"field":"password","command":"printenv PW","secrets":[{"item":"AWS","env":"PW"}]}]}`
	out, err := tool(kit, task, "vault_save", json.RawMessage(call))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"SU-998877", "s3cr3t", "hunter2", "11"} {
		if leak != "11" && strings.Contains(out, leak) {
			t.Fatalf("%q in result %q", leak, out)
		}
	}
	if !strings.Contains(out, "password=stored") || !strings.Contains(out, "custom:Super User ID=stored") || strings.Contains(out, "length") {
		t.Fatalf("result %q", out)
	}
	if len(commands) != 2 || !strings.HasPrefix(commands[0], "unset HISTFILE; export IMAP_PW='s3cr3t'; ( eval ") || !strings.HasSuffix(commands[0], ") 2>/dev/null") || !strings.HasPrefix(commands[1], "unset HISTFILE; export PW='hunter2'; ") {
		t.Fatalf("commands %q", commands)
	}
	keys := 0
	for _, r := range f.requests {
		if r == "POST /fs/write" {
			t.Fatal("a secret was staged in a file")
		}
		if r == "POST /terminals/t3/keys" {
			keys++
		}
	}
	if keys != 4 {
		t.Fatalf("the shell's history file was not unset in the pane before each injecting command: %d key requests", keys)
	}
}

func TestVaultSaveCommandSourceFailuresShowNothing(t *testing.T) {
	exit := 1
	var output any = "boom s3cr3t SU-998877"
	var code any = exit
	f := &fakeNas{exec: func(string) map[string]any { return map[string]any{"exit_code": code, "output": output} }}
	kit, task := newTestKit(t, f)
	field := func(extra string) json.RawMessage {
		return json.RawMessage(`{"kind":"login","name":"X","folder":"Finance","fields":[{"field":"password","command":"x","secrets":[{"name":"Gmail App Password","env":"PW"}]` + extra + `}]}`)
	}
	if _, err := tool(kit, task, "vault_save", field("")); err == nil || strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "SU-998877") {
		t.Fatalf("a failing command: %v", err)
	}
	code, output = 0, " \n\t"
	if _, err := tool(kit, task, "vault_save", field("")); err == nil || !strings.Contains(err.Error(), "printed nothing") {
		t.Fatalf("empty output: %v", err)
	}
	if _, err := tool(kit, task, "vault_save", json.RawMessage(`{"kind":"login","name":"X","folder":"Finance","fields":[{"field":"password","value":"literal-pw-1234"}]}`)); err == nil || strings.Contains(err.Error(), "literal-pw-1234") {
		t.Fatalf("a literal secret: %v", err)
	}
	if _, err := tool(kit, task, "vault_save", json.RawMessage(`{"kind":"login","name":"X","folder":"Finance","fields":[{"field":"password","file":"/x","secrets":[{"name":"n","env":"E"}]}]}`)); err == nil {
		t.Fatal("secrets with a file")
	}
}

type fakeTabs struct {
	opened []string
	closed []string
	fail   error
}

func (f *fakeTabs) OpenAgentTerminal(agent, id, title, terminal string) (string, error) {
	if f.fail != nil {
		return "", f.fail
	}
	f.opened = append(f.opened, agent+"|"+id+"|"+title+"|"+terminal)
	return id, nil
}

func (f *fakeTabs) CloseAgentTerminal(id string) error {
	f.closed = append(f.closed, id)
	return nil
}

func tabbedKit(t *testing.T, f *fakeNas, tabs Tabs) *Kit {
	t.Helper()
	srv := f.server(t)
	kit, err := New(srv.URL, srv.URL, "/var/home/dadi", "/var/lib/dadi-agent/.cache/dadi-helpers", tabs)
	if err != nil {
		t.Fatal(err)
	}
	return kit
}

func TestWakeShowsTheShellAsTheTasksTabAndSleepAndCloseTakeItAway(t *testing.T) {
	f := &fakeNas{}
	tabs := &fakeTabs{}
	kit := tabbedKit(t, f, tabs)
	task := &helpers.Task{ID: "ab12cd34", Kind: "terminal", Owner: "finance", Purpose: "Reconcile the statement\nthen file it", Memo: map[string]string{}}
	if err := kit.Wake(task, helpers.Where{}); err != nil {
		t.Fatal(err)
	}
	if task.Tab != "t-ab12cd34" || len(tabs.opened) != 1 || tabs.opened[0] != "finance|t-ab12cd34|Reconcile the statement|t3" {
		t.Fatalf("tab %q, opened %v", task.Tab, tabs.opened)
	}
	if err := kit.Sleep(task); err != nil {
		t.Fatal(err)
	}
	if task.Tab != "" || len(tabs.closed) != 1 || tabs.closed[0] != "t-ab12cd34" {
		t.Fatalf("tab %q, closed %v", task.Tab, tabs.closed)
	}
	if err := kit.Wake(task, helpers.Where{}); err != nil || task.Tab != "t-ab12cd34" {
		t.Fatalf("a re-wake gives another link: %q %v", task.Tab, err)
	}
	if err := kit.Close(task); err != nil || task.Tab != "" || tabs.closed[len(tabs.closed)-1] != "t-ab12cd34" {
		t.Fatalf("close: tab %q, closed %v, %v", task.Tab, tabs.closed, err)
	}
	if kit.Expired(task, web.AgentTabLifetime) || !kit.Expired(task, web.AgentTabLifetime+time.Second) {
		t.Fatal("a shell and its tab do not live the agent tab hour")
	}
}

func TestWakeThatCannotShowTheShellEndsItAndFails(t *testing.T) {
	f := &fakeNas{}
	kit := tabbedKit(t, f, &fakeTabs{fail: errors.New("tree unavailable")})
	task := &helpers.Task{ID: "ab12cd34", Kind: "terminal", Owner: "finance", Memo: map[string]string{}}
	if err := kit.Wake(task, helpers.Where{}); err == nil || task.Tab != "" || task.Resource != "" {
		t.Fatalf("%v %+v", err, task)
	}
	if got := f.requests[len(f.requests)-1]; got != "DELETE /terminals/t3" {
		t.Fatalf("the shell was left running: %s", got)
	}
}

func TestWakeWithoutABrowserTreeHasNoTab(t *testing.T) {
	kit, task := newTestKit(t, &fakeNas{})
	if task.Tab != "" || task.Resource != "t3" {
		t.Fatalf("%+v", task)
	}
	if err := kit.Sleep(task); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptPostsToTheTasksShellAndNothingWithoutOne(t *testing.T) {
	f := &fakeNas{}
	kit, task := newTestKit(t, f)
	if err := kit.Interrupt(task); err != nil {
		t.Fatal(err)
	}
	if got := f.requests[len(f.requests)-1]; got != "POST /terminals/t3/interrupt" {
		t.Fatalf("request %q", got)
	}
	n := len(f.requests)
	task.Resource = ""
	if err := kit.Interrupt(task); err != nil || len(f.requests) != n {
		t.Fatalf("interrupt without a shell: %v, %d requests", err, len(f.requests)-n)
	}
}
