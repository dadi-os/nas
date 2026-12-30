package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFoldersAreWhatFindOffersForNothingTypedNewestFirst(t *testing.T) {
	ix := indexed("Projects/lumen/src/main.go", "Documents/", "Projects/lumen/node_modules/pkg/index.js", "Projects/.git/hooks/", ".cache/thumbs/", "Inbox/scan.pdf", "Photos/")
	ix.mu.Lock()
	got := ix.layout().folders()
	ix.mu.Unlock()
	want := []string{"Projects", "Projects/lumen", "Projects/lumen/src", "Documents", "Projects/lumen/node_modules", "Inbox", "Photos"}
	if !slices.Equal(got, want) {
		t.Errorf("folders %q, want %q", got, want)
	}
	if find := found(t, ix, findQuery{kind: "folder", limit: findLimitMax}); !slices.Equal(got, find) {
		t.Errorf("folders %q, find offers %q", got, find)
	}
}

// folderIndex is a built index of a home on disk that a test changes and tells of each change.
type folderIndex struct {
	t      *testing.T
	ix     *findIndex
	root   string
	events []FSFoldersEvent
}

func newFolderIndex(t *testing.T, paths ...string) *folderIndex {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &folderIndex{t: t, ix: newFindIndex(root, osDisk{}, runHere), root: root}
	for _, p := range paths {
		f.mkdir(p)
	}
	f.ix.folders.delay = time.Hour
	f.ix.folders.publish = func(ev FSFoldersEvent) { f.events = append(f.events, ev) }
	f.ix.walk(f.ix.top, root)
	f.ix.ready()
	return f
}

func (f *folderIndex) mkdir(rel string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.root, rel), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// saw tells the index that rel changed, as a watch does.
func (f *folderIndex) saw(rels ...string) {
	for _, rel := range rels {
		path := filepath.Join(f.root, rel)
		if node, at := f.ix.touch(path); node != nil {
			f.ix.walk(node, at)
		}
	}
}

// since is the delta from rev, which the journal has to reach.
func (f *folderIndex) since(rev int) (int, FSFolderLists) {
	f.t.Helper()
	head, delta, _ := f.ix.foldersSince(f.ix.folders.epoch, rev)
	if delta == nil {
		f.t.Fatalf("no delta since %d at rev %d", rev, head.Rev)
	}
	return head.Rev, *delta
}

func (f *folderIndex) expect(what string, since, rev int, added, removed []string) {
	f.t.Helper()
	got, delta := f.since(since)
	if got != rev || !slices.Equal(delta.Added, added) || !slices.Equal(delta.Removed, removed) || delta.Added == nil || delta.Removed == nil {
		f.t.Fatalf("%s: rev %d, added %q, removed %q; want rev %d, added %q, removed %q", what, got, delta.Added, delta.Removed, rev, added, removed)
	}
}

func TestFolderDeltasFollowCreateRenameAndRemove(t *testing.T) {
	f := newFolderIndex(t, "Documents")
	none := []string{}
	f.expect("a built index", 1, 1, none, none)

	f.mkdir("Projects/lumen/src")
	f.saw("Projects")
	f.expect("a new subtree", 1, 2, []string{"Projects", "Projects/lumen", "Projects/lumen/src"}, none)

	if err := os.Rename(filepath.Join(f.root, "Projects/lumen"), filepath.Join(f.root, "Projects/prism")); err != nil {
		t.Fatal(err)
	}
	f.saw("Projects/lumen", "Projects/prism")
	f.expect("a rename", 2, 3, []string{"Projects/prism", "Projects/prism/src"}, []string{"Projects/lumen", "Projects/lumen/src"})
	f.expect("the net of both", 1, 3, []string{"Projects", "Projects/prism", "Projects/prism/src"}, none)

	writeUnder(t, f.root, "Projects/prism/notes.md", "")
	f.mkdir("Projects/.git/hooks")
	f.saw("Projects/prism/notes.md", "Projects/.git")
	f.expect("a file and a hidden folder", 3, 3, none, none)

	f.mkdir("Inbox/scratch")
	f.saw("Inbox")
	if err := os.RemoveAll(filepath.Join(f.root, "Inbox")); err != nil {
		t.Fatal(err)
	}
	f.saw("Inbox")
	f.expect("a folder made and removed between revs", 3, 3, none, none)

	writeUnder(t, f.root, "Projects/prism/pyvenv.cfg", "")
	f.saw("Projects/prism/pyvenv.cfg")
	f.expect("a folder that turned out generated keeps its name and loses its contents", 3, 4, none, []string{"Projects/prism/src"})

	if err := os.RemoveAll(filepath.Join(f.root, "Projects")); err != nil {
		t.Fatal(err)
	}
	f.saw("Projects")
	f.expect("a removed subtree", 4, 5, none, []string{"Projects", "Projects/prism"})
	f.expect("everything since it was built", 1, 5, none, none)

	if len(f.events) != 5 || f.events[0].FSFolderLists != nil || f.events[0].From != 0 || f.events[0].Rev != 1 {
		t.Fatalf("events %+v", f.events)
	}
	for i, ev := range f.events[1:] {
		if ev.Type != "fs_folders" || ev.Epoch != f.ix.folders.epoch || ev.From != i+1 || ev.Rev != i+2 || ev.FSFolderLists == nil {
			t.Fatalf("event %d: %+v", i+1, ev)
		}
	}
	if last := f.events[4]; !slices.Equal(last.Removed, []string{"Projects", "Projects/prism"}) || len(last.Added) != 0 {
		t.Fatalf("last event %+v", last.FSFolderLists)
	}
}

func TestFolderDeltasFollowAReadOfTheWholeHome(t *testing.T) {
	f := newFolderIndex(t, "Documents/old")
	f.mkdir("Documents/new/deep")
	if err := os.Remove(filepath.Join(f.root, "Documents/old")); err != nil {
		t.Fatal(err)
	}
	f.ix.relist()
	f.expect("a relist", 1, 2, []string{"Documents/new", "Documents/new/deep"}, []string{"Documents/old"})
}

func TestFoldersFallBackToTheWholeList(t *testing.T) {
	disk := newTreeDisk("Documents/")
	ix := newFindIndex("/h", disk, runHere)
	ix.folders.delay = time.Hour
	var events []FSFoldersEvent
	ix.folders.publish = func(ev FSFoldersEvent) { events = append(events, ev) }
	ix.walk(ix.top, ix.root)
	epoch := ix.folders.epoch

	if head, delta, flat := ix.foldersSince(epoch, 0); delta != nil || flat == nil || !head.Indexing || head.Rev != 0 || len(events) != 0 {
		t.Fatalf("before it is built: %+v, delta %v, %d events", head, delta, len(events))
	}
	ix.ready()
	if len(events) != 1 || events[0].From != 0 || events[0].Rev != 1 || events[0].FSFolderLists != nil {
		t.Fatalf("built: %+v", events)
	}
	for what, c := range map[string]struct {
		epoch string
		since int
	}{"a rev from before it was built": {epoch, 0}, "another epoch": {"0000000000000000", 1}, "no epoch": {"", 1}, "no rev": {epoch, -1}, "a rev not reached yet": {epoch, 2}} {
		if head, delta, flat := ix.foldersSince(c.epoch, c.since); delta != nil || flat == nil || head.Indexing || head.Rev != 1 || head.Epoch != epoch {
			t.Errorf("%s: %+v, delta %v", what, head, delta)
		}
	}
	if _, delta, _ := ix.foldersSince(epoch, 1); delta == nil {
		t.Fatal("the current rev has no delta")
	}

	add := func(n int, prefix string) {
		for i := range n {
			disk["/h"] = append(disk["/h"], findEntry{name: fmt.Sprintf("%s%04d", prefix, i), dir: true, mtime: 1})
		}
		ix.relist()
	}
	add(findFoldersEventMax, "a")
	if _, delta, _ := ix.foldersSince(epoch, 1); delta == nil || len(delta.Added) != findFoldersEventMax {
		t.Fatalf("a batch at the bound: %v", delta)
	}
	if last := events[len(events)-1]; last.Rev != 2 || last.FSFolderLists == nil || len(last.Added) != findFoldersEventMax {
		t.Fatalf("a batch at the bound is announced without its lists: %+v", last)
	}
	add(findFoldersEventMax+1, "b")
	if _, delta, _ := ix.foldersSince(epoch, 1); delta == nil || len(delta.Added) != 2*findFoldersEventMax+1 {
		t.Fatalf("two batches: %v", delta)
	}
	if last := events[len(events)-1]; last.From != 2 || last.Rev != 3 || last.FSFolderLists != nil {
		t.Fatalf("a batch over the bound is announced with its lists: %+v", last)
	}

	add(findFoldersJournalMax, "c")
	if head, delta, flat := ix.foldersSince(epoch, 1); delta != nil || flat == nil || head.Rev != 4 {
		t.Fatalf("a rev the journal let go of: %+v, delta %v", head, delta)
	}
	if _, delta, _ := ix.foldersSince(epoch, 3); delta == nil || len(delta.Added) != findFoldersJournalMax {
		t.Fatalf("the rev the journal still reaches: %v", delta)
	}
	ix.mu.Lock()
	held := ix.folders.held
	ix.mu.Unlock()
	if held > findFoldersJournalMax {
		t.Fatalf("the journal holds %d changes", held)
	}
}

func TestFoldersRoute(t *testing.T) {
	files, mux, home := testFSEnv(t)
	type answer struct {
		Epoch    string    `json:"epoch"`
		Rev      int       `json:"rev"`
		Indexing bool      `json:"indexing"`
		Folders  *[]string `json:"folders"`
		Added    *[]string `json:"added"`
		Removed  *[]string `json:"removed"`
	}
	get := func(query string) (a answer, raw string) {
		t.Helper()
		code, body := fsCall(mux, "GET", "/fs/folders"+query, nil, "user")
		if code != 200 {
			t.Fatalf("GET /fs/folders%s: %d %s", query, code, body)
		}
		if err := json.Unmarshal(body, &a); err != nil {
			t.Fatal(err)
		}
		return a, string(body)
	}
	for _, rel := range []string{"Videos", "Photos/trip", ".config/app", "Projects/lumen/node_modules/pkg"} {
		writeUnder(t, home, rel+"/keep.txt", "")
	}
	// The oldest first; the test home comes with Inbox/Downloads.
	old := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i, rel := range []string{"Inbox/Downloads", "Inbox", "Videos", "Photos/trip", "Projects/lumen", "Projects/lumen/node_modules", "Photos", "Projects"} {
		if err := os.Chtimes(filepath.Join(home, rel), old, old.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	if a, raw := get(""); !a.Indexing || a.Rev != 0 || a.Epoch == "" || !strings.Contains(raw, `"folders":[]`) {
		t.Fatalf("an index that was never built: %s", raw)
	}
	files.index.folders.delay = time.Hour
	stop := make(chan struct{})
	defer close(stop)
	files.index.start(nil, stop)
	for built := false; !built; time.Sleep(time.Millisecond) {
		files.index.mu.Lock()
		built = files.index.built
		files.index.mu.Unlock()
	}

	full, raw := get("")
	want := []string{"Projects", "Photos", "Projects/lumen/node_modules", "Projects/lumen", "Photos/trip", "Videos", "Inbox", "Inbox/Downloads"}
	if full.Indexing || full.Rev != 1 || full.Folders == nil || !slices.Equal(*full.Folders, want) || full.Added != nil || full.Removed != nil {
		t.Fatalf("full: %s, want %q", raw, want)
	}
	since := func(rev int) string { return fmt.Sprintf("?epoch=%s&since=%d", full.Epoch, rev) }
	if a, raw := get(since(1)); a.Folders != nil || a.Rev != 1 || !strings.Contains(raw, `"added":[],"removed":[]`) {
		t.Fatalf("nothing changed: %s", raw)
	}

	if code, body := fsCall(mux, "POST", "/fs/mkdir", map[string]any{"path": filepath.Join(home, "Documents/Taxes")}, "user"); code != 200 {
		t.Fatalf("mkdir: %d %s", code, body)
	}
	fsCall(mux, "POST", "/fs/move", map[string]any{"from": filepath.Join(home, "Photos/trip"), "to": filepath.Join(home, "Photos/coast")}, "user")
	var delta answer
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if delta, raw = get(since(1)); delta.Added != nil && len(*delta.Added) == 3 || time.Now().After(deadline) {
			break
		}
	}
	if delta.Folders != nil || delta.Rev <= 1 || !slices.Equal(*delta.Added, []string{"Documents", "Documents/Taxes", "Photos/coast"}) || !slices.Equal(*delta.Removed, []string{"Photos/trip"}) {
		t.Fatalf("delta: %s", raw)
	}

	for _, query := range []string{"?epoch=other&since=1", "?since=1", since(delta.Rev + 1)} {
		if a, raw := get(query); a.Folders == nil || a.Added != nil || a.Rev != delta.Rev || len(*a.Folders) != 10 {
			t.Errorf("%s is not answered in full: %s", query, raw)
		}
	}
	for _, query := range []string{"?since=", "?since=x", "?since=-1", "?since=1.5", "?epoch=" + full.Epoch + "&since=one"} {
		if code, body := fsCall(mux, "GET", "/fs/folders"+query, nil, "user"); code != 400 || errorType(t, body) != CodeInvalidRequest {
			t.Errorf("%s: %d %s", query, code, body)
		}
	}

	// With no watch the index has not heard of this removal: the answer leaves the folder out all the same.
	if err := os.RemoveAll(filepath.Join(home, "Videos")); err != nil {
		t.Fatal(err)
	}
	if a, raw := get(""); slices.Contains(*a.Folders, "Videos") || len(*a.Folders) != 9 {
		t.Fatalf("a gone folder is offered: %s", raw)
	}
	if a, raw := get(since(delta.Rev)); a.Removed == nil || !slices.Equal(*a.Removed, []string{"Videos"}) {
		t.Fatalf("the removal it found out about is not in the next delta: %s", raw)
	}

	if err := os.Chmod(filepath.Join(home, "Projects"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(home, "Projects"), 0o755) })
	if _, err := os.Lstat(filepath.Join(home, "Projects/lumen")); err == nil {
		t.Skip("this user sees into every folder")
	}
	if a, raw := get(""); !slices.Contains(*a.Folders, "Projects") || slices.Contains(*a.Folders, "Projects/lumen") || len(*a.Folders) != 7 {
		t.Fatalf("a folder the caller may not see is offered: %s", raw)
	}
}

func TestFoldersEventsAreCoalescedAndOnlyForSchema4(t *testing.T) {
	files, mux, home := testFSEnv(t)
	bus := newChangeBus()
	files.bus = bus
	_, v4, _, unsubscribe4 := bus.subscribe(true)
	defer unsubscribe4()
	_, v3, _, unsubscribe3 := bus.subscribe(false)
	defer unsubscribe3()
	next := func(wait time.Duration) (map[string]any, string) {
		t.Helper()
		for deadline := time.After(wait); ; {
			select {
			case raw := <-v4:
				var ev map[string]any
				if err := json.Unmarshal(raw, &ev); err != nil {
					t.Fatal(err)
				}
				if ev["type"] == "fs_folders" {
					return ev, string(raw)
				}
			case <-deadline:
				return nil, ""
			}
		}
	}
	writeUnder(t, home, "Documents/keep.txt", "")
	files.index.folders.delay = 200 * time.Millisecond
	stop := make(chan struct{})
	defer close(stop)
	files.index.start(nil, stop)

	epoch := files.index.folders.epoch
	if ev, raw := next(5 * time.Second); raw != fmt.Sprintf(`{"type":"fs_folders","epoch":%q,"from":0,"rev":1}`, epoch) {
		t.Fatalf("the built index announced %v", ev)
	}
	for _, name := range []string{"Projects/lumen", "Projects/prism", "Archive"} {
		if code, body := fsCall(mux, "POST", "/fs/mkdir", map[string]any{"path": filepath.Join(home, name)}, "user"); code != 200 {
			t.Fatalf("mkdir: %d %s", code, body)
		}
	}
	want := fmt.Sprintf(`{"type":"fs_folders","epoch":%q,"from":1,"rev":2,"added":["Archive","Projects","Projects/lumen","Projects/prism"],"removed":[]}`, epoch)
	if _, raw := next(5 * time.Second); raw != want {
		t.Fatalf("three new folders announced\n%s, want\n%s", raw, want)
	}
	if ev, _ := next(400 * time.Millisecond); ev != nil {
		t.Fatalf("a second event for one burst: %v", ev)
	}

	for i := range findFoldersEventMax {
		if err := os.Mkdir(filepath.Join(home, "Inbox", fmt.Sprintf("scan-%03d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if code, body := fsCall(mux, "POST", "/fs/mkdir", map[string]any{"path": filepath.Join(home, "Inbox/last")}, "user"); code != 200 {
		t.Fatalf("mkdir: %d %s", code, body)
	}
	files.index.relist()
	if _, raw := next(5 * time.Second); raw != fmt.Sprintf(`{"type":"fs_folders","epoch":%q,"from":2,"rev":3}`, epoch) {
		t.Fatalf("a long batch announced %s", raw)
	}
	code, body := fsCall(mux, "GET", fmt.Sprintf("/fs/folders?epoch=%s&since=2", epoch), nil, "user")
	var delta foldersDelta
	if err := json.Unmarshal(body, &delta); err != nil || code != http.StatusOK || delta.Rev != 3 || len(delta.Added) != findFoldersEventMax+1 {
		t.Fatalf("the delta of the long batch: %d %v, %d added", code, err, len(delta.Added))
	}

	for {
		select {
		case raw := <-v3:
			if strings.Contains(string(raw), `"fs_folders"`) {
				t.Fatalf("a subscriber without v=4 was sent %s", raw)
			}
			continue
		default:
		}
		break
	}
}
