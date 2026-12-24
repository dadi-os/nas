package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	gitWatchDebounce = 300 * time.Millisecond
	gitWatchIdle     = 15 * time.Minute
	gitWatchMaxRoots = 8
	gitWatchMaxDirs  = 4096
)

// GitChangedEvent tells subscribers that the working tree, index, HEAD or refs of the repository at
// Root changed, by anyone: the client refetches status. Events are not replayed.
type GitChangedEvent struct {
	Type string    `json:"type"`
	Root string    `json:"root"`
	At   time.Time `json:"at"`
}

// gitWatches keeps one inotify watcher per recently queried repository, started by the first status
// request, stopped after gitWatchIdle without one, and capped at gitWatchMaxRoots (least recently
// used goes first).
type gitWatches struct {
	g     *gitHost
	mu    sync.Mutex
	roots map[string]*gitWatch
}

type gitWatch struct {
	root    string
	gitDir  string
	w       *fsnotify.Watcher
	idle    *time.Timer
	used    time.Time
	partial bool
	mu      sync.Mutex
	pending *time.Timer
	dirs    int
}

func newGitWatches(g *gitHost) *gitWatches {
	return &gitWatches{g: g, roots: map[string]*gitWatch{}}
}

// ensure starts or refreshes the watcher of root and reports whether it covers only part of the
// tree (more directories than gitWatchMaxDirs, or the inotify limit was reached).
func (ws *gitWatches) ensure(root string) bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if gw := ws.roots[root]; gw != nil {
		gw.used = time.Now()
		gw.idle.Reset(gitWatchIdle)
		return gw.partial
	}
	if len(ws.roots) >= gitWatchMaxRoots {
		var oldest *gitWatch
		for _, gw := range ws.roots {
			if oldest == nil || gw.used.Before(oldest.used) {
				oldest = gw
			}
		}
		ws.stopLocked(oldest)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		slog.Warn("git watcher unavailable", "code", LogGitWatchPartial, "root", root, "err", err)
		return true
	}
	gw := &gitWatch{root: root, gitDir: gitDirOf(root), w: w, used: time.Now()}
	gw.idle = time.AfterFunc(gitWatchIdle, func() {
		ws.mu.Lock()
		defer ws.mu.Unlock()
		if ws.roots[root] == gw {
			ws.stopLocked(gw)
		}
	})
	ws.roots[root] = gw
	slog.Info("git watch started", "code", LogGitWatchStarted, "root", root)
	go ws.run(gw)
	return gw.partial
}

func (ws *gitWatches) stopLocked(gw *gitWatch) {
	delete(ws.roots, gw.root)
	gw.idle.Stop()
	_ = gw.w.Close()
	slog.Info("git watch stopped", "code", LogGitWatchStopped, "root", gw.root)
}

func (gw *gitWatch) add(dir string) {
	if gw.dirs >= gitWatchMaxDirs {
		gw.partial = true
		return
	}
	if err := gw.w.Add(dir); err != nil {
		gw.partial = true
		slog.Warn("git watch directory skipped", "code", LogGitWatchPartial, "root", gw.root, "err", err)
		return
	}
	gw.dirs++
}

// run watches the directories of the files git would show (tracked and not ignored), the git
// directory and its branch refs, and publishes one coalesced git_changed per debounce window.
func (ws *gitWatches) run(gw *gitWatch) {
	gw.add(gw.gitDir)
	_ = filepath.WalkDir(filepath.Join(gw.gitDir, "refs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			gw.add(p)
		}
		return nil
	})
	gw.add(gw.root)
	ctx, cancel := context.WithTimeout(context.Background(), gitReadTimeout)
	out, err := ws.g.runGit(ctx, gw.root, gitStatusMaxBytes, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cancel()
	if err != nil {
		gw.partial = true
	}
	seen := map[string]bool{gw.root: true}
	for _, name := range strings.Split(string(out), "\x00") {
		for dir := filepath.Dir(filepath.Join(gw.root, name)); !seen[dir] && pathUnderPrefix(dir, gw.root); dir = filepath.Dir(dir) {
			seen[dir] = true
			gw.add(dir)
		}
	}
	for {
		select {
		case ev, ok := <-gw.w.Events:
			if !ok {
				return
			}
			ws.handle(gw, ev)
		case err, ok := <-gw.w.Errors:
			if !ok {
				return
			}
			slog.Warn("git watch error", "code", LogGitWatchPartial, "root", gw.root, "err", err)
			gw.partial = true
		}
	}
}

func (ws *gitWatches) handle(gw *gitWatch, ev fsnotify.Event) {
	if ev.Op == fsnotify.Chmod {
		return
	}
	if pathUnderPrefix(ev.Name, gw.gitDir) {
		rel, _ := filepath.Rel(gw.gitDir, ev.Name)
		if strings.HasSuffix(rel, ".lock") {
			return
		}
		switch {
		case strings.HasPrefix(rel, "refs"+string(filepath.Separator)):
			if ev.Has(fsnotify.Create) {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					gw.add(ev.Name)
				}
			}
		case rel == "HEAD", rel == "index", rel == "packed-refs", rel == "MERGE_HEAD", rel == "CHERRY_PICK_HEAD",
			rel == "REVERT_HEAD", strings.HasPrefix(rel, "rebase-"):
		default:
			return
		}
	} else if strings.Contains(ev.Name, string(filepath.Separator)+".git"+string(filepath.Separator)) || filepath.Base(ev.Name) == ".git" {
		return
	} else if ev.Has(fsnotify.Create) && filepath.Base(ev.Name) != "node_modules" {
		if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() {
			rel, _ := filepath.Rel(gw.root, ev.Name)
			cctx, cancel := context.WithTimeout(context.Background(), gitReadTimeout)
			_, ignored := ws.g.runGit(cctx, gw.root, 1<<10, "check-ignore", "-q", "--", rel)
			cancel()
			if ignored != nil {
				gw.add(ev.Name)
			}
		}
	}
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if gw.pending != nil {
		return
	}
	gw.pending = time.AfterFunc(gitWatchDebounce, func() {
		gw.mu.Lock()
		gw.pending = nil
		gw.mu.Unlock()
		ws.g.invalidate(gw.root)
		ws.g.publish(gw.root)
	})
}

// publish sends a git_changed event for root to every subscriber without blocking.
func (g *gitHost) publish(root string) {
	if g.fs.bus == nil {
		return
	}
	raw, err := json.Marshal(GitChangedEvent{Type: "git_changed", Root: root, At: time.Now().UTC()})
	if err != nil {
		slog.Error("encode git_changed failed", "code", CodeInternal, "err", err)
		return
	}
	g.fs.bus.fanout(raw, false, "git_changed", "root", root)
}
