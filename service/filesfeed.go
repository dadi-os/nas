package main

import (
	"errors"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/dadi-os/nas/service/helpers"
)

// Bounds of the files-touched feed: it is memory only, so a restart clears it.
const (
	feedMaxTasks = 64
	feedMaxPaths = 200
)

// fileFeed remembers, per helper task, the paths its fs writes touched. Changes a task makes
// through a shell command carry no attribution and are not here.
type fileFeed struct {
	mu    sync.Mutex
	tasks map[string]*feedTask
}

type feedTask struct {
	paths map[string]time.Time
	last  time.Time
}

func newFileFeed() *fileFeed { return &fileFeed{tasks: map[string]*feedTask{}} }

// record notes that task touched path at at, forgetting the task idle longest past feedMaxTasks and
// the task's oldest path past feedMaxPaths.
func (f *fileFeed) record(task, path string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ft := f.tasks[task]
	if ft == nil {
		ft = &feedTask{paths: map[string]time.Time{}}
		f.tasks[task] = ft
		if len(f.tasks) > feedMaxTasks {
			oldest := ""
			for id, other := range f.tasks {
				if id != task && (oldest == "" || other.last.Before(f.tasks[oldest].last)) {
					oldest = id
				}
			}
			delete(f.tasks, oldest)
		}
	}
	ft.last = at
	ft.paths[path] = at
	if len(ft.paths) > feedMaxPaths {
		oldest := ""
		for p, t := range ft.paths {
			if oldest == "" || t.Before(ft.paths[oldest]) {
				oldest = p
			}
		}
		delete(ft.paths, oldest)
	}
}

// TouchedFile is one path a helper task touched. Mtime and Etag are the path's now, as GET
// /fs/stat reports them (Mtime in nanoseconds), and both are empty with Gone true for a path that no
// longer exists. At is when the task last touched it.
type TouchedFile struct {
	Path  string    `json:"path"`
	Mtime int64     `json:"mtime"`
	Etag  string    `json:"etag"`
	Gone  bool      `json:"gone"`
	At    time.Time `json:"at"`
}

// TouchedFiles is GET /tasks/{kind}/{id}/files: the paths task's fs writes touched, most recent
// first, at most feedMaxPaths.
type TouchedFiles struct {
	Files []TouchedFile `json:"files"`
}

// files returns task's touched paths with their current state.
func (f *fileFeed) files(task string) []TouchedFile {
	f.mu.Lock()
	out := []TouchedFile{}
	if ft := f.tasks[task]; ft != nil {
		for p, at := range ft.paths {
			out = append(out, TouchedFile{Path: p, At: at})
		}
	}
	f.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	for i := range out {
		info, err := os.Lstat(out[i].Path)
		if err != nil {
			out[i].Gone = true
			continue
		}
		out[i].Mtime, out[i].Etag = info.ModTime().UnixNano(), fsEtag(info)
	}
	return out
}

// handleTaskFiles is GET /tasks/{kind}/{id}/files. The id is the one a helper sends as
// X-Dadi-By: helper:<id>, so the kind only has to name an existing task.
func handleTaskFiles(feed *fileFeed, runner *helpers.Runner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		kind, id := r.PathValue("kind"), r.PathValue("id")
		if _, _, err := runner.Status(kind, id); err != nil {
			var e helpers.Error
			if errors.As(err, &e) {
				writeError(w, r, e.Status, e.Code, e.Message)
				return
			}
			writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, TouchedFiles{Files: feed.files(id)})
	}
}
