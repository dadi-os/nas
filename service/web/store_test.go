package web

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type recordingSink struct {
	mu      sync.Mutex
	changed []int64
	events  []any
}

func (s *recordingSink) TreeChanged(rev int64, _ time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = append(s.changed, rev)
}

func (s *recordingSink) Publish(e any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *recordingSink) tabStates() []TabStateEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []TabStateEvent
	for _, e := range s.events {
		if ev, ok := e.(TabStateEvent); ok {
			out = append(out, ev)
		}
	}
	return out
}

type failingProfiles struct {
	Profiles
	failIDs map[string]bool
}

func (f *failingProfiles) Remove(id string) error {
	if f.failIDs[id] {
		return errors.New("disk on fire")
	}
	return f.Profiles.Remove(id)
}

type harness struct {
	*Store
	dir   string
	clock *fakeClock
	sink  *recordingSink
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return openHarness(t, t.TempDir(), &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)})
}

func openHarness(t *testing.T, dir string, clock *fakeClock) *harness {
	t.Helper()
	sink := &recordingSink{}
	s, err := Open(Options{Dir: dir, Profiles: NewDirProfiles(filepath.Join(dir, "profiles")), Sink: sink, Now: clock.now,
		TabStateInterval: 30 * time.Millisecond, FlushDelay: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{Store: s, dir: dir, clock: clock, sink: sink}
}

func (h *harness) workspace(t *testing.T, name string) Workspace {
	t.Helper()
	created, err := h.CreateWorkspace(WorkspaceCreate{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return created.Workspace
}

func (h *harness) tab(t *testing.T, ws, url string) Tab {
	t.Helper()
	tab, err := h.CreateTab(ws, TabCreate{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

func (h *harness) profileExists(id string) bool {
	_, err := os.Stat(filepath.Join(h.dir, "profiles", id))
	return err == nil
}

func tabIDs(tree Tree, ws string, pinned bool) []string {
	var ids []string
	for _, tab := range tree.Tabs {
		if tab.WorkspaceID == ws && tab.Pinned == pinned {
			ids = append(ids, tab.ID)
		}
	}
	return ids
}

func equalIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func wantCode(t *testing.T, err error, status int, code string) {
	t.Helper()
	var e Error
	if !errors.As(err, &e) || e.Status != status || e.Code != code {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
}

func TestUserAndAgentWorkspacesAreOrderedApart(t *testing.T) {
	h := newHarness(t)
	a, b, c := h.workspace(t, "a"), h.workspace(t, "b"), h.workspace(t, "c")
	agent, err := h.EnsureAgentWorkspace("finance", "finance")
	if err != nil {
		t.Fatal(err)
	}
	if a.Order != 0 || b.Order != 1 || c.Order != 2 {
		t.Fatalf("orders %d %d %d", a.Order, b.Order, c.Order)
	}
	if moved, err := h.UpdateWorkspace(c.ID, WorkspacePatch{Order: ptr(0)}); err != nil || moved.Order != 0 {
		t.Fatalf("move: %+v %v", moved, err)
	}
	var got []string
	for _, w := range h.Tree().Workspaces {
		got = append(got, w.ID)
	}
	if !equalIDs(got, []string{c.ID, a.ID, b.ID, agent}) {
		t.Fatalf("user workspaces by order, then agents: %v", got)
	}
	_, err = h.UpdateWorkspace(a.ID, WorkspacePatch{Order: ptr(5)})
	wantCode(t, err, 400, CodeInvalidRequest)
	again, err := h.EnsureAgentWorkspace("finance", "other name")
	if err != nil || again != agent {
		t.Fatalf("an agent gets one workspace: %s %v", again, err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestPinAndUnpinOrdering(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	a, b, c := h.tab(t, ws.ID, "https://a.example"), h.tab(t, ws.ID, "https://b.example"), h.tab(t, ws.ID, "https://c.example")
	for _, id := range []string{c.ID, a.ID} {
		if _, err := h.PatchTab(id, TabPatch{Pinned: ptr(true)}); err != nil {
			t.Fatal(err)
		}
	}
	tree := h.Tree()
	if got := tabIDs(tree, ws.ID, true); !equalIDs(got, []string{c.ID, a.ID}) {
		t.Fatalf("pinned %v, want c then a", got)
	}
	if got := tabIDs(tree, ws.ID, false); !equalIDs(got, []string{b.ID}) {
		t.Fatalf("unpinned %v", got)
	}
	if tree.Tabs[0].Pinned != true || tree.Tabs[2].Pinned != false {
		t.Fatal("pinned tabs must sort first")
	}
	if tree.Tabs[0].ExpiresAt != nil || tree.Tabs[2].ExpiresAt == nil {
		t.Fatal("pinned tabs have no expires_at, unpinned ones do")
	}

	h.clock.advance(10 * time.Hour)
	patched, err := h.PatchTab(c.ID, TabPatch{Pinned: ptr(false)})
	if err != nil || patched.Reopened {
		t.Fatalf("unpin: %+v %v", patched, err)
	}
	if !patched.Tab.LastUsedAt.Equal(h.clock.now()) {
		t.Fatal("unpinning must restart the 36 hours")
	}
	if got := tabIDs(h.Tree(), ws.ID, false); !equalIDs(got, []string{c.ID, b.ID}) {
		t.Fatalf("unpinned %v, want c first", got)
	}

	if _, err := h.PatchTab(b.ID, TabPatch{After: ptr("")}); err != nil {
		t.Fatal(err)
	}
	if got := tabIDs(h.Tree(), ws.ID, false); !equalIDs(got, []string{b.ID, c.ID}) {
		t.Fatalf("after reorder %v", got)
	}
	_, err = h.PatchTab(b.ID, TabPatch{After: ptr(a.ID)})
	wantCode(t, err, 400, CodeInvalidRequest)
	_, err = h.PatchTab(b.ID, TabPatch{After: ptr(b.ID)})
	wantCode(t, err, 400, CodeInvalidRequest)
	_, err = h.PatchTab(b.ID, TabPatch{})
	wantCode(t, err, 400, CodeInvalidRequest)
}

func TestNoOpPatchDoesNotBumpRev(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	tab := h.tab(t, ws.ID, "https://a.example")
	rev := h.Tree().Rev
	if _, err := h.PatchTab(tab.ID, TabPatch{Pinned: ptr(false), WorkspaceID: &ws.ID}); err != nil {
		t.Fatal(err)
	}
	if h.Tree().Rev != rev {
		t.Fatal("a patch that changes nothing must not commit")
	}
}

func TestMovingATabReopensItUnderANewID(t *testing.T) {
	h := newHarness(t)
	one, two := h.workspace(t, "one"), h.workspace(t, "two")
	keep := h.tab(t, one.ID, "https://keep.example")
	moving := h.tab(t, one.ID, "https://moving.example")
	if _, err := h.PatchTab(moving.ID, TabPatch{Pinned: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	h.clock.advance(time.Hour)
	patched, err := h.PatchTab(moving.ID, TabPatch{WorkspaceID: &two.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !patched.Reopened || patched.PreviousID != moving.ID || patched.Tab.ID == moving.ID || patched.Tab.WorkspaceID != two.ID {
		t.Fatalf("patched %+v", patched)
	}
	if !patched.Tab.Pinned || patched.Tab.URL != moving.URL || patched.Tab.SnapshotVersion != 0 {
		t.Fatalf("reopened tab %+v", patched.Tab)
	}
	tree := h.Tree()
	if len(tree.Tabs) != 2 {
		t.Fatalf("tabs %+v", tree.Tabs)
	}
	if _, err := h.Tab(moving.ID); err == nil {
		t.Fatal("old tab id must be gone")
	}
	if got := tabIDs(tree, one.ID, false); !equalIDs(got, []string{keep.ID}) || tree.Tabs[0].Order != 0 {
		t.Fatalf("source tabs %v", got)
	}
	_, err = h.PatchTab(keep.ID, TabPatch{WorkspaceID: ptr("w-deadbeef")})
	wantCode(t, err, 404, CodeNotFound)
}

func TestDeleteWorkspaceRemovesTabsAndProfile(t *testing.T) {
	h := newHarness(t)
	ws, other := h.workspace(t, "w"), h.workspace(t, "other")
	h.tab(t, ws.ID, "https://a.example")
	h.tab(t, other.ID, "https://b.example")
	if !h.profileExists(ws.ID) || !h.profileExists(other.ID) {
		t.Fatal("creating a workspace must allocate its profile folder")
	}
	cookies := filepath.Join(h.dir, "profiles", ws.ID, "Cookies")
	if err := os.WriteFile(cookies, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.DeleteWorkspace(ws.ID); err != nil {
		t.Fatal(err)
	}
	if h.profileExists(ws.ID) || !h.profileExists(other.ID) {
		t.Fatal("deleting a workspace removes its profile folder and only that one")
	}
	tree := h.Tree()
	if len(tree.Workspaces) != 1 || len(tree.Tabs) != 1 || tree.Tabs[0].WorkspaceID != other.ID {
		t.Fatalf("tree %+v", tree)
	}
	wantCode(t, deleteErr(h.DeleteWorkspace(ws.ID)), 404, CodeNotFound)
}

func TestDeleteCommitsBeforeRemovingFoldersAndAFolderLeftBehindIsSweptAtStart(t *testing.T) {
	dir := t.TempDir()
	sink := &recordingSink{}
	profiles := &failingProfiles{Profiles: NewDirProfiles(filepath.Join(dir, "profiles")), failIDs: map[string]bool{}}
	clock := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	s, err := Open(Options{Dir: dir, Profiles: profiles, Sink: sink, Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.CreateWorkspace(WorkspaceCreate{Name: "b", URL: "https://b.example"})
	profiles.failIDs[b.Workspace.ID] = true
	_, err = s.DeleteWorkspace(b.Workspace.ID)
	wantCode(t, err, 500, CodeInternal)
	tree := s.Tree()
	if len(tree.Workspaces) != 0 || len(tree.Tabs) != 0 {
		t.Fatalf("the tree change is one commit and must not be half done: %+v", tree)
	}
	if _, err := os.Stat(filepath.Join(dir, "profiles", b.Workspace.ID)); err != nil {
		t.Fatal("the folder that could not be removed stays for the next start")
	}
	if ev := sink.events[len(sink.events)-1].(WebDeletedEvent); ev.Kind != "workspace" {
		t.Fatalf("a delete that left a folder behind is still announced: %+v", ev)
	}
	profiles.failIDs = map[string]bool{}
	gone, err := s.RemoveOrphanProfiles()
	if err != nil || len(gone) != 1 || gone[0] != b.Workspace.ID {
		t.Fatalf("orphans %v %v", gone, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "profiles", b.Workspace.ID)); !os.IsNotExist(err) {
		t.Fatal("the orphan folder must be removed")
	}
}

func TestOrphanScanTouchesOnlyUnownedWorkspaceFolders(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "kept")
	root := filepath.Join(h.dir, "profiles")
	for _, name := range []string{"w-0badf00d", "notes", "g-0badf00d", "w-xyz"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	gone, err := h.RemoveOrphanProfiles()
	if err != nil || len(gone) != 1 || gone[0] != "w-0badf00d" {
		t.Fatalf("orphans %v %v", gone, err)
	}
	for _, name := range []string{ws.ID, "notes", "g-0badf00d", "w-xyz"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatalf("%s must stay: %v", name, err)
		}
	}
}

func TestDeleteDoesNotHoldTheStoreLockWhileAProcessIsStopped(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	h.tab(t, ws.ID, "https://a.example")
	entered, release := make(chan struct{}), make(chan struct{})
	h.SetWorkspaceStopper(func(string, []string) error {
		close(entered)
		<-release
		return nil
	})
	done := make(chan error, 1)
	go func() { _, err := h.DeleteWorkspace(ws.ID); done <- err }()
	<-entered
	treeRead := make(chan struct{})
	go func() { h.Tree(); close(treeRead) }()
	select {
	case <-treeRead:
	case <-time.After(2 * time.Second):
		t.Fatal("the store is locked while a Chromium is being killed")
	}
	_, err := h.CreateTab(ws.ID, TabCreate{URL: "https://b.example"})
	wantCode(t, err, 409, CodeBusy)
	if !h.Deleting(ws.ID) {
		t.Fatal("a workspace being deleted says so")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if h.Deleting(ws.ID) {
		t.Fatal("the mark is cleared when the delete ends")
	}
}

func TestWorkspaceStaysWhenItsLastTabGoes(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	tab := h.tab(t, ws.ID, "https://a.example")
	if err := h.DeleteTab(tab.ID); err != nil {
		t.Fatal(err)
	}
	tree := h.Tree()
	if len(tree.Workspaces) != 1 || len(tree.Tabs) != 0 || !h.profileExists(ws.ID) {
		t.Fatalf("an empty workspace stays: %+v", tree)
	}
}

func TestExpiryRemovesOnlyIdleUnpinnedTabs(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	old, pinned, held, fresh := h.tab(t, ws.ID, "https://old.example"), h.tab(t, ws.ID, "https://pinned.example"),
		h.tab(t, ws.ID, "https://held.example"), h.tab(t, ws.ID, "https://fresh.example")
	h.PatchTab(pinned.ID, TabPatch{Pinned: ptr(true)})
	h.SetDriving(held.ID, &Driving{Task: "task/browser/2"})
	h.clock.advance(35 * time.Hour)
	if err := h.UpdateTab(fresh.ID, TabUpdate{Activity: true}); err != nil {
		t.Fatal(err)
	}
	if gone, err := h.Sweep(); err != nil || len(gone) != 0 {
		t.Fatalf("nothing is 36 hours idle yet: %v %v", gone, err)
	}
	h.clock.advance(2 * time.Hour)
	rev := h.Tree().Rev
	gone, err := h.Sweep()
	if err != nil || !equalIDs(gone, []string{old.ID}) {
		t.Fatalf("swept %v %v, want only the idle unpinned tab", gone, err)
	}
	tree := h.Tree()
	if tree.Rev != rev+1 || len(tree.Tabs) != 3 || len(tree.Workspaces) != 1 {
		t.Fatalf("tree after sweep %+v", tree)
	}
	h.clock.advance(100 * time.Hour)
	if err := h.SetDriving(held.ID, nil); err != nil {
		t.Fatal(err)
	}
	gone, _ = h.Sweep()
	if len(gone) != 2 {
		t.Fatalf("swept %v, want the released and the fresh tab", gone)
	}
	tree = h.Tree()
	if len(tree.Tabs) != 1 || tree.Tabs[0].ID != pinned.ID || len(tree.Workspaces) != 1 {
		t.Fatalf("a pinned tab and the workspace must survive: %+v", tree)
	}
}

func TestRevOnlyIncreasesAndOnlyStructureBumpsIt(t *testing.T) {
	h := newHarness(t)
	last := h.Tree().Rev
	step := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if rev := h.Tree().Rev; rev != last+1 {
			t.Fatalf("%s: rev %d, want %d", what, rev, last+1)
		}
		last++
	}
	ws, err := h.CreateWorkspace(WorkspaceCreate{Name: "w", URL: "https://a.example"})
	step("create workspace", err)
	_, err = h.PatchTab(ws.Tab.ID, TabPatch{Pinned: ptr(true)})
	step("pin", err)
	step("rename", func() error {
		_, err := h.UpdateWorkspace(ws.Workspace.ID, WorkspacePatch{Name: ptr("renamed")})
		return err
	}())
	if err := h.UpdateTab(ws.Tab.ID, TabUpdate{Loading: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if h.Tree().Rev != last {
		t.Fatal("tab state changes must not bump rev")
	}
	if _, err := h.CreateWorkspace(WorkspaceCreate{Name: ""}); err == nil || h.Tree().Rev != last {
		t.Fatal("a rejected change must not bump rev")
	}
	step("delete", h.DeleteTab(ws.Tab.ID))
	h.mu.Lock()
	published := append([]int64{}, h.sink.changed...)
	h.mu.Unlock()
	for i := 1; i < len(published); i++ {
		if published[i] != published[i-1]+1 {
			t.Fatalf("published revs %v", published)
		}
	}
}

func TestPersistenceRoundTripKeepsRevAndTabs(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	ws := h.workspace(t, "Math")
	tab := h.tab(t, ws.ID, "https://a.example")
	live := TabLive
	if err := h.UpdateTab(tab.ID, TabUpdate{State: &live, Loading: ptr(true), Title: ptr("A")}); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	want := h.Tree()

	again := openHarness(t, dir, clock)
	got := again.Tree()
	if got.Rev != want.Rev || len(got.Workspaces) != 1 || len(got.Tabs) != 1 {
		t.Fatalf("reloaded %+v, want %+v", got, want)
	}
	if got.Tabs[0].State != TabFrozen || got.Tabs[0].Loading || got.Tabs[0].Title != "A" {
		t.Fatalf("a tab that was live when Nas stopped loads frozen: %+v", got.Tabs[0])
	}
	if _, err := again.CreateWorkspace(WorkspaceCreate{Name: "next"}); err != nil || again.Tree().Rev != want.Rev+1 {
		t.Fatalf("rev must continue after a restart: %v", err)
	}
}

func TestDebouncedStateWriteReachesDisk(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	ws := h.workspace(t, "w")
	tab := h.tab(t, ws.ID, "https://a.example")
	if err := h.UpdateTab(tab.ID, TabUpdate{Title: ptr("later")}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		tree, _, err := readTree(filepath.Join(dir, "tree.json"))
		if err == nil && tree.Tabs[0].Title == "later" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("tab title never reached tree.json")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDamagedTreeFileIsRejected(t *testing.T) {
	good := `{"schema":2,"rev":3,` +
		`"workspaces":[{"id":"w-00000001","name":"W","order":0,"created_at":"2026-12-16T12:00:00Z"}],"favorites":[],"tabs":[]}`
	cases := map[string]string{
		"not json":            `{"schema":2,"rev":`,
		"wrong schema":        `{"schema":4,"rev":0,"workspaces":[],"tabs":[]}`,
		"unknown field":       `{"schema":2,"rev":0,"workspaces":[],"tabs":[],"extra":1}`,
		"groups in schema 2":  `{"schema":2,"rev":0,"groups":[],"workspaces":[],"tabs":[]}`,
		"dangling workspace":  `{"schema":2,"rev":0,"workspaces":[],"tabs":[{"id":"t-00000001","workspace_id":"w-00000009","state":"frozen","created_by":"user"}]}`,
		"duplicate order":     `{"schema":2,"rev":0,"workspaces":[{"id":"w-00000001","name":"A","order":0,"created_at":"2026-12-16T12:00:00Z"},{"id":"w-00000002","name":"B","order":0,"created_at":"2026-12-16T12:00:00Z"}],"tabs":[]}`,
		"path in id":          `{"schema":2,"rev":0,"workspaces":[{"id":"w-../../etc","name":"W","order":0,"created_at":"2026-12-16T12:00:00Z"}],"tabs":[]}`,
		"empty name":          `{"schema":2,"rev":0,"workspaces":[{"id":"w-00000001","name":" ","order":0,"created_at":"2026-12-16T12:00:00Z"}],"tabs":[]}`,
		"live without owner":  `{"schema":2,"rev":0,"workspaces":[{"id":"w-00000001","name":"W","live":true,"order":0,"created_at":"2026-12-16T12:00:00Z"}],"tabs":[]}`,
		"owner without agent": `{"schema":2,"rev":0,"workspaces":[{"id":"w-00000001","name":"W","owner":{"kind":"agent","agent_id":""},"order":0,"created_at":"2026-12-16T12:00:00Z"}],"tabs":[]}`,
		"one agent twice":     `{"schema":2,"rev":0,"workspaces":[{"id":"w-00000001","name":"A","owner":{"kind":"agent","agent_id":"x"},"order":0,"created_at":"2026-12-16T12:00:00Z"},{"id":"w-00000002","name":"B","owner":{"kind":"agent","agent_id":"x"},"order":1,"created_at":"2026-12-16T12:00:00Z"}],"tabs":[]}`,
		"bad tab state":       good[:len(good)-len(`"tabs":[]}`)] + `"tabs":[{"id":"t-00000001","workspace_id":"w-00000001","state":"asleep","created_by":"user"}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "tree.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			clock := &fakeClock{t: time.Now()}
			_, err := Open(Options{Dir: dir, Profiles: NewDirProfiles(filepath.Join(dir, "profiles")), Sink: &recordingSink{}, Now: clock.now})
			if err == nil {
				t.Fatal("Open accepted a damaged tree file")
			}
		})
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "tree.json"), []byte(good), 0o600)
	clock := &fakeClock{t: time.Now()}
	if _, err := Open(Options{Dir: dir, Profiles: NewDirProfiles(filepath.Join(dir, "profiles")), Sink: &recordingSink{}, Now: clock.now}); err != nil {
		t.Fatalf("the control file must load: %v", err)
	}
}

func TestOpenRequiresItsInputs(t *testing.T) {
	if _, err := Open(Options{Dir: t.TempDir()}); err == nil {
		t.Fatal("Open must refuse missing profiles, sink and clock")
	}
}

func TestFailedWriteLeavesTheTreeAsItWas(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	rev := h.Tree().Rev
	if err := os.Chmod(h.dir, 0o500); err != nil {
		t.Skip("cannot make the directory read-only")
	}
	defer os.Chmod(h.dir, 0o700)
	if f, err := os.CreateTemp(h.dir, "probe"); err == nil {
		f.Close()
		t.Skip("directory permissions are not enforced here")
	}
	_, err := h.CreateTab(ws.ID, TabCreate{URL: "https://a.example"})
	wantCode(t, err, http.StatusInternalServerError, CodeInternal)
	if tree := h.Tree(); tree.Rev != rev || len(tree.Tabs) != 0 {
		t.Fatalf("tree changed despite the failed write: %+v", tree)
	}
}

func TestTabStateEventsAreThrottledAndCarryRev(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	tab := h.tab(t, ws.ID, "https://a.example")
	for i, title := range []string{"one", "two", "three"} {
		if err := h.UpdateTab(tab.ID, TabUpdate{Title: ptr(title), Loading: ptr(i < 2)}); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.sink.tabStates(); len(got) != 1 || got[0].Title != "one" || got[0].Rev != h.Tree().Rev {
		t.Fatalf("first state goes out at once with the tree rev: %+v", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(h.sink.tabStates()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the trailing state never came")
		}
		time.Sleep(5 * time.Millisecond)
	}
	got := h.sink.tabStates()
	if len(got) != 2 || got[1].Title != "three" || got[1].Loading {
		t.Fatalf("the latest state wins: %+v", got)
	}
}

func TestTabStateRevGapTellsAClientItMissedAChange(t *testing.T) {
	h := newHarness(t)
	ws := h.workspace(t, "w")
	tab := h.tab(t, ws.ID, "https://a.example")
	clientRev := h.Tree().Rev
	h.workspace(t, "created while the client was away")
	if err := h.UpdateTab(tab.ID, TabUpdate{Title: ptr("x")}); err != nil {
		t.Fatal(err)
	}
	ev := h.sink.tabStates()[0]
	if ev.Rev <= clientRev {
		t.Fatalf("tab_state rev %d must exceed the client's %d so it refetches", ev.Rev, clientRev)
	}
	if h.Tree().Rev != ev.Rev {
		t.Fatalf("the refetched tree is at %d, the event said %d", h.Tree().Rev, ev.Rev)
	}
}

func TestUpdateTabValidates(t *testing.T) {
	h := newHarness(t)
	bad := TabState("asleep")
	wantCode(t, h.UpdateTab("t-00000000", TabUpdate{State: &bad}), 400, CodeInvalidRequest)
	wantCode(t, h.UpdateTab("t-00000000", TabUpdate{}), 404, CodeNotFound)
}

func deleteErr(_ int, err error) error { return err }

func TestLegacyTreeWithGroupsIsFlattenedOnce(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"schema":1,"rev":7,` +
		`"groups":[{"id":"g-00000001","name":"School","order":0},{"id":"g-00000002","name":"Agents","order":1}],` +
		`"workspaces":[` +
		`{"id":"w-00000001","group_id":"g-00000002","name":"finance","order":0,"created_at":"2026-12-16T12:00:00Z"},` +
		`{"id":"w-00000002","group_id":"g-00000001","name":"Math","order":0,"created_at":"2026-12-16T12:00:00Z"},` +
		`{"id":"w-00000003","group_id":null,"name":"Personal","order":0,"created_at":"2026-12-16T12:00:00Z"}],` +
		`"favorites":[],"tabs":[{"id":"t-00000001","workspace_id":"w-00000001","state":"frozen","created_by":"user","order":0,"pinned":false,"favorite":false}]}`
	if err := os.WriteFile(filepath.Join(dir, "tree.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	clock := &fakeClock{t: time.Now()}
	s, err := Open(Options{Dir: dir, Profiles: NewDirProfiles(filepath.Join(dir, "profiles")), Sink: sink, Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	tree := s.Tree()
	var names []string
	for _, w := range tree.Workspaces {
		names = append(names, w.Name)
	}
	if got := strings.Join(names, ","); got != "Personal,Math,finance" || tree.Rev != 8 || len(tree.Tabs) != 1 {
		t.Fatalf("flattened tree %s rev %d tabs %d", got, tree.Rev, len(tree.Tabs))
	}
	if kept, err := os.ReadFile(filepath.Join(dir, legacyBackupName(legacySchemaVersion))); err != nil || string(kept) != legacy {
		t.Fatalf("the schema 1 file is kept untouched for a rollback: %v", err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "tree.json"))
	if !strings.Contains(string(raw), `"schema": 3`) || strings.Contains(string(raw), "group") {
		t.Fatalf("the file is rewritten as schema 3 right away: %s", raw)
	}
	adopted, already, missing, err := s.AdoptAgentOwners(map[string]string{"finance": "w-00000001", "ghost": "w-00000099"})
	if err != nil || adopted != 1 || already != 0 || missing != 1 {
		t.Fatalf("adopt %d %d %d %v", adopted, already, missing, err)
	}
	rev := s.Tree().Rev
	adopted, already, _, err = s.AdoptAgentOwners(map[string]string{"finance": "w-00000001"})
	if err != nil || adopted != 0 || already != 1 || s.Tree().Rev != rev {
		t.Fatalf("a second adoption changes nothing: %d %d %v", adopted, already, err)
	}
	if id, ok := s.AgentWorkspace("finance"); !ok || id != "w-00000001" {
		t.Fatalf("owner lookup: %s %v", id, ok)
	}
}

func TestAgentWorkspaceLivenessFollowsTabsAndTasks(t *testing.T) {
	h := newHarness(t)
	ws, err := h.EnsureAgentWorkspace("finance", "finance")
	if err != nil {
		t.Fatal(err)
	}
	user := h.workspace(t, "mine")
	live := func() bool {
		t.Helper()
		for _, w := range h.Tree().Workspaces {
			if w.ID == user.ID && w.Live != nil {
				t.Fatal("a user workspace has no live field")
			}
			if w.ID == ws {
				return *w.Live
			}
		}
		t.Fatal("workspace missing")
		return false
	}
	if live() {
		t.Fatal("a new agent workspace with no tab is not live")
	}
	tab, err := h.CreateTabBy(ws, TabCreate{URL: "https://a.example"}, "agent:finance")
	if err != nil || !live() {
		t.Fatalf("a tab makes it live: %v", err)
	}
	if err := h.DeleteTab(tab.ID); err != nil || live() {
		t.Fatalf("closing the last tab lets it go: %v", err)
	}
}

func TestRemoveAgentWorkspaceDeletesTabsAndProfileAndIsIdempotent(t *testing.T) {
	h := newHarness(t)
	ws, _ := h.EnsureAgentWorkspace("finance", "finance")
	h.tab(t, ws, "https://a.example")
	out, err := h.RemoveAgentWorkspace("finance")
	if err != nil || !out.Removed || out.WorkspaceID != ws || h.profileExists(ws) || len(h.Tree().Tabs) != 0 || len(h.Tree().Workspaces) != 0 {
		t.Fatalf("%+v %v", out, err)
	}
	if out, err = h.RemoveAgentWorkspace("finance"); err != nil || out.Removed {
		t.Fatalf("a second removal is a no-op: %+v %v", out, err)
	}
}

func TestTheSchema1BackupIsNeverOverwritten(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tree.json")
	os.WriteFile(path, []byte("first"), 0o600)
	if _, err := backupLegacyTree(path, legacySchemaVersion); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte("second"), 0o600)
	if _, err := backupLegacyTree(path, legacySchemaVersion); err != nil {
		t.Fatal(err)
	}
	if kept, _ := os.ReadFile(filepath.Join(dir, legacyBackupName(legacySchemaVersion))); string(kept) != "first" {
		t.Fatalf("backup was replaced: %q", kept)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func TestASchema2TreeIsUpgradedKeepingItsBackup(t *testing.T) {
	dir := t.TempDir()
	old := `{"schema":2,"rev":7,"workspaces":[{"id":"w-11111111","name":"W","order":0,"created_at":"2026-12-01T09:00:00Z"}],"favorites":[],"tabs":[
 {"id":"t-a0000001","workspace_id":"w-11111111","order":0,"pinned":false,"favorite":false,"where":"box","state":"frozen","loading":false,"url":"https://a.example/","title":"A","snapshot_version":0,"can_back":false,"can_forward":false,"created_by":"user","created_at":"2026-12-01T09:00:00Z","last_active_at":"2026-12-16T11:30:00Z","user_touched_at":"2026-12-16T11:31:00Z","attached":[{"task":"task/browser/1","status":"asleep"}]}]}`
	if err := os.WriteFile(filepath.Join(dir, "tree.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	h := openHarness(t, dir, &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)})
	tabs := h.Tree().Tabs
	if len(tabs) != 1 || !tabs[0].LastUsedAt.Equal(time.Date(2026, 12, 16, 11, 30, 0, 0, time.UTC)) {
		t.Fatalf("tabs %+v", tabs)
	}
	if kept, _ := os.ReadFile(filepath.Join(dir, legacyBackupName(agentTabSchemaVersion))); string(kept) != old {
		t.Fatalf("the schema 2 file must be kept: %q", kept)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "tree.json")); !strings.Contains(string(raw), `"schema": 3`) || strings.Contains(string(raw), "attached") {
		t.Fatalf("tree.json was not rewritten: %s", raw)
	}
}

func TestAgentTabsAreDroppedWhenTheTreeOpens(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	h := openHarness(t, dir, clock)
	ws, err := h.CreateWorkspace(WorkspaceCreate{Name: "W"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.CreateTabBy(ws.Workspace.ID, TabCreate{URL: "https://a.example/"}, "agent:x"); err != nil {
		t.Fatal(err)
	}
	user, err := h.CreateTab(ws.Workspace.ID, TabCreate{URL: "https://b.example/"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	again := openHarness(t, dir, clock)
	tabs := again.Tree().Tabs
	if len(tabs) != 1 || tabs[0].ID != user.ID {
		t.Fatalf("only the user's tab comes back: %+v", tabs)
	}
}
