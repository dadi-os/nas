// Package helpers runs Dadi's browser and terminal helpers: one model loop per task, on
// Dwar's /chat/complete, operating one browser or one shell for whichever agent steers it.
// A helper is not an agent. Its charter and tools come from its kind (see the browser and
// terminal packages); everything about the job comes in the steer.
package helpers

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// forgetAfter is how long a task may sit idle before its history is dropped and its id
	// retired (the 24 hours Ankur agreed, 2026-10-29).
	forgetAfter = 24 * time.Hour
	// sweepInterval is how often tasks are checked for sleep and forgetting.
	sweepInterval = 30 * time.Second
	// resultsMaxChars and keptResultChars bound a helper's history: once its tool results
	// pass resultsMaxChars, all but the newest keptResultChars of them read as a short
	// cleared receipt.
	resultsMaxChars = 120_000
	keptResultChars = 50_000
	// pauseNoticeAfter is how long a paused task may go without input from Ankur before its
	// resource is put to sleep, and its agent, if it was working, is told once that it is still
	// paused. The task stays paused: nothing resumes it but his hand back.
	pauseNoticeAfter = 30 * time.Minute
	// promptLimitTokens is the ceiling of one model request: Anthropic prices a whole request
	// at 5x once its prompt passes 100k tokens. When a request would pass promptLimitTokens -
	// promptMarginTokens, the oldest turns leave in one jump down to promptTrimTokens under that,
	// so the model's cached prefix holds until the next jump. The margin is room for what the
	// estimate misses, and matches Hath's window.
	promptLimitTokens  = 100_000
	promptMarginTokens = 3_000
	promptTrimTokens   = 10_000
	// charsPerToken estimates a request from its JSON: browser tasks measured 3.4 to 3.9
	// characters per token on 2026-12-14, so 3 errs toward dropping early.
	charsPerToken = 3
	// imageTokens is what one screenshot costs: the page, scaled by Dwar to 1568 pixels on its
	// long edge, is about 1568x830 pixels at 750 pixels per token.
	imageTokens = 1_800
	// keptImages is how many of a task's newest screenshots reach the model whole; older ones
	// read as the file they were saved to.
	keptImages = 3
	// noProgressAfter is how many turns in a row without new information bring the
	// [no progress] fact, which tells the helper what it has seen and never what to do about it.
	noProgressAfter = 3
	// notRun is the result of a tool call the helper asked for after Ankur took over.
	notRun = "[not run] Ankur took over before this ran. Look again before you act."
	// purposeChars is how much of a task's purpose its view shows.
	purposeChars = 120
	// logLimitDefault and logLimitMax are the default and largest page of a task's log.
	logLimitDefault = 200
	logLimitMax     = 1000
	toolFinish      = "finish"
	toolAsk         = "ask"
	textTurn        = "[continue] Text you write reaches no one. Take the next step with a tool, call ask for something only the steering agent can give, or call finish with the result."
)

// Status is where a task stands: its helper is working, paused while Ankur drives its
// browser or terminal, idle after a finish, waiting on an answer it asked for, or asleep
// with its resource stopped and its history kept, or stopped for good by Halt.
type Status string

const (
	StatusWorking Status = "working"
	StatusPaused  Status = "paused"
	StatusIdle    Status = "idle"
	StatusAsking  Status = "asking"
	StatusAsleep  Status = "asleep"
	StatusStopped Status = "stopped"
)

// Kit is one kind of helper: its charter, its tools, and how it wakes, sleeps and acts on
// its resource. A tool's error is shown to the model as the tool's result.
type Kit interface {
	Kind() string
	Charter() string
	Tools() []ToolSpec
	// Wake starts the task's resource (its tabs in a browser workspace, a shell in its
	// directory).
	Wake(t *Task) error
	// Sleep lets go of the task's resource, keeping what Wake restores.
	Sleep(t *Task) error
	// Halt ends the task's resource and every process it started, including background
	// jobs that survive Sleep. It is safe to repeat.
	Halt(t *Task) error
	Call(t *Task, name string, input json.RawMessage) (string, error)
	// State is the short state of the work: tabs and their pages, or directory and files touched.
	State(t *Task) string
	// IdleSleep is how long a task of this kind may sit idle before it sleeps.
	IdleSleep() time.Duration
	// Room reports whether there is memory to wake one more task of this kind.
	Room() (bool, error)
}

// holderKit is implemented by a kit whose resource several tasks may hold at once, and that
// names it by more than Task.Resource: a browser tab held by every task attached to it.
type holderKit interface {
	// Holds reports whether t holds resource.
	Holds(t *Task, resource string) bool
}

// statusKit is implemented by a kit that shows a task's status where its resource is shown.
type statusKit interface {
	// StatusChanged is called whenever t's status becomes status, and with "" when t is
	// forgotten. It runs under the runner's lock, so it must not call the runner.
	StatusChanged(t *Task, status string)
}

// parkKit is implemented by a kit that releases a paused task's resource more thoroughly than
// Sleep does: a browser freezes the tabs the task holds.
type parkKit interface {
	// Park releases t's resource while t stays paused.
	Park(t *Task) error
}

// tabbedKit is implemented by a kit whose resource is tabs.
type tabbedKit interface {
	// Tabs lists the tabs t holds.
	Tabs(t *Task) []TabView
}

// TabView is a tab as a browser task's view lists it.
type TabView struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	URL         string `json:"url"`
	Title       string `json:"title"`
	State       string `json:"state"`
}

// frontPager is implemented by a kit whose resource shows one page at a time and is read live,
// over a connection that can stall. The runner calls such a kit's State and FrontURL without
// holding its lock, so they may use only the task's notes and the kit's own state.
type frontPager interface {
	// FrontURL is the address of the page the resource shows, or "" when none is in front.
	FrontURL(t *Task) string
}

// Task is one helper run, addressed task/<kind>/<id>. Its fields persist across sleep and
// Nas restarts; a kit keeps what it needs to wake in Resource, Cwd, Workspace, Tab and its notes
// (Note, Notes), which are safe to change while the task is being listed.
type Task struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Owner string `json:"owner"`
	// SteeredBy is the agent whose steer the helper is working on; its result goes there.
	SteeredBy string `json:"steered_by"`
	// Purpose is the whole first steer; views clip it.
	Purpose      string            `json:"purpose"`
	Status       Status            `json:"status"`
	Resource     string            `json:"resource,omitempty"`
	Cwd          string            `json:"cwd,omitempty"`
	Workspace    string            `json:"workspace,omitempty"`
	Tab          string            `json:"tab,omitempty"`
	Memo         map[string]string `json:"memo,omitempty"`
	History      []Message         `json:"history"`
	ResultSizes  map[string]int    `json:"result_sizes"`
	ResultOrder  []string          `json:"result_order"`
	Cleared      map[string]bool   `json:"cleared"`
	Pending      []Steer           `json:"pending,omitempty"`
	LastReport   *Report           `json:"last_report,omitempty"`
	CreatedAt    time.Time         `json:"created_at"`
	LastActivity time.Time         `json:"last_activity"`
	memoMu       sync.Mutex
	// wakeMu serializes Steer on t, so two steers to a sleeping task wake it once and the second
	// finds it working and queues; it is never held by the loop itself.
	wakeMu sync.Mutex
	// loopDone is closed when the helper loop started with the task's last move to working
	// ends; resuming is set while a hand back waits for that loop to end; pausedFrom is the
	// status the task had when Ankur took it (working, idle or asking); pauseNoticed is set
	// once its agent has been told it is still paused; parked is set once the sweep has put its
	// resource to sleep while it stays paused. All five are guarded by the runner's lock and are
	// not saved.
	loopDone     chan struct{}
	resuming     bool
	pausedFrom   Status
	pauseNoticed bool
	parked       bool
}

// startLoop marks t working with a new loop about to run on it. Callers hold the runner's lock.
func (t *Task) startLoop() {
	t.Status = StatusWorking
	t.loopDone = make(chan struct{})
}

// Note sets a kit's note key to value; an empty value removes it.
func (t *Task) Note(key, value string) {
	t.memoMu.Lock()
	defer t.memoMu.Unlock()
	if value == "" {
		delete(t.Memo, key)
		return
	}
	t.Memo[key] = value
}

// Notes is a copy of the kit's notes.
func (t *Task) Notes() map[string]string {
	t.memoMu.Lock()
	defer t.memoMu.Unlock()
	out := make(map[string]string, len(t.Memo))
	for k, v := range t.Memo {
		out[k] = v
	}
	return out
}

// Steer is one message from an agent to a helper.
type Steer struct {
	From    string `json:"from"`
	Message string `json:"message"`
}

// Report is what a helper hands back: an answer (done), a question (needs_input), the error
// that stopped it (failed), or Ankur's word that he stopped it (stopped). Text is the answer
// followed by one "Not read:" line per source the helper did not read. Detail is the absolute
// path of the file holding what the helper put in its finish's detail, empty when it gave
// none. Seq orders reports across all tasks since Nas started.
type Report struct {
	Seq     int64    `json:"seq"`
	Task    string   `json:"task"`
	Kind    string   `json:"kind"`
	ID      string   `json:"id"`
	AgentID string   `json:"agent_id"`
	State   string   `json:"state"`
	Text    string   `json:"text"`
	Files   []string `json:"files"`
	Detail  string   `json:"detail"`
	// Hosts is the host names the task navigated since its previous report, in first-visit
	// order; empty for a kit that navigates nothing.
	Hosts []string  `json:"hosts"`
	At    time.Time `json:"at"`
}

// View is a task as GET /tasks shows it.
type View struct {
	Task      string `json:"task"`
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	Owner     string `json:"owner"`
	SteeredBy string `json:"steered_by"`
	Purpose   string `json:"purpose"`
	Status    Status `json:"status"`
	Resource  string `json:"resource,omitempty"`
	State     string `json:"state"`
	// Tabs are the tabs a browser task holds; omitted for other kinds.
	Tabs []TabView `json:"tabs,omitempty"`
	// ActiveURL is the address of the page in front in a browser task, empty for other kinds
	// and while no page is in front.
	ActiveURL    string    `json:"active_url,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	LastActivity time.Time `json:"last_activity"`
	LastReport   *Report   `json:"last_report,omitempty"`
}

// Runner owns every task: it starts and steers helpers, runs their loops, sleeps idle ones,
// wakes them on a steer, and forgets them after forgetAfter.
type Runner struct {
	dir     string
	dwar    *dwarClient
	kits    map[string]Kit
	publish func(Report)
	work    Workspace
	mu      sync.Mutex
	tasks   map[string]*Task
	seq     int64
	journal *journal
}

// Workspace is the dadi home a finish's detail is written under, and how to write there as the
// user the helpers' shells run as.
type Workspace struct {
	Home   string
	AsDadi func(fn func() error) error
}

// progressKit is implemented by a kit that knows which of its successful tool results bring
// something new. A kit without it counts a result as new when its text is non-empty and has not
// come back earlier in the steer.
type progressKit interface {
	// Progress is a key naming the news in the result of tool, or "" when it brings none. A
	// result progresses when its key has not come up earlier in the steer.
	Progress(t *Task, tool, result string) string
}

// hostKit is implemented by a kit that navigates to hosts.
type hostKit interface {
	// TakeHosts is the host names t navigated since the last call, in first-visit order, and
	// forgets them.
	TakeHosts(t *Task) []string
}

// Error is a request failure with its HTTP status and stable code.
type Error struct {
	Status  int
	Code    string
	Message string
}

// Error returns the message.
func (e Error) Error() string {
	return e.Message
}

// NewRunner loads the tasks saved under dir as asleep and drops those past forgetAfter. A
// loaded task keeps the Resource it last had, which its kit's Wake clears up first. work is
// where a finish's detail is written. publish receives every report as it is made.
func NewRunner(dir, dwarURL string, work Workspace, kits []Kit, publish func(Report)) (*Runner, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("helpers dir: %w", err)
	}
	jr, err := newJournal(filepath.Join(dir, logDirName))
	if err != nil {
		return nil, err
	}
	r := &Runner{dir: dir, journal: jr, dwar: newDwarClient(dwarURL), work: work, kits: map[string]Kit{}, publish: publish, tasks: map[string]*Task{}}
	for _, kit := range kits {
		r.kits[kit.Kind()] = kit
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read helpers dir: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read task %s: %w", entry.Name(), err)
		}
		var t Task
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, fmt.Errorf("parse task %s: %w", entry.Name(), err)
		}
		if _, ok := r.kits[t.Kind]; !ok {
			return nil, fmt.Errorf("task %s has unknown kind %q", entry.Name(), t.Kind)
		}
		if time.Since(t.LastActivity) > forgetAfter {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return nil, fmt.Errorf("forget task %s: %w", entry.Name(), err)
			}
			continue
		}
		if t.Status != StatusStopped {
			t.Status = StatusAsleep
		}
		if t.Memo == nil {
			t.Memo = map[string]string{}
		}
		if t.LastReport != nil && t.LastReport.Hosts == nil {
			t.LastReport.Hosts = []string{}
		}
		r.tasks[t.Kind+"/"+t.ID] = &t
		r.announce(&t)
		if kept, dropped := repairHistory(t.History); dropped > 0 {
			slog.Error("helper history cut back to its last sound message", "code", "history_repaired", "task", t.Kind+"/"+t.ID, "dropped", dropped, "kept", len(kept))
			t.History = kept
			if err := r.save(&t); err != nil {
				return nil, fmt.Errorf("save repaired task %s: %w", entry.Name(), err)
			}
		}
	}
	return r, nil
}

// Register mounts the /tasks routes on mux.
func (r *Runner) Register(mux *http.ServeMux, writeError func(http.ResponseWriter, *http.Request, int, string, string), writeJSON func(http.ResponseWriter, int, any)) {
	fail := func(w http.ResponseWriter, req *http.Request, err error) {
		var e Error
		if errors.As(err, &e) {
			writeError(w, req, e.Status, e.Code, e.Message)
			return
		}
		writeError(w, req, http.StatusInternalServerError, "internal_error", err.Error())
	}
	type steerBody struct {
		AgentID   string `json:"agent_id"`
		Message   string `json:"message"`
		Cwd       string `json:"cwd"`
		Workspace string `json:"workspace"`
		Tab       string `json:"tab"`
	}
	read := func(w http.ResponseWriter, req *http.Request) (steerBody, bool) {
		var body steerBody
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.AgentID == "" || strings.TrimSpace(body.Message) == "" {
			writeError(w, req, http.StatusBadRequest, "invalid_request", "body must be {agent_id, message}")
			return body, false
		}
		return body, true
	}
	mux.HandleFunc("POST /tasks/{kind}", func(w http.ResponseWriter, req *http.Request) {
		body, ok := read(w, req)
		if !ok {
			return
		}
		view, err := r.Start(req.PathValue("kind"), body.AgentID, body.Message, Where{Cwd: body.Cwd, Workspace: body.Workspace, Tab: body.Tab})
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusCreated, view)
	})
	mux.HandleFunc("POST /tasks/{kind}/{id}/steer", func(w http.ResponseWriter, req *http.Request) {
		body, ok := read(w, req)
		if !ok {
			return
		}
		view, err := r.Steer(req.PathValue("kind"), req.PathValue("id"), body.AgentID, body.Message)
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("POST /tasks/{kind}/{id}/pause", func(w http.ResponseWriter, req *http.Request) {
		view, err := r.Pause(req.PathValue("kind"), req.PathValue("id"))
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("POST /tasks/{kind}/{id}/resume", func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Note string `json:"note"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			writeError(w, req, http.StatusBadRequest, "invalid_request", "body must be {note?}")
			return
		}
		view, err := r.Resume(req.PathValue("kind"), req.PathValue("id"), body.Note)
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("POST /tasks/{kind}/{id}/stop", func(w http.ResponseWriter, req *http.Request) {
		view, err := r.Stop(req.PathValue("kind"), req.PathValue("id"))
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("POST /tasks/{kind}/{id}/halt", func(w http.ResponseWriter, req *http.Request) {
		view, err := r.Halt(req.PathValue("kind"), req.PathValue("id"))
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("GET /tasks", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, r.List())
	})
	mux.HandleFunc("GET /tasks/usage", func(w http.ResponseWriter, req *http.Request) {
		since, err := time.Parse(time.RFC3339, req.URL.Query().Get("since"))
		if err != nil {
			writeError(w, req, http.StatusUnprocessableEntity, "invalid_request", "since is required, an RFC3339 time")
			return
		}
		tasks, err := r.journal.usage(since)
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
	})
	mux.HandleFunc("GET /tasks/{kind}/{id}/log", func(w http.ResponseWriter, req *http.Request) {
		after, limit := int64(0), logLimitDefault
		var err error
		if v := req.URL.Query().Get("after_seq"); v != "" {
			if after, err = strconv.ParseInt(v, 10, 64); err != nil || after < 0 {
				writeError(w, req, http.StatusUnprocessableEntity, "invalid_request", "after_seq must be a non-negative integer")
				return
			}
		}
		if v := req.URL.Query().Get("limit"); v != "" {
			if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > logLimitMax {
				writeError(w, req, http.StatusUnprocessableEntity, "invalid_request", fmt.Sprintf("limit must be an integer from 1 to %d", logLimitMax))
				return
			}
		}
		kind, id := req.PathValue("kind"), req.PathValue("id")
		entries, next, exists, err := r.journal.read(kind, id, after, limit)
		if err != nil {
			fail(w, req, err)
			return
		}
		if !exists {
			writeError(w, req, http.StatusNotFound, "not_found", fmt.Sprintf("task/%s/%s has no log", kind, id))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"task": "task/" + kind + "/" + id, "entries": entries, "next_seq": next})
	})
	mux.HandleFunc("GET /tasks/{kind}/{id}", func(w http.ResponseWriter, req *http.Request) {
		view, err := r.Get(req.PathValue("kind"), req.PathValue("id"))
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
}

// record appends row to t's log as the agent now steering t; a failure is logged and the
// work goes on. Callers hold r.mu.
func (r *Runner) record(t *Task, typ string, row entry) {
	h := row.header()
	h.Type, h.Agent = typ, t.SteeredBy
	if err := r.journal.append(t.Kind, t.ID, row); err != nil {
		slog.Error("helper log failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
	}
}

// announce tells t's kit what t's status now is. Callers hold r.mu.
func (r *Runner) announce(t *Task) {
	if sk, ok := r.kits[t.Kind].(statusKit); ok {
		sk.StatusChanged(t, string(t.Status))
	}
}

// newID returns a random 8-hex-digit task id.
func newID() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// clip shortens s to max characters with an ellipsis.
func clip(s string, max int) string {
	if len([]rune(s)) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}

// kit returns the kit for kind, or a not_found Error.
func (r *Runner) kit(kind string) (Kit, error) {
	kit, ok := r.kits[kind]
	if !ok {
		return nil, Error{http.StatusNotFound, "not_found", fmt.Sprintf("no helper kind %q", kind)}
	}
	return kit, nil
}

// Where says where a new task works: a terminal in Cwd, a browser task in Workspace and, when
// Tab is given, on that tab. Empty fields take the kit's defaults.
type Where struct {
	Cwd       string
	Workspace string
	Tab       string
}

// Start creates a task of kind owned by agent, wakes its resource where says and starts its
// helper on message.
func (r *Runner) Start(kind, agent, message string, where Where) (View, error) {
	kit, err := r.kit(kind)
	if err != nil {
		return View{}, err
	}
	id, err := newID()
	if err != nil {
		return View{}, err
	}
	now := time.Now().UTC()
	t := &Task{
		ID: id, Kind: kind, Owner: agent, SteeredBy: agent, Purpose: strings.TrimSpace(message),
		Status: StatusAsleep, Cwd: where.Cwd, Workspace: where.Workspace, Tab: where.Tab, Memo: map[string]string{}, ResultSizes: map[string]int{}, Cleared: map[string]bool{},
		CreatedAt: now, LastActivity: now,
	}
	r.mu.Lock()
	r.tasks[kind+"/"+id] = t
	r.mu.Unlock()
	if err := r.wake(kit, t); err != nil {
		r.mu.Lock()
		delete(r.tasks, kind+"/"+id)
		r.mu.Unlock()
		return View{}, err
	}
	return r.steer(kit, t, agent, message)
}

// Steer gives task kind/id a message from agent: joined to its stream between steps while it
// works, held until Ankur hands it back while he has it paused, or starting its next stretch
// of work, after waking it when it sleeps or was stopped: a stopped task revives with its
// history.
func (r *Runner) Steer(kind, id, agent, message string) (View, error) {
	kit, err := r.kit(kind)
	if err != nil {
		return View{}, err
	}
	r.mu.Lock()
	t, ok := r.tasks[kind+"/"+id]
	r.mu.Unlock()
	if !ok {
		return View{}, Error{http.StatusNotFound, "not_found", fmt.Sprintf("task/%s/%s does not exist or was forgotten after 24 idle hours", kind, id)}
	}
	t.wakeMu.Lock()
	defer t.wakeMu.Unlock()
	r.mu.Lock()
	stopped, asleep := t.Status == StatusStopped, t.Status == StatusAsleep
	done := t.loopDone
	r.mu.Unlock()
	if stopped && done != nil {
		<-done
	}
	if stopped || asleep {
		if err := r.wake(kit, t); err != nil {
			return View{}, err
		}
	}
	return r.steer(kit, t, agent, message)
}

// steer queues message for a working or paused helper, or appends it and starts the loop.
func (r *Runner) steer(kit Kit, t *Task, agent, message string) (View, error) {
	r.mu.Lock()
	t.SteeredBy = agent
	t.LastActivity = time.Now().UTC()
	r.record(t, entrySteer, &steerRow{From: agent, Message: clipRunes(message, logLongMax), Held: t.Status == StatusPaused, Start: len(t.History) == 0})
	if t.Status == StatusWorking || t.Status == StatusPaused {
		t.Pending = append(t.Pending, Steer{From: agent, Message: message})
		r.mu.Unlock()
		return r.view(kit, t), r.save(t)
	}
	text := Block{"type": "text", "text": fmt.Sprintf("[Steer from %s]\n%s\n\n[State of the work]\n%s", agent, message, kit.State(t))}
	if n := len(t.History); n > 0 && t.History[n-1].Role == "user" {
		t.History[n-1].Content = append(t.History[n-1].Content, text)
	} else {
		t.History = append(t.History, Message{Role: "user", Content: []Block{text}})
	}
	t.startLoop()
	r.announce(t)
	r.mu.Unlock()
	if err := r.save(t); err != nil {
		return View{}, err
	}
	go r.run(kit, t)
	return r.view(kit, t), nil
}

// find returns task kind/id and its kit, or a not_found Error.
func (r *Runner) find(kind, id string) (Kit, *Task, error) {
	kit, err := r.kit(kind)
	if err != nil {
		return nil, nil, err
	}
	r.mu.Lock()
	t, ok := r.tasks[kind+"/"+id]
	r.mu.Unlock()
	if !ok {
		return nil, nil, Error{http.StatusNotFound, "not_found", fmt.Sprintf("task/%s/%s does not exist", kind, id)}
	}
	return kit, t, nil
}

// interrupted reports whether t is no longer working, which ends its helper loop at the next
// boundary: Ankur paused it.
func (r *Runner) interrupted(t *Task) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return t.Status != StatusWorking
}

// conflict is the Error for a pause, resume or stop the task's status does not allow.
func conflict(t *Task, status Status, want string) Error {
	return Error{http.StatusConflict, "conflict", fmt.Sprintf("task/%s/%s is %s; only %s", t.Kind, t.ID, status, want)}
}

// Drive records that Ankur is acting on the resource of kind that tasks hold (a browser tab
// or a tmux session): every awake task holding it counts the input as activity, so it neither
// sleeps nor is forgotten while he drives, and a working helper is paused at its next boundary
// while an idle or asking one is paused at once, so steers sent to it wait until he hands it
// back. Tasks that hold other tabs are not touched. It reports whether a task changed status;
// input for a resource no awake task holds changes nothing. It is called for every input event, so it only takes the runner's lock.
func (r *Runner) Drive(kind, resource string) bool {
	r.mu.Lock()
	var paused []*Task
	for _, candidate := range r.tasks {
		if candidate.Kind != kind || candidate.Status == StatusAsleep || candidate.Status == StatusStopped || !r.holds(candidate, resource) {
			continue
		}
		candidate.LastActivity = time.Now().UTC()
		if candidate.Status == StatusPaused {
			continue
		}
		candidate.pausedFrom = candidate.Status
		candidate.pauseNoticed = false
		candidate.parked = false
		candidate.Status = StatusPaused
		r.announce(candidate)
		paused = append(paused, candidate)
	}
	r.mu.Unlock()
	for _, t := range paused {
		if err := r.save(t); err != nil {
			slog.Error("helper save failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
		}
	}
	return len(paused) > 0
}

// holds reports whether t holds resource: by the kit's own answer when it has one, else when
// resource is the task's. Callers hold r.mu.
func (r *Runner) holds(t *Task, resource string) bool {
	if hk, ok := r.kits[t.Kind].(holderKit); ok {
		return hk.Holds(t, resource)
	}
	return t.Resource == resource
}

// Pause pauses task kind/id's helper: a working one takes no new step once the one under way
// ends, and an idle or asking one holds the steers it is sent. Pausing a paused task changes
// nothing; an asleep task is a conflict.
func (r *Runner) Pause(kind, id string) (View, error) {
	kit, t, err := r.find(kind, id)
	if err != nil {
		return View{}, err
	}
	r.mu.Lock()
	switch t.Status {
	case StatusPaused:
	case StatusWorking, StatusIdle, StatusAsking:
		t.pausedFrom = t.Status
		t.pauseNoticed = false
		t.parked = false
		t.Status = StatusPaused
		t.LastActivity = time.Now().UTC()
		r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: "ankur took over"})
		r.announce(t)
	default:
		status := t.Status
		r.mu.Unlock()
		return View{}, conflict(t, status, "an awake task can be paused")
	}
	r.mu.Unlock()
	return r.view(kit, t), r.save(t)
}

// Resume hands a paused task back to its helper with the note Ankur wrote, if any, and the
// state of the work as he left it, and starts its loop again. Steers held while he drove
// join the same turn. The hand back waits for the paused loop to finish the step it was in,
// so a task can stay paused for a moment after Resume answers, and a second Resume in that
// moment changes nothing. A task that was idle or asking when he took it has no loop to
// continue: see handBackIdle. A task that is not paused is a conflict.
func (r *Runner) Resume(kind, id, note string) (View, error) {
	kit, t, err := r.find(kind, id)
	if err != nil {
		return View{}, err
	}
	r.mu.Lock()
	if t.Status != StatusPaused {
		status := t.Status
		r.mu.Unlock()
		return View{}, conflict(t, status, "a paused task can be resumed")
	}
	if t.resuming {
		r.mu.Unlock()
		return r.view(kit, t), nil
	}
	t.resuming = true
	if t.pausedFrom != StatusWorking {
		r.mu.Unlock()
		return r.handBackIdle(kit, t, note)
	}
	done := t.loopDone
	r.mu.Unlock()
	select {
	case <-done:
		return r.handBackNow(kit, t, note)
	default:
	}
	go func() {
		<-done
		if _, err := r.handBackNow(kit, t, note); err != nil {
			slog.Error("helper resume failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
		}
	}()
	return r.view(kit, t), nil
}

// handBackNow hands t back to its helper and starts its loop, unless a stop came first. t.wakeMu
// keeps the sweep from putting the resource to sleep between the check for a parked resource
// and the hand back.
func (r *Runner) handBackNow(kit Kit, t *Task, note string) (View, error) {
	t.wakeMu.Lock()
	defer t.wakeMu.Unlock()
	return r.handBackWorking(kit, t, note)
}

// handBackWorking wakes t's resource if it was parked, then hands t back and starts its loop.
// resuming stays set until the hand back has run, so a second Resume changes nothing. The
// caller holds t.wakeMu and has set resuming.
func (r *Runner) handBackWorking(kit Kit, t *Task, note string) (View, error) {
	r.mu.Lock()
	if t.Status != StatusPaused || !t.resuming {
		r.mu.Unlock()
		return r.view(kit, t), nil
	}
	parked := t.parked
	r.mu.Unlock()
	if parked {
		if err := r.wake(kit, t); err != nil {
			r.mu.Lock()
			t.resuming = false
			r.mu.Unlock()
			return View{}, err
		}
	}
	r.mu.Lock()
	if t.Status != StatusPaused || !t.resuming {
		r.mu.Unlock()
		return r.view(kit, t), nil
	}
	t.parked = false
	r.handBack(kit, t, note)
	r.mu.Unlock()
	if err := r.save(t); err != nil {
		return View{}, err
	}
	go r.run(kit, t)
	return r.view(kit, t), nil
}

// handBackIdle hands back a task that was idle or asking when Ankur took it. Its helper has no
// loop to continue, so with no steer held it goes back to the status it had, and his note
// waits in its history for the next steer; with steers held it starts the stretch they ask
// for, preceded by his note and the state of the work, as a working task would. The caller has
// set resuming.
func (r *Runner) handBackIdle(kit Kit, t *Task, note string) (View, error) {
	t.wakeMu.Lock()
	defer t.wakeMu.Unlock()
	r.mu.Lock()
	if t.Status != StatusPaused || !t.resuming {
		r.mu.Unlock()
		return r.view(kit, t), nil
	}
	if len(t.Pending) > 0 {
		r.mu.Unlock()
		return r.handBackWorking(kit, t, note)
	}
	t.resuming = false
	t.Status = t.pausedFrom
	if t.parked {
		t.Status, t.parked = StatusAsleep, false
	}
	t.LastActivity = time.Now().UTC()
	r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: "resume"})
	r.announce(t)
	if note = strings.TrimSpace(note); note != "" {
		text := Block{"type": "text", "text": "[Hand back from Ankur]\n" + note}
		if n := len(t.History); n > 0 && t.History[n-1].Role == "user" {
			t.History[n-1].Content = append(t.History[n-1].Content, text)
		} else {
			t.History = append(t.History, Message{Role: "user", Content: []Block{text}})
		}
	}
	r.mu.Unlock()
	return r.view(kit, t), r.save(t)
}

// handBack gives a paused helper its loop back: a turn with the summary of what Ankur did
// (or the plain fact that he drove, when there is none), and the state of the work now,
// joined by the steers held while he drove. The task is working again. Callers hold r.mu.
func (r *Runner) handBack(kit Kit, t *Task, summary string) {
	head := "[Resumed after Ankur drove]"
	follow := fmt.Sprintf("Ankur used this %s while you were paused. What he did is not replayed to you: look at it again before your next step.", t.Kind)
	if summary = strings.TrimSpace(summary); summary != "" {
		head = "[Hand back from Ankur]\n" + summary
		follow = fmt.Sprintf("That is a summary of what Ankur did in this %s while you were paused. Look at the %s again before your next step.", t.Kind, screenOf(t.Kind))
	}
	blocks := []Block{{"type": "text", "text": fmt.Sprintf("%s\n\n%s\n\n[State of the work]\n%s", head, follow, kit.State(t))}}
	for _, s := range t.Pending {
		blocks = append(blocks, Block{"type": "text", "text": fmt.Sprintf("[Steer from %s]\n%s", s.From, s.Message)})
		t.SteeredBy = s.From
	}
	t.Pending = nil
	if n := len(t.History); n > 0 && t.History[n-1].Role == "user" {
		t.History[n-1].Content = append(t.History[n-1].Content, blocks...)
	} else {
		t.History = append(t.History, Message{Role: "user", Content: blocks})
	}
	t.resuming = false
	t.startLoop()
	t.LastActivity = time.Now().UTC()
	r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: "resume"})
	r.announce(t)
}

// screenOf is what a task of the kind shows Ankur: a browser's page or a terminal's pane.
func screenOf(kind string) string {
	if kind == "browser" {
		return "page"
	}
	return "terminal"
}

// Stop ends a paused task's work once its loop has finished the step it was in: its resource
// goes to sleep with its history kept and the steers held while Ankur drove are dropped. The
// agent whose steer it was answering is told in a stopped report when the task was working or
// steers were dropped; an idle or asking task had already reported. A task that is not paused
// is a conflict.
func (r *Runner) Stop(kind, id string) (View, error) {
	kit, t, err := r.find(kind, id)
	if err != nil {
		return View{}, err
	}
	r.mu.Lock()
	if t.Status != StatusPaused {
		status := t.Status
		r.mu.Unlock()
		return View{}, conflict(t, status, "a paused task can be stopped")
	}
	held := len(t.Pending)
	wasWorking := t.pausedFrom == StatusWorking
	t.Pending = nil
	t.resuming = false
	done := t.loopDone
	r.mu.Unlock()
	if done != nil {
		<-done
	}
	if err := kit.Sleep(t); err != nil {
		return View{}, fmt.Errorf("sleep task/%s/%s: %w", t.Kind, t.ID, err)
	}
	r.mu.Lock()
	t.Status = StatusAsleep
	r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: "stop"})
	r.announce(t)
	if !wasWorking && held == 0 {
		t.LastActivity = time.Now().UTC()
		r.mu.Unlock()
		return r.view(kit, t), r.save(t)
	}
	text := "Ankur stopped this task while he was driving it."
	if held > 0 {
		text += fmt.Sprintf(" %d steer(s) sent while he drove were not read.", held)
	}
	report := r.newReport(t, "stopped", text, nil, "")
	t.LastActivity = report.At
	r.mu.Unlock()
	if err := r.save(t); err != nil {
		slog.Error("helper save failed", "code", "internal_error", "task", report.Task, "err", err)
	}
	r.publish(report)
	return r.view(kit, t), nil
}

// Halt is the hard stop: whatever the task is doing, it ends in status stopped. Its loop takes
// no further step (a tool call already running is cut short by the kill and its result
// dropped), its resource and every process under it are killed, and held steers are dropped.
// Its history is kept: a later steer revives it. An asleep task has no resource to kill. The
// agent whose steer was in flight is told in a stopped report. Halting a stopped task only
// repeats the kill.
func (r *Runner) Halt(kind, id string) (View, error) {
	kit, t, err := r.find(kind, id)
	if err != nil {
		return View{}, err
	}
	r.mu.Lock()
	wasStopped := t.Status == StatusStopped
	holdsResource := t.Status != StatusAsleep && (!wasStopped || t.Resource != "")
	inFlight := t.Status == StatusWorking || t.Status == StatusPaused || len(t.Pending) > 0
	held := len(t.Pending)
	state := ""
	if inFlight && holdsResource {
		state = kit.State(t)
	}
	t.Status = StatusStopped
	t.Pending = nil
	t.resuming = false
	t.LastActivity = time.Now().UTC()
	r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: "halt"})
	r.announce(t)
	r.mu.Unlock()
	if holdsResource {
		if err := kit.Halt(t); err != nil {
			return View{}, fmt.Errorf("halt task/%s/%s: %w", t.Kind, t.ID, err)
		}
		t.Resource = ""
	}
	if wasStopped || !inFlight {
		return r.view(kit, t), r.save(t)
	}
	text := "This task was stopped; its resource and every process it started were killed."
	if t.Kind == "browser" {
		text = "This task was stopped; the tabs it opened were closed."
	}
	if held > 0 {
		text += fmt.Sprintf(" %d steer(s) were not read.", held)
	}
	if state != "" {
		text += "\n[State of the work when it stopped]\n" + state
	}
	r.mu.Lock()
	report := r.newReport(t, "stopped", text, nil, "")
	r.mu.Unlock()
	if err := r.save(t); err != nil {
		slog.Error("helper save failed", "code", "internal_error", "task", report.Task, "err", err)
	}
	slog.Info("helper halted", "task", report.Task)
	r.publish(report)
	return r.view(kit, t), nil
}

// wake starts t's resource, first putting the longest-idle awake task of its kind to sleep
// while memory is short. With nothing left to put to sleep it fails busy.
func (r *Runner) wake(kit Kit, t *Task) error {
	for {
		room, err := kit.Room()
		if err != nil {
			return err
		}
		if room {
			break
		}
		victim := r.longestIdle(t.Kind)
		if victim == nil {
			return Error{http.StatusConflict, "busy", fmt.Sprintf("not enough memory to wake another %s, and every awake one is working", t.Kind)}
		}
		if err := r.sleep(kit, victim, "memory"); err != nil {
			return err
		}
	}
	if err := kit.Wake(t); err != nil {
		return fmt.Errorf("wake task/%s/%s: %w", t.Kind, t.ID, err)
	}
	r.mu.Lock()
	if t.Status == StatusAsleep || t.Status == StatusStopped {
		t.Status = StatusIdle
	}
	r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: "wake"})
	r.announce(t)
	r.mu.Unlock()
	return nil
}

// longestIdle is the awake, not working task of kind that has been idle longest, or nil.
func (r *Runner) longestIdle(kind string) *Task {
	r.mu.Lock()
	defer r.mu.Unlock()
	var oldest *Task
	for _, t := range r.tasks {
		if t.Kind != kind || (t.Status != StatusIdle && t.Status != StatusAsking) {
			continue
		}
		if oldest == nil || t.LastActivity.Before(oldest.LastActivity) {
			oldest = t
		}
	}
	return oldest
}

// sleep stops t's resource and marks it asleep, keeping its history; reason is logged.
func (r *Runner) sleep(kit Kit, t *Task, reason string) error {
	if err := kit.Sleep(t); err != nil {
		return fmt.Errorf("sleep task/%s/%s: %w", t.Kind, t.ID, err)
	}
	r.mu.Lock()
	t.Status = StatusAsleep
	r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: reason})
	r.announce(t)
	r.mu.Unlock()
	return r.save(t)
}

// Sweep puts tasks idle past their kind's limit to sleep, forgets tasks idle past
// forgetAfter, and tells the agent of a working task that Ankur has left paused for
// pauseNoticeAfter that it still is. Failures are logged; the next sweep tries again.
func (r *Runner) Sweep(now time.Time) {
	r.mu.Lock()
	tasks := make([]*Task, 0, len(r.tasks))
	for _, t := range r.tasks {
		tasks = append(tasks, t)
	}
	r.mu.Unlock()
	for _, t := range tasks {
		kit := r.kits[t.Kind]
		r.mu.Lock()
		status, idle := t.Status, now.Sub(t.LastActivity)
		r.mu.Unlock()
		switch {
		case idle > forgetAfter && status != StatusWorking && status != StatusPaused:
			if status != StatusAsleep && status != StatusStopped {
				if err := r.sleep(kit, t, "forget"); err != nil {
					slog.Error("helper sleep failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
					continue
				}
			}
			r.mu.Lock()
			delete(r.tasks, t.Kind+"/"+t.ID)
			r.record(t, entryState, &stateRow{Status: "forgotten", Reason: "forget"})
			if sk, ok := kit.(statusKit); ok {
				sk.StatusChanged(t, "")
			}
			r.mu.Unlock()
			if err := os.Remove(r.path(t)); err != nil {
				slog.Error("helper forget failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
			}
		case status == StatusPaused && idle > pauseNoticeAfter:
			r.noticePaused(t, idle)
			r.parkPaused(kit, t)
		case (status == StatusIdle || status == StatusAsking) && idle > kit.IdleSleep():
			if err := r.sleep(kit, t, "idle"); err != nil {
				slog.Error("helper sleep failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
			}
		}
	}
	if err := r.journal.pruneDue(now); err != nil {
		slog.Error("helper log prune failed", "code", "internal_error", "err", err)
	}
}

// noticePaused tells t's steering agent, once per pause, that Ankur has not handed it back.
// It publishes a needs_input report and leaves the task paused. A task that was idle or asking
// when he took it has no agent waiting on it, so it says nothing.
func (r *Runner) noticePaused(t *Task, idle time.Duration) {
	r.mu.Lock()
	if t.Status != StatusPaused || t.pauseNoticed || t.pausedFrom != StatusWorking {
		r.mu.Unlock()
		return
	}
	t.pauseNoticed = true
	report := r.newReport(t, "needs_input", fmt.Sprintf("Ankur took over this task's %s %d minutes ago and has not handed it back. The task is paused and does not move until he does; a steer you send is held until then. Decide whether to wait, or to stop the task.", t.Kind, int(idle.Minutes())), nil, "")
	r.mu.Unlock()
	if err := r.save(t); err != nil {
		slog.Error("helper save failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
	}
	r.publish(report)
}

// parkPaused puts the resource of t, still paused, to sleep once, so an abandoned takeover does
// not hold it for ever. The hand back wakes it, and the helper looks at the work again before it
// acts, as after any takeover. A working loop that has not ended its step keeps its resource.
func (r *Runner) parkPaused(kit Kit, t *Task) {
	t.wakeMu.Lock()
	defer t.wakeMu.Unlock()
	r.mu.Lock()
	done, workingFrom := t.loopDone, t.pausedFrom == StatusWorking
	if t.Status != StatusPaused || t.parked || t.resuming {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	if workingFrom {
		select {
		case <-done:
		default:
			return
		}
	}
	release := kit.Sleep
	if pk, ok := kit.(parkKit); ok {
		release = pk.Park
	}
	if err := release(t); err != nil {
		slog.Error("helper sleep failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
		return
	}
	r.mu.Lock()
	t.parked = true
	r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: "paused idle"})
	r.mu.Unlock()
}

// RunSweeper sweeps every sweepInterval until stop is closed.
func (r *Runner) RunSweeper(stop <-chan struct{}) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			r.Sweep(now)
		}
	}
}

// List is every task, most recently active first.
func (r *Runner) List() []View {
	r.mu.Lock()
	tasks := make([]*Task, 0, len(r.tasks))
	for _, t := range r.tasks {
		tasks = append(tasks, t)
	}
	r.mu.Unlock()
	out := make([]View, len(tasks))
	var wg sync.WaitGroup
	for i, t := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = r.view(r.kits[t.Kind], t)
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].LastActivity.After(out[j].LastActivity) })
	return out
}

// Get is one task, or not_found.
func (r *Runner) Get(kind, id string) (View, error) {
	kit, err := r.kit(kind)
	if err != nil {
		return View{}, err
	}
	r.mu.Lock()
	t, ok := r.tasks[kind+"/"+id]
	r.mu.Unlock()
	if !ok {
		return View{}, Error{http.StatusNotFound, "not_found", fmt.Sprintf("task/%s/%s does not exist", kind, id)}
	}
	return r.view(kit, t), nil
}

// view is t as GET /tasks shows it. A live read of a stalled resource waits out its timeout, so
// it runs after the runner's lock is released: one wedged browser must not hold up every other
// call on the runner.
func (r *Runner) view(kit Kit, t *Task) View {
	r.mu.Lock()
	pager, live := kit.(frontPager)
	tabbed, hasTabs := kit.(tabbedKit)
	awake := t.Status != StatusAsleep
	state := ""
	if awake && !live {
		state = kit.State(t)
	}
	v := View{
		Task: "task/" + t.Kind + "/" + t.ID, Kind: t.Kind, ID: t.ID, Owner: t.Owner, SteeredBy: t.SteeredBy,
		Purpose: clip(t.Purpose, purposeChars), Status: t.Status, Resource: t.Resource, State: state,
		CreatedAt: t.CreatedAt, LastActivity: t.LastActivity, LastReport: t.LastReport,
	}
	r.mu.Unlock()
	if awake && live {
		v.State = kit.State(t)
		v.ActiveURL = pager.FrontURL(t)
	}
	if hasTabs {
		v.Tabs = tabbed.Tabs(t)
	}
	return v
}

// path is where t is saved.
func (r *Runner) path(t *Task) string {
	return filepath.Join(r.dir, t.Kind+"-"+t.ID+".json")
}

// save writes t through a temp file and rename.
func (r *Runner) save(t *Task) error {
	r.mu.Lock()
	t.memoMu.Lock()
	raw, err := json.Marshal(t)
	t.memoMu.Unlock()
	r.mu.Unlock()
	if err != nil {
		return fmt.Errorf("encode task: %w", err)
	}
	tmp, err := os.CreateTemp(r.dir, "task.tmp.*")
	if err != nil {
		return fmt.Errorf("create task temp: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write task temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close task temp: %w", err)
	}
	if err := os.Rename(tmp.Name(), r.path(t)); err != nil {
		return fmt.Errorf("write task: %w", err)
	}
	return nil
}

var (
	finishSpec = ToolSpec{
		Name:        toolFinish,
		Description: "Report the result of the work you were steered to do. answer is read inline: exact figures, names, dates and paths, or what stopped you, what you tried and what would get past it. not_read lists each source you did not read and the symptom that stopped you. detail is anything long (full lists, page text, command output) and reaches the agent as a file. files are absolute paths of files to hand back. Your resource stays as it is for the next steer.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"answer"},
			"properties": map[string]any{
				"answer": map[string]any{"type": "string", "description": "The answer, as the agent should read it"},
				"not_read": map[string]any{"type": "array", "description": "Sources you did not read", "items": map[string]any{
					"type": "object", "additionalProperties": false, "required": []string{"source", "symptom"},
					"properties": map[string]any{"source": map[string]any{"type": "string", "description": "The page, site or file"}, "symptom": map[string]any{"type": "string", "description": "What happened when you tried"}},
				}},
				"detail": map[string]any{"type": "string", "description": "Long material of any length, handed back as a file"},
				"files":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Absolute paths of files to hand back"},
			},
		},
	}
	askSpec = ToolSpec{
		Name:        toolAsk,
		Description: "Stop and ask the steering agent for something no page or box can give: a one-time code, a choice, a missing fact. Say exactly what you need and where it was sent. Your resource stays as it is, and the answer arrives as the next steer.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"question"},
			"properties": map[string]any{"question": map[string]any{"type": "string", "description": "Exactly what you need, in one or two lines"}},
		},
	}
)

// messages is t's history as the next call sends it, fitted under the prompt limit. Once
// results pass resultsMaxChars, all but the newest keptResultChars of them read as a cleared
// receipt, and all but the newest keptImages screenshots read as the file they were saved to.
// Both only move forward. A request that would pass promptLimitTokens - promptMarginTokens
// loses its oldest turns, whole, in one jump (see dropOldest). fixed is the tokens the system
// prompt and tools take. Callers hold r.mu.
func (r *Runner) messages(t *Task, fixed int) []Message {
	total := 0
	for _, id := range t.ResultOrder {
		if !t.Cleared[id] {
			total += t.ResultSizes[id]
		}
	}
	if total > resultsMaxChars {
		kept := 0
		for i := len(t.ResultOrder) - 1; i >= 0; i-- {
			id := t.ResultOrder[i]
			if t.Cleared[id] {
				continue
			}
			if kept+t.ResultSizes[id] > keptResultChars {
				t.Cleared[id] = true
			} else {
				kept += t.ResultSizes[id]
			}
		}
	}
	dropOldImages(t.History, keptImages)
	out := rendered(t)
	if fixed+promptTokens(out) <= promptLimitTokens-promptMarginTokens {
		return out
	}
	for fixed+promptTokens(out) > promptLimitTokens-promptMarginTokens-promptTrimTokens && dropOldest(t) {
		out = rendered(t)
	}
	return out
}

// rendered is t's history with its cleared results as receipts and earlier steers compacted.
func rendered(t *Task) []Message {
	out := make([]Message, len(t.History))
	for i, m := range t.History {
		content := make([]Block, len(m.Content))
		for j, b := range m.Content {
			if b["type"] == "tool_result" {
				if id, _ := b["tool_use_id"].(string); t.Cleared[id] {
					content[j] = Block{"type": "tool_result", "tool_use_id": id, "content": "[cleared] " + clip(resultText(b), 160), "is_error": b["is_error"]}
					continue
				}
			}
			content[j] = b
		}
		out[i] = Message{Role: m.Role, Content: content}
	}
	return compactSteers(out)
}

// startsSteer reports whether m opens a steer: it carries a steer's text and is the first
// message or follows a finish or ask.
func startsSteer(history []Message, i int) bool {
	hasSteer := false
	for _, b := range history[i].Content {
		if text, _ := b["text"].(string); b["type"] == "text" && strings.HasPrefix(text, "[Steer from ") {
			hasSteer = true
		}
	}
	if !hasSteer {
		return false
	}
	return i == 0 || endsTurn(history[i-1])
}

// endsTurn reports whether m is an assistant message that calls finish or ask.
func endsTurn(m Message) bool {
	for _, b := range m.Content {
		if b["type"] == "tool_use" && (b["name"] == toolFinish || b["name"] == toolAsk) {
			return true
		}
	}
	return false
}

// compactSteers reduces every steer before the newest to its steer message and the report it
// finished with, so a follow-up steer does not carry the earlier steers' pages and calls. A
// steer that ended in ask, or in nothing, stays whole. The newest report message is marked
// as the cache breakpoint, so the next steer reads the compacted history it starts from.
func compactSteers(history []Message) []Message {
	var starts []int
	for i := range history {
		if startsSteer(history, i) {
			starts = append(starts, i)
		}
	}
	if len(starts) < 2 {
		return history
	}
	out := append([]Message{}, history[:starts[0]]...)
	compacted := false
	reportAt := -1
	for n, from := range starts {
		to := len(history)
		if n+1 < len(starts) {
			to = starts[n+1]
		}
		seg := history[from:to]
		head := seg[0]
		if compacted {
			head = withoutResults(head)
		}
		report, ok := finishReport(seg)
		if !ok || n == len(starts)-1 {
			out = append(out, head)
			out = append(out, seg[1:]...)
			compacted = false
			continue
		}
		out = append(out, head, Message{Role: "assistant", Content: []Block{{"type": "text", "text": "[Your report] " + report}}})
		reportAt = len(out) - 1
		compacted = true
	}
	if reportAt >= 0 {
		out[reportAt].CacheBreakpoint = true
	}
	return out
}

// withoutResults is m without its tool results, which answer calls that are no longer there.
func withoutResults(m Message) Message {
	var content []Block
	for _, b := range m.Content {
		if b["type"] != "tool_result" {
			content = append(content, b)
		}
	}
	return Message{Role: m.Role, Content: content}
}

// finishReport is the result of the finish that ends seg.
func finishReport(seg []Message) (string, bool) {
	for i := len(seg) - 1; i >= 0; i-- {
		if seg[i].Role != "assistant" {
			continue
		}
		for _, b := range seg[i].Content {
			if b["type"] == "tool_use" && b["name"] == toolFinish {
				input, _ := b["input"].(map[string]any)
				text, _, _ := finishInput(input)
				return text, true
			}
		}
		return "", false
	}
	return "", false
}

// run is a helper's loop: call the model, run its tools, fold in steers that arrived, until
// it finishes or asks. A failure stops the loop and is reported. When Ankur pauses the task
// the loop ends at the next boundary: a model answer that arrives after the pause is dropped,
// a tool call already running finishes, and the calls after it are answered as not run, so the
// history stays valid for the hand back.
func (r *Runner) run(kit Kit, t *Task) {
	r.mu.Lock()
	done := t.loopDone
	r.mu.Unlock()
	defer close(done)
	seen := map[string]bool{}
	stalled := 0
	for {
		r.mu.Lock()
		broken := historyBreak(t.History)
		tools := append(kit.Tools(), askSpec, finishSpec)
		req := chatRequest{System: kit.Charter(), Messages: r.messages(t, fixedTokens(kit.Charter(), tools)), Tools: tools, ToolChoice: "auto"}
		caller := "nas/helper/" + t.Kind + "/" + t.SteeredBy
		r.mu.Unlock()
		if broken >= 0 {
			r.finish(t, "failed", fmt.Sprintf("history_invalid: message %d breaks the pairing of tool calls and results, so the model would refuse it", broken), nil, "")
			return
		}
		began := time.Now()
		resp, err := r.dwar.complete(caller, req)
		if err != nil {
			r.finish(t, "failed", err.Error(), nil, "")
			return
		}
		r.mu.Lock()
		r.record(t, entryTurn, newTurnRow(resp, time.Since(began)))
		if t.Status != StatusWorking {
			r.mu.Unlock()
			return
		}
		t.History = append(t.History, Message{Role: "assistant", Content: resp.Content})
		r.mu.Unlock()
		var results []Block
		var end Block
		detail := ""
		progressed := false
		uses := 0
		for _, b := range resp.Content {
			if b["type"] != "tool_use" {
				continue
			}
			uses++
			id, _ := b["id"].(string)
			name, _ := b["name"].(string)
			if r.interrupted(t) {
				results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": notRun, "is_error": true})
				continue
			}
			if name == toolFinish && end == nil {
				input, _ := b["input"].(map[string]any)
				_, _, body := finishInput(input)
				path, err := r.writeDetail(t, body)
				if err != nil {
					results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": "detail was not saved: " + err.Error(), "is_error": true})
					continue
				}
				detail = path
			}
			if name == toolFinish || name == toolAsk {
				if end == nil {
					end = b
				}
				results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": "delivered", "is_error": false})
				continue
			}
			input, err := json.Marshal(b["input"])
			if err != nil {
				input = []byte("{}")
			}
			calledAt := time.Now()
			var out string
			var img *Image
			var callErr error
			if ik, ok := kit.(imageKit); ok {
				out, img, callErr = ik.CallImage(t, name, input)
			} else {
				out, callErr = kit.Call(t, name, input)
			}
			isErr := callErr != nil
			if isErr {
				out, img = callErr.Error(), nil
			}
			results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": resultContent(out, img), "is_error": isErr})
			if key := progressKey(kit, t, name, out, isErr); key != "" && !seen[key] {
				seen[key] = true
				progressed = true
			}
			r.mu.Lock()
			r.record(t, entryResult, &resultRow{ToolUseID: id, Name: name, IsError: isErr, Chars: len([]rune(out)), Head: clipRunes(out, logTextMax), Ms: time.Since(calledAt).Milliseconds()})
			t.ResultSizes[id] = len(out)
			t.ResultOrder = append(t.ResultOrder, id)
			r.mu.Unlock()
		}
		if uses == 0 {
			if resp.StopReason == "error" {
				r.finish(t, "failed", "the helper's model stopped with an error and no tool call", nil, "")
				return
			}
			results = append(results, Block{"type": "text", "text": textTurn})
		}
		if progressed {
			stalled = 0
		} else {
			stalled++
		}
		if stalled == noProgressAfter && end == nil {
			results = append(results, Block{"type": "text", "text": noProgress(kit, t)})
		}
		r.mu.Lock()
		if t.Status != StatusWorking {
			if len(results) > 0 {
				t.History = append(t.History, Message{Role: "user", Content: results})
			}
			r.mu.Unlock()
			if err := r.save(t); err != nil {
				slog.Error("helper save failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
			}
			return
		}
		pending := t.Pending
		t.Pending = nil
		if len(pending) > 0 {
			seen, stalled = map[string]bool{}, 0
		}
		for _, s := range pending {
			results = append(results, Block{"type": "text", "text": fmt.Sprintf("[Steer from %s]\n%s", s.From, s.Message)})
			t.SteeredBy = s.From
		}
		t.History = append(t.History, Message{Role: "user", Content: results})
		t.LastActivity = time.Now().UTC()
		r.mu.Unlock()
		if err := r.save(t); err != nil {
			slog.Error("helper save failed", "code", "internal_error", "task", t.Kind+"/"+t.ID, "err", err)
		}
		if end != nil && len(pending) == 0 {
			input, _ := end["input"].(map[string]any)
			if end["name"] == toolAsk {
				question, _ := input["question"].(string)
				r.finish(t, "needs_input", question, nil, "")
				return
			}
			text, files, _ := finishInput(input)
			r.finish(t, "done", text, files, detail)
			return
		}
	}
}

// newReport makes t's next report and records it as its last. Callers hold r.mu.
func (r *Runner) newReport(t *Task, state, text string, files []string, detail string) Report {
	r.seq++
	report := Report{
		Seq: r.seq, Task: "task/" + t.Kind + "/" + t.ID, Kind: t.Kind, ID: t.ID, AgentID: t.SteeredBy,
		State: state, Text: strings.TrimSpace(text), Files: files, Detail: detail, Hosts: []string{}, At: time.Now().UTC(),
	}
	if hk, ok := r.kits[t.Kind].(hostKit); ok {
		report.Hosts = append(report.Hosts, hk.TakeHosts(t)...)
	}
	if report.Files == nil {
		report.Files = []string{}
	}
	t.LastReport = &report
	r.record(t, entryReport, &reportRow{State: state, Text: clipRunes(report.Text, logLongMax), Files: report.Files, Detail: report.Detail})
	return report
}

// finish ends a stretch of work: t goes idle (asking for a question), and its report is
// saved and published. Steers that arrived as the stretch ended start the next one.
func (r *Runner) finish(t *Task, state, text string, files []string, detail string) {
	r.mu.Lock()
	if t.Status == StatusStopped {
		r.mu.Unlock()
		return
	}
	report := r.newReport(t, state, text, files, detail)
	t.Status = StatusIdle
	if state == "needs_input" {
		t.Status = StatusAsking
	}
	r.announce(t)
	t.LastActivity = report.At
	resume := len(t.Pending) > 0
	if resume {
		var steers []Block
		for _, s := range t.Pending {
			steers = append(steers, Block{"type": "text", "text": fmt.Sprintf("[Steer from %s]\n%s", s.From, s.Message)})
			t.SteeredBy = s.From
		}
		t.Pending = nil
		if n := len(t.History); n > 0 && t.History[n-1].Role == "user" {
			t.History[n-1].Content = append(t.History[n-1].Content, steers...)
		} else {
			t.History = append(t.History, Message{Role: "user", Content: steers})
		}
		t.startLoop()
		r.announce(t)
	}
	r.mu.Unlock()
	if resume {
		go r.run(r.kits[t.Kind], t)
	}
	if err := r.save(t); err != nil {
		slog.Error("helper save failed", "code", "internal_error", "task", report.Task, "err", err)
	}
	if state == "failed" {
		slog.Error("helper failed", "code", "helper_failed", "task", report.Task, "msg_detail", text)
	}
	r.publish(report)
}

// finishInput reads a finish call: the report text (the answer, then one "Not read:" line per
// source), the files to hand back and the detail.
func finishInput(input map[string]any) (text string, files []string, detail string) {
	answer, _ := input["answer"].(string)
	lines := []string{strings.TrimSpace(answer)}
	if list, ok := input["not_read"].([]any); ok {
		for _, item := range list {
			entry, _ := item.(map[string]any)
			source, _ := entry["source"].(string)
			symptom, _ := entry["symptom"].(string)
			lines = append(lines, fmt.Sprintf("Not read: %s: %s", source, symptom))
		}
	}
	if list, ok := input["files"].([]any); ok {
		for _, f := range list {
			if path, ok := f.(string); ok {
				files = append(files, path)
			}
		}
	}
	detail, _ = input["detail"].(string)
	return strings.Join(lines, "\n"), files, detail
}

// writeDetail saves a finish's detail under t's folder in the dadi home and returns its path;
// with no detail it returns "".
func (r *Runner) writeDetail(t *Task, detail string) (string, error) {
	if strings.TrimSpace(detail) == "" {
		return "", nil
	}
	path := filepath.Join(r.work.Home, WorkDir, t.ID, fmt.Sprintf("detail-%d.txt", time.Now().UnixNano()))
	err := r.work.AsDadi(func() error {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, []byte(detail), 0o644)
	})
	if err != nil {
		return "", err
	}
	return path, nil
}

// progressKey is the key of what a tool call brought that is new, or "" when it failed or
// brought nothing. Without a kit opinion, a non-empty result is its own key.
func progressKey(kit Kit, t *Task, tool, result string, failed bool) string {
	if failed {
		return ""
	}
	if pk, ok := kit.(progressKit); ok {
		return pk.Progress(t, tool, result)
	}
	if strings.TrimSpace(result) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(result))
	return hex.EncodeToString(sum[:])
}

// noProgress is the fact that the helper's last turns brought nothing new, naming the host of
// the page in front when the kit has one. It is information for the helper's next move and ends
// nothing: the steer's outcome is still the job.
func noProgress(kit Kit, t *Task) string {
	where := ""
	if f, ok := kit.(frontPager); ok {
		if u, err := url.Parse(f.FrontURL(t)); err == nil && u.Hostname() != "" {
			where = " on " + u.Hostname()
		}
	}
	return fmt.Sprintf("[no progress] %d turns brought nothing new%s; what came back was already in front of you. Try the control another way (a fresh ref, find by its name, the keyboard, a different scope) and carry on with the steer.", noProgressAfter, where)
}
