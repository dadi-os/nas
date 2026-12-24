package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/web"
)

func eventLines(t *testing.T, url string) (chan string, func()) {
	t.Helper()
	stream, err := http.Get(url + "/events")
	if err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 64)
	go func() {
		scanner := bufio.NewScanner(stream.Body)
		for scanner.Scan() {
			if strings.HasPrefix(scanner.Text(), "data: ") {
				lines <- strings.TrimPrefix(scanner.Text(), "data: ")
			}
		}
	}()
	return lines, func() { stream.Body.Close() }
}

func nextEvent(t *testing.T, lines chan string) map[string]any {
	t.Helper()
	select {
	case line := <-lines:
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("event %q: %v", line, err)
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("no event arrived")
		return nil
	}
}

// noProcesses is a Processes that never starts a browser: the events test only changes the tree.
type noProcesses struct{}

func (noProcesses) Start(context.Context, string, string) (web.Process, error) {
	return web.Process{}, errors.New("no browser in this test")
}
func (noProcesses) Stop(string) error { return nil }
func (noProcesses) Alive(string) bool { return false }
func (noProcesses) Running() []string { return nil }

func TestWebEventsReachSubscribersAndReconcileOnRev(t *testing.T) {
	bus := newChangeBus()
	dir := t.TempDir()
	store, err := web.Open(web.Options{Dir: dir, Profiles: web.NewDirProfiles(filepath.Join(dir, "profiles")), Sink: bus, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	cgroup := t.TempDir()
	for name, v := range map[string]string{"memory.current": "1", "memory.stat": "inactive_file 0\n", "memory.high": "max", "memory.max": "max"} {
		if err := os.WriteFile(filepath.Join(cgroup, name), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	manager, err := web.NewManager(web.ManagerConfig{Store: store, Processes: noProcesses{}, Memory: web.CgroupMemory(cgroup), Sink: bus,
		DownloadsDir: dir, SnapshotDir: dir, FaviconDir: dir, ResolveFile: func(p string) (string, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /events", bus.handleEvents)
	web.Register(mux, manager, writeError, writeJSON)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	lines, stop := eventLines(t, srv.URL)
	defer stop()
	time.Sleep(50 * time.Millisecond)

	for _, name := range []string{"one", "two", "three"} {
		if _, err := store.CreateWorkspace(web.WorkspaceCreate{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	first := nextEvent(t, lines)
	if first["type"] != web.EventWebChanged {
		t.Fatalf("event %v", first)
	}
	rev := int64(first["rev"].(float64))
	if rev < 1 || rev > 3 {
		t.Fatalf("rev %d", rev)
	}
	for rev < 3 {
		ev := nextEvent(t, lines)
		if ev["type"] != web.EventWebChanged || int64(ev["rev"].(float64)) <= rev {
			t.Fatalf("event %v after rev %d", ev, rev)
		}
		rev = int64(ev["rev"].(float64))
	}

	tree := store.Tree()
	tab, err := store.CreateTab(tree.Workspaces[0].ID, web.TabCreate{URL: "https://a.example"})
	if err != nil {
		t.Fatal(err)
	}
	if ev := nextEvent(t, lines); ev["type"] != web.EventWebChanged {
		t.Fatalf("event %v", ev)
	}
	staleClientRev := int64(0)
	title := "Title"
	if err := store.UpdateTab(tab.ID, web.TabUpdate{Title: &title}); err != nil {
		t.Fatal(err)
	}
	ev := nextEvent(t, lines)
	if ev["type"] != web.EventTabState || ev["tab"] != tab.ID || ev["title"] != title {
		t.Fatalf("event %v", ev)
	}
	if got := int64(ev["rev"].(float64)); got <= staleClientRev || got != store.Tree().Rev {
		t.Fatalf("tab_state rev %d, tree rev %d: a client behind this rev must refetch", got, store.Tree().Rev)
	}
}

func TestSlowSubscriberGetsOneWebChangedWithTheLatestRev(t *testing.T) {
	bus := newChangeBus()
	_, _, webSignals, unsubscribe := bus.subscribe(false)
	defer unsubscribe()
	for rev := int64(1); rev <= 5; rev++ {
		bus.TreeChanged(rev, time.Now())
	}
	if len(webSignals) != 1 {
		t.Fatalf("%d pending signals, want 1", len(webSignals))
	}
	if bus.webRev != 5 {
		t.Fatalf("latest rev %d", bus.webRev)
	}
}

func TestSlowSubscriberDropsWebEventsWithoutBlocking(t *testing.T) {
	bus := newChangeBus()
	_, reports, _, unsubscribe := bus.subscribe(false)
	defer unsubscribe()
	done := make(chan struct{})
	go func() {
		for i := 0; i < changesReportBuffer*2; i++ {
			bus.Publish(web.TabStateEvent{Type: web.EventTabState, Tab: "t-00000001"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Publish blocked on a slow subscriber")
	}
	if len(reports) != changesReportBuffer {
		t.Fatalf("buffered %d, want %d", len(reports), changesReportBuffer)
	}
}

func TestNonWebTabStateReachesOnlySubscribersThatOptedInToV4(t *testing.T) {
	bus := newChangeBus()
	_, old, _, unsubscribeOld := bus.subscribe(false)
	defer unsubscribeOld()
	_, current, _, unsubscribeCurrent := bus.subscribe(true)
	defer unsubscribeCurrent()
	bus.Publish(web.TabStateEvent{Type: web.EventTabState, Tab: "t-00000001", Kind: web.KindTerminal})
	bus.Publish(web.TabStateEvent{Type: web.EventTabState, Tab: "t-00000002"})
	if len(old) != 1 || len(current) != 2 {
		t.Fatalf("old subscriber got %d events, v4 subscriber %d", len(old), len(current))
	}
	if ev := string(<-old); strings.Contains(ev, "t-00000001") {
		t.Fatalf("an old client was sent a terminal tab's state: %s", ev)
	}
}

func TestPatchEventsReachOnlyV4SubscribersAndADroppedOneLeavesARevGap(t *testing.T) {
	bus := newChangeBus()
	_, old, _, unsubscribeOld := bus.subscribe(false)
	defer unsubscribeOld()
	_, current, _, unsubscribeCurrent := bus.subscribe(true)
	defer unsubscribeCurrent()
	for rev := int64(1); rev <= changesReportBuffer+10; rev++ {
		bus.Publish(&web.RemoveEvent{PatchHeader: web.PatchHeader{Type: web.EventTabRemove, Rev: rev, Part: 1, Parts: 1}, ID: "t-00000001"})
		bus.TreeChanged(rev, time.Now())
	}
	if len(old) != 0 {
		t.Fatalf("an old client was sent %d patch events", len(old))
	}
	if len(current) != changesReportBuffer {
		t.Fatalf("buffered %d, want %d", len(current), changesReportBuffer)
	}
	var last struct{ Rev int64 }
	for len(current) > 0 {
		if err := json.Unmarshal(<-current, &last); err != nil {
			t.Fatal(err)
		}
	}
	if last.Rev >= bus.webRev {
		t.Fatalf("the last patch %d is not behind web_changed %d: the loss would go unseen", last.Rev, bus.webRev)
	}
}
