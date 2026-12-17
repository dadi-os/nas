package helpers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testWorkspace is a dadi home in a temp dir, written as the process user.
func testWorkspace(t *testing.T) Workspace {
	return Workspace{Home: t.TempDir(), AsDadi: func(fn func() error) error { return fn() }}
}

// fakeKit is a Kit that records wakes, sleeps and calls; Call signals started, then blocks on
// gate, when they are set.
type fakeKit struct {
	mu      sync.Mutex
	wakes   int
	sleeps  int
	halts   int
	calls   []string
	room    func() bool
	gate    chan struct{}
	started chan struct{}
	// wakeGate, when set, holds every Wake until it is closed.
	wakeGate chan struct{}
	// sleepGate, when set, holds every Sleep until it is closed; sleeping reports each Sleep that began.
	sleepGate chan struct{}
	sleeping  chan struct{}
}

func (k *fakeKit) sleepCount() int { k.mu.Lock(); defer k.mu.Unlock(); return k.sleeps }
func (k *fakeKit) wakeCount() int  { k.mu.Lock(); defer k.mu.Unlock(); return k.wakes }

func (k *fakeKit) Kind() string    { return "terminal" }
func (k *fakeKit) Charter() string { return "charter" }
func (k *fakeKit) Tools() []ToolSpec {
	return []ToolSpec{{Name: "run", InputSchema: map[string]any{"type": "object"}}}
}
func (k *fakeKit) IdleSleep() time.Duration { return time.Minute }
func (k *fakeKit) State(t *Task) string     { return "cwd /home" }
func (k *fakeKit) Wake(t *Task) error {
	if k.wakeGate != nil {
		<-k.wakeGate
	}
	k.mu.Lock()
	k.wakes++
	k.mu.Unlock()
	if t.Resource == "" {
		t.Resource = "t1"
	}
	return nil
}
func (k *fakeKit) Sleep(t *Task) error {
	if k.sleeping != nil {
		k.sleeping <- struct{}{}
	}
	if k.sleepGate != nil {
		<-k.sleepGate
	}
	k.mu.Lock()
	k.sleeps++
	k.mu.Unlock()
	return nil
}
func (k *fakeKit) Halt(t *Task) error { k.mu.Lock(); k.halts++; k.mu.Unlock(); return nil }
func (k *fakeKit) Room() (bool, error) {
	if k.room == nil {
		return true, nil
	}
	return k.room(), nil
}
func (k *fakeKit) Call(t *Task, name string, input json.RawMessage) (string, error) {
	if k.started != nil {
		k.started <- struct{}{}
	}
	if k.gate != nil {
		<-k.gate
	}
	k.mu.Lock()
	k.calls = append(k.calls, name+" "+string(input))
	k.mu.Unlock()
	return "ok " + string(input), nil
}

// fakeDwar answers each /chat/complete call with the next scripted content and records the
// requests; it waits on hold, when set, before answering.
type fakeDwar struct {
	mu       sync.Mutex
	script   [][]Block
	requests []chatRequest
	callers  []string
	hold     chan struct{}
	usage    Usage
}

func (d *fakeDwar) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		d.mu.Lock()
		d.requests = append(d.requests, req)
		d.callers = append(d.callers, r.Header.Get("X-Dadi-Caller"))
		if d.hold != nil {
			d.mu.Unlock()
			<-d.hold
			d.mu.Lock()
		}
		if len(d.script) == 0 {
			d.mu.Unlock()
			http.Error(w, `{"error":{"type":"test","message":"script exhausted"}}`, http.StatusInternalServerError)
			return
		}
		next := d.script[0]
		d.script = d.script[1:]
		d.mu.Unlock()
		_ = json.NewEncoder(w).Encode(chatResponse{Content: next, StopReason: "tool_use", Usage: d.usage})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func use(id, name string, input map[string]any) Block {
	return Block{"type": "tool_use", "id": id, "name": name, "input": input}
}

// newTestRunner returns a runner over a temp dir with kit and dwar, and a channel of its reports.
func newTestRunner(t *testing.T, kit Kit, dwar *fakeDwar) (*Runner, chan Report, string) {
	t.Helper()
	dir := t.TempDir()
	reports := make(chan Report, 16)
	r, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), []Kit{kit}, func(rep Report) { reports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	return r, reports, dir
}

func waitReport(t *testing.T, reports chan Report) Report {
	t.Helper()
	select {
	case rep := <-reports:
		return rep
	case <-time.After(5 * time.Second):
		t.Fatal("no report")
		return Report{}
	}
}

func TestPurposeKeepsTheFullFirstSteerAndViewsClipIt(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "ok"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	steer := strings.Repeat("sign in at example.com and ", 20) + "then read the statement from chase.com"
	view, err := r.Start("terminal", "agent-a", "  "+steer+"  ", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	if !strings.HasSuffix(view.Purpose, "…") || len([]rune(view.Purpose)) != purposeChars+1 {
		t.Fatalf("view purpose not clipped: %q", view.Purpose)
	}
	r.mu.Lock()
	full := r.tasks["terminal/"+view.ID].Purpose
	r.mu.Unlock()
	if full != steer {
		t.Fatalf("task purpose %q, want the whole first steer", full)
	}
	for _, v := range r.List() {
		if v.ID == view.ID && len([]rune(v.Purpose)) != purposeChars+1 {
			t.Fatalf("listed purpose not clipped: %q", v.Purpose)
		}
	}
}

func TestHelperRunsToolsThenFinishes(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "run", map[string]any{"command": "ls"})},
		{use("u2", "finish", map[string]any{"answer": "listed", "files": []any{"/home/a.txt"}})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "list the home", Where{})
	if err != nil {
		t.Fatal(err)
	}
	if view.Task != "task/terminal/"+view.ID || view.Owner != "agent-a" || view.Purpose != "list the home" {
		t.Fatalf("view %+v", view)
	}
	rep := waitReport(t, reports)
	if rep.State != "done" || rep.Text != "listed" || rep.AgentID != "agent-a" || len(rep.Files) != 1 || rep.Files[0] != "/home/a.txt" {
		t.Fatalf("report %+v", rep)
	}
	if len(kit.calls) != 1 || !strings.HasPrefix(kit.calls[0], "run ") {
		t.Fatalf("calls %v", kit.calls)
	}
	got, err := r.Get("terminal", view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusIdle || got.LastReport == nil || got.LastReport.Seq != rep.Seq {
		t.Fatalf("after finish %+v", got)
	}
	first := dwar.requests[0]
	if first.System != "charter" || len(first.Tools) != 3 || !strings.Contains(fmt.Sprint(first.Messages[0].Content), "[Steer from agent-a]") {
		t.Fatalf("first request %+v", first)
	}
	if dwar.callers[0] != "nas/helper/terminal/agent-a" {
		t.Fatalf("caller %s", dwar.callers[0])
	}
}

func TestHelperAskThenAnswerContinuesTheSameHistory(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "ask", map[string]any{"question": "need the 6-digit code"})},
		{use("u2", "finish", map[string]any{"answer": "signed in"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "sign in", Where{})
	if err != nil {
		t.Fatal(err)
	}
	asked := waitReport(t, reports)
	if asked.State != "needs_input" || asked.Text != "need the 6-digit code" {
		t.Fatalf("ask report %+v", asked)
	}
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusAsking {
		t.Fatalf("status %s", got.Status)
	}
	if _, err := r.Steer("terminal", view.ID, "agent-b", "865353"); err != nil {
		t.Fatal(err)
	}
	done := waitReport(t, reports)
	if done.State != "done" || done.AgentID != "agent-b" {
		t.Fatalf("done report %+v", done)
	}
	second := dwar.requests[1]
	if len(second.Messages) != 3 || !strings.Contains(fmt.Sprint(second.Messages[2].Content), "865353") {
		t.Fatalf("answer did not join the same history: %+v", second.Messages)
	}
	if kit.wakes != 1 {
		t.Fatalf("woke %d times, want 1", kit.wakes)
	}
}

func TestSteerWhileWorkingJoinsBeforeTheNextStep(t *testing.T) {
	kit := &fakeKit{gate: make(chan struct{})}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "run", map[string]any{"command": "make"})},
		{use("u2", "finish", map[string]any{"answer": "built with the flag"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "build it", Where{})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		dwar.mu.Lock()
		n := len(dwar.requests)
		dwar.mu.Unlock()
		if n == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := r.Steer("terminal", view.ID, "agent-a", "use the release flag"); err != nil {
		t.Fatal(err)
	}
	close(kit.gate)
	waitReport(t, reports)
	second := dwar.requests[1].Messages
	last := fmt.Sprint(second[len(second)-1].Content)
	if !strings.Contains(last, "tool_result") || !strings.Contains(last, "use the release flag") {
		t.Fatalf("steer not folded in after the tool result: %s", last)
	}
}

func TestIdleTasksSleepWakeOnSteerAndAreForgotten(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "finish", map[string]any{"answer": "first"})},
		{use("u2", "finish", map[string]any{"answer": "second"})},
	}}
	r, reports, dir := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "first job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	r.Sweep(time.Now().Add(30 * time.Second))
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusIdle {
		t.Fatalf("slept before its idle limit: %s", got.Status)
	}
	r.Sweep(time.Now().Add(2 * time.Minute))
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusAsleep || kit.sleeps != 1 {
		t.Fatalf("after idle limit: %s, sleeps %d", got.Status, kit.sleeps)
	}
	if _, err := r.Steer("terminal", view.ID, "agent-a", "second job"); err != nil {
		t.Fatal(err)
	}
	if rep := waitReport(t, reports); rep.Text != "second" {
		t.Fatalf("report %+v", rep)
	}
	if kit.wakes != 2 || len(dwar.requests[1].Messages) != 3 {
		t.Fatalf("wakes %d, history %d turns", kit.wakes, len(dwar.requests[1].Messages))
	}
	r.Sweep(time.Now().Add(forgetAfter + time.Hour))
	if _, err := r.Get("terminal", view.ID); err == nil {
		t.Fatal("task not forgotten after 24 idle hours")
	}
	if _, err := os.Stat(filepath.Join(dir, "terminal-"+view.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("forgotten task's file: %v", err)
	}
	if _, err := r.Steer("terminal", view.ID, "agent-a", "again"); err == nil {
		t.Fatal("steered a forgotten task")
	}
}

func TestWakeSleepsTheLongestIdleWhenMemoryIsShort(t *testing.T) {
	awake := 0
	kit := &fakeKit{}
	kit.room = func() bool { return awake < 1 }
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "finish", map[string]any{"answer": "one"})},
		{use("u2", "finish", map[string]any{"answer": "two"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	first, err := r.Start("terminal", "agent-a", "one", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	awake = 1
	kit.room = func() bool { return kit.sleeps >= 1 }
	if _, err := r.Start("terminal", "agent-b", "two", Where{}); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	if got, _ := r.Get("terminal", first.ID); got.Status != StatusAsleep {
		t.Fatalf("longest-idle task not put to sleep: %s", got.Status)
	}
}

func TestTasksReloadAsleepAfterRestart(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, dir := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	reloaded, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), []Kit{kit}, func(Report) {})
	if err != nil {
		t.Fatal(err)
	}
	got, err := reloaded.Get("terminal", view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusAsleep || got.Owner != "agent-a" || got.LastReport == nil {
		t.Fatalf("reloaded %+v", got)
	}
}

func TestOldResultsAreClearedPastTheBudget(t *testing.T) {
	task := &Task{ResultSizes: map[string]int{}, Cleared: map[string]bool{}}
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("u%d", i)
		task.ResultOrder = append(task.ResultOrder, id)
		task.ResultSizes[id] = 40_000
		task.History = append(task.History, Message{Role: "user", Content: []Block{{"type": "tool_result", "tool_use_id": id, "content": strings.Repeat("x", 40_000), "is_error": false}}})
	}
	r := &Runner{}
	msgs := r.messages(task, 0)
	cleared := 0
	for _, m := range msgs {
		if text, _ := m.Content[0]["content"].(string); strings.HasPrefix(text, "[cleared]") {
			cleared++
		}
	}
	if cleared != 3 || !task.Cleared["u0"] || task.Cleared["u3"] {
		t.Fatalf("cleared %d, map %v", cleared, task.Cleared)
	}
	if text, _ := task.History[0].Content[0]["content"].(string); strings.HasPrefix(text, "[cleared]") {
		t.Fatal("clearing rewrote the stored history")
	}
}

// TestHistoryIsAppendOnlyUnderTheBudget sends every page outline whole and keeps the earlier
// messages byte-identical as new ones arrive, so the model's cached prefix holds.
func TestHistoryIsAppendOnlyUnderTheBudget(t *testing.T) {
	task := &Task{ResultSizes: map[string]int{}, Cleared: map[string]bool{}}
	r := &Runner{}
	var previous string
	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("u%d", i)
		task.ResultOrder = append(task.ResultOrder, id)
		task.ResultSizes[id] = 100
		task.History = append(task.History,
			Message{Role: "assistant", Content: []Block{use(id, "look", map[string]any{})}},
			Message{Role: "user", Content: []Block{{"type": "tool_result", "tool_use_id": id, "content": fmt.Sprintf("url: https://x.example/%d\nbody %d", i, i), "is_error": false}}})
		got := fmt.Sprint(r.messages(task, 0))
		if !strings.HasPrefix(got[:len(got)-1], previous[:max(len(previous)-1, 0)]) {
			t.Fatalf("turn %d rewrote earlier history: %s", i, got)
		}
		if strings.Contains(got, "[outline cleared]") || strings.Contains(got, "[cleared]") {
			t.Fatalf("turn %d cleared a result under the budget: %s", i, got)
		}
		previous = got
	}
	if !strings.Contains(previous, "body 1") {
		t.Fatal("the oldest outline was cut")
	}
}

// waitRequests waits until dwar has received n requests.
func waitRequests(t *testing.T, dwar *fakeDwar, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		dwar.mu.Lock()
		got := len(dwar.requests)
		dwar.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("dwar got %d requests, want %d", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitStatus waits until task kind/id has status want.
func waitStatus(t *testing.T, r *Runner, kind, id string, want Status) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := r.Get(kind, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status %s, want %s", got.Status, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDrivePausesAtTheBoundaryAndHandBackResumesWithTheNote(t *testing.T) {
	kit := &fakeKit{gate: make(chan struct{}), started: make(chan struct{}, 4)}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "run", map[string]any{"command": "login"})},
		{use("u2", "finish", map[string]any{"answer": "carried on"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "sign in", Where{})
	if err != nil {
		t.Fatal(err)
	}
	<-kit.started
	if !r.Drive("terminal", "t1") {
		t.Fatal("first input did not pause a working helper")
	}
	if r.Drive("terminal", "t1") {
		t.Fatal("a second input changed the task again")
	}
	close(kit.gate)
	time.Sleep(100 * time.Millisecond)
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusPaused {
		t.Fatalf("status %s, want paused", got.Status)
	}
	if len(dwar.requests) != 1 {
		t.Fatalf("a model turn started after the pause: %d requests", len(dwar.requests))
	}
	if len(kit.calls) != 1 {
		t.Fatalf("the in-flight call did not finish: %v", kit.calls)
	}
	if _, err := r.Resume("terminal", view.ID, "I signed in by hand"); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	last := dwar.requests[1].Messages[len(dwar.requests[1].Messages)-1]
	text := fmt.Sprint(last.Content)
	for _, want := range []string{"tool_result", "[Hand back from Ankur]", "I signed in by hand", "cwd /home", "summary of what Ankur did", "Look at the terminal again"} {
		if !strings.Contains(text, want) {
			t.Fatalf("resume turn lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "not replayed") {
		t.Fatalf("a summary was given, yet the turn says nothing is known: %s", text)
	}
}

func TestPauseDropsAModelAnswerThatArrivesAfterIt(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{hold: make(chan struct{}), script: [][]Block{
		{use("u1", "finish", map[string]any{"answer": "too early"})},
		{use("u2", "finish", map[string]any{"answer": "after the hand back"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitRequests(t, dwar, 1)
	if _, err := r.Pause("terminal", view.ID); err != nil {
		t.Fatal(err)
	}
	dwar.hold <- struct{}{}
	select {
	case rep := <-reports:
		t.Fatalf("a paused helper reported %+v", rep)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := r.Resume("terminal", view.ID, ""); err != nil {
		t.Fatal(err)
	}
	go func() { dwar.hold <- struct{}{} }()
	if rep := waitReport(t, reports); rep.Text != "after the hand back" {
		t.Fatalf("report %+v", rep)
	}
	plain := fmt.Sprint(dwar.requests[1].Messages)
	if !strings.Contains(plain, "[Resumed after Ankur drove]") || !strings.Contains(plain, "not replayed to you") {
		t.Fatalf("no plain resume turn: %v", dwar.requests[1].Messages)
	}
}

func TestPauseAnswersTheCallsAfterTheRunningOneAsNotRun(t *testing.T) {
	kit := &fakeKit{gate: make(chan struct{}), started: make(chan struct{}, 4)}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "run", map[string]any{"command": "one"}), use("u2", "run", map[string]any{"command": "two"})},
		{use("u3", "finish", map[string]any{"answer": "ok"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	<-kit.started
	r.Drive("terminal", "t1")
	close(kit.gate)
	waitStatus(t, r, "terminal", view.ID, StatusPaused)
	if _, err := r.Resume("terminal", view.ID, ""); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	if len(kit.calls) != 1 {
		t.Fatalf("the second call ran after the pause: %v", kit.calls)
	}
	resumed := fmt.Sprint(dwar.requests[1].Messages)
	if strings.Count(resumed, "[not run]") != 1 || !strings.Contains(resumed, "u2") {
		t.Fatalf("second call not answered as not run: %s", resumed)
	}
}

func TestSteerWhilePausedIsHeldUntilResume(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{hold: make(chan struct{}), script: [][]Block{
		{use("u1", "finish", map[string]any{"answer": "ignored"})},
		{use("u2", "finish", map[string]any{"answer": "used the held steer"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitRequests(t, dwar, 1)
	if _, err := r.Pause("terminal", view.ID); err != nil {
		t.Fatal(err)
	}
	held, err := r.Steer("terminal", view.ID, "agent-b", "also check the footer")
	if err != nil {
		t.Fatal(err)
	}
	if held.Status != StatusPaused {
		t.Fatalf("steer changed a paused task to %s", held.Status)
	}
	dwar.hold <- struct{}{}
	time.Sleep(100 * time.Millisecond)
	if len(dwar.requests) != 1 {
		t.Fatalf("a held steer started a model turn: %d requests", len(dwar.requests))
	}
	if _, err := r.Resume("terminal", view.ID, ""); err != nil {
		t.Fatal(err)
	}
	go func() { dwar.hold <- struct{}{} }()
	rep := waitReport(t, reports)
	if rep.AgentID != "agent-b" || !strings.Contains(fmt.Sprint(dwar.requests[1].Messages), "also check the footer") {
		t.Fatalf("held steer not delivered: report %+v", rep)
	}
}

func TestStopSleepsAPausedTaskAndTellsItsAgent(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{hold: make(chan struct{}), script: [][]Block{{use("u1", "finish", map[string]any{"answer": "x"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitRequests(t, dwar, 1)
	if _, err := r.Pause("terminal", view.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Steer("terminal", view.ID, "agent-a", "hurry"); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		dwar.hold <- struct{}{}
	}()
	stopped, err := r.Stop("terminal", view.ID)
	if err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	if stopped.Status != StatusAsleep || kit.sleeps != 1 {
		t.Fatalf("status %s, sleeps %d", stopped.Status, kit.sleeps)
	}
	if rep.State != "stopped" || rep.AgentID != "agent-a" || !strings.Contains(rep.Text, "1 steer(s)") {
		t.Fatalf("report %+v", rep)
	}
	if len(dwar.requests) != 1 {
		t.Fatalf("the stopped loop went on: %d requests", len(dwar.requests))
	}
}

func TestPauseResumeAndStopRefuseTheWrongStatus(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	for name, call := range map[string]func() error{
		"resume": func() error { _, err := r.Resume("terminal", view.ID, ""); return err },
		"stop":   func() error { _, err := r.Stop("terminal", view.ID); return err },
	} {
		var e Error
		if err := call(); !errors.As(err, &e) || e.Status != http.StatusConflict || e.Code != "conflict" {
			t.Errorf("%s on an idle task: %v", name, err)
		}
	}
	r.Sweep(time.Now().Add(2 * time.Minute))
	waitStatus(t, r, "terminal", view.ID, StatusAsleep)
	for name, call := range map[string]func() error{
		"pause":  func() error { _, err := r.Pause("terminal", view.ID); return err },
		"resume": func() error { _, err := r.Resume("terminal", view.ID, ""); return err },
		"stop":   func() error { _, err := r.Stop("terminal", view.ID); return err },
	} {
		var e Error
		if err := call(); !errors.As(err, &e) || e.Status != http.StatusConflict || e.Code != "conflict" {
			t.Errorf("%s on an asleep task: %v", name, err)
		}
	}
	if _, err := r.Pause("terminal", "nope"); err == nil {
		t.Error("paused a task that does not exist")
	}
}

func TestDriveIgnoresResourcesNoAwakeTaskHolds(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	if r.Drive("terminal", "other") || r.Drive("browser", "t1") {
		t.Fatal("input for a resource no task holds changed a task")
	}
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusIdle {
		t.Fatalf("status %s", got.Status)
	}
}

func TestDriveTakesAnIdleTaskAndHoldsSteersUntilHandBack(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "finish", map[string]any{"answer": "first"})},
		{use("u2", "finish", map[string]any{"answer": "after the hand back"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	if !r.Drive("terminal", "t1") {
		t.Fatal("input did not take an idle task")
	}
	if r.Drive("terminal", "t1") {
		t.Fatal("a second input changed the task again")
	}
	held, err := r.Steer("terminal", view.ID, "agent-b", "check the footer")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if held.Status != StatusPaused || len(dwar.requests) != 1 {
		t.Fatalf("steer started work on a task Ankur holds: %s, %d requests", held.Status, len(dwar.requests))
	}
	if _, err := r.Resume("terminal", view.ID, "I fixed the header"); err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	if rep.AgentID != "agent-b" || rep.Text != "after the hand back" {
		t.Fatalf("report %+v", rep)
	}
	turn := fmt.Sprint(dwar.requests[1].Messages[len(dwar.requests[1].Messages)-1].Content)
	for _, want := range []string{"[Hand back from Ankur]", "I fixed the header", "[Steer from agent-b]", "check the footer", "cwd /home"} {
		if !strings.Contains(turn, want) {
			t.Fatalf("hand back turn lacks %q: %s", want, turn)
		}
	}
}

func TestHandBackOfAnIdleOrAskingTaskWithNoSteerKeepsItsStatusAndNote(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "ask", map[string]any{"question": "which account?"})},
		{use("u2", "finish", map[string]any{"answer": "used the note"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusAsking)
	if !r.Drive("terminal", "t1") {
		t.Fatal("input did not take an asking task")
	}
	back, err := r.Resume("terminal", view.ID, "the account is the work one")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if back.Status != StatusAsking || len(dwar.requests) != 1 {
		t.Fatalf("hand back with no steer: %s, %d requests", back.Status, len(dwar.requests))
	}
	if _, err := r.Steer("terminal", view.ID, "agent-a", "go on"); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	turn := fmt.Sprint(dwar.requests[1].Messages[len(dwar.requests[1].Messages)-1].Content)
	for _, want := range []string{"the account is the work one", "go on"} {
		if !strings.Contains(turn, want) {
			t.Fatalf("next turn lacks %q: %s", want, turn)
		}
	}
}

func TestPauseTakesAnIdleTask(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	paused, err := r.Pause("terminal", view.ID)
	if err != nil || paused.Status != StatusPaused {
		t.Fatalf("pause of an idle task: %+v, %v", paused, err)
	}
	back, err := r.Resume("terminal", view.ID, "")
	if err != nil || back.Status != StatusIdle {
		t.Fatalf("resume of a paused idle task: %+v, %v", back, err)
	}
}

func TestStopOfAnIdleTaskSleepsItAndReportsOnlyDroppedSteers(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "finish", map[string]any{"answer": "first"})},
		{use("u2", "finish", map[string]any{"answer": "second"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	r.Drive("terminal", "t1")
	stopped, err := r.Stop("terminal", view.ID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case rep := <-reports:
		t.Fatalf("stopping a task that had already reported sent %+v", rep)
	case <-time.After(100 * time.Millisecond):
	}
	if stopped.Status != StatusAsleep || kit.sleeps != 1 {
		t.Fatalf("status %s, sleeps %d", stopped.Status, kit.sleeps)
	}
	if _, err := r.Steer("terminal", view.ID, "agent-a", "again"); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	r.Drive("terminal", "t1")
	if _, err := r.Steer("terminal", view.ID, "agent-b", "while he drove"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Stop("terminal", view.ID); err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	if rep.State != "stopped" || rep.AgentID != "agent-b" || !strings.Contains(rep.Text, "1 steer(s)") {
		t.Fatalf("report %+v", rep)
	}
}

func TestPausedIdleTaskStaysPausedAndSaysNothing(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	r.Drive("terminal", "t1")
	r.Sweep(time.Now().Add(pauseNoticeAfter + time.Minute))
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusPaused || len(dwar.requests) != 1 {
		t.Fatalf("takeover of an idle task: %s, %d requests", got.Status, len(dwar.requests))
	}
	select {
	case rep := <-reports:
		t.Fatalf("an idle task's agent was told: %+v", rep)
	default:
	}
}

func TestPausedWorkingTaskTellsItsAgentOnceAndNothingResumesIt(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{hold: make(chan struct{}), script: [][]Block{
		{use("u0", "finish", map[string]any{"answer": "dropped: it arrived after the pause"})},
		{use("u1", "finish", map[string]any{"answer": "after the hand back"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitRequests(t, dwar, 1)
	if _, err := r.Pause("terminal", view.ID); err != nil {
		t.Fatal(err)
	}
	dwar.hold <- struct{}{}
	r.Sweep(time.Now().Add(pauseNoticeAfter - time.Minute))
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusPaused || kit.sleeps != 0 {
		t.Fatalf("paused task after %s of quiet: %s, sleeps %d", pauseNoticeAfter-time.Minute, got.Status, kit.sleeps)
	}
	r.Sweep(time.Now().Add(pauseNoticeAfter + time.Minute))
	rep := waitReport(t, reports)
	if rep.State != "needs_input" || rep.AgentID != "agent-a" || !strings.Contains(rep.Text, "paused") {
		t.Fatalf("notice %+v", rep)
	}
	for deadline := time.Now().Add(2 * time.Second); kit.sleepCount() == 0 && time.Now().Before(deadline); {
		r.Sweep(time.Now().Add(2 * pauseNoticeAfter))
		time.Sleep(10 * time.Millisecond)
	}
	r.Sweep(time.Now().Add(3 * pauseNoticeAfter))
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusPaused || len(dwar.requests) != 1 || kit.sleepCount() != 1 {
		t.Fatalf("after the notice: %s, %d requests, %d sleeps (the resource sleeps once, the task stays paused)", got.Status, len(dwar.requests), kit.sleepCount())
	}
	select {
	case again := <-reports:
		t.Fatalf("a second notice: %+v", again)
	default:
	}
	if _, err := r.Resume("terminal", view.ID, ""); err != nil {
		t.Fatal(err)
	}
	go func() { dwar.hold <- struct{}{} }()
	if rep := waitReport(t, reports); rep.Text != "after the hand back" {
		t.Fatalf("report %+v", rep)
	}
	if kit.wakeCount() != 2 {
		t.Fatalf("the hand back did not wake the slept resource: %d wakes", kit.wakeCount())
	}
}

func TestPausedIdleTaskSleepsItsResourceAndAsleepWhenHandedBack(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	r.Drive("terminal", "t1")
	r.Sweep(time.Now().Add(pauseNoticeAfter + time.Minute))
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusPaused || kit.sleepCount() != 1 {
		t.Fatalf("abandoned takeover: %s, %d sleeps", got.Status, kit.sleepCount())
	}
	if got, err := r.Resume("terminal", view.ID, ""); err != nil || got.Status != StatusAsleep {
		t.Fatalf("hand back of a slept idle task: %+v, %v", got, err)
	}
	if kit.wakeCount() != 1 {
		t.Fatalf("a hand back with nothing to do woke the resource: %d wakes", kit.wakeCount())
	}
}

func TestTextOnlyTurnsAreNudgedNeverFailed(t *testing.T) {
	kit := &fakeKit{}
	text := []Block{{"type": "text", "text": "thinking aloud"}}
	dwar := &fakeDwar{script: [][]Block{text, text, text, text, text, {use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	if _, err := r.Start("terminal", "agent-a", "job", Where{}); err != nil {
		t.Fatal(err)
	}
	if rep := waitReport(t, reports); rep.State != "done" {
		t.Fatalf("report %+v", rep)
	}
}

func TestPausedTaskReloadsAsleepAfterRestart(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{hold: make(chan struct{}), script: [][]Block{{use("u1", "finish", map[string]any{"answer": "x"})}}}
	r, _, dir := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitRequests(t, dwar, 1)
	if _, err := r.Pause("terminal", view.ID); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), []Kit{kit}, func(Report) {})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reloaded.Get("terminal", view.ID); err != nil || got.Status != StatusAsleep {
		t.Fatalf("reloaded %+v, %v", got, err)
	}
	dwar.hold <- struct{}{}
}

func TestHaltEndsAWorkingTaskAndALaterSteerRevivesItWithItsHistory(t *testing.T) {
	kit := &fakeKit{gate: make(chan struct{}), started: make(chan struct{}, 4)}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "run", map[string]any{"command": "one"})},
		{use("u2", "finish", map[string]any{"answer": "back at it"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	<-kit.started
	if _, err := r.Steer("terminal", view.ID, "agent-b", "while it works"); err != nil {
		t.Fatal(err)
	}
	halted, err := r.Halt("terminal", view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if halted.Status != StatusStopped || kit.halts != 1 || halted.Resource != "" {
		t.Fatalf("status %s, halts %d, resource %q", halted.Status, kit.halts, halted.Resource)
	}
	rep := waitReport(t, reports)
	if rep.State != "stopped" || !strings.Contains(rep.Text, "1 steer(s)") || !strings.Contains(rep.Text, "cwd /home") {
		t.Fatalf("report %+v", rep)
	}
	close(kit.gate)
	time.Sleep(200 * time.Millisecond)
	if got, _ := r.Get("terminal", view.ID); got.Status != StatusStopped {
		t.Fatalf("the loop revived a stopped task: %s", got.Status)
	}
	if len(dwar.requests) != 1 {
		t.Fatalf("the stopped loop took another step: %d requests", len(dwar.requests))
	}
	if _, err = r.Steer("terminal", view.ID, "agent-a", "are you there"); err != nil {
		t.Fatalf("steer of a stopped task: %v", err)
	}
	if rep := waitReport(t, reports); rep.State != "done" || rep.Text != "back at it" {
		t.Fatalf("revived report %+v", rep)
	}
	if kit.wakes != 2 {
		t.Fatalf("a steer did not wake a stopped task: %d wakes", kit.wakes)
	}
	revived := fmt.Sprint(dwar.requests[1].Messages)
	if !strings.Contains(revived, "[Steer from agent-a]\njob") || !strings.Contains(revived, "are you there") {
		t.Fatalf("the revived task lost its earlier transcript: %s", revived)
	}
	got, err := r.Get("terminal", view.ID)
	if err != nil || got.Status != StatusIdle {
		t.Fatalf("revived task %+v %v", got, err)
	}
}

func TestHaltOfAnIdleOrStoppedTaskIsQuietAndRepeatable(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "x"})}}}
	r, reports, dir := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	for i := 0; i < 2; i++ {
		halted, err := r.Halt("terminal", view.ID)
		if err != nil || halted.Status != StatusStopped {
			t.Fatalf("halt %d: %+v %v", i, halted, err)
		}
	}
	select {
	case rep := <-reports:
		t.Fatalf("an idle task's halt reported %+v", rep)
	default:
	}
	if kit.halts != 1 {
		t.Fatalf("halts %d: the repeat killed a resource the task no longer holds", kit.halts)
	}
	reloaded, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), []Kit{kit}, func(Report) {})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reloaded.Get("terminal", view.ID); err != nil || got.Status != StatusStopped {
		t.Fatalf("stopped task after restart: %+v %v", got, err)
	}
}

func TestSteerRouteRevivesAHaltedTask(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "x"})}, {use("u2", "finish", map[string]any{"answer": "y"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	mux := http.NewServeMux()
	r.Register(mux, func(w http.ResponseWriter, _ *http.Request, status int, code, msg string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"type": code, "message": msg}})
	}, func(w http.ResponseWriter, status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	})
	post := func(path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return rec
	}
	if rec := post("/tasks/terminal/"+view.ID+"/halt", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"stopped"`) {
		t.Fatalf("halt %d %s", rec.Code, rec.Body)
	}
	rec := post("/tasks/terminal/"+view.ID+"/steer", `{"agent_id":"agent-a","message":"hi"}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "task_stopped") {
		t.Fatalf("steer %d %s", rec.Code, rec.Body)
	}
	if rep := waitReport(t, reports); rep.Text != "y" {
		t.Fatalf("revived report %+v", rep)
	}
	if rec := post("/tasks/terminal/nope/halt", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("halt of an unknown task %d", rec.Code)
	}
}

type frontKit struct{ fakeKit }

func (k *frontKit) FrontURL(t *Task) string { return "https://front.example" }

func TestViewCarriesTheFrontPageOfAKitThatHasOne(t *testing.T) {
	kit := &frontKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "ok"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	got, err := r.Get("terminal", view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ActiveURL != "https://front.example" {
		t.Fatalf("ActiveURL %q", got.ActiveURL)
	}
}

// TestEarlierSteersReachTheModelAsTheirReports keeps the newest steer whole and reduces each
// finished one before it to its steer and its report.
func TestEarlierSteersReachTheModelAsTheirReports(t *testing.T) {
	steer := func(n string, withResult bool) Message {
		content := []Block{}
		if withResult {
			content = append(content, Block{"type": "tool_result", "tool_use_id": "fin" + n, "content": "delivered"})
		}
		return Message{Role: "user", Content: append(content, Block{"type": "text", "text": "[Steer from a]\nsteer " + n})}
	}
	turn := func(id, name string, in map[string]any) []Message {
		return []Message{
			{Role: "assistant", Content: []Block{use(id, name, in)}},
			{Role: "user", Content: []Block{{"type": "tool_result", "tool_use_id": id, "content": "page " + id}}},
		}
	}
	h := []Message{steer("1", false)}
	h = append(h, turn("u1", "look", nil)...)
	h = append(h, Message{Role: "assistant", Content: []Block{use("fin1", "finish", map[string]any{"answer": "report one"})}})
	h = append(h, steer("2", true))
	h = append(h, turn("u2", "look", nil)...)
	got := compactSteers(h)
	text := fmt.Sprint(got)
	if strings.Contains(text, "page u1") || !strings.Contains(text, "report one") || !strings.Contains(text, "page u2") {
		t.Fatalf("history %v", got)
	}
	if len(got) != 5 || got[0].Role != "user" || got[1].Role != "assistant" || got[2].Role != "user" {
		t.Fatalf("shape %v", got)
	}
	for _, b := range got[2].Content {
		if b["type"] == "tool_result" {
			t.Fatal("the new steer still answers a call that was compacted away")
		}
	}
	if single := compactSteers(h[:3]); len(single) != 3 {
		t.Fatal("a single steer was changed")
	}
	marked := 0
	for i, m := range got {
		if m.CacheBreakpoint {
			marked++
			if i != 1 || !strings.Contains(fmt.Sprint(m.Content), "[Your report] report one") {
				t.Fatalf("breakpoint on message %d: %v", i, m)
			}
		}
	}
	if marked != 1 {
		t.Fatalf("%d messages carry the cache breakpoint", marked)
	}
}

// TestLongFinishIsDeliveredWithItsDetailAsAFile finishes with a 5,000-character answer and a
// detail: nothing is refused, the report carries the answer inline and the path of the file
// holding the detail.
func TestLongFinishIsDeliveredWithItsDetailAsAFile(t *testing.T) {
	long := strings.Repeat("x", 5_000)
	dwar := &fakeDwar{script: [][]Block{{use("f", "finish", map[string]any{"answer": long, "detail": "page text\nsecond line"})}}}
	work := testWorkspace(t)
	dir := t.TempDir()
	reports := make(chan Report, 4)
	r, err := NewRunner(dir, dwar.server(t).URL, work, []Kit{&fakeKit{}}, func(rep Report) { reports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	view, err := r.Start("terminal", "agent-a", "list", Where{})
	if err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	if rep.State != "done" || rep.Text != long || len(dwar.requests) != 1 {
		t.Fatalf("state %s, %d answer characters, %d requests", rep.State, len(rep.Text), len(dwar.requests))
	}
	if filepath.Dir(rep.Detail) != filepath.Join(work.Home, WorkDir, view.ID) {
		t.Fatalf("detail at %s", rep.Detail)
	}
	if got, err := os.ReadFile(rep.Detail); err != nil || string(got) != "page text\nsecond line" {
		t.Fatalf("detail file %q %v", got, err)
	}
}

// TestFinishWithoutDetailHasNoDetailFile leaves the report's detail empty.
func TestFinishWithoutDetailHasNoDetailFile(t *testing.T) {
	dwar := &fakeDwar{script: [][]Block{{use("f", "finish", map[string]any{"answer": "ok"})}}}
	r, reports, _ := newTestRunner(t, &fakeKit{}, dwar)
	if _, err := r.Start("terminal", "agent-a", "list", Where{}); err != nil {
		t.Fatal(err)
	}
	if rep := waitReport(t, reports); rep.Detail != "" {
		t.Fatalf("detail %q", rep.Detail)
	}
}

// hostFakeKit reports the hosts of a task it was taken from once.
type hostFakeKit struct {
	fakeKit
	hosts []string
}

func (k *hostFakeKit) TakeHosts(t *Task) []string {
	hosts := k.hosts
	k.hosts = nil
	return hosts
}

// TestReportCarriesTheHostsTheKitNavigated gives the report its kit's hosts, and an empty list
// when the kit navigates nothing.
func TestReportCarriesTheHostsTheKitNavigated(t *testing.T) {
	dwar := &fakeDwar{script: [][]Block{{use("f", "finish", map[string]any{"answer": "ok"})}}}
	r, reports, _ := newTestRunner(t, &hostFakeKit{hosts: []string{"d2l.msu.edu", "login.msu.edu"}}, dwar)
	if _, err := r.Start("terminal", "agent-a", "read", Where{}); err != nil {
		t.Fatal(err)
	}
	if rep := waitReport(t, reports); !slices.Equal(rep.Hosts, []string{"d2l.msu.edu", "login.msu.edu"}) {
		t.Fatalf("hosts %v", rep.Hosts)
	}
	dwar = &fakeDwar{script: [][]Block{{use("f", "finish", map[string]any{"answer": "ok"})}}}
	r, reports, _ = newTestRunner(t, &fakeKit{}, dwar)
	if _, err := r.Start("terminal", "agent-a", "list", Where{}); err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	raw, err := json.Marshal(rep)
	if err != nil || !strings.Contains(string(raw), `"hosts":[]`) {
		t.Fatalf("report %s %v", raw, err)
	}
}

// TestNotReadRendersOneLinePerSource lists each source the helper did not read after the answer.
func TestNotReadRendersOneLinePerSource(t *testing.T) {
	dwar := &fakeDwar{script: [][]Block{{use("f", "finish", map[string]any{
		"answer": "HW3 due Nov 20",
		"not_read": []any{
			map[string]any{"source": "gradescope.com", "symptom": "login loop"},
			map[string]any{"source": "piazza.com", "symptom": "dialog blocked the page"},
		},
	})}}}
	r, reports, _ := newTestRunner(t, &fakeKit{}, dwar)
	if _, err := r.Start("terminal", "agent-a", "list", Where{}); err != nil {
		t.Fatal(err)
	}
	want := "HW3 due Nov 20\nNot read: gradescope.com: login loop\nNot read: piazza.com: dialog blocked the page"
	if rep := waitReport(t, reports); rep.Text != want {
		t.Fatalf("text %q", rep.Text)
	}
}

// TestDetailThatCannotBeSavedIsAnErrorTheHelperSees answers the finish with the failure and
// takes the next finish.
func TestDetailThatCannotBeSavedIsAnErrorTheHelperSees(t *testing.T) {
	dwar := &fakeDwar{script: [][]Block{
		{use("f1", "finish", map[string]any{"answer": "a", "detail": "long"})},
		{use("f2", "finish", map[string]any{"answer": "a"})},
	}}
	reports := make(chan Report, 4)
	work := Workspace{Home: t.TempDir(), AsDadi: func(func() error) error { return errors.New("disk full") }}
	r, err := NewRunner(t.TempDir(), dwar.server(t).URL, work, []Kit{&fakeKit{}}, func(rep Report) { reports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Start("terminal", "agent-a", "list", Where{}); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	if len(dwar.requests) != 2 || !strings.Contains(fmt.Sprint(dwar.requests[1].Messages), "detail was not saved: disk full") {
		t.Fatalf("%d requests; the failure did not reach the helper", len(dwar.requests))
	}
}

// TestALongSteerOfNewPagesIsNeverCutShort lets a helper take 25 turns that each read something
// new: no turn budget ends it, it keeps every tool, and no stall fact is added.
func TestALongSteerOfNewPagesIsNeverCutShort(t *testing.T) {
	var script [][]Block
	for i := 1; i <= 25; i++ {
		script = append(script, []Block{use(fmt.Sprintf("u%d", i), "run", map[string]any{"command": fmt.Sprintf("page %d", i)})})
	}
	script = append(script, []Block{use("fin", "finish", map[string]any{"answer": "all four pages"})})
	dwar := &fakeDwar{script: script}
	r, reports, _ := newTestRunner(t, &fakeKit{}, dwar)
	if _, err := r.Start("terminal", "agent-a", "read the pages", Where{}); err != nil {
		t.Fatal(err)
	}
	if rep := waitReport(t, reports); rep.State != "done" || rep.Text != "all four pages" {
		t.Fatalf("report %+v", rep)
	}
	for i, req := range dwar.requests {
		if len(req.Tools) != 3 || strings.Contains(fmt.Sprint(req.Messages), "[no progress]") || strings.Contains(fmt.Sprint(req.Messages), "[budget]") {
			t.Fatalf("request %d: %d tools, a budget or stall note", i, len(req.Tools))
		}
	}
}

// failKit is a kit whose every call fails.
type failKit struct{ fakeKit }

func (k *failKit) Call(t *Task, name string, input json.RawMessage) (string, error) {
	return "", errors.New("click timed out")
}

// TestAHelperLoopingOnTheSameFailureGetsTheNoProgressFactOnce adds the fact after the third
// turn in a row that brought nothing new, and not again while the stall goes on.
func TestAHelperLoopingOnTheSameFailureGetsTheNoProgressFactOnce(t *testing.T) {
	var script [][]Block
	for i := 1; i <= 5; i++ {
		script = append(script, []Block{use(fmt.Sprintf("u%d", i), "run", map[string]any{"command": "click"})})
	}
	script = append(script, []Block{use("fin", "finish", map[string]any{"answer": "stuck"})})
	dwar := &fakeDwar{script: script}
	r, reports, _ := newTestRunner(t, &failKit{}, dwar)
	if _, err := r.Start("terminal", "agent-a", "click it", Where{}); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	fact := "[no progress] 3 turns brought nothing new"
	if strings.Contains(fmt.Sprint(dwar.requests[2].Messages), fact) || !strings.Contains(fmt.Sprint(dwar.requests[3].Messages), fact) {
		t.Fatal("the fact is missing after the third stalled turn or came early")
	}
	if note := noProgress(&fakeKit{}, &Task{}); strings.Contains(note, "finish") || strings.Contains(note, "ask") {
		t.Fatalf("the fact must not tell the helper to stop: %s", note)
	}
	if n := strings.Count(fmt.Sprint(dwar.requests[5].Messages), fact); n != 1 {
		t.Fatalf("the fact appears %d times", n)
	}
}

// TestRepeatedResultsAreNoProgress counts a result that came back earlier in the steer as
// nothing new, and a new result as progress that restarts the count.
func TestRepeatedResultsAreNoProgress(t *testing.T) {
	var script [][]Block
	for _, command := range []string{"a", "a", "a", "b", "a", "a"} {
		script = append(script, []Block{use(fmt.Sprintf("u%d", len(script)), "run", map[string]any{"command": command})})
	}
	script = append(script, []Block{use("fin", "finish", map[string]any{"answer": "done"})})
	dwar := &fakeDwar{script: script}
	r, reports, _ := newTestRunner(t, &fakeKit{}, dwar)
	if _, err := r.Start("terminal", "agent-a", "go", Where{}); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	// a(new) a a, then b is new and restarts the count, then a a: never three in a row.
	if strings.Contains(fmt.Sprint(dwar.requests[len(dwar.requests)-1].Messages), "[no progress]") {
		t.Fatal("a new result did not restart the stall count")
	}
}

// TestReportSavedBeforeHostsExistedReloadsWithAnEmptyHostList reloads a task file whose last report has no
// hosts field and checks the report is served with `"hosts":[]`, never null.
func TestReportSavedBeforeHostsExistedReloadsWithAnEmptyHostList(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "x"})}}}
	r, reports, dir := newTestRunner(t, kit, dwar)
	view, _ := r.Start("terminal", "agent-a", "job", Where{})
	waitReport(t, reports)
	file := filepath.Join(dir, "terminal-"+view.ID+".json")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	delete(saved["last_report"].(map[string]any), "hosts")
	raw, err = json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := NewRunner(dir, "http://unused", testWorkspace(t), []Kit{kit}, func(Report) {})
	if err != nil {
		t.Fatal(err)
	}
	served, err := json.Marshal(again.List()[0].LastReport)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(served), `"hosts":[]`) {
		t.Fatalf("report served as %s", served)
	}
}

// stalledKit is a fakeKit whose live page read blocks until release is closed, like a browser
// whose Chromium has stopped answering.
type stalledKit struct {
	*fakeKit
	stalled atomic.Bool
	release chan struct{}
}

func (k *stalledKit) FrontURL(t *Task) string {
	if k.stalled.Load() {
		<-k.release
	}
	return ""
}

func TestAStalledLiveReadDoesNotHoldTheRunnerLock(t *testing.T) {
	kit := &stalledKit{fakeKit: &fakeKit{}, release: make(chan struct{})}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "ok"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	if _, err := r.Start("terminal", "agent-a", "look", Where{}); err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	kit.stalled.Store(true)
	listed := make(chan struct{})
	go func() { r.List(); close(listed) }()
	locked := make(chan struct{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		r.mu.Lock()
		r.mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("the runner's lock stayed held while a live read was stalled")
	}
	select {
	case <-listed:
		t.Fatal("List returned before the stalled read was released")
	default:
	}
	close(kit.release)
	<-listed
}

func TestConcurrentSteersOnASleepingTaskWakeItOnceAndRunOneLoop(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "finish", map[string]any{"answer": "first"})},
		{use("u2", "run", map[string]any{"cmd": "a"}), use("u3", "run", map[string]any{"cmd": "b"})},
		{use("u4", "finish", map[string]any{"answer": "second"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "go", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	r.mu.Lock()
	task := r.tasks["terminal/"+view.ID]
	r.mu.Unlock()
	if err := r.sleep(kit, task, "test"); err != nil {
		t.Fatal(err)
	}
	kit.wakeGate = make(chan struct{})
	var wg sync.WaitGroup
	for _, m := range []string{"one", "two"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Steer("terminal", view.ID, "agent-a", m); err != nil {
				t.Error(err)
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(kit.wakeGate)
	wg.Wait()
	waitReport(t, reports)
	dwar.mu.Lock()
	defer dwar.mu.Unlock()
	for i, req := range dwar.requests {
		for j, m := range req.Messages {
			var ids []string
			for _, b := range m.Content {
				if b["type"] == "tool_use" {
					ids = append(ids, b["id"].(string))
				}
			}
			if len(ids) == 0 {
				continue
			}
			if j+1 >= len(req.Messages) {
				continue
			}
			answered := 0
			for _, b := range req.Messages[j+1].Content {
				if b["type"] == "tool_result" {
					answered++
				}
			}
			if answered != len(ids) {
				t.Fatalf("request %d: assistant message %d calls %v but the next message answers %d", i, j, ids, answered)
			}
		}
	}
	kit.mu.Lock()
	defer kit.mu.Unlock()
	if kit.wakes != 2 {
		t.Fatalf("wakes %d, want 2 (the start and one wake for both steers)", kit.wakes)
	}
}

// shot is a tool result holding a picture, as the runner stores it.
func shot(id, data string) Message {
	return Message{Role: "user", Content: []Block{{"type": "tool_result", "tool_use_id": id, "content": resultContent("screenshot saved to /f/"+id+".png", &Image{MediaType: "image/png", Data: data}), "is_error": false}}}
}

func TestOnlyTheNewestScreenshotsStayWhole(t *testing.T) {
	task := &Task{ResultSizes: map[string]int{}, Cleared: map[string]bool{}}
	for i := 0; i < keptImages+2; i++ {
		id := fmt.Sprintf("s%d", i)
		task.History = append(task.History, Message{Role: "assistant", Content: []Block{use(id, "screenshot", map[string]any{})}}, shot(id, "AAAA"))
	}
	msgs := (&Runner{}).messages(task, 0)
	var whole []string
	for _, m := range msgs {
		for _, b := range m.Content {
			if holdsImage(b) {
				whole = append(whole, b["tool_use_id"].(string))
			}
		}
	}
	if fmt.Sprint(whole) != "[s2 s3 s4]" {
		t.Fatalf("whole screenshots %v", whole)
	}
	if text, _ := task.History[1].Content[0]["content"].(string); text != "screenshot saved to /f/s0.png" {
		t.Fatalf("old screenshot reads %q", text)
	}
}

func TestAScreenshotResultSurvivesAReload(t *testing.T) {
	raw, err := json.Marshal(Message{Role: "user", Content: shot("s1", "AAAA").Content})
	if err != nil {
		t.Fatal(err)
	}
	var back Message
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !holdsImage(back.Content[0]) || resultText(back.Content[0]) != "screenshot saved to /f/s1.png" {
		t.Fatalf("reloaded %+v", back)
	}
	h := []Message{back}
	dropOldImages(h, 0)
	if text, _ := h[0].Content[0]["content"].(string); text != "screenshot saved to /f/s1.png" {
		t.Fatalf("dropped to %q", text)
	}
}

func TestPromptOverTheLimitLosesWholeOldTurnsAndKeepsOpenSteers(t *testing.T) {
	task := &Task{ResultSizes: map[string]int{}, Cleared: map[string]bool{}}
	task.History = []Message{{Role: "user", Content: []Block{{"type": "text", "text": "[Steer from agent-a]\nread the statement"}}}}
	big := strings.Repeat("x", 30_000)
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("u%d", i)
		task.ResultOrder = append(task.ResultOrder, id)
		task.ResultSizes[id] = 2
		task.History = append(task.History,
			Message{Role: "assistant", Content: []Block{{"type": "thinking", "thinking": big}, use(id, "look", map[string]any{})}},
			Message{Role: "user", Content: []Block{{"type": "tool_result", "tool_use_id": id, "content": "ok", "is_error": false}}})
	}
	r := &Runner{}
	msgs := r.messages(task, 5_000)
	if got := 5_000 + promptTokens(msgs); got > promptLimitTokens-promptMarginTokens {
		t.Fatalf("fitted prompt is %d tokens", got)
	}
	if at := historyBreak(msgs); at >= 0 {
		t.Fatalf("fitted history breaks at %d", at)
	}
	text, _ := msgs[0].Content[0]["text"].(string)
	steer, _ := msgs[0].Content[1]["text"].(string)
	if !strings.HasPrefix(text, "[trimmed]") || !strings.Contains(steer, "read the statement") {
		t.Fatalf("history opens with %v", msgs[0])
	}
	last := msgs[len(msgs)-1].Content[0]["tool_use_id"]
	if last != "u11" {
		t.Fatalf("newest turn is %v", last)
	}
	for id := range task.ResultSizes {
		found := false
		for _, m := range task.History {
			for _, b := range m.Content {
				found = found || b["tool_use_id"] == id
			}
		}
		if !found {
			t.Fatalf("result %s kept its size after its turn left", id)
		}
	}
}

func TestTwoQuickResumesOfAParkedTaskStartOneLoop(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{hold: make(chan struct{}), script: [][]Block{
		{use("u0", "finish", map[string]any{"answer": "dropped"})},
		{use("u1", "finish", map[string]any{"answer": "after the hand back"})},
		{use("u2", "finish", map[string]any{"answer": "a second loop"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitRequests(t, dwar, 1)
	if _, err := r.Pause("terminal", view.ID); err != nil {
		t.Fatal(err)
	}
	dwar.hold <- struct{}{}
	for deadline := time.Now().Add(2 * time.Second); kit.sleepCount() == 0 && time.Now().Before(deadline); {
		r.Sweep(time.Now().Add(2 * pauseNoticeAfter))
		time.Sleep(10 * time.Millisecond)
	}
	waitReport(t, reports)
	kit.wakeGate = make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Resume("terminal", view.ID, ""); err != nil {
				t.Error(err)
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(kit.wakeGate)
	wg.Wait()
	go func() { dwar.hold <- struct{}{} }()
	if rep := waitReport(t, reports); rep.Text != "after the hand back" {
		t.Fatalf("report %+v", rep)
	}
	time.Sleep(100 * time.Millisecond)
	dwar.mu.Lock()
	defer dwar.mu.Unlock()
	if len(dwar.requests) != 2 {
		t.Fatalf("%d requests, want 2: a second Resume started a second loop", len(dwar.requests))
	}
}

func TestResumeDuringParkWaitsForTheParkAndWakesNothingStale(t *testing.T) {
	kit := &fakeKit{sleepGate: make(chan struct{}), sleeping: make(chan struct{}, 1)}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "terminal", view.ID, StatusIdle)
	r.Drive("terminal", "t1")
	swept := make(chan struct{})
	go func() {
		r.Sweep(time.Now().Add(pauseNoticeAfter + time.Minute))
		close(swept)
	}()
	<-kit.sleeping
	resumed := make(chan View, 1)
	go func() {
		got, err := r.Resume("terminal", view.ID, "")
		if err != nil {
			t.Error(err)
		}
		resumed <- got
	}()
	time.Sleep(100 * time.Millisecond)
	close(kit.sleepGate)
	<-swept
	if got := <-resumed; got.Status != StatusAsleep {
		t.Fatalf("a hand back during the park left the task %s with a closed resource", got.Status)
	}
	r.mu.Lock()
	parked := r.tasks["terminal/"+view.ID].parked
	r.mu.Unlock()
	if parked {
		t.Fatal("parked is set on a task that is no longer paused")
	}
}
