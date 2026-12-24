package helpers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTabKit is a browser of agent tabs whose pages are text.
type fakeTabKit struct {
	mu      sync.Mutex
	tabs    map[string]string
	next    int
	calls   []string
	driving map[string]*Driving
	used    []string
	hold    chan struct{}
	full    bool
	forgot  []string
}

func newFakeTabKit() *fakeTabKit {
	return &fakeTabKit{tabs: map[string]string{}, driving: map[string]*Driving{}}
}

func (k *fakeTabKit) Charter() string { return "charter" }
func (k *fakeTabKit) Tools() []ToolSpec {
	return []ToolSpec{{Name: "look", InputSchema: map[string]any{"type": "object"}}, {Name: "act", InputSchema: map[string]any{"type": "object"}}}
}
func (k *fakeTabKit) Open(context.Context, string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.full {
		return "", Error{409, "busy", "browser is full"}
	}
	k.next++
	id := fmt.Sprintf("t-%08d", k.next)
	k.tabs[id] = "agent-a"
	return id, nil
}
func (k *fakeTabKit) Tabs(agent string) []TabSummary {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []TabSummary
	for id, owner := range k.tabs {
		if owner == agent {
			out = append(out, TabSummary{Tab: id, Domain: "example.com", Title: "T", URL: "https://example.com/", LastUsedAt: time.Now().Add(-5 * time.Minute)})
		}
	}
	return out
}
func (k *fakeTabKit) Owns(agent, tab string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.tabs[tab] == agent
}
func (k *fakeTabKit) Alive(tab string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.tabs[tab]
	return ok
}
func (k *fakeTabKit) Use(tab string) { k.mu.Lock(); k.used = append(k.used, tab); k.mu.Unlock() }
func (k *fakeTabKit) Drive(tab string, d *Driving) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if d == nil {
		delete(k.driving, tab)
		return
	}
	k.driving[tab] = d
}
func (k *fakeTabKit) Page(_ context.Context, tab string) (string, error) {
	return "URL https://example.com/\nOUTLINE-OF-" + tab, nil
}
func (k *fakeTabKit) Call(_ context.Context, tab, runID, name string, input json.RawMessage) (string, *Image, error) {
	k.mu.Lock()
	k.calls = append(k.calls, name+string(input))
	hold := k.hold
	n := len(k.calls)
	k.mu.Unlock()
	if hold != nil {
		<-hold
	}
	return fmt.Sprintf("result %d of %s", n, name), nil, nil
}
func (k *fakeTabKit) Outline(tool string) bool  { return tool == "look" }
func (k *fakeTabKit) TakeHosts(string) []string { return []string{"example.com"} }
func (k *fakeTabKit) Forget(tab string)         { k.mu.Lock(); k.forgot = append(k.forgot, tab); k.mu.Unlock() }
func (k *fakeTabKit) closeTab(tab string)       { k.mu.Lock(); delete(k.tabs, tab); k.mu.Unlock() }
func (k *fakeTabKit) drivingOf(tab string) *Driving {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.driving[tab]
}

func newTabRunner(t *testing.T, kit *fakeTabKit, dwar *fakeDwar) (*Runner, chan Report) {
	t.Helper()
	reports := make(chan Report, 16)
	r, err := NewRunner(t.TempDir(), dwar.server(t).URL, testWorkspace(t), nil, kit, func(rep Report) { reports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	return r, reports
}

func finishWith(id, state, answer string, extra map[string]any) Block {
	in := map[string]any{"state": state, "answer": answer}
	for k, v := range extra {
		in[k] = v
	}
	return use(id, "finish", in)
}

func TestSteerWithoutATabOpensOneAndReturnsAtOnceThenReportsTheResult(t *testing.T) {
	kit := newFakeTabKit()
	dwar := &fakeDwar{script: [][]Block{{use("u1", "act", map[string]any{"actions": []any{}})}, {finishWith("f", "done", "done", nil)}}}
	r, reports := newTabRunner(t, kit, dwar)
	out, err := r.tabs.Steer(context.Background(), "agent-a", "log in", "")
	if err != nil || out.Tab != "t-00000001" || !strings.HasPrefix(out.Task, "task/browser/") {
		t.Fatalf("%+v %v", out, err)
	}
	if d := kit.drivingOf(out.Tab); d == nil || d.Task != out.Task || d.Instruction != "log in" {
		t.Fatalf("the tab shows the helper driving: %+v", d)
	}
	rep := waitReport(t, reports)
	if rep.State != "done" || rep.Text != "done" || rep.Tab != out.Tab || rep.Task != out.Task || rep.AgentID != "agent-a" || rep.Kind != "browser" {
		t.Fatalf("report %+v", rep)
	}
	if kit.drivingOf(out.Tab) != nil {
		t.Fatal("a finished run no longer drives the tab")
	}
	view, err := r.Get("browser", rep.ID)
	if err != nil || view.Status != StatusFinished || view.Tab != out.Tab {
		t.Fatalf("%+v %v", view, err)
	}
	if len(kit.used) != 2 {
		t.Fatalf("the steer's start and end are use of the tab: %v", kit.used)
	}
}

func TestSteeringALiveTabContinuesWithItsLastResultAndActionsButNotItsHistory(t *testing.T) {
	kit := newFakeTabKit()
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "act", map[string]any{"actions": "first"})},
		{finishWith("f1", "done", "first result", nil)},
		{finishWith("f2", "done", "second result", nil)},
	}}
	r, reports := newTabRunner(t, kit, dwar)
	first, err := r.tabs.Steer(context.Background(), "agent-a", "one", "")
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	if _, err := r.tabs.Steer(context.Background(), "agent-a", "two", first.Tab); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	dwar.mu.Lock()
	defer dwar.mu.Unlock()
	third := dwar.requests[2]
	if len(third.Messages) != 1 {
		t.Fatalf("a new run starts from the tab's memory, not the old messages: %d messages", len(third.Messages))
	}
	text := fmt.Sprint(third.Messages[0].Content)
	for _, want := range []string{"two", "first result", `act {"actions":"first"}`, "OUTLINE-OF-" + first.Tab} {
		if !strings.Contains(text, want) {
			t.Fatalf("the run's first message misses %q: %s", want, text)
		}
	}
}

func TestSteeringADeadTabIsAnOrdinaryErrorAndAnotherAgentsTabIsRefused(t *testing.T) {
	kit := newFakeTabKit()
	r, _ := newTabRunner(t, kit, &fakeDwar{})
	kit.tabs["t-x"] = "agent-b"
	_, err := r.tabs.Steer(context.Background(), "agent-a", "go", "t-missing")
	var e Error
	if !asError(err, &e) || e.Code != CodeTabGone || e.Status != 404 || !strings.Contains(e.Message, "without tab") {
		t.Fatalf("a dead tab: %v", err)
	}
	_, err = r.tabs.Steer(context.Background(), "agent-a", "go", "t-x")
	if !asError(err, &e) || e.Code != CodeNotYourTab || e.Status != 403 || !strings.Contains(e.Message, "without tab") {
		t.Fatalf("another agent's tab: %v", err)
	}
	kit.mu.Lock()
	defer kit.mu.Unlock()
	if slices.Contains(kit.forgot, "t-x") {
		t.Fatal("a refused steer leaves the other agent's tab and its helper alone")
	}
}

func asError(err error, e *Error) bool {
	got, ok := err.(Error)
	if ok {
		*e = got
	}
	return ok
}

func TestASteerToAWorkingTabIsRefusedAndAFullBrowserFailsTheNewTab(t *testing.T) {
	kit := newFakeTabKit()
	kit.hold = make(chan struct{})
	dwar := &fakeDwar{script: [][]Block{{use("u1", "act", map[string]any{})}, {finishWith("f", "done", "ok", nil)}}}
	r, reports := newTabRunner(t, kit, dwar)
	out, err := r.tabs.Steer(context.Background(), "agent-a", "go", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.tabs.Steer(context.Background(), "agent-a", "again", out.Tab); err == nil || err.(Error).Code != CodeTabWorking {
		t.Fatalf("%v", err)
	}
	tabs := r.tabs.Tabs("agent-a")
	if len(tabs) != 1 || !tabs[0].Working || tabs[0].MinutesSinceUse != 5 || tabs[0].Domain != "example.com" {
		t.Fatalf("%+v", tabs)
	}
	kit.full = true
	if _, err := r.tabs.Steer(context.Background(), "agent-a", "new", ""); err == nil || err.(Error).Message != "browser is full" {
		t.Fatalf("%v", err)
	}
	close(kit.hold)
	waitReport(t, reports)
}

func TestInterruptEndsTheRunAfterTheCurrentActionAndReportsInterrupted(t *testing.T) {
	kit := newFakeTabKit()
	kit.hold = make(chan struct{})
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "act", map[string]any{}), use("u2", "act", map[string]any{})},
		{finishWith("f", "done", "never reached", nil)},
	}}
	r, reports := newTabRunner(t, kit, dwar)
	out, err := r.tabs.Steer(context.Background(), "agent-a", "go", "")
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimPrefix(out.Task, "task/browser/")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		kit.mu.Lock()
		n := len(kit.calls)
		kit.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := r.tabs.Interrupt(id, ReasonInterrupted); err != nil {
		t.Fatal(err)
	}
	close(kit.hold)
	rep := waitReport(t, reports)
	if rep.State != StateInterrupted || rep.Text != "interrupted by Ankur" {
		t.Fatalf("%+v", rep)
	}
	kit.mu.Lock()
	calls := len(kit.calls)
	kit.mu.Unlock()
	if calls != 1 {
		t.Fatalf("the action under way completed and the next did not run: %d calls", calls)
	}
	if _, err := r.tabs.Interrupt(id, ReasonInterrupted); err == nil || err.(Error).Status != 409 {
		t.Fatalf("a finished run cannot be interrupted: %v", err)
	}
	if _, err := r.tabs.Interrupt("nope", ReasonInterrupted); err == nil || err.(Error).Status != 404 {
		t.Fatalf("%v", err)
	}
}

func TestTheStepCeilingEndsTheRunWithDidNotFinishAndTheLastState(t *testing.T) {
	kit := newFakeTabKit()
	var script [][]Block
	for i := 0; i < 5; i++ {
		script = append(script, []Block{use(fmt.Sprintf("u%d", i), "act", map[string]any{})})
	}
	dwar := &fakeDwar{script: script}
	r, reports := newTabRunner(t, kit, dwar)
	r.tabs.steps = 3
	if _, err := r.tabs.Steer(context.Background(), "agent-a", "go", ""); err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	if rep.State != StateDidNotFinish || !strings.HasPrefix(rep.Text, "did not finish: act: result 3 of act") {
		t.Fatalf("%+v", rep)
	}
}

func TestANeedsResultAndALongAnswerGoToTheDetailFile(t *testing.T) {
	kit := newFakeTabKit()
	long := strings.Repeat("row of the table. ", 100)
	dwar := &fakeDwar{script: [][]Block{{finishWith("f", "needs", "2FA code", nil)}, {finishWith("g", "done", long, nil)}}}
	r, reports := newTabRunner(t, kit, dwar)
	first, _ := r.tabs.Steer(context.Background(), "agent-a", "go", "")
	if rep := waitReport(t, reports); rep.State != StateNeeds || rep.Text != "2FA code" {
		t.Fatalf("%+v", rep)
	}
	if _, err := r.tabs.Steer(context.Background(), "agent-a", "list", first.Tab); err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	body, err := os.ReadFile(rep.Detail)
	if err != nil || strings.TrimSpace(string(body)) != strings.TrimSpace(long) || len([]rune(rep.Text)) > resultChars+60 || !strings.Contains(rep.Text, "detail file") {
		t.Fatalf("text %d chars, detail %q %v", len(rep.Text), rep.Detail, err)
	}
}

func TestOnlyTheNewestOutlineStaysWholeAndOldResultsAreClearedInAJump(t *testing.T) {
	kit := newFakeTabKit()
	var script [][]Block
	for i := 0; i < 30; i++ {
		name := "act"
		if i%10 == 0 {
			name = "look"
		}
		script = append(script, []Block{use(fmt.Sprintf("u%d", i), name, map[string]any{})})
	}
	script = append(script, []Block{finishWith("f", "done", "ok", nil)})
	dwar := &fakeDwar{script: script}
	r, reports := newTabRunner(t, kit, dwar)
	if _, err := r.tabs.Steer(context.Background(), "agent-a", "go", ""); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	dwar.mu.Lock()
	defer dwar.mu.Unlock()
	last := fmt.Sprint(dwar.requests[len(dwar.requests)-1].Messages)
	if n := strings.Count(last, "replaced by the newer one"); n < 2 {
		t.Fatalf("older outlines are replaced, not appended: %d", n)
	}
	if !strings.Contains(last, "[cleared] result 2 of act") || strings.Contains(last, "[cleared] result 29") {
		t.Fatal("old results are cleared in one jump and the newest stay whole")
	}
}

func TestAClosedTabFailsTheRunAndTheSweepForgetsDeadTabs(t *testing.T) {
	kit := newFakeTabKit()
	kit.hold = make(chan struct{})
	dwar := &fakeDwar{script: [][]Block{{use("u1", "act", map[string]any{})}, {use("u2", "act", map[string]any{})}}}
	r, reports := newTabRunner(t, kit, dwar)
	out, _ := r.tabs.Steer(context.Background(), "agent-a", "go", "")
	time.Sleep(50 * time.Millisecond)
	kit.closeTab(out.Tab)
	close(kit.hold)
	if rep := waitReport(t, reports); rep.State != "failed" || !strings.Contains(rep.Text, "tab was closed") {
		t.Fatalf("%+v", rep)
	}
	r.Sweep(time.Now())
	if len(r.tabs.views()) != 0 || len(kit.forgot) != 1 {
		t.Fatalf("the dead tab's session goes: %v %v", r.tabs.views(), kit.forgot)
	}
}

func TestStoredBrowserTasksAreDroppedAtStartAndTerminalTasksAreKept(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(dir+"/"+name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("browser-aaaa1111.json", `{"id":"aaaa1111","kind":"browser","history":[{"role":"user"},{"role":"assistant"}]}`)
	write("browser-bbbb2222.json", `{"id":"bbbb2222","kind":"browser","history":[]}`)
	term := &fakeKit{}
	write("terminal-cccc3333.json", fmt.Sprintf(`{"id":"cccc3333","kind":"terminal","status":"idle","last_activity":%q,"memo":{},"history":[],"result_sizes":{},"result_order":[],"cleared":{}}`, time.Now().UTC().Format(time.RFC3339)))
	r, err := NewRunner(dir, "http://unused", testWorkspace(t), []Kit{term}, nil, func(Report) {})
	if err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(dir)
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	if strings.Contains(strings.Join(names, " "), "browser-") || !strings.Contains(strings.Join(names, " "), "terminal-cccc3333.json") || len(r.List()) != 1 {
		t.Fatalf("files %v tasks %d", names, len(r.List()))
	}
}

func TestInterruptAgentEndsOnlyThatAgentsRunsAndWaitsForThem(t *testing.T) {
	kit := newFakeTabKit()
	kit.hold = make(chan struct{})
	dwar := &fakeDwar{script: [][]Block{{use("u1", "act", map[string]any{})}, {finishWith("f", "done", "x", nil)}}}
	r, reports := newTabRunner(t, kit, dwar)
	if _, err := r.tabs.Steer(context.Background(), "agent-a", "go", ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	go func() { time.Sleep(100 * time.Millisecond); close(kit.hold) }()
	r.InterruptAgent("agent-b")
	r.InterruptAgent("agent-a")
	rep := waitReport(t, reports)
	if rep.State != StateInterrupted || !strings.Contains(rep.Text, "retired") {
		t.Fatalf("%+v", rep)
	}
}

func TestARunLeftByARestartIsReportedDidNotFinishAndStaysListed(t *testing.T) {
	kit := newFakeTabKit()
	kit.hold = make(chan struct{})
	dwar := &fakeDwar{script: [][]Block{{use("u1", "act", map[string]any{})}}}
	dir := t.TempDir()
	firstReports := make(chan Report, 4)
	first, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), nil, kit, func(rep Report) { firstReports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	out, err := first.tabs.Steer(context.Background(), "agent-a", "submit the form", "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	reports := make(chan Report, 4)
	second, err := NewRunner(dir, "http://unused", testWorkspace(t), nil, newFakeTabKit(), func(rep Report) { reports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	if rep.State != StateDidNotFinish || rep.Task != out.Task || rep.AgentID != "agent-a" || rep.Tab != out.Tab || !strings.Contains(rep.Text, "Nas restarted") {
		t.Fatalf("%+v", rep)
	}
	if views := second.List(); len(views) != 1 || views[0].LastReport == nil || views[0].Status != StatusFinished {
		t.Fatalf("a Hath that connects late reads the report from the task list: %+v", views)
	}
	if left, _ := os.ReadDir(dir + "/runs"); len(left) != 0 {
		t.Fatal("the record is removed once reported")
	}
	close(kit.hold)
	waitReport(t, firstReports)
}

func TestAFinishedRunLeavesNoRecordAndNotReadLinesAreNeverCut(t *testing.T) {
	kit := newFakeTabKit()
	long := strings.Repeat("x", 590)
	dwar := &fakeDwar{script: [][]Block{{finishWith("f", "done", long, map[string]any{"not_read": []any{map[string]any{"source": "gradescope.com", "symptom": "login loop"}}})}}}
	dir := t.TempDir()
	reports := make(chan Report, 2)
	r, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), nil, kit, func(rep Report) { reports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.tabs.Steer(context.Background(), "agent-a", "go", ""); err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	if !strings.HasSuffix(rep.Text, "\nNot read: gradescope.com: login loop") {
		t.Fatalf("%q", rep.Text)
	}
	if left, _ := os.ReadDir(dir + "/runs"); len(left) != 0 {
		t.Fatal("a finished run leaves no record")
	}
}

func TestTheStartingOutlineIsReplacedByTheFirstLook(t *testing.T) {
	kit := newFakeTabKit()
	dwar := &fakeDwar{script: [][]Block{{use("u1", "look", map[string]any{})}, {finishWith("f", "done", "ok", nil)}}}
	r, reports := newTabRunner(t, kit, dwar)
	out, _ := r.tabs.Steer(context.Background(), "agent-a", "go", "")
	waitReport(t, reports)
	dwar.mu.Lock()
	defer dwar.mu.Unlock()
	last := fmt.Sprint(dwar.requests[len(dwar.requests)-1].Messages)
	if strings.Contains(last, "OUTLINE-OF-"+out.Tab) || !strings.Contains(last, "Page at the start; replaced") {
		t.Fatalf("the first outline stays next to the newer one: %s", last)
	}
}

func TestACorruptStoredBrowserTaskIsDroppedAndDoesNotStopTheStart(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/browser-zzzz9999.json", []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRunner(dir, "http://unused", testWorkspace(t), nil, nil, func(Report) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir + "/browser-zzzz9999.json"); !os.IsNotExist(err) {
		t.Fatal("the unreadable file is removed")
	}
}
