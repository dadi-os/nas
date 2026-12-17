package main

import (
	"strings"

	"github.com/dadi-os/nas/service/helpers"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTakeoverResourceNamesOnlyAnkursWrites(t *testing.T) {
	cases := []struct {
		method, path, kind, resource string
		ok                           bool
	}{
		{http.MethodPost, "/terminals/t7/keys", "terminal", "t7", true},
		{http.MethodPost, "/terminals/t7/exec", "", "", false},
		{http.MethodGet, "/terminals/t7/keys", "", "", false},
		{http.MethodPost, "/terminals//keys", "", "", false},
		{http.MethodPost, "/terminals/t7/x/keys", "", "", false},
		{http.MethodPost, "/browsers/3/input", "", "", false},
		{http.MethodPost, "/tasks/terminal/ab12/steer", "", "", false},
	}
	for _, c := range cases {
		kind, resource, ok := takeoverResource(httptest.NewRequest(c.method, c.path, nil))
		if kind != c.kind || resource != c.resource || ok != c.ok {
			t.Errorf("%s %s = %q %q %v, want %q %q %v", c.method, c.path, kind, resource, ok, c.kind, c.resource, c.ok)
		}
	}
}

type fakeRunner struct {
	tasks  []helpers.View
	halted []string
}

func (f *fakeRunner) Drive(string, string) bool { return false }
func (f *fakeRunner) List() []helpers.View      { return f.tasks }
func (f *fakeRunner) Halt(kind, id string) (helpers.View, error) {
	f.halted = append(f.halted, kind+"/"+id)
	return helpers.View{}, nil
}

func TestHaltAgentHaltsOnlyThatAgentsAwakeBrowserTasks(t *testing.T) {
	runner := &fakeRunner{tasks: []helpers.View{
		{Kind: "browser", ID: "1", Owner: "agent-a", Status: helpers.StatusWorking},
		{Kind: "browser", ID: "2", Owner: "agent-a", Status: helpers.StatusIdle},
		{Kind: "browser", ID: "3", Owner: "agent-a", Status: helpers.StatusAsleep},
		{Kind: "browser", ID: "4", Owner: "agent-a", Status: helpers.StatusStopped},
		{Kind: "browser", ID: "5", Owner: "agent-b", Status: helpers.StatusWorking},
		{Kind: "terminal", ID: "6", Owner: "agent-a", Status: helpers.StatusWorking},
	}}
	(&tabDriver{runner: runner, bus: newChangeBus()}).haltAgent("agent-a")
	if got := strings.Join(runner.halted, ","); got != "browser/1,browser/2" {
		t.Fatalf("halted %q: only the agent's awake browser tasks stop", got)
	}
}
