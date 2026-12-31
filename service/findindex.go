package main

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// findReconcileHour is the local hour at which the whole index is checked against the disk.
	findReconcileHour = 4
	// findReconcileUnwatched is how often it is checked while some folders cannot be watched.
	findReconcileUnwatched = 10 * time.Minute
	// findRetryEvery is how long the index waits for the owner's account when there is none yet.
	findRetryEvery = time.Minute
)

// findDisk is what the index reads names from.
type findDisk interface {
	// stat describes path itself, a symlink by what it points at.
	stat(path string) (findEntry, error)
	// list describes what dir holds, in no order.
	list(dir string) ([]findEntry, error)
}

// findEntry is one name in a folder.
type findEntry struct {
	name  string
	dir   bool
	link  bool
	mtime int64
	// tag is a CACHEDIR.TAG that carries the signature of one.
	tag bool
}

// findWatch reports names created in, removed from and renamed within the folders added to it.
type findWatch interface {
	// add watches path, a folder, and returns its handle, never 0. A folder already watched keeps
	// its handle, wherever it was moved.
	add(path string) (int, error)
	remove(handle int)
	events() <-chan findEvent
	close()
}

// findEvent says that name changed in the watched folder, or that events were lost.
type findEvent struct {
	handle int
	name   string
	lost   bool
}

// errWatchLimit is a findWatch that may hold no more folders.
var errWatchLimit = errors.New("folder watch limit reached")

// findNode is one indexed path. Its fields are guarded by findIndex.mu.
type findNode struct {
	parent *findNode
	name   string
	dir    bool
	mtime  int64
	// closed is a folder whose contents are not indexed: a hidden or generated one, or a symlink.
	closed bool
	// gone is a node taken out of the index.
	gone bool
	// listed is the folder's modification time when its contents were last read, 0 before.
	listed int64
	// edits counts the changes touch made here, so a listing read before one is not put over it.
	edits int
	// watch is the folder's handle in findIndex.watch, 0 while it has none.
	watch    int
	children []*findNode
}

// findIndex holds the name of every path under root worth finding, in memory. It is built once and
// then follows the disk through watches; a search reads whatever is there.
type findIndex struct {
	root string
	disk findDisk
	// as runs a function with the identity that may read root.
	as    func(func() error) error
	watch findWatch

	mu      sync.Mutex
	top     *findNode
	watched map[int]*findNode
	// built is set once the first walk is complete, unwatched once a folder could not be watched.
	built     bool
	unwatched bool
	// walkRead and walkFound count the first walk while it runs: the folders it has read, and
	// those it has found so far, read or still to read. walkFound grows as folders are read, so
	// one over the other is how far the walk is through what it knows of, not a promise of how
	// much is left.
	walkRead, walkFound atomic.Int64
	// flat is the index laid out for searching, nil after a change.
	flat *findFlat
	// size is how much room the last layout took, for the next.
	size struct{ entries, text int }
	// folders records which folders entered and left the index, for GET /fs/folders.
	folders folderLog
}

func newFindIndex(root string, disk findDisk, as func(func() error) error) *findIndex {
	return &findIndex{root: root, disk: disk, as: as, unwatched: true, top: &findNode{dir: true}, watched: map[int]*findNode{}, folders: newFolderLog()}
}

// start builds the index and keeps it true to the disk, in the background, until stop closes. With
// no watch it is checked on a timer.
func (ix *findIndex) start(watch findWatch, stop <-chan struct{}) {
	ix.watch, ix.unwatched = watch, watch == nil
	go func() {
		for {
			err := ix.as(func() error {
				ix.follow(stop)
				return nil
			})
			if err == nil {
				return
			}
			slog.Error("file name index cannot read the home", "code", LogFindIndexFailed, "root", ix.root, "err", err)
			select {
			case <-stop:
				return
			case <-time.After(findRetryEvery):
			}
		}
	}()
}

func (ix *findIndex) follow(stop <-chan struct{}) {
	var events <-chan findEvent
	if ix.watch != nil {
		defer ix.watch.close()
		events = ix.watch.events()
	}
	start := time.Now()
	folders, _ := ix.walk(ix.top, ix.root)
	entries, watched := ix.ready()
	slog.Info("file name index built", "code", LogFindIndexBuilt, "root", ix.root, "folders", folders, "watched", watched, "paths", entries, "ms", time.Since(start).Milliseconds())
	for {
		ix.mu.Lock()
		wait := findReconcileUnwatched
		if !ix.unwatched {
			wait = untilHour(time.Now(), findReconcileHour)
		}
		ix.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
			ix.walk(ix.top, ix.root)
		case ev, ok := <-events:
			timer.Stop()
			switch {
			case !ok:
				slog.Error("file name index lost its folder watches", "code", LogFindWatchPartial, "root", ix.root)
				events = nil
				ix.mu.Lock()
				ix.unwatched = true
				ix.mu.Unlock()
			case ev.lost:
				slog.Warn("folder watch events were lost; reading the home again", "code", LogFindWatchOverflow, "root", ix.root)
				ix.relist()
			default:
				if path, ok := ix.pathOf(ev.handle); ok {
					if node, at := ix.touch(filepath.Join(path, ev.name)); node != nil {
						ix.walk(node, at)
					}
				}
			}
		}
	}
}

// ready marks the first walk complete and tells GET /fs/folders readers to ask again. It returns
// how many paths the index holds and how many folders it watches.
func (ix *findIndex) ready() (entries, watched int) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.built = true
	ix.publishFolders(true)
	return len(ix.layout().entries), len(ix.watched)
}

// untilHour is how long after now the clock next shows hour.
func untilHour(now time.Time, hour int) time.Duration {
	next := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next.Sub(now)
}

// relist reads every folder again, changed or not. Searches keep what is known meanwhile.
func (ix *findIndex) relist() {
	ix.mu.Lock()
	ix.top.each(func(n *findNode) { n.listed = 0 })
	ix.mu.Unlock()
	ix.walk(ix.top, ix.root)
}

// path is the node's path relative to the index's root. A node keeps its name and parent for good.
func (n *findNode) path() string {
	path := n.name
	for up := n.parent; up.parent != nil; up = up.parent {
		path = up.name + "/" + path
	}
	return path
}

func (n *findNode) each(fn func(*findNode)) {
	fn(n)
	for _, child := range n.children {
		child.each(fn)
	}
}

// pathOf is the path of the folder watched as handle.
func (ix *findIndex) pathOf(handle int) (string, bool) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	node := ix.watched[handle]
	if node == nil {
		return "", false
	}
	path := ""
	for ; node.parent != nil; node = node.parent {
		path = filepath.Join(node.name, path)
	}
	return filepath.Join(ix.root, path), true
}

// walk watches and reads the folder node, at path, and every indexed folder below it that changed
// since it was last read, the shallowest first. It returns how many folders it looked at and how
// many it listed.
func (ix *findIndex) walk(node *findNode, path string) (folders, listed int) {
	type step struct {
		node *findNode
		path string
	}
	queue := []step{{node, path}}
	for ; len(queue) > 0; queue = queue[1:] {
		node, path := queue[0].node, queue[0].path
		folders++
		if ix.read(node, path) {
			listed++
		}
		ix.mu.Lock()
		for _, child := range node.children {
			if child.dir && !child.closed {
				queue = append(queue, step{child, filepath.Join(path, child.name)})
			}
		}
		first := !ix.built
		ix.mu.Unlock()
		if first {
			ix.walkRead.Store(int64(folders))
			ix.walkFound.Store(int64(folders + len(queue) - 1))
		}
	}
	return folders, listed
}

// read lists node, the folder at path, when it changed since it was last listed, and reports whether
// it did. The watch comes first, so nothing falls between the two. A folder that may not be read is
// indexed without contents.
func (ix *findIndex) read(node *findNode, path string) bool {
	ix.follows(node, path)
	for try := 0; ; try++ {
		self, err := ix.disk.stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false
		}
		ix.mu.Lock()
		edits, done := node.edits, node.gone || node.closed || err == nil && node.listed == self.mtime
		ix.mu.Unlock()
		if done {
			return false
		}
		var entries []findEntry
		if err == nil {
			entries, err = ix.disk.list(path)
		}
		if err != nil && !errors.Is(err, fs.ErrPermission) && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("folder left out of the file name index", "code", LogFindFolderUnread, "path", path, "err", err)
		}
		ix.mu.Lock()
		stale := node.edits != edits
		if stale && try < 5 {
			ix.mu.Unlock()
			continue
		}
		node.listed = self.mtime
		if stale {
			node.listed = 0
		}
		ix.take(node, entries)
		ix.mu.Unlock()
		return true
	}
}

// follows watches node, the folder at path, unless it is watched already or watching is at its limit.
func (ix *findIndex) follows(node *findNode, path string) {
	ix.mu.Lock()
	skip := node.watch != 0 || ix.unwatched
	ix.mu.Unlock()
	if skip {
		return
	}
	handle, err := ix.watch.add(path)
	ix.mu.Lock()
	defer ix.mu.Unlock()
	switch {
	case errors.Is(err, errWatchLimit):
		if !ix.unwatched {
			slog.Warn("too many folders to watch; the file name index is also checked on a timer", "code", LogFindWatchPartial, "root", ix.root, "watched", len(ix.watched), "every", findReconcileUnwatched.String())
			ix.unwatched = true
		}
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
	case err != nil:
		slog.Warn("folder not watched by the file name index", "code", LogFindFolderUnread, "path", path, "err", err)
	case node.gone:
		if ix.watched[handle] == nil {
			ix.watch.remove(handle)
		}
	default:
		node.watch, ix.watched[handle] = handle, node
	}
}

// drop forgets nodes and all below them, with their watches.
func (ix *findIndex) drop(nodes ...*findNode) {
	for _, node := range nodes {
		node.each(func(n *findNode) {
			if !n.gone {
				ix.folderChanged(n, false)
			}
			n.gone = true
			ix.unfollow(n)
		})
	}
}

func (ix *findIndex) unfollow(n *findNode) {
	if n.watch != 0 && ix.watched[n.watch] == n {
		delete(ix.watched, n.watch)
		ix.watch.remove(n.watch)
	}
	n.watch = 0
}

// shut makes n a folder whose contents are not indexed.
func (ix *findIndex) shut(n *findNode) {
	ix.drop(n.children...)
	ix.unfollow(n)
	n.closed, n.children = true, nil
}

// take makes entries the contents of n, keeping what is known below the folders that stay.
func (ix *findIndex) take(n *findNode, entries []findEntry) {
	ix.flat = nil
	if generatedInside(entries) {
		ix.shut(n)
		return
	}
	known := make(map[string]*findNode, len(n.children))
	for _, child := range n.children {
		known[child.name] = child
	}
	beside := make(map[string]bool, len(entries))
	for _, e := range entries {
		beside[e.name] = true
	}
	children := make([]*findNode, 0, len(entries))
	var made []*findNode
	for _, e := range entries {
		child := known[e.name]
		if child == nil || child.dir != e.dir {
			child = &findNode{parent: n, name: e.name, dir: e.dir}
			made = append(made, child)
		} else {
			delete(known, e.name)
		}
		child.mtime = e.mtime
		if e.dir && (e.link || generatedName(e.name) || builtBy(e.name, beside)) {
			ix.shut(child)
		} else if child.closed {
			child.closed, child.listed = false, 0
		}
		children = append(children, child)
	}
	for _, left := range known {
		ix.drop(left)
	}
	for _, child := range made {
		ix.folderChanged(child, true)
	}
	sort.Slice(children, func(i, j int) bool { return children[i].name < children[j].name })
	n.children = children
}

// touch makes the index agree with the disk about path and the folders above it, at once. The folder
// it returns, when there is one, has to be walked: it is new, or what counts as generated in it may
// have changed.
func (ix *findIndex) touch(path string) (*findNode, string) {
	rel, err := filepath.Rel(ix.root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, ""
	}
	at, node := ix.root, ix.top
	var unread *findNode
	var unreadAt string
	for _, name := range strings.Split(rel, "/") {
		folder := at
		at = filepath.Join(at, name)
		entry, err := ix.disk.stat(at)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return unread, unreadAt
		}
		ix.mu.Lock()
		if node.closed {
			ix.mu.Unlock()
			return unread, unreadAt
		}
		i := sort.Search(len(node.children), func(i int) bool { return node.children[i].name >= name })
		found := i < len(node.children) && node.children[i].name == name
		same := found && err == nil && node.children[i].dir == entry.dir
		if !same && (found || err == nil) {
			ix.flat = nil
			node.edits++
			children := append([]*findNode{}, node.children[:i]...)
			if found {
				ix.drop(node.children[i])
			}
			if err == nil {
				child := &findNode{parent: node, name: name, dir: entry.dir, closed: entry.dir && (entry.link || generatedName(name))}
				children = append(children, child)
				ix.folderChanged(child, true)
				if unread == nil && entry.dir && !child.closed {
					unread, unreadAt = child, at
				}
			}
			if found {
				i++
			}
			node.children = append(children, node.children[i:]...)
			if projectSign[name] || buildOutput[name] != nil {
				node.listed = 0
				unread, unreadAt = node, folder
			}
		}
		if err != nil {
			ix.mu.Unlock()
			return unread, unreadAt
		}
		node = node.children[sort.Search(len(node.children), func(i int) bool { return node.children[i].name >= name })]
		if node.mtime != entry.mtime {
			node.mtime, ix.flat = entry.mtime, nil
		}
		ix.mu.Unlock()
	}
	return unread, unreadAt
}

// generatedName reports whether a folder is generated, or hidden, going by its name alone.
func generatedName(name string) bool {
	switch name {
	case "node_modules", "__pycache__", "site-packages", "_deps", "CMakeFiles", "DerivedData", "Pods":
		return true
	}
	return strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".egg-info")
}

// generatedInside reports whether what a folder holds says a tool made it: a virtual environment, a
// tagged cache, a CMake build or Doxygen's pages.
func generatedInside(entries []findEntry) bool {
	for _, e := range entries {
		switch e.name {
		case "pyvenv.cfg", "CMakeCache.txt", "doxygen.css":
			return true
		}
		if e.tag {
			return true
		}
	}
	return false
}

// buildOutput names the folders that are generated when they sit beside one of these project files.
// The same names anywhere else are the owner's own.
var buildOutput = map[string][]string{
	"build":    {"package.json", "CMakeLists.txt", "pyproject.toml", "setup.py", "build.gradle", "build.gradle.kts"},
	"dist":     {"package.json", "pyproject.toml", "setup.py"},
	"out":      {"package.json", "CMakeLists.txt", "build.gradle", "build.gradle.kts"},
	"coverage": {"package.json", "pyproject.toml"},
	"target":   {"Cargo.toml", "pom.xml"},
	"vendor":   {"go.mod", "composer.json", "Cargo.toml", "Gemfile"},
	"venv":     {"pyproject.toml", "setup.py", "requirements.txt"},
}

// projectSign holds every name that decides whether a folder, or one beside it, is generated.
var projectSign = func() map[string]bool {
	signs := map[string]bool{"pyvenv.cfg": true, "CMakeCache.txt": true, "doxygen.css": true, "CACHEDIR.TAG": true}
	for _, files := range buildOutput {
		for _, file := range files {
			signs[file] = true
		}
	}
	return signs
}()

func builtBy(name string, beside map[string]bool) bool {
	for _, file := range buildOutput[name] {
		if beside[file] {
			return true
		}
	}
	return false
}

// osDisk is the disk itself.
type osDisk struct{}

func (osDisk) stat(path string) (findEntry, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return findEntry{}, err
	}
	return describe(filepath.Dir(path), info), nil
}

func (osDisk) list(dir string) ([]findEntry, error) {
	names, err := os.ReadDir(dir)
	entries := make([]findEntry, 0, len(names))
	for _, d := range names {
		// A name that went between the listing and here is not in the folder any more.
		if info, err := d.Info(); err == nil {
			e := describe(dir, info)
			e.tag = e.name == "CACHEDIR.TAG" && cacheTagged(filepath.Join(dir, e.name))
			entries = append(entries, e)
		}
	}
	return entries, err
}

func describe(dir string, info fs.FileInfo) findEntry {
	e := findEntry{name: info.Name(), dir: info.IsDir(), mtime: info.ModTime().UnixNano()}
	if info.Mode()&fs.ModeSymlink != 0 {
		e.link = true
		if target, err := os.Stat(filepath.Join(dir, info.Name())); err == nil {
			e.dir = target.IsDir()
		}
	}
	return e
}

// cacheTagged reports whether the file at path starts with the signature of a cache folder's tag
// (https://bford.info/cachedir/).
func cacheTagged(path string) bool {
	const signature = "Signature: 8a477f597d28d172789f06886806bc55"
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, len(signature))
	_, err = io.ReadFull(f, head)
	return err == nil && string(head) == signature
}
