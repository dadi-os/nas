package helpers

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// tabKit is a browser-kind kit whose tasks hold tabs: it answers Holds from a table, records the
// statuses the runner shows it and how a paused task's resource was released.
type tabKit struct {
	fakeKit
	mu2      sync.Mutex
	holds    map[string][]string
	statuses []string
	parks    int
	steered  Where
}

func (k *tabKit) Kind() string { return "browser" }
func (k *tabKit) Wake(t *Task) error {
	k.mu2.Lock()
	k.steered = Where{Workspace: t.Workspace, Tab: t.Tab}
	k.mu2.Unlock()
	return k.fakeKit.Wake(t)
}
func (k *tabKit) Holds(t *Task, resource string) bool {
	k.mu2.Lock()
	defer k.mu2.Unlock()
	return slices.Contains(k.holds[t.ID], resource)
}
func (k *tabKit) StatusChanged(t *Task, status string) {
	k.mu2.Lock()
	defer k.mu2.Unlock()
	k.statuses = append(k.statuses, t.ID+":"+status)
}
func (k *tabKit) Park(t *Task) error {
	k.mu2.Lock()
	k.parks++
	k.mu2.Unlock()
	return nil
}
func (k *tabKit) Tabs(t *Task) []TabView {
	return []TabView{{ID: "t-1", WorkspaceID: "w-1", URL: "https://a.example/", Title: "A", State: "live"}}
}

func (k *tabKit) hold(task string, tabs ...string) {
	k.mu2.Lock()
	k.holds[task] = tabs
	k.mu2.Unlock()
}

func TestDrivingATabPausesEveryAwakeTaskHoldingItAndNoOther(t *testing.T) {
	kit := &tabKit{holds: map[string][]string{}}
	dwar := &fakeDwar{script: [][]Block{
		{use("u1", "finish", map[string]any{"answer": "a"})}, {use("u2", "finish", map[string]any{"answer": "b"})}, {use("u3", "finish", map[string]any{"answer": "c"})},
	}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	var ids []string
	for _, name := range []string{"one", "two", "three"} {
		view, err := r.Start("browser", "agent-a", name, Where{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, view.ID)
		waitReport(t, reports)
		waitStatus(t, r, "browser", view.ID, StatusIdle)
	}
	kit.hold(ids[0], "tab-x")
	kit.hold(ids[1], "tab-y")
	kit.hold(ids[2], "tab-x", "tab-y")
	if !r.Drive("browser", "tab-x") {
		t.Fatal("driving a held tab changed no task")
	}
	status := func(i int) Status { v, _ := r.Get("browser", ids[i]); return v.Status }
	if status(0) != StatusPaused || status(2) != StatusPaused {
		t.Fatalf("both tasks holding the tab pause: %s %s", status(0), status(2))
	}
	if status(1) != StatusIdle {
		t.Fatalf("a task on another tab of the same workspace keeps its status: %s", status(1))
	}
	if r.Drive("browser", "tab-x") {
		t.Fatal("a second drive changed a task again")
	}
	if !r.Drive("browser", "tab-y") || status(1) != StatusPaused {
		t.Fatal("driving the other tab pauses the task holding it")
	}
	if r.Drive("browser", "tab-none") {
		t.Fatal("a tab nobody holds changed a task")
	}
}

func TestKitSeesEveryStatusAndIsToldWhenATaskIsForgotten(t *testing.T) {
	kit := &tabKit{holds: map[string][]string{}}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("browser", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "browser", view.ID, StatusIdle)
	kit.hold(view.ID, "tab-x")
	r.Drive("browser", "tab-x")
	if _, err := r.Resume("browser", view.ID, ""); err != nil {
		t.Fatal(err)
	}
	r.Sweep(time.Now().Add(forgetAfter + time.Hour))
	kit.mu2.Lock()
	got := slices.Clone(kit.statuses)
	kit.mu2.Unlock()
	want := []string{"idle", "working", "idle", "paused", "idle", "asleep", ""}
	for _, w := range want {
		if !slices.Contains(got, view.ID+":"+w) {
			t.Fatalf("statuses %v lack %q", got, w)
		}
	}
	if got[len(got)-1] != view.ID+":" {
		t.Fatalf("a forgotten task is announced last: %v", got)
	}
}

func TestParkedPausedBrowserTaskFreezesItsTabsInsteadOfSleeping(t *testing.T) {
	kit := &tabKit{holds: map[string][]string{}}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("browser", "agent-a", "job", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	waitStatus(t, r, "browser", view.ID, StatusIdle)
	kit.hold(view.ID, "tab-x")
	r.Drive("browser", "tab-x")
	r.Sweep(time.Now().Add(pauseNoticeAfter + time.Minute))
	if kit.parks != 1 || kit.sleepCount() != 0 {
		t.Fatalf("parked %d times, slept %d", kit.parks, kit.sleepCount())
	}
}

func TestStartPassesTheSteersWorkspaceAndTabToTheKitAndShowsTheTabs(t *testing.T) {
	kit := &tabKit{holds: map[string][]string{}}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "done"})}}}
	r, reports, _ := newTestRunner(t, kit, dwar)
	view, err := r.Start("browser", "agent-a", "job", Where{Workspace: "w-9", Tab: "t-9"})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	if kit.steered != (Where{Workspace: "w-9", Tab: "t-9"}) {
		t.Fatalf("the kit woke for %+v", kit.steered)
	}
	got, err := r.Get("browser", view.ID)
	if err != nil || len(got.Tabs) != 1 || got.Tabs[0].WorkspaceID != "w-1" || got.Tabs[0].State != "live" {
		t.Fatalf("view tabs %+v %v", got.Tabs, err)
	}
	halted, err := r.Halt("browser", view.ID)
	if err != nil || halted.Status != StatusStopped {
		t.Fatal(err)
	}
}
