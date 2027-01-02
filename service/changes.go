package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/web"
)

// changesHeartbeat is how often an idle GET /events stream writes a comment so proxies and
// clients see the connection is alive.
const changesHeartbeat = 20 * time.Second

// changesReportBuffer is how many helper reports a slow subscriber may fall behind by before
// one is dropped (and logged); a client refetches GET /tasks on reconnect.
const changesReportBuffer = 64

// changeBus fans "the browser, terminal or task lists changed" and helper reports out to
// GET /events subscribers. A subscriber that has not read the last change signal yet gets no
// second one: it will refetch once for both.
type changeBus struct {
	mu      sync.Mutex
	subs    map[chan struct{}]struct{}
	reports map[chan []byte]bool
	web     map[chan struct{}]struct{}
	webRev  int64
	webAt   time.Time
	// onFS, when set, hears of every changed path as publishFS does (gone when it was removed).
	onFS func(path string, gone bool)
}

func newChangeBus() *changeBus {
	return &changeBus{subs: map[chan struct{}]struct{}{}, reports: map[chan []byte]bool{}, web: map[chan struct{}]struct{}{}}
}

// publishReport sends a helper's report to every subscriber as a helper_report event, and
// signals that the task list changed.
func (b *changeBus) publishReport(report helpers.Report) {
	raw, err := json.Marshal(struct {
		Type string `json:"type"`
		helpers.Report
	}{"helper_report", report})
	if err != nil {
		slog.Error("encode helper report failed", "code", CodeInternal, "err", err)
		return
	}
	b.fanout(raw, false, "helper_report", "task", report.Task, "seq", report.Seq)
	b.publish()
}

// FSChangedEvent is the event for one changed path in the owner's home: a file written, edited,
// uploaded, moved (once for each end), trashed or a folder made. Mtime is the path's modification
// time in nanoseconds, 0 when the path is gone; By is user, helper:<task_id> or unknown. Events
// are not replayed and may be dropped for a slow subscriber: a client refetches what it has open
// (compare etags) when it reconnects.
type FSChangedEvent struct {
	Type  string    `json:"type"`
	Path  string    `json:"path"`
	Mtime int64     `json:"mtime"`
	By    string    `json:"by"`
	At    time.Time `json:"at"`
}

// publishFS sends an fs_changed event to every subscriber without blocking.
func (b *changeBus) publishFS(path string, mtime int64, by string) {
	at := time.Now().UTC()
	raw, err := json.Marshal(FSChangedEvent{Type: "fs_changed", Path: path, Mtime: mtime, By: by, At: at})
	if err != nil {
		slog.Error("encode fs_changed failed", "code", CodeInternal, "err", err)
		return
	}
	b.fanout(raw, false, "fs_changed", "path", path)
	if b.onFS != nil {
		b.onFS(path, mtime == 0)
	}
}

// FSFoldersEvent says the set of folders GET /fs/folders lists went from rev From to Rev of index
// Epoch. The lists are absent when they would be long, and when the home has just been read for the
// first time: a client then asks GET /fs/folders?epoch=&since=. Events are not replayed and may be
// dropped for a slow subscriber: a client whose rev is not From asks the same way.
type FSFoldersEvent struct {
	Type  string `json:"type"`
	Epoch string `json:"epoch"`
	From  int    `json:"from"`
	Rev   int    `json:"rev"`
	*FSFolderLists
}

// FSFolderLists is the folders that entered and left the set, as paths relative to the owner's
// home in path order. Neither is ever null.
type FSFolderLists struct {
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
}

// publishFolders sends an fs_folders event without blocking, to the subscribers that opted in to
// schema 4: a client that predates it reads an event it does not know as a reason to refetch.
func (b *changeBus) publishFolders(ev FSFoldersEvent) {
	raw, err := json.Marshal(ev)
	if err != nil {
		slog.Error("encode fs_folders failed", "code", CodeInternal, "err", err)
		return
	}
	b.fanout(raw, true, "fs_folders", "rev", ev.Rev)
}

// fanout sends a raw event to every subscriber, or only to those that opted in to schema 4 when
// v4Only, dropping and logging it for one that is too slow.
func (b *changeBus) fanout(raw []byte, v4Only bool, kind string, attrs ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch, v4 := range b.reports {
		if v4Only && !v4 {
			continue
		}
		select {
		case ch <- raw:
		default:
			slog.Warn("events subscriber too slow; event dropped", append([]any{"code", web.LogEventDropped, "event", kind}, attrs...)...)
		}
	}
}

// Publish sends a web event (tab_state, tab_prompt and the like) to every subscriber; a client
// that misses one reconciles from GET /web/tree.
func (b *changeBus) Publish(event any) {
	raw, err := json.Marshal(event)
	if err != nil {
		slog.Error("encode web event failed", "code", CodeInternal, "err", err)
		return
	}
	b.fanout(raw, web.V4Only(event), "web")
}

// TreeChanged signals every subscriber that the web tree reached rev. A subscriber that has
// not read the last signal gets one web_changed carrying the latest rev.
func (b *changeBus) TreeChanged(rev int64, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.webRev, b.webAt = rev, at
	for ch := range b.web {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// publish signals every subscriber without blocking.
func (b *changeBus) publish() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// subscribe registers a subscriber; v4 opts it in to the events only schema 4 clients can read.
func (b *changeBus) subscribe(v4 bool) (chan struct{}, chan []byte, chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	reports := make(chan []byte, changesReportBuffer)
	webCh := make(chan struct{}, 1)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.reports[reports] = v4
	b.web[webCh] = struct{}{}
	b.mu.Unlock()
	return ch, reports, webCh, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		delete(b.reports, reports)
		delete(b.web, webCh)
		b.mu.Unlock()
	}
}

// handleEvents is GET /events: a Server-Sent Events stream that emits {"type":"changed"}
// whenever a browser, terminal or task changes (see affectsSessions), and each helper report
// as {"type":"helper_report", …}, plus the web tree's web_changed, tab_state and prompt events.
// A web_changed follows the patch events of its commit. ?v=4 opts in to the events that only schema 4 clients can read: tab_state of a terminal or file
// tab (see web.V4Only) and fs_folders. Without it the stream carries exactly what it carried before schema 4.
func (b *changeBus) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, "streaming unsupported")
		return
	}
	v := r.URL.Query().Get("v")
	if v != "" && v != "4" {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "v must be 4 or absent")
		return
	}
	v4 := v == "4"
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	signals, reports, webSignals, unsubscribe := b.subscribe(v4)
	defer unsubscribe()
	heartbeat := time.NewTicker(changesHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-signals:
			fmt.Fprintf(w, "data: {\"type\":\"changed\",\"at\":%q}\n\n", time.Now().UTC().Format(time.RFC3339Nano))
		case <-webSignals:
			for queued := true; queued; {
				select {
				case raw := <-reports:
					fmt.Fprintf(w, "data: %s\n\n", raw)
				default:
					queued = false
				}
			}
			b.mu.Lock()
			rev, at := b.webRev, b.webAt
			b.mu.Unlock()
			raw, err := json.Marshal(web.WebChangedEvent{Type: web.EventWebChanged, Rev: rev, At: at.UTC()})
			if err != nil {
				slog.Error("encode web_changed failed", "code", CodeInternal, "err", err)
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", raw)
		case raw := <-reports:
			fmt.Fprintf(w, "data: %s\n\n", raw)
		case <-heartbeat.C:
			fmt.Fprint(w, ": ping\n\n")
		}
		flusher.Flush()
	}
}

// affectsSessions reports whether r can change what GET /terminals or GET /tasks return:
// starting or steering a task, and any write to a terminal (running a command flips busy, keys
// move the working directory). Browser input is left out: it fires
// constantly while someone drives a browser and changes no list.
func affectsSessions(r *http.Request) bool {
	if r.Method == http.MethodGet {
		return false
	}
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/tasks/"):
		return true
	default:
		return path == "/terminals" || strings.HasPrefix(path, "/terminals/")
	}
}

// withChangePublish publishes before and after any request that affectsSessions, so a
// command that runs for a while shows busy while it runs and idle once it returns.
func withChangePublish(bus *changeBus, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !affectsSessions(r) {
			next.ServeHTTP(w, r)
			return
		}
		bus.publish()
		defer bus.publish()
		next.ServeHTTP(w, r)
	})
}
