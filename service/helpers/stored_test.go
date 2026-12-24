package helpers

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// earlierState copies testdata/stored, the task files and browser run record the Nas before the
// unified helpers wrote (made from its own types), into a helpers dir, as fresh as an hour ago,
// and adds a task file whose history cannot be read but whose head can, one that is not JSON and
// a run record that is not JSON.
func earlierState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	recent := []byte(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	for _, name := range []string{"terminal-a1b2c3d4.json", "terminal-b1b2c3d4.json", "terminal-c1b2c3d4.json", "runs/d1b2c3d4.json"} {
		raw, err := os.ReadFile(filepath.Join("testdata", "stored", name))
		if err != nil {
			t.Fatal(err)
		}
		raw = bytes.ReplaceAll(raw, []byte("2026-12-24T09:00:00Z"), recent)
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, raw := range map[string]string{
		"terminal-e1b2c3d4.json": `{"id":"e1b2c3d4","kind":"terminal","owner":"agent-e","purpose":"deploy","history":"not a list"}`,
		"terminal-f1b2c3d4.json": `{"id":"f1b2c3d4",`,
		"runs/0badbad0.json":     `not json`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestTheEarlierNasStateLoadsAndEveryTaskItCutShortIsReported(t *testing.T) {
	dir := earlierState(t)
	var reports []Report
	r, err := NewRunner(dir, "http://unused", testWorkspace(t), []Kit{&fakeKit{}}, func(rep Report) { reports = append(reports, rep) })
	if err != nil {
		t.Fatalf("Nas did not start on the earlier state: %v", err)
	}
	byTask := map[string]Report{}
	for _, rep := range reports {
		byTask[rep.Task] = rep
		if rep.State != StateDidNotFinish {
			t.Fatalf("report %+v", rep)
		}
	}
	if len(reports) != 3 {
		t.Fatalf("%d reports: %+v", len(reports), reports)
	}
	if rep := byTask["task/terminal/a1b2c3d4"]; rep.AgentID != "agent-a" || !strings.HasPrefix(rep.Text, restartText) || !strings.Contains(rep.Text, "1 steer(s)") {
		t.Fatalf("working terminal task %+v", rep)
	}
	if rep := byTask["task/browser/d1b2c3d4"]; rep.AgentID != "agent-c" || rep.Tab != "t-0badf00d" || rep.Kind != BrowserKind {
		t.Fatalf("browser run record %+v", rep)
	}
	if rep := byTask["task/terminal/e1b2c3d4"]; rep.AgentID != "agent-e" || rep.Text != unreadableText {
		t.Fatalf("unreadable task %+v", rep)
	}
	r.mu.Lock()
	working := r.tasks["terminal/a1b2c3d4"]
	r.mu.Unlock()
	if working.Status != StatusAsleep || len(working.Pending) != 0 || len(working.History) != 3 || working.Memo["job:4242"] == "" {
		t.Fatalf("working task loaded as %+v", working)
	}
	if text, _ := working.History[0].Content[0]["text"].(string); !strings.Contains(text, "](file:///var/home/dadi/Projects/x)") {
		t.Fatalf("box link not rewritten: %s", text)
	}
	states := map[string]string{}
	for _, v := range r.List() {
		if v.Status != StatusAsleep {
			t.Fatalf("%s loaded %s", v.Task, v.Status)
		}
		states[v.Task] = v.LastReport.State
	}
	want := map[string]string{
		"task/terminal/a1b2c3d4": StateDidNotFinish, "task/terminal/b1b2c3d4": StateInterrupted, "task/terminal/c1b2c3d4": StateNeeds,
		"task/browser/d1b2c3d4": StateDidNotFinish, "task/terminal/e1b2c3d4": StateDidNotFinish,
	}
	if len(states) != len(want) {
		t.Fatalf("tasks %v", states)
	}
	for task, state := range want {
		if states[task] != state {
			t.Fatalf("%s reports %q, want %q", task, states[task], state)
		}
	}
	var files []string
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && !strings.Contains(path, "/log/") {
			rel, _ := filepath.Rel(dir, path)
			files = append(files, rel)
		}
		return nil
	})
	sort.Strings(files)
	wantFiles := "browser-d1b2c3d4.json,runs/0badbad0.json.unreadable,terminal-a1b2c3d4.json,terminal-b1b2c3d4.json,terminal-c1b2c3d4.json,terminal-e1b2c3d4.json,terminal-e1b2c3d4.json.unreadable,terminal-f1b2c3d4.json.unreadable"
	if got := strings.Join(files, ","); got != wantFiles {
		t.Fatalf("files %s", got)
	}

	var again []Report
	reloaded, err := NewRunner(dir, "http://unused", testWorkspace(t), []Kit{&fakeKit{}}, func(rep Report) { again = append(again, rep) })
	if err != nil || len(again) != 0 || len(reloaded.List()) != len(want) {
		t.Fatalf("a second start: %v, %d reports, %d tasks", err, len(again), len(reloaded.List()))
	}
}

func TestATaskOfTheEarlierBrowserRunWakesOnItsTabWithANewOne(t *testing.T) {
	dir := earlierState(t)
	tabs := newFakeTabKit()
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "read it"})}}}
	reports := make(chan Report, 16)
	r, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), []Kit{&fakeKit{}, tabs}, func(rep Report) { reports <- rep })
	if err != nil {
		t.Fatal(err)
	}
	for len(reports) > 0 {
		<-reports
	}
	view, err := r.Start(BrowserKind, "agent-c", "read the statement again", Where{Tab: "t-0badf00d"})
	if err != nil {
		t.Fatal(err)
	}
	if view.ID != "d1b2c3d4" || view.Tab == "" || view.Tab == "t-0badf00d" {
		t.Fatalf("view %+v", view)
	}
	if rep := waitReport(t, reports); rep.Task != "task/browser/d1b2c3d4" || rep.Text != "read it" {
		t.Fatalf("report %+v", rep)
	}
}
