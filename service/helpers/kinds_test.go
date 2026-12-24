package helpers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTabKit is a browser Kit over a map of open tabs to their owners. Call signals started,
// then blocks on gate, when they are set.
type fakeTabKit struct {
	mu      sync.Mutex
	tabs    map[string]string
	next    int
	full    bool
	calls   []string
	drives  []string
	gate    chan struct{}
	started chan struct{}
}

func newFakeTabKit() *fakeTabKit { return &fakeTabKit{tabs: map[string]string{}} }

func (k *fakeTabKit) Kind() string    { return BrowserKind }
func (k *fakeTabKit) Charter() string { return "browser charter" }
func (k *fakeTabKit) Tools() []ToolSpec {
	return []ToolSpec{{Name: "look", InputSchema: map[string]any{"type": "object"}}, {Name: "act", InputSchema: map[string]any{"type": "object"}}}
}
func (k *fakeTabKit) open(agent string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.next++
	tab := fmt.Sprintf("t-%08x", k.next)
	k.tabs[tab] = agent
	return tab
}
func (k *fakeTabKit) owner(tab string) (string, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	agent, ok := k.tabs[tab]
	return agent, ok
}
func (k *fakeTabKit) closeTab(tab string) { k.mu.Lock(); delete(k.tabs, tab); k.mu.Unlock() }
func (k *fakeTabKit) Wake(t *Task, where Where) error {
	tab := where.Tab
	owner, open := k.owner(tab)
	switch {
	case tab != "" && open && owner != t.Owner:
		return Error{http.StatusForbidden, CodeNotYourTab, "not your tab"}
	case tab != "" && !open:
		return Error{http.StatusNotFound, CodeTabGone, "gone"}
	case tab == "":
		if owner, open := k.owner(t.Resource); open && owner == t.Owner {
			tab = t.Resource
			break
		}
		if k.full {
			return Error{http.StatusConflict, "busy", "browser is full"}
		}
		tab = k.open(t.Owner)
	}
	t.Resource, t.Tab = tab, tab
	return nil
}
func (k *fakeTabKit) Sleep(t *Task) error      { t.Tab = ""; return nil }
func (k *fakeTabKit) Close(t *Task) error      { k.closeTab(t.Resource); t.Tab = ""; return nil }
func (k *fakeTabKit) Interrupt(*Task) error    { return nil }
func (k *fakeTabKit) State(t *Task) string     { return "Tab " + t.Resource }
func (k *fakeTabKit) Address(t *Task) string   { return "https://example.com/" + t.Resource }
func (k *fakeTabKit) TakeHosts(*Task) []string { return []string{"example.com"} }
func (k *fakeTabKit) Expired(t *Task, _ time.Duration) bool {
	_, open := k.owner(t.Resource)
	return !open
}
func (k *fakeTabKit) Drive(t *Task, d *Driving) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if d == nil {
		k.drives = append(k.drives, t.Resource+":-")
		return
	}
	k.drives = append(k.drives, t.Resource+":"+d.Task)
}
func (k *fakeTabKit) Call(_ context.Context, t *Task, name string, input json.RawMessage) (string, *Image, error) {
	if k.started != nil {
		k.started <- struct{}{}
	}
	if k.gate != nil {
		<-k.gate
	}
	k.mu.Lock()
	k.calls = append(k.calls, name+" "+string(input))
	k.mu.Unlock()
	return "page " + string(input), nil, nil
}
func (k *fakeTabKit) Tabs(agent string) []TabSummary {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []TabSummary
	for tab, owner := range k.tabs {
		if owner == agent {
			out = append(out, TabSummary{Tab: tab, Domain: "example.com", URL: "https://example.com/", LastUsedAt: time.Now()})
		}
	}
	return out
}
func (k *fakeTabKit) callCount() int { k.mu.Lock(); defer k.mu.Unlock(); return len(k.calls) }

// newKindsRunner is a runner with both kinds over a temp dir.
func newKindsRunner(t *testing.T, term *fakeKit, tabs *fakeTabKit, dwar *fakeDwar) (*Runner, chan Report) {
	t.Helper()
	reports := make(chan Report, 16)
	r, err := NewRunner(t.TempDir(), dwar.server(t).URL, testWorkspace(t), []Kit{term, tabs}, func(rep Report) { reports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	return r, reports
}

// taskMux is r's routes with Nas's error shape.
func taskMux(r *Runner) *http.ServeMux {
	mux := http.NewServeMux()
	r.Register(mux, func(w http.ResponseWriter, _ *http.Request, status int, code, msg string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"type": code, "message": msg}})
	}, func(w http.ResponseWriter, status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	})
	return mux
}

func send(mux *http.ServeMux, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestABrowserStartOpensATabAndReportsLikeATerminalWithItsTabAndHosts(t *testing.T) {
	tabs := newFakeTabKit()
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "look", map[string]any{})},
		{use("u2", "finish", map[string]any{"state": "done", "answer": "balance $12"})},
	}}
	r, reports := newKindsRunner(t, &fakeKit{}, tabs, dwar)
	rec := send(taskMux(r), http.MethodPost, "/tasks/browser", `{"agent_id":"agent-a","message":"read the balance"}`)
	var view View
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || rec.Code != http.StatusCreated || view.Tab == "" || view.Task != "task/browser/"+view.ID {
		t.Fatalf("start %d %s", rec.Code, rec.Body)
	}
	rep := waitReport(t, reports)
	if rep.State != StateDone || rep.Text != "balance $12" || rep.Tab != view.Tab || rep.Kind != BrowserKind || len(rep.Hosts) != 1 || rep.AgentID != "agent-a" {
		t.Fatalf("report %+v", rep)
	}
	waitStatus(t, r, BrowserKind, view.ID, StatusIdle)
	tabs.mu.Lock()
	drives := strings.Join(tabs.drives, ",")
	tabs.mu.Unlock()
	if drives != view.Tab+":task/browser/"+view.ID+","+view.Tab+":-" {
		t.Fatalf("drives %s", drives)
	}
	first := dwar.requests[0]
	if first.System != "browser charter" || len(first.Tools) != 4 || !strings.Contains(fmt.Sprint(first.Messages[0].Content), "[State of the work]\nTab "+view.Tab) {
		t.Fatalf("first request %+v", first)
	}
	if dwar.callers[0] != "nas/helper/browser/agent-a" {
		t.Fatalf("caller %s", dwar.callers[0])
	}
}

func TestABrowserStartNamingItsTabSteersTheTaskThatHoldsItWithItsHistory(t *testing.T) {
	tabs := newFakeTabKit()
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "finish", map[string]any{"state": "needs", "answer": "code texted to ***3805"})},
		{use("u2", "finish", map[string]any{"state": "done", "answer": "signed in"})},
	}}
	r, reports := newKindsRunner(t, &fakeKit{}, tabs, dwar)
	first, err := r.Start(BrowserKind, "agent-a", "sign in", Where{})
	if err != nil {
		t.Fatal(err)
	}
	if rep := waitReport(t, reports); rep.State != StateNeeds {
		t.Fatalf("report %+v", rep)
	}
	waitStatus(t, r, BrowserKind, first.ID, StatusAsking)
	again, err := r.Start(BrowserKind, "agent-a", "the code is 865353", Where{Tab: first.Tab})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID || again.Tab != first.Tab {
		t.Fatalf("a start naming the tab made %s on %s, want %s on %s", again.ID, again.Tab, first.ID, first.Tab)
	}
	if rep := waitReport(t, reports); rep.State != StateDone || rep.Task != first.Task {
		t.Fatalf("report %+v", rep)
	}
	if second := fmt.Sprint(dwar.requests[1].Messages); !strings.Contains(second, "sign in") || !strings.Contains(second, "865353") {
		t.Fatalf("the second steer did not join the same history: %s", second)
	}
}

func TestASteerToAWorkingTaskOfEitherKindQueuesBeforeTheNextStep(t *testing.T) {
	tabs := newFakeTabKit()
	tabs.gate, tabs.started = make(chan struct{}), make(chan struct{}, 4)
	term := &fakeKit{gate: make(chan struct{}), started: make(chan struct{}, 4)}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "act", map[string]any{"n": 1})},
		{use("u2", "finish", map[string]any{"answer": "done with the change"})},
	}}
	r, reports := newKindsRunner(t, term, tabs, dwar)
	view, err := r.Start(BrowserKind, "agent-a", "fill the form", Where{})
	if err != nil {
		t.Fatal(err)
	}
	<-tabs.started
	queued, err := r.Start(BrowserKind, "agent-a", "use the work address", Where{Tab: view.Tab})
	if err != nil || queued.ID != view.ID || queued.Status != StatusWorking {
		t.Fatalf("a steer to a working tab: %+v %v", queued, err)
	}
	close(tabs.gate)
	waitReport(t, reports)
	second := dwar.requests[1].Messages
	if last := fmt.Sprint(second[len(second)-1].Content); !strings.Contains(last, "tool_result") || !strings.Contains(last, "use the work address") {
		t.Fatalf("steer not folded in after the tool result: %s", last)
	}
}

func TestABrowserStartNamingATabThatIsNotTheAgentsIsRefused(t *testing.T) {
	tabs := newFakeTabKit()
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "b's"})}}}
	r, reports := newKindsRunner(t, &fakeKit{}, tabs, dwar)
	mux := taskMux(r)
	ankurs := tabs.open("user")
	if rec := send(mux, http.MethodPost, "/tasks/browser", `{"agent_id":"agent-a","message":"x","tab":"`+ankurs+`"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), CodeNotYourTab) {
		t.Fatalf("Ankur's tab %d %s", rec.Code, rec.Body)
	}
	theirs, err := r.Start(BrowserKind, "agent-b", "theirs", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	if rec := send(mux, http.MethodPost, "/tasks/browser", `{"agent_id":"agent-a","message":"x","tab":"`+theirs.Tab+`"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), CodeNotYourTab) {
		t.Fatalf("another agent's task's tab %d %s", rec.Code, rec.Body)
	}
	if rec := send(mux, http.MethodPost, "/tasks/browser", `{"agent_id":"agent-a","message":"x","tab":"t-00000999"}`); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), CodeTabGone) {
		t.Fatalf("a gone tab %d %s", rec.Code, rec.Body)
	}
	tabs.full = true
	if rec := send(mux, http.MethodPost, "/tasks/browser", `{"agent_id":"agent-a","message":"x"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"busy"`) {
		t.Fatalf("a full browser %d %s", rec.Code, rec.Body)
	}
	if got := len(r.List()); got != 1 {
		t.Fatalf("refused starts left %d tasks", got)
	}
}

func TestOnlyTheOwnerSteersATaskOfEitherKind(t *testing.T) {
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "x"})}, {use("u2", "finish", map[string]any{"answer": "y"})}}}
	r, reports := newKindsRunner(t, &fakeKit{}, newFakeTabKit(), dwar)
	mux := taskMux(r)
	for _, kind := range []string{TerminalKind, BrowserKind} {
		view, err := r.Start(kind, "agent-a", "job", Where{})
		if err != nil {
			t.Fatal(err)
		}
		waitReport(t, reports)
		if rec := send(mux, http.MethodPost, "/tasks/"+kind+"/"+view.ID+"/steer", `{"agent_id":"agent-b","message":"mine now"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"type":"`+CodeNotYourTask+`"`) {
			t.Fatalf("%s: %d %s", kind, rec.Code, rec.Body)
		}
	}
}

func TestABrowserTaskWhoseTabIsGoneSleepsAndASteerToItsTabWakesItInANewOne(t *testing.T) {
	tabs := newFakeTabKit()
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "finish", map[string]any{"answer": "first"})},
		{use("u2", "finish", map[string]any{"answer": "second"})},
	}}
	r, reports := newKindsRunner(t, &fakeKit{}, tabs, dwar)
	view, err := r.Start(BrowserKind, "agent-a", "first job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	r.Sweep(time.Now())
	if got, _ := r.Get(BrowserKind, view.ID); got.Status != StatusIdle {
		t.Fatalf("slept with its tab open: %s", got.Status)
	}
	tabs.closeTab(view.Tab)
	r.Sweep(time.Now())
	got, _ := r.Get(BrowserKind, view.ID)
	if got.Status != StatusAsleep || got.Tab != "" || got.Resource != view.Tab {
		t.Fatalf("after its tab went: %+v", got)
	}
	again, err := r.Start(BrowserKind, "agent-a", "second job", Where{Tab: view.Tab})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != view.ID || again.Tab == "" || again.Tab == view.Tab {
		t.Fatalf("woken %+v", again)
	}
	if rep := waitReport(t, reports); rep.Text != "second" || rep.Tab != again.Tab {
		t.Fatalf("report %+v", rep)
	}
	if woken := fmt.Sprint(dwar.requests[1].Messages); !strings.Contains(woken, "first job") {
		t.Fatalf("the woken task lost its history: %s", woken)
	}
}

func TestInterruptOfABrowserTaskLetsTheCurrentActionCompleteAndSkipsTheRest(t *testing.T) {
	tabs := newFakeTabKit()
	tabs.gate, tabs.started = make(chan struct{}), make(chan struct{}, 4)
	dwar := &fakeDwar{script: [][]Block{{use("u1", "act", map[string]any{"n": 1}), use("u2", "act", map[string]any{"n": 2})}}}
	r, reports := newKindsRunner(t, &fakeKit{}, tabs, dwar)
	view, err := r.Start(BrowserKind, "agent-a", "submit", Where{})
	if err != nil {
		t.Fatal(err)
	}
	<-tabs.started
	if rec := send(taskMux(r), http.MethodPost, "/tasks/browser/"+view.ID+"/interrupt", ""); rec.Code != http.StatusOK {
		t.Fatalf("interrupt %d %s", rec.Code, rec.Body)
	}
	close(tabs.gate)
	rep := waitReport(t, reports)
	if rep.State != StateInterrupted || rep.Text != ReasonInterrupted || rep.Tab != view.Tab {
		t.Fatalf("report %+v", rep)
	}
	waitStatus(t, r, BrowserKind, view.ID, StatusIdle)
	if tabs.callCount() != 1 {
		t.Fatalf("calls %v: the action in progress completes and the next is not run", tabs.calls)
	}
	if _, open := tabs.owner(view.Tab); !open {
		t.Fatal("an interrupt closed the tab")
	}
}

func TestTheStepCeilingEndsAStretchDidNotFinishAndASteerCarriesOn(t *testing.T) {
	var script [][]Block
	for i := 0; i < stepCeiling; i++ {
		script = append(script, []Block{use(fmt.Sprintf("u%d", i), "run", map[string]any{"page": i})})
	}
	script = append(script, []Block{use("fin", "finish", map[string]any{"answer": "carried on"})})
	dwar := &fakeDwar{script: script}
	r, reports, _ := newTestRunner(t, &fakeKit{}, dwar)
	view, err := r.Start(TerminalKind, "agent-a", "read every page", Where{})
	if err != nil {
		t.Fatal(err)
	}
	rep := waitReport(t, reports)
	if rep.State != StateDidNotFinish || !strings.HasPrefix(rep.Text, `did not finish: run: ok {"page":59}`) || len(dwar.requests) != stepCeiling {
		t.Fatalf("report %+v after %d requests", rep, len(dwar.requests))
	}
	waitStatus(t, r, TerminalKind, view.ID, StatusIdle)
	if _, err := r.Steer(TerminalKind, view.ID, "agent-a", "go on"); err != nil {
		t.Fatal(err)
	}
	if rep := waitReport(t, reports); rep.State != StateDone || rep.Text != "carried on" {
		t.Fatalf("report %+v", rep)
	}
}

func TestRetiringAnAgentStopsAndClosesEveryTaskItOwnsAndWaitsForTheirLoops(t *testing.T) {
	tabs := newFakeTabKit()
	term := &fakeKit{gate: make(chan struct{}), started: make(chan struct{}, 4), tabs: true}
	dwar := &fakeDwar{script: [][]Block{
		{use("b1", "finish", map[string]any{"answer": "a's page"})},
		{use("b2", "finish", map[string]any{"answer": "b's page"})},
		{use("t1", "run", map[string]any{"command": "make"})},
	}}
	r, reports := newKindsRunner(t, term, tabs, dwar)
	browsing, err := r.Start(BrowserKind, "agent-a", "a's page", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	other, err := r.Start(BrowserKind, "agent-b", "b's page", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	building, err := r.Start(TerminalKind, "agent-a", "build", Where{})
	if err != nil {
		t.Fatal(err)
	}
	<-term.started
	retired := make(chan struct{})
	go func() {
		r.RetireAgent("agent-a")
		close(retired)
	}()
	select {
	case <-retired:
		t.Fatal("retiring returned while a loop of the agent still ran")
	case <-time.After(100 * time.Millisecond):
	}
	close(term.gate)
	<-retired
	rep := waitReport(t, reports)
	if rep.Task != building.Task || rep.State != StateInterrupted || rep.Text != ReasonRetired {
		t.Fatalf("report %+v", rep)
	}
	for _, v := range []View{browsing, building} {
		if got, _ := r.Get(v.Kind, v.ID); got.Status != StatusAsleep || got.Tab != "" {
			t.Fatalf("%s after retiring: %+v", v.Task, got)
		}
	}
	if _, open := tabs.owner(browsing.Tab); open || term.closeCount() != 1 || term.interrupts != 1 {
		t.Fatalf("tab open %v, shells closed %d, interrupts %d", open, term.closeCount(), term.interrupts)
	}
	if got, _ := r.Get(BrowserKind, other.ID); got.Status != StatusIdle {
		t.Fatalf("another agent's task: %+v", got)
	}
}

func TestTheTabListSaysWhichTabATaskWorks(t *testing.T) {
	tabs := newFakeTabKit()
	tabs.gate, tabs.started = make(chan struct{}), make(chan struct{}, 4)
	dwar := &fakeDwar{script: [][]Block{{use("u1", "look", map[string]any{})}, {use("u2", "finish", map[string]any{"answer": "x"})}}}
	r, reports := newKindsRunner(t, &fakeKit{}, tabs, dwar)
	idle := tabs.open("agent-a")
	view, err := r.Start(BrowserKind, "agent-a", "look", Where{})
	if err != nil {
		t.Fatal(err)
	}
	<-tabs.started
	rec := send(taskMux(r), http.MethodGet, "/tasks/browser/tabs?agent_id=agent-a", "")
	var body struct {
		Tabs []BrowserTab `json:"tabs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Tabs) != 2 {
		t.Fatalf("tabs %d %s", rec.Code, rec.Body)
	}
	for _, tab := range body.Tabs {
		if tab.Working != (tab.Tab == view.Tab) || (tab.Tab != idle && tab.Tab != view.Tab) {
			t.Fatalf("tab %+v", tab)
		}
	}
	close(tabs.gate)
	waitReport(t, reports)
}

func TestWithoutABrowserItsRoutesAnswerUnavailableAndItsTasksStillList(t *testing.T) {
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "x"})}}}
	reports := make(chan Report, 4)
	dir := t.TempDir()
	r, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), []Kit{&fakeKit{}, newFakeTabKit()}, func(rep Report) { reports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	view, err := r.Start(BrowserKind, "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	down, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), []Kit{&fakeKit{}}, func(Report) {})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := down.Get(BrowserKind, view.ID); err != nil || got.Status != StatusAsleep {
		t.Fatalf("a browser task with the browser down: %+v %v", got, err)
	}
	mux := taskMux(down)
	for _, req := range [][3]string{
		{http.MethodPost, "/tasks/browser", `{"agent_id":"agent-a","message":"x"}`},
		{http.MethodPost, "/tasks/browser/" + view.ID + "/steer", `{"agent_id":"agent-a","message":"x"}`},
		{http.MethodGet, "/tasks/browser/tabs?agent_id=agent-a", ""},
	} {
		if rec := send(mux, req[0], req[1], req[2]); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), CodeWebUnavailable) {
			t.Fatalf("%s %s: %d %s", req[0], req[1], rec.Code, rec.Body)
		}
	}
	var e Error
	if _, err := down.Start("nope", "agent-a", "x", Where{}); !errors.As(err, &e) || e.Code != "not_found" {
		t.Fatalf("unknown kind: %v", err)
	}
}
