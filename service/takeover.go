package main

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/dadi-os/nas/service/helpers"
)

// taskRunner is the part of the helper runner the browser tree's hooks use.
type taskRunner interface {
	Drive(kind, resource string) bool
	List() []helpers.View
	Halt(kind, id string) (helpers.View, error)
}

// tabDriver is the browser tree's takeover hook: when Ankur drives a tab, every awake browser
// task holding it is paused and the change is announced on bus. A task on another tab of the
// same workspace keeps working.
type tabDriver struct {
	runner taskRunner
	bus    *changeBus
}

// Drive implements web.TabDriver.
func (d *tabDriver) Drive(tab string) {
	if d.runner.Drive("browser", tab) {
		d.bus.publish()
	}
}

// haltAgent halts every browser task of agent that is awake, so none is left driving the
// workspace that is about to be removed.
func (d *tabDriver) haltAgent(agent string) {
	for _, v := range d.runner.List() {
		if v.Kind != "browser" || v.Owner != agent || v.Status == helpers.StatusAsleep || v.Status == helpers.StatusStopped {
			continue
		}
		if _, err := d.runner.Halt(v.Kind, v.ID); err != nil {
			slog.Error("browser task of a removed agent was not halted", "code", CodeInternal, "task", v.Task, "agent", agent, "err", err)
		}
	}
	d.bus.publish()
}

// takeoverRoutes are the writes Ankur makes into a live terminal, with the kind of task whose
// resource each one reaches. The helpers use /terminals/{id}/exec instead, so these routes are
// his alone. Browser tabs reach the runner through tabDriver.
var takeoverRoutes = []struct{ prefix, suffix, kind string }{
	{"/terminals/", "/keys", "terminal"},
}

// takeoverResource reports which task kind and resource r writes into when it is one of
// Ankur's takeover routes.
func takeoverResource(r *http.Request) (kind, resource string, ok bool) {
	if r.Method != http.MethodPost {
		return "", "", false
	}
	for _, route := range takeoverRoutes {
		rest, found := strings.CutPrefix(r.URL.Path, route.prefix)
		if !found {
			continue
		}
		resource, found = strings.CutSuffix(rest, route.suffix)
		if found && resource != "" && !strings.Contains(resource, "/") {
			return route.kind, resource, true
		}
	}
	return "", "", false
}

// withTakeover pauses a helper, whether working, idle or asking, the first time Ankur types
// into the terminal it holds, before the input reaches the shell, and announces the change on
// bus. Every later input only counts as activity, which keeps the task awake while he drives.
func withTakeover(runner *helpers.Runner, bus *changeBus, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if kind, resource, ok := takeoverResource(r); ok && runner.Drive(kind, resource) {
			bus.publish()
		}
		next.ServeHTTP(w, r)
	})
}
