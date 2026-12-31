package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// treeDisk is a findDisk held in memory: what each folder holds. The newest path is the first given.
type treeDisk map[string][]findEntry

// newTreeDisk makes a disk of paths under /h, a folder where a path ends in a slash and wherever one
// is named above another.
func newTreeDisk(paths ...string) treeDisk {
	d := treeDisk{}
	made := map[string]bool{}
	for i, p := range paths {
		dir := strings.HasSuffix(p, "/")
		for at := "/h/" + strings.TrimSuffix(p, "/"); at != "/h" && !made[at]; at, dir = filepath.Dir(at), true {
			made[at] = true
			d[filepath.Dir(at)] = append(d[filepath.Dir(at)], findEntry{name: filepath.Base(at), dir: dir, mtime: int64(len(paths) - i)})
		}
	}
	return d
}

func (d treeDisk) stat(p string) (findEntry, error) {
	return findEntry{name: filepath.Base(p), dir: true, mtime: 1}, nil
}

func (d treeDisk) list(p string) ([]findEntry, error) { return d[p], nil }

func runHere(fn func() error) error { return fn() }

func indexed(paths ...string) *findIndex {
	ix := newFindIndex("/h", newTreeDisk(paths...), runHere)
	ix.walk(ix.top, ix.root)
	return ix
}

func found(t *testing.T, ix *findIndex, q findQuery) []string {
	t.Helper()
	if q.limit == 0 {
		q.limit = 100
	}
	ix.mu.Lock()
	flat := ix.layout()
	ix.mu.Unlock()
	hits, _, ok, err := flat.search(context.Background(), q)
	if err != nil || !ok {
		t.Fatalf("search %q: ok %v, %v", q.text, ok, err)
	}
	paths := []string{}
	for _, hit := range hits {
		paths = append(paths, hit.entry.path())
	}
	return paths
}

func TestFindRanks(t *testing.T) {
	for _, c := range []struct {
		name, query string
		paths, want []string
	}{
		{"whole, stem, prefix, word, inside", "card",
			[]string{"a/discard.ts", "a/myCard.ts", "a/red-card.ts", "a/cards.ts", "a/Card.tsx", "a/card"},
			[]string{"a/card", "a/Card.tsx", "a/cards.ts", "a/myCard.ts", "a/red-card.ts", "a/discard.ts"}},
		{"a folder before a file, then the shallower", "notes",
			[]string{"x/y/notes/", "notes", "z/notes/"},
			[]string{"z/notes", "x/y/notes", "notes"}},
		{"the newer of two alike", "notes",
			[]string{"b/notes/", "a/notes/"},
			[]string{"b/notes", "a/notes"}},
		{"what sits inside a match comes after every name", "resume",
			[]string{"Documents/Resume/main.tex", "Inbox/old resumed.txt"},
			[]string{"Documents/Resume", "Inbox/old resumed.txt", "Documents/Resume/main.tex"}},
		{"words in any order, one in a folder above", "tracker resume",
			[]string{"Documents/Resume/applications/2027/TRACKER.md", "Inbox/tracker.json"},
			[]string{"Documents/Resume/applications/2027/TRACKER.md"}},
		{"a typed path goes segment by segment", "Doc/res",
			[]string{"Documents/Resume/a/b/resume.pdf", "Inbox/resume.pdf"},
			[]string{"Documents/Resume", "Documents/Resume/a/b/resume.pdf"}},
		{"a path with a space in it", "My Work/no",
			[]string{"My Work/notes.md", "Work/no.md"},
			[]string{"My Work/notes.md"}},
		{"a path ending in a slash lists inside", "Documents/",
			[]string{"Documents/a.txt"},
			[]string{"Documents/a.txt"}},
		{"a name with spaces as typed", "cse 335",
			[]string{"335/cse", "School/CSE 335/"},
			[]string{"School/CSE 335", "335/cse"}},
		{"accents and case fold", "resume",
			[]string{"Résumé.pdf", "Re\u0301sume\u0301.txt"},
			[]string{"Résumé.pdf", "Re\u0301sume\u0301.txt"}},
		{"spelled out only when little else matches", "rsm",
			[]string{"hours.md", "Resume/"},
			[]string{"Resume", "hours.md"}},
		{"hidden names only for a dot", "env",
			[]string{".env", "env.ts"},
			[]string{"env.ts"}},
		{"a dot asks for hidden names", ".env",
			[]string{".env", "a.env.ts"},
			[]string{".env", "a.env.ts"}},
		{"nothing", "zzz", []string{"a"}, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := found(t, indexed(c.paths...), findQuery{text: c.query}); !slices.Equal(got, c.want) {
				t.Errorf("%q gives %q, want %q", c.query, got, c.want)
			}
		})
	}
}

func TestFindScope(t *testing.T) {
	ix := indexed("src/lib/cards-old.ts", "docs/card.md", "src/z.ts", "docs/card/")
	for _, c := range []struct {
		name string
		q    findQuery
		want []string
	}{
		{"near comes first, even matching worse", findQuery{text: "card", near: "src"}, []string{"src/lib/cards-old.ts", "docs/card", "docs/card.md"}},
		{"near's own path is no match", findQuery{text: "src", near: "src"}, []string{"src", "src/lib", "src/z.ts", "src/lib/cards-old.ts"}},
		{"cwd is all there is", findQuery{text: "card", cwd: "docs"}, []string{"docs/card", "docs/card.md"}},
		{"cwd's own path is no match", findQuery{text: "docs", cwd: "docs"}, []string{}},
		{"folders", findQuery{text: "card", kind: "folder"}, []string{"docs/card"}},
		{"files", findQuery{text: "card", kind: "file"}, []string{"docs/card.md", "src/lib/cards-old.ts"}},
		{"the newest for nothing typed", findQuery{kind: "file"}, []string{"src/lib/cards-old.ts", "docs/card.md", "src/z.ts"}},
		{"a page", findQuery{text: "card", offset: 1, limit: 1}, []string{"docs/card.md"}},
	} {
		if got := found(t, ix, c.q); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestFindSkipsGeneratedFolders(t *testing.T) {
	ix := indexed(
		"app/package.json", "app/node_modules/x/index.js", "app/dist/x.js", "app/target/x-mine.txt",
		"rust/Cargo.toml", "rust/target/x.o",
		"Photos/build/x-porch.jpg", "Photos/out/x.jpg",
		"py/venv2/pyvenv.cfg", "py/venv2/x.py", "py/a.egg-info/x",
		"cpp/any/CMakeCache.txt", "cpp/any/x.o",
		".cache/x")
	want := []string{"Photos/build/x-porch.jpg", "Photos/out/x.jpg", "app/target/x-mine.txt"}
	got := found(t, ix, findQuery{text: "x", kind: "file"})
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("files found: %q, want %q", got, want)
	}
	for _, folder := range []string{"node_modules", "dist", "venv2", "any"} {
		if got := found(t, ix, findQuery{text: folder, kind: "folder"}); len(got) != 1 {
			t.Errorf("the skipped folder %s itself: %q", folder, got)
		}
	}
}

func TestCacheTagNeedsItsSignature(t *testing.T) {
	root := t.TempDir()
	for name, tag := range map[string]string{"cache": "Signature: 8a477f597d28d172789f06886806bc55\n# x", "mine": "a note"} {
		writeUnder(t, root, name+"/CACHEDIR.TAG", tag)
		writeUnder(t, root, name+"/kept.txt", "")
	}
	ix := newFindIndex(root, osDisk{}, runHere)
	ix.walk(ix.top, ix.root)
	if got := found(t, ix, findQuery{text: "kept"}); !slices.Equal(got, []string{"mine/kept.txt"}) {
		t.Errorf("found %q", got)
	}
}

func writeUnder(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// eventually waits until query finds exactly want.
func eventually(t *testing.T, ix *findIndex, query string, want ...string) {
	t.Helper()
	var got []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if got = found(t, ix, findQuery{text: query}); slices.Equal(got, want) || len(got)+len(want) == 0 {
			return
		}
	}
	t.Fatalf("%q finds %q, want %q", query, got, want)
}

// followDisk changes the disk behind an index that follows it; announce tells its watch of a path.
func followDisk(t *testing.T, watch findWatch, announce func(path string)) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeUnder(t, root, "kept/old.txt", "")
	ix := newFindIndex(root, osDisk{}, runHere)
	stop := make(chan struct{})
	defer close(stop)
	ix.start(watch, stop)
	eventually(t, ix, "old", "kept/old.txt")
	rename := func(from, to string) {
		t.Helper()
		if err := os.Rename(filepath.Join(root, from), filepath.Join(root, to)); err != nil {
			t.Fatal(err)
		}
		announce(filepath.Join(root, from))
		announce(filepath.Join(root, to))
	}

	writeUnder(t, root, "kept/fresh.txt", "")
	announce(filepath.Join(root, "kept/fresh.txt"))
	eventually(t, ix, "fresh", "kept/fresh.txt")

	writeUnder(t, root, "made/deep/inside.txt", "")
	announce(filepath.Join(root, "made"))
	eventually(t, ix, "inside", "made/deep/inside.txt")

	rename("made", "moved")
	eventually(t, ix, "inside", "moved/deep/inside.txt")

	writeUnder(t, root, "moved/deep/after.txt", "")
	announce(filepath.Join(root, "moved/deep/after.txt"))
	eventually(t, ix, "after", "moved/deep/after.txt")

	writeUnder(t, root, "moved/deep/pyvenv.cfg", "")
	announce(filepath.Join(root, "moved/deep/pyvenv.cfg"))
	eventually(t, ix, "inside")

	if err := os.RemoveAll(filepath.Join(root, "kept")); err != nil {
		t.Fatal(err)
	}
	announce(filepath.Join(root, "kept"))
	eventually(t, ix, "old")
}

// saidWatch is a findWatch that reports what a test says changed.
type saidWatch struct {
	mu      sync.Mutex
	handles map[string]int
	made    int
	limit   int
	out     chan findEvent
}

func (w *saidWatch) add(path string) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := os.Stat(path); err != nil {
		return 0, err
	}
	if w.limit > 0 && len(w.handles) >= w.limit {
		return 0, errWatchLimit
	}
	w.made++
	w.handles[path] = w.made
	return w.made, nil
}

func (w *saidWatch) remove(handle int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for path, h := range w.handles {
		if h == handle {
			delete(w.handles, path)
		}
	}
}

func (w *saidWatch) events() <-chan findEvent { return w.out }
func (w *saidWatch) close()                   {}

func (w *saidWatch) announce(path string) {
	for {
		w.mu.Lock()
		handle := w.handles[filepath.Dir(path)]
		w.mu.Unlock()
		if handle != 0 {
			w.out <- findEvent{handle: handle, name: filepath.Base(path)}
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func newSaidWatch() *saidWatch {
	return &saidWatch{handles: map[string]int{}, out: make(chan findEvent)}
}

func TestFindFollowsItsWatch(t *testing.T) {
	watch := newSaidWatch()
	followDisk(t, watch, watch.announce)
}

func TestFindReadsAgainAfterLostEvents(t *testing.T) {
	root := t.TempDir()
	writeUnder(t, root, "a/one.txt", "")
	watch := newSaidWatch()
	ix := newFindIndex(root, osDisk{}, runHere)
	stop := make(chan struct{})
	defer close(stop)
	ix.start(watch, stop)
	eventually(t, ix, "one", "a/one.txt")
	writeUnder(t, root, "a/two.txt", "")
	watch.out <- findEvent{lost: true}
	eventually(t, ix, "two", "a/two.txt")
}

func TestFindWithoutEnoughWatchesStillIndexes(t *testing.T) {
	root := t.TempDir()
	writeUnder(t, root, "a/b/c/one.txt", "")
	watch := newSaidWatch()
	watch.limit = 1
	ix := newFindIndex(root, osDisk{}, runHere)
	stop := make(chan struct{})
	defer close(stop)
	ix.start(watch, stop)
	eventually(t, ix, "one", "a/b/c/one.txt")
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if !ix.unwatched {
		t.Error("the index does not know that folders go unwatched")
	}
}

func TestUntilHour(t *testing.T) {
	at := func(hour int) time.Time { return time.Date(2026, 6, 1, hour, 0, 0, 0, time.UTC) }
	if got := untilHour(at(3), 4); got != time.Hour {
		t.Errorf("at 3: %v", got)
	}
	if got := untilHour(at(4), 4); got != 24*time.Hour {
		t.Errorf("at 4: %v", got)
	}
}

func TestFindRoute(t *testing.T) {
	files, mux, home := testFSEnv(t)
	call := func(path, body string, out any) int {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(body)))
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatalf("%s: %v: %s", path, err, w.Body)
			}
		}
		return w.Code
	}
	find := func(body string) (paths []string, resp findResponse) {
		t.Helper()
		if code := call("/fs/find", body, &resp); code != 200 {
			t.Fatalf("find %s: %d", body, code)
		}
		for _, e := range resp.Entries {
			paths = append(paths, strings.TrimPrefix(e.Path, home+"/"))
		}
		return paths, resp
	}
	writeUnder(t, home, "Documents/Resume/main.tex", "")
	if _, resp := find(`{"query":"resume"}`); !resp.Indexing {
		t.Error("an index that was never built must say so")
	}
	files.index.walkRead.Store(2)
	files.index.walkFound.Store(5)
	if _, resp := find(`{"query":"resume"}`); resp.IndexingRead != 2 || resp.IndexingFound != 5 {
		t.Errorf("while the home is first read the answer says how far: read %d of %d", resp.IndexingRead, resp.IndexingFound)
	}
	stop := make(chan struct{})
	defer close(stop)
	files.index.start(nil, stop)
	eventually(t, files.index, "main", "Documents/Resume/main.tex")
	for built := false; !built; {
		files.index.mu.Lock()
		built = files.index.built
		files.index.mu.Unlock()
	}
	// The first walk ends having read every folder it found, the home, Documents and Resume among them.
	if read, found := files.index.walkRead.Load(), files.index.walkFound.Load(); read < 3 || found != read {
		t.Errorf("the first walk read %d folders of %d found, want all of at least 3", read, found)
	}
	if _, resp := find(`{"query":"resume"}`); resp.IndexingRead != 0 || resp.IndexingFound != 0 {
		t.Errorf("a built index sends no counts: %d of %d", resp.IndexingRead, resp.IndexingFound)
	}

	for _, query := range []string{"resume", "/resume", "~/resume", home + "/Documents/Resume"} {
		if got, resp := find(fmt.Sprintf(`{"query":%q}`, query)); len(got) == 0 || got[0] != "Documents/Resume" || !resp.Entries[0].IsDir || resp.Indexing {
			t.Errorf("%s gives %q", query, got)
		}
	}
	if got, resp := find(`{"query":"","kind":"file","limit":1}`); len(got) != 1 || resp.Next != 0 {
		t.Errorf("one file gives %q, next %d", got, resp.Next)
	}
	if got, resp := find(`{"query":"resume","limit":1}`); len(got) != 1 || resp.Next != 1 {
		t.Errorf("a first page gives %q, next %d", got, resp.Next)
	}

	call("/fs/write", fmt.Sprintf(`{"path":"%s/New/Place/written.md","content":"x"}`, home), nil)
	if got, _ := find(`{"query":"written"}`); !slices.Equal(got, []string{"New/Place/written.md"}) {
		t.Errorf("right after a write: %q", got)
	}
	call("/fs/move", fmt.Sprintf(`{"from":"%s/New","to":"%s/Newer"}`, home, home), nil)
	eventually(t, files.index, "written", "Newer/Place/written.md")
	if err := os.Remove(filepath.Join(home, "Newer/Place/written.md")); err != nil {
		t.Fatal(err)
	}
	if got, _ := find(`{"query":"written"}`); len(got) != 0 {
		t.Errorf("a gone path is offered: %q", got)
	}

	writeUnder(t, home, ".hidden/x", "")
	for body, want := range map[string]int{
		`{"query":"x","cwd":"` + home + `/.hidden"}`: 409,
		`{"query":"x","cwd":"/etc"}`:                 403,
		`{"query":"x","cwd":"` + home + `/none"}`:    404,
		`{"query":"x","kind":"web"}`:                 400,
		`{"query":"x","limit":0}`:                    400,
		`{"query":"x","offset":-1}`:                  400,
	} {
		if code := call("/fs/find", body, nil); code != want {
			t.Errorf("%s: %d, want %d", body, code, want)
		}
	}
}

func TestFindLeavesOutFoldersItMayNotRead(t *testing.T) {
	root := t.TempDir()
	writeUnder(t, root, "shut/secret.txt", "")
	writeUnder(t, root, "open.txt", "")
	if err := os.Chmod(filepath.Join(root, "shut"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(root, "shut"), 0o755) })
	if _, err := os.ReadDir(filepath.Join(root, "shut")); err == nil {
		t.Skip("this user reads every folder")
	}
	ix := newFindIndex(root, osDisk{}, runHere)
	ix.walk(ix.top, ix.root)
	if got := found(t, ix, findQuery{}); len(got) != 2 {
		t.Errorf("found %q", got)
	}
}

// bigIndex holds 100,000 paths, most of them an archive of like names, and one folder called Resume.
func bigIndex() *findIndex {
	paths := []string{"Documents/Resume/applications/2027/TRACKER.md"}
	for i := 0; len(paths) < 98_000; i++ {
		paths = append(paths, fmt.Sprintf("archive/run-%d/course-%d/work/Resume notes %d/source-file-%d.cpp", i%7, i%311, i%1013, i))
	}
	return indexed(paths...)
}

func BenchmarkFind(b *testing.B) {
	ix := bigIndex()
	flat := ix.layout()
	b.Logf("%d paths, %d bytes of text", len(flat.entries), len(flat.text))
	for _, query := range []string{"resume", "resume tracker", "doc/res", "e", "rsmtrk", ""} {
		b.Run(query, func(b *testing.B) {
			for range b.N {
				flat.search(context.Background(), findQuery{text: query, limit: findLimitDefault})
			}
		})
	}
	b.Run("layout", func(b *testing.B) {
		for range b.N {
			ix.flat = nil
			ix.layout()
		}
	})
}
