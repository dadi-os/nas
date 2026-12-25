// Package helpers runs Dadi's helpers: one model loop per task, on Dwar's /chat/complete,
// operating one resource for the agent that owns the task. A browser helper works one tab and a
// terminal helper one shell; the loop, statuses, reports, routes and lifecycle are the same for
// both, and the resource is a Kit. A helper is not an agent. Its charter and tools come from its
// kind (see the browser and terminal packages); everything about the job comes in the steer.
package helpers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The kinds of helper.
const (
	BrowserKind  = "browser"
	TerminalKind = "terminal"
)

// knownKinds are the kinds a stored task may have; a kind whose kit did not start is loaded and
// listed, but cannot wake.
var knownKinds = map[string]bool{BrowserKind: true, TerminalKind: true}

const (
	// forgetAfter is how long a task may sit idle before its history is dropped and its id
	// retired (the 24 hours Ankur agreed, 2026-10-29).
	forgetAfter = 24 * time.Hour
	// sweepInterval is how often tasks are checked for sleep and forgetting.
	sweepInterval = 30 * time.Second
	// stepCeiling is how many model turns one stretch of work may take, counted afresh when a
	// steer joins it, before it ends did_not_finish.
	stepCeiling = 60
	// resultChars is the longest a report's answer is, about what an agent reads at a glance;
	// a longer answer is cut and handed over whole as the detail file.
	resultChars = 600
	// instructionChars is how much of a steer the tab's driving field carries.
	instructionChars = 500
	// interruptWait is how long retiring an agent waits for each loop it stopped to end.
	interruptWait = 20 * time.Second
	// resultsMaxChars and keptResultChars bound a helper's history: once its tool results
	// pass resultsMaxChars, all but the newest keptResultChars of them read as a short
	// cleared receipt.
	resultsMaxChars = 120_000
	keptResultChars = 50_000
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
	// notRun is the result of a tool call the helper asked for after its work was interrupted.
	notRun = "[not run] The work was interrupted before this ran. Look again before you act."
	// notAfterEnd is the result of a tool call that came after the finish or ask that ended a turn.
	notAfterEnd = "[not run] It came after the call that ended your work."
	// purposeChars is how much of a task's purpose its view shows.
	purposeChars = 120
	// logLimitDefault and logLimitMax are the default and largest page of a task's log.
	logLimitDefault = 200
	logLimitMax     = 1000
	toolFinish      = "finish"
	toolAsk         = "ask"
	textTurn        = "[continue] Text you write reaches no one. Take the next step with a tool, call ask for something only the steering agent can give, or call finish with the result."
)

// Report states: what a stretch of work ended in.
const (
	StateDone   = "done"
	StateNeeds  = "needs"
	StateFailed = "failed"
	// StateDidNotFinish is a stretch that reached stepCeiling, or that a Nas restart cut short.
	StateDidNotFinish = "did_not_finish"
	StateInterrupted  = "interrupted"
)

// Reasons a loop is interrupted, each the text of the report it ends with.
const (
	ReasonInterrupted = "interrupted by Ankur; the work so far stays as it is for the next steer"
	ReasonStopped     = "stopped: its tab or shell and everything started in it were closed; a steer wakes the task with its history"
	ReasonRetired     = "interrupted: the agent was retired"
)

// restartText is what the agent hears of a stretch of work a Nas restart cut short.
const restartText = "did not finish: Nas restarted while the helper worked, so what it had done is unknown; look before repeating anything. A steer carries on with the task's history."

// Status is where a task stands: its helper is working, idle after a report, waiting on an
// answer it asked for (a report of state needs), or asleep with its resource let go and its
// history kept.
type Status string

const (
	StatusWorking Status = "working"
	StatusIdle    Status = "idle"
	StatusAsking  Status = "asking"
	StatusAsleep  Status = "asleep"
)

// Kit is one kind of helper: its charter and tools, and the resource a task of the kind works in
// (a browser tab, a shell). A tool's error is shown to the model as the tool's result.
type Kit interface {
	Kind() string
	Charter() string
	Tools() []ToolSpec
	// Wake gives t a live resource and sets t.Resource and t.Tab: the one where names, else the
	// one t.Resource still names, else a new one. It fails busy when there is no room for one.
	Wake(t *Task, where Where) error
	// Sleep lets go of t's resource, keeping what Wake restores.
	Sleep(t *Task) error
	// Close ends t's resource and everything started in it. It is safe to repeat.
	Close(t *Task) error
	// Interrupt cuts short what t's helper has running in its resource, leaving the resource
	// alive: a terminal kills the running command now, a browser lets its current action
	// complete. It is safe when nothing runs.
	Interrupt(t *Task) error
	// Call runs one tool on t's resource and returns its text and the picture it took, if any.
	Call(ctx context.Context, t *Task, name string, input json.RawMessage) (string, *Image, error)
	// State is the short state of the work (the tab's page, or the directory and files touched).
	// It is read for every view and must not wait on the resource.
	State(t *Task) string
	// Expired reports whether the awake task t, idle and not working for idle, should let go of
	// its resource: a shell after an agent tab's hour, a browser task once its tab is gone.
	Expired(t *Task, idle time.Duration) bool
	// Drive says on t's resource that its loop d works on it, or with nil that none does; both
	// count as use of the resource.
	Drive(t *Task, d *Driving)
	// TakeHosts is the host names t's resource navigated since the last call, in first-visit
	// order; nil for a resource that navigates nothing.
	TakeHosts(t *Task) []string
	// Address is the address of the page t's resource shows, "" for one that shows none.
	Address(t *Task) string
}

// TabLister is a kit whose resources an agent lists itself: the browser's tabs.
type TabLister interface {
	Tabs(agent string) []TabSummary
}

// TabSummary is one open agent tab as the kit lists it.
type TabSummary struct {
	Tab        string
	Domain     string
	Title      string
	URL        string
	LastUsedAt time.Time
}

// BrowserTab is one entry of GET /tasks/browser/tabs.
type BrowserTab struct {
	Tab             string `json:"tab"`
	Domain          string `json:"domain"`
	Title           string `json:"title"`
	URL             string `json:"url"`
	MinutesSinceUse int    `json:"minutes_since_use"`
	Working         bool   `json:"working"`
}

// Driving says which loop works on a resource, for its tab.
type Driving struct {
	Task        string
	Since       time.Time
	Instruction string
}

// Where says where a new task works: a terminal in Cwd, a browser task on Tab, an open tab of
// the agent's own. An empty field takes the kit's default (the owner's home, a new tab).
type Where struct {
	Cwd string
	Tab string
}

// Task is one helper task, addressed task/<kind>/<id>. Its fields persist across sleep and Nas
// restarts; a kit keeps what it needs to wake in Resource, Cwd and its notes (Note, Notes), which
// are safe to change while the task is being listed.
type Task struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Owner string `json:"owner"`
	// SteeredBy is the agent whose steer the helper is working on; its result goes there. Only the
	// owner steers a task, so it is the owner.
	SteeredBy string `json:"steered_by"`
	// Purpose is the whole first steer; views clip it.
	Purpose string `json:"purpose"`
	Status  Status `json:"status"`
	// Resource is what the task works in: a browser task's tab id, which it keeps while asleep so
	// that a start naming the tab finds the task, or a terminal task's session id.
	Resource string `json:"resource,omitempty"`
	// Tab is the agent tab showing the task's work while it is awake (a browser task's tab, a
	// terminal task's shell tab); its kit sets it in Wake and clears it in Sleep and Close. It is
	// not saved: a Nas restart drops agent tabs.
	Tab          string            `json:"-"`
	Cwd          string            `json:"cwd,omitempty"`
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
	// ends. workSince and instruction are when that loop started and the steer that started it;
	// interruptedBy is the reason its loop was interrupted, empty until it is; closing is set when
	// the task's resource is closed under a working loop, which leaves it asleep when the loop
	// ends. All five are guarded by the runner's lock and are not saved.
	loopDone      chan struct{}
	workSince     time.Time
	instruction   string
	interruptedBy string
	closing       bool
}

// startLoop marks t working with a new loop about to run on it for the steer instruction and
// returns what its resource shows of it. Callers hold the runner's lock.
func (t *Task) startLoop(instruction string) *Driving {
	t.Status = StatusWorking
	t.workSince = time.Now().UTC()
	t.instruction = clipRunes(instruction, instructionChars)
	t.interruptedBy = ""
	t.loopDone = make(chan struct{})
	return &Driving{Task: "task/" + t.Kind + "/" + t.ID, Since: t.workSince, Instruction: t.instruction}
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

// Report is what a helper hands back: State is one of the report states. Text is the answer, cut
// to about resultChars, followed by one "Not read:" line per source the helper did not read.
// Detail is the absolute path of the file holding what the helper put in its finish's detail (or
// its whole answer when that was cut), empty when there is none. Seq orders reports across all
// tasks since Nas started.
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
	// Tab is the agent tab the task was awake in when it reported; omitted when there is none.
	Tab string `json:"tab,omitempty"`
	// Hosts is the host names the task's resource navigated since its last report, in first-visit
	// order; empty for a terminal task.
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
	// Tab is the agent tab the task is awake in; omitted when there is none. The link is
	// tab://<id>.
	Tab string `json:"tab,omitempty"`
	// ActiveURL is the address of the page the task's resource shows while it works; omitted
	// otherwise and for a shell.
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

// Workspace is the owner's home a finish's detail is written under, and how to write there as the
// user the helpers' shells run as.
type Workspace struct {
	// Cache is the helpers' own folder for the files they make (details, command logs, extracts,
	// screenshots): dadi's, outside every person's home.
	Cache  string
	AsDadi func(fn func() error) error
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

// NewRunner loads the tasks saved under dir, each asleep, and publishes a did_not_finish report
// for each one a restart cut short (see loadTasks). kits are the kinds that can wake; a kind left
// out (the browser, when it did not start) is still loaded and listed. work is where a finish's
// detail is written. publish receives every report as it is made.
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
	reports, err := r.loadTasks()
	if err != nil {
		return nil, err
	}
	reports = append(reports, r.upgradeRunRecords()...)
	for _, report := range reports {
		r.publish(report)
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
		AgentID string `json:"agent_id"`
		Message string `json:"message"`
		Cwd     string `json:"cwd"`
		Tab     string `json:"tab"`
	}
	read := func(w http.ResponseWriter, req *http.Request) (steerBody, bool) {
		var body steerBody
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.AgentID == "" || strings.TrimSpace(body.Message) == "" {
			writeError(w, req, http.StatusBadRequest, "invalid_request", "body must be {agent_id, message, cwd?, tab?}")
			return body, false
		}
		return body, true
	}
	mux.HandleFunc("POST /tasks/{kind}", func(w http.ResponseWriter, req *http.Request) {
		body, ok := read(w, req)
		if !ok {
			return
		}
		view, err := r.Start(req.PathValue("kind"), body.AgentID, body.Message, Where{Cwd: body.Cwd, Tab: body.Tab})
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
	mux.HandleFunc("POST /tasks/{kind}/{id}/interrupt", func(w http.ResponseWriter, req *http.Request) {
		view, err := r.Interrupt(req.PathValue("kind"), req.PathValue("id"))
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
	mux.HandleFunc("GET /tasks/browser/tabs", func(w http.ResponseWriter, req *http.Request) {
		kit, err := r.kit(BrowserKind)
		if err != nil {
			fail(w, req, err)
			return
		}
		agent := req.URL.Query().Get("agent_id")
		if agent == "" {
			writeError(w, req, http.StatusBadRequest, "invalid_request", "agent_id is required")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tabs": r.browserTabs(kit.(TabLister), agent)})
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

// browserTabs is agent's open tabs, each saying whether a task works on it.
func (r *Runner) browserTabs(kit TabLister, agent string) []BrowserTab {
	now := time.Now()
	out := []BrowserTab{}
	for _, t := range kit.Tabs(agent) {
		status, _, _ := r.Holder(BrowserKind, t.Tab)
		out = append(out, BrowserTab{Tab: t.Tab, Domain: t.Domain, Title: t.Title, URL: t.URL, MinutesSinceUse: int(now.Sub(t.LastUsedAt).Round(time.Minute).Minutes()), Working: status == StatusWorking})
	}
	return out
}

// record appends row to t's log as the agent now steering t; a failure is logged and the
// work goes on. Callers hold r.mu.
func (r *Runner) record(t *Task, typ string, row entry) {
	h := row.header()
	h.Type, h.Agent = typ, t.SteeredBy
	if err := r.journal.append(t.Kind, t.ID, row); err != nil {
		slog.Error("helper log failed", "code", LogInternal, "task", t.Kind+"/"+t.ID, "err", err)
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

// kit returns the kit for kind: a not_found Error for a kind there is none of, web_unavailable for
// the browser when it did not start.
func (r *Runner) kit(kind string) (Kit, error) {
	if kit, ok := r.kits[kind]; ok {
		return kit, nil
	}
	if kind == BrowserKind {
		return nil, Error{http.StatusServiceUnavailable, CodeWebUnavailable, "the browser is unavailable"}
	}
	return nil, Error{http.StatusNotFound, "not_found", fmt.Sprintf("no helper kind %q", kind)}
}

// holding is the task of kind whose resource is resource, or nil.
func (r *Runner) holding(kind, resource string) *Task {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.tasks {
		if t.Kind == kind && t.Resource == resource {
			return t
		}
	}
	return nil
}

// Start creates a task of kind owned by agent, wakes its resource where says and starts its
// helper on message. A start naming a tab that a task of agent's holds, awake or asleep, steers
// that task instead; one that another agent's task holds is not_your_tab.
func (r *Runner) Start(kind, agent, message string, where Where) (View, error) {
	kit, err := r.kit(kind)
	if err != nil {
		return View{}, err
	}
	if where.Tab != "" {
		if t := r.holding(kind, where.Tab); t != nil {
			if t.Owner != agent {
				return View{}, Error{http.StatusForbidden, CodeNotYourTab, fmt.Sprintf("tab %s is not one of your tabs; steer one of yours, or start without tab to open a new one", where.Tab)}
			}
			return r.Steer(kind, t.ID, agent, message)
		}
	}
	id, err := newID()
	if err != nil {
		return View{}, err
	}
	now := time.Now().UTC()
	t := &Task{
		ID: id, Kind: kind, Owner: agent, SteeredBy: agent, Purpose: strings.TrimSpace(message),
		Status: StatusAsleep, Memo: map[string]string{}, ResultSizes: map[string]int{}, Cleared: map[string]bool{},
		CreatedAt: now, LastActivity: now,
	}
	r.mu.Lock()
	r.tasks[kind+"/"+id] = t
	r.mu.Unlock()
	if err := r.wake(kit, t, where); err != nil {
		r.mu.Lock()
		delete(r.tasks, kind+"/"+id)
		r.mu.Unlock()
		return View{}, err
	}
	return r.steer(kit, t, agent, message)
}

// Steer gives task kind/id a message from agent, its owner: joined to its history before the
// next step while it works, or starting its next stretch of work, after waking it when it is
// asleep. A steer from any other agent is not_your_task.
func (r *Runner) Steer(kind, id, agent, message string) (View, error) {
	kit, t, err := r.find(kind, id)
	if err != nil {
		return View{}, err
	}
	if t.Owner != agent {
		return View{}, Error{http.StatusForbidden, CodeNotYourTask, fmt.Sprintf("task/%s/%s belongs to %s; steer one of your own tasks, or start a new one", kind, id, t.Owner)}
	}
	t.wakeMu.Lock()
	defer t.wakeMu.Unlock()
	r.mu.Lock()
	closing, done := t.Status == StatusWorking && t.closing, t.loopDone
	r.mu.Unlock()
	if closing {
		<-done
	}
	r.mu.Lock()
	asleep := t.Status == StatusAsleep
	r.mu.Unlock()
	if asleep {
		if err := r.wake(kit, t, Where{}); err != nil {
			return View{}, err
		}
	}
	return r.steer(kit, t, agent, message)
}

// steer queues message for a working helper, or appends it with the state of the work and
// starts the loop.
func (r *Runner) steer(kit Kit, t *Task, agent, message string) (View, error) {
	r.mu.Lock()
	t.SteeredBy = agent
	t.LastActivity = time.Now().UTC()
	r.record(t, entrySteer, &steerRow{From: agent, Message: clipRunes(message, logLongMax), Start: len(t.History) == 0})
	if t.Status == StatusWorking {
		t.Pending = append(t.Pending, Steer{From: agent, Message: message})
		r.mu.Unlock()
		return r.view(kit, t), r.save(t)
	}
	r.mu.Unlock()
	state := kit.State(t)
	r.mu.Lock()
	text := Block{"type": "text", "text": fmt.Sprintf("[Steer from %s]\n%s\n\n[State of the work]\n%s", agent, message, state)}
	if n := len(t.History); n > 0 && t.History[n-1].Role == "user" {
		t.History[n-1].Content = append(t.History[n-1].Content, text)
	} else {
		t.History = append(t.History, Message{Role: "user", Content: []Block{text}})
	}
	d := t.startLoop(message)
	r.mu.Unlock()
	kit.Drive(t, d)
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
		return nil, nil, Error{http.StatusNotFound, "not_found", fmt.Sprintf("task/%s/%s does not exist or was forgotten after 24 idle hours", kind, id)}
	}
	return kit, t, nil
}

// interrupted reports whether t's loop was interrupted, which ends it at the next boundary.
func (r *Runner) interrupted(t *Task) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return t.interruptedBy != ""
}

// stop is the one way a task's work is cut short, for reason. A working task's loop ends at its
// next boundary: its resource's Interrupt runs now, the calls after the one running are answered
// as not run, a model answer that arrives afterwards is dropped, and the steering agent gets a
// report of state interrupted whose text is reason; steers that arrived meanwhile start the next
// stretch. With close, the task's resource and everything started in it end as well (Close),
// steers still waiting are dropped, and the task is asleep once its loop has ended; a later steer
// wakes it with its history. stop returns the channel closed when the loop ends, nil when none was
// working; a repeat while the loop ends changes nothing but a close.
func (r *Runner) stop(kit Kit, t *Task, reason string, close bool) (<-chan struct{}, error) {
	r.mu.Lock()
	working := t.Status == StatusWorking
	awake := t.Status != StatusAsleep
	var done chan struct{}
	if working {
		done = t.loopDone
	}
	first := working && t.interruptedBy == ""
	if close && len(t.Pending) > 0 {
		reason += fmt.Sprintf("; %d steer(s) that arrived meanwhile were not read", len(t.Pending))
		t.Pending = nil
	}
	if first {
		t.interruptedBy = reason
	}
	if close {
		t.closing = working
	}
	if first || (close && awake) {
		label := "interrupt"
		if close {
			label = "close"
		}
		r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: label})
	}
	r.mu.Unlock()
	if first {
		if err := kit.Interrupt(t); err != nil {
			slog.Error("helper interrupt failed", "code", LogInterruptFailed, "task", "task/"+t.Kind+"/"+t.ID, "err", err)
			return done, fmt.Errorf("interrupt task/%s/%s: %w", t.Kind, t.ID, err)
		}
		slog.Info("helper interrupted", "code", LogHelperInterrupted, "task", "task/"+t.Kind+"/"+t.ID, "reason", reason)
	}
	if !close || !awake {
		return done, nil
	}
	if err := kit.Close(t); err != nil {
		slog.Error("helper close failed", "code", LogInterruptFailed, "task", "task/"+t.Kind+"/"+t.ID, "err", err)
		return done, fmt.Errorf("close task/%s/%s: %w", t.Kind, t.ID, err)
	}
	r.mu.Lock()
	if t.Status != StatusWorking {
		t.Status = StatusAsleep
	}
	r.mu.Unlock()
	return done, r.save(t)
}

// Interrupt cuts the working task kind/id's work short (see stop): it reports interrupted and
// is idle with its resource open. Interrupting a task already interrupted changes nothing; a task
// that is not working is a conflict.
func (r *Runner) Interrupt(kind, id string) (View, error) {
	kit, t, err := r.find(kind, id)
	if err != nil {
		return View{}, err
	}
	r.mu.Lock()
	status := t.Status
	r.mu.Unlock()
	if status != StatusWorking {
		return View{}, Error{http.StatusConflict, "conflict", fmt.Sprintf("task/%s/%s is %s; only a working task can be interrupted", kind, id, status)}
	}
	if _, err := r.stop(kit, t, ReasonInterrupted, false); err != nil {
		return View{}, err
	}
	return r.view(kit, t), nil
}

// Halt interrupts task kind/id if it works and closes its resource with everything started in it,
// whatever its status (see stop); the task ends asleep. BRIDGE: Hath's stop_task, stopAgent and
// session halt call POST /tasks/terminal/{id}/halt; delete Halt and its route once Hath stops
// tasks through interrupt alone.
func (r *Runner) Halt(kind, id string) (View, error) {
	kit, t, err := r.find(kind, id)
	if err != nil {
		return View{}, err
	}
	if _, err := r.stop(kit, t, ReasonStopped, true); err != nil {
		return View{}, err
	}
	return r.view(kit, t), nil
}

// RetireAgent stops every task agent owns, of every kind, closing their resources (its shells and
// their tabs, its browser tabs), and waits up to interruptWait for each loop to end, so that none
// is left working in a workspace that is about to be removed.
func (r *Runner) RetireAgent(agent string) {
	r.mu.Lock()
	var tasks []*Task
	for _, t := range r.tasks {
		if t.Owner == agent {
			tasks = append(tasks, t)
		}
	}
	r.mu.Unlock()
	var loops []<-chan struct{}
	for _, t := range tasks {
		kit, ok := r.kits[t.Kind]
		if !ok {
			continue
		}
		done, err := r.stop(kit, t, ReasonRetired, true)
		if err != nil {
			slog.Error("task of a retired agent not stopped", "code", LogInterruptFailed, "task", "task/"+t.Kind+"/"+t.ID, "agent", agent, "err", err)
		}
		if done != nil {
			loops = append(loops, done)
		}
	}
	deadline := time.Now().Add(interruptWait)
	for _, done := range loops {
		select {
		case <-done:
		case <-time.After(time.Until(deadline)):
			slog.Error("loop of a retired agent did not end", "code", LogInternal, "agent", agent)
		}
	}
}

// wake starts t's resource where says and marks it idle.
func (r *Runner) wake(kit Kit, t *Task, where Where) error {
	if err := kit.Wake(t, where); err != nil {
		return fmt.Errorf("wake task/%s/%s: %w", t.Kind, t.ID, err)
	}
	r.mu.Lock()
	t.Status = StatusIdle
	t.closing = false
	r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: "wake"})
	r.mu.Unlock()
	return nil
}

// sleep lets go of t's resource and marks it asleep, keeping its history; reason is logged.
func (r *Runner) sleep(kit Kit, t *Task, reason string) error {
	if err := kit.Sleep(t); err != nil {
		return fmt.Errorf("sleep task/%s/%s: %w", t.Kind, t.ID, err)
	}
	r.mu.Lock()
	t.Status = StatusAsleep
	r.record(t, entryState, &stateRow{Status: string(t.Status), Reason: reason})
	r.mu.Unlock()
	return r.save(t)
}

// Sweep puts tasks whose kit says their resource expired to sleep and forgets tasks idle past
// forgetAfter. Failures are logged; the next sweep tries again.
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
		case idle > forgetAfter && status != StatusWorking:
			if status != StatusAsleep {
				if err := r.sleep(kit, t, "forget"); err != nil {
					slog.Error("helper sleep failed", "code", LogInternal, "task", t.Kind+"/"+t.ID, "err", err)
					continue
				}
			}
			r.mu.Lock()
			delete(r.tasks, t.Kind+"/"+t.ID)
			r.record(t, entryState, &stateRow{Status: "forgotten", Reason: "forget"})
			r.mu.Unlock()
			if err := os.Remove(r.path(t)); err != nil {
				slog.Error("helper forget failed", "code", LogInternal, "task", t.Kind+"/"+t.ID, "err", err)
			}
		case (status == StatusIdle || status == StatusAsking) && kit.Expired(t, idle):
			if err := r.sleep(kit, t, "idle"); err != nil {
				slog.Error("helper sleep failed", "code", LogInternal, "task", t.Kind+"/"+t.ID, "err", err)
			}
		}
	}
	if err := r.journal.pruneDue(now); err != nil {
		slog.Error("helper log prune failed", "code", LogInternal, "err", err)
	}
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
	for i, t := range tasks {
		out[i] = r.view(r.kits[t.Kind], t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastActivity.After(out[j].LastActivity) })
	return out
}

// Get is one task, or not_found.
func (r *Runner) Get(kind, id string) (View, error) {
	r.mu.Lock()
	t, ok := r.tasks[kind+"/"+id]
	r.mu.Unlock()
	if !ok {
		return View{}, Error{http.StatusNotFound, "not_found", fmt.Sprintf("task/%s/%s does not exist", kind, id)}
	}
	return r.view(r.kits[kind], t), nil
}

// Holder returns the status of the task of kind that works in resource, such as a terminal
// session or a tab id, and while it works the Driving that describes its loop; false when no task
// holds the resource.
func (r *Runner) Holder(kind, resource string) (Status, *Driving, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.tasks {
		if t.Kind == kind && resource != "" && t.Resource == resource {
			if t.Status != StatusWorking {
				return t.Status, nil, true
			}
			return t.Status, &Driving{Task: "task/" + t.Kind + "/" + t.ID, Since: t.workSince, Instruction: t.instruction}, true
		}
	}
	return "", nil, false
}

// view is t as GET /tasks shows it; kit is nil for a kind that did not start, whose tasks are
// all asleep. The kit's reads of the resource run after the runner's lock is released.
func (r *Runner) view(kit Kit, t *Task) View {
	r.mu.Lock()
	awake, working := t.Status != StatusAsleep, t.Status == StatusWorking
	v := View{
		Task: "task/" + t.Kind + "/" + t.ID, Kind: t.Kind, ID: t.ID, Owner: t.Owner, SteeredBy: t.SteeredBy,
		Purpose: clip(t.Purpose, purposeChars), Status: t.Status, Resource: t.Resource, Tab: t.Tab,
		CreatedAt: t.CreatedAt, LastActivity: t.LastActivity, LastReport: t.LastReport,
	}
	r.mu.Unlock()
	if awake && kit != nil {
		v.State = kit.State(t)
	}
	if working && kit != nil {
		v.ActiveURL = kit.Address(t)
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
	return writeFileAtomic(r.dir, r.path(t), raw)
}

// writeFileAtomic writes raw to path through a temp file in dir and a rename.
func writeFileAtomic(dir, path string, raw []byte) error {
	tmp, err := os.CreateTemp(dir, "task.tmp.*")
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
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write task: %w", err)
	}
	return nil
}

var (
	finishSpec = ToolSpec{
		Name:        toolFinish,
		Description: "Report the result of the work you were steered to do. state is done (open answer with partial or declined when that is the truth), needs (only the steering agent can supply something: say exactly what) or failed (what stopped you and what you tried). answer is read inline and is about 600 characters: done, or exactly the facts asked for (names, dates, amounts, paths), nothing narrated; a longer answer is cut and handed over whole as a file. not_read lists each source you did not read and the symptom that stopped you. detail is anything long (full lists, page text, command output) and reaches the agent as a file. files are absolute paths of files to hand back. Your tab or shell stays as it is for the next steer.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"state", "answer"},
			"properties": map[string]any{
				"state":  map[string]any{"type": "string", "enum": []string{StateDone, StateNeeds, StateFailed}},
				"answer": map[string]any{"type": "string", "description": "The result, as the agent should read it"},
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
		Description: "Stop and ask the steering agent for something only it can give: a one-time code, a choice the steer left open, a missing fact. Say exactly what you need and where it was sent. Your tab or shell stays as it is, and the answer arrives as the next steer.",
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
				f := readFinish(input)
				return f.answer + f.notRead, true
			}
		}
		return "", false
	}
	return "", false
}

// run is a helper's loop: call the model, run its tools, fold in steers that arrived, until it
// finishes or asks, reaches stepCeiling or is interrupted. A failure stops the loop and is
// reported. Once the loop is interrupted it ends at the next boundary: a model answer that
// arrives afterwards is dropped, a tool call already running finishes (or is cut short by the
// resource's Interrupt), and the calls after it are answered as not run, so the history stays
// valid for the next steer.
func (r *Runner) run(kit Kit, t *Task) {
	r.mu.Lock()
	done := t.loopDone
	r.mu.Unlock()
	defer close(done)
	ctx := context.Background()
	seen := map[string]bool{}
	stalled, steps := 0, 0
	last := ""
	for {
		if steps >= stepCeiling {
			r.finish(kit, t, StateDidNotFinish, "did not finish: "+clip(strings.Join(strings.Fields(last), " "), 300), "", nil, "")
			return
		}
		steps++
		r.mu.Lock()
		broken := historyBreak(t.History)
		tools := append(kit.Tools(), askSpec, finishSpec)
		req := chatRequest{System: kit.Charter(), Messages: r.messages(t, fixedTokens(kit.Charter(), tools)), Tools: tools, ToolChoice: "auto"}
		caller := "nas/helper/" + t.Kind + "/" + t.SteeredBy
		r.mu.Unlock()
		if broken >= 0 {
			r.finish(kit, t, StateFailed, fmt.Sprintf("history_invalid: message %d breaks the pairing of tool calls and results, so the model would refuse it", broken), "", nil, "")
			return
		}
		began := time.Now()
		resp, err := r.dwar.complete(caller, req)
		if err != nil {
			r.finish(kit, t, StateFailed, err.Error(), "", nil, "")
			return
		}
		r.mu.Lock()
		r.record(t, entryTurn, newTurnRow(resp, time.Since(began)))
		if t.interruptedBy != "" {
			r.mu.Unlock()
			r.finishInterrupted(kit, t)
			return
		}
		t.History = append(t.History, Message{Role: "assistant", Content: resp.Content})
		r.mu.Unlock()
		var results []Block
		var end Block
		progressed := false
		uses := 0
		for _, b := range resp.Content {
			if b["type"] != "tool_use" {
				continue
			}
			uses++
			id, _ := b["id"].(string)
			name, _ := b["name"].(string)
			switch {
			case r.interrupted(t):
				results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": notRun, "is_error": true})
				continue
			case end != nil:
				results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": notAfterEnd, "is_error": true})
				continue
			case name == toolFinish || name == toolAsk:
				end = b
				results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": "delivered", "is_error": false})
				continue
			}
			input, err := json.Marshal(b["input"])
			if err != nil {
				input = []byte("{}")
			}
			calledAt := time.Now()
			out, img, callErr := kit.Call(ctx, t, name, input)
			isErr := callErr != nil
			if isErr {
				out, img = callErr.Error(), nil
			}
			last = name + ": " + out
			results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": resultContent(out, img), "is_error": isErr})
			if key := progressKey(out, isErr); key != "" && !seen[key] {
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
				r.finish(kit, t, StateFailed, "the helper's model stopped with an error and no tool call", "", nil, "")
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
			results = append(results, Block{"type": "text", "text": noProgress()})
		}
		r.mu.Lock()
		if t.interruptedBy != "" {
			t.History = append(t.History, Message{Role: "user", Content: results})
			r.mu.Unlock()
			if err := r.save(t); err != nil {
				slog.Error("helper save failed", "code", LogInternal, "task", t.Kind+"/"+t.ID, "err", err)
			}
			r.finishInterrupted(kit, t)
			return
		}
		pending := t.Pending
		t.Pending = nil
		if len(pending) > 0 {
			seen, stalled, steps = map[string]bool{}, 0, 0
		}
		for _, s := range pending {
			results = append(results, Block{"type": "text", "text": fmt.Sprintf("[Steer from %s]\n%s", s.From, s.Message)})
			t.SteeredBy = s.From
		}
		t.History = append(t.History, Message{Role: "user", Content: results})
		t.LastActivity = time.Now().UTC()
		r.mu.Unlock()
		if err := r.save(t); err != nil {
			slog.Error("helper save failed", "code", LogInternal, "task", t.Kind+"/"+t.ID, "err", err)
		}
		if end != nil && len(pending) == 0 {
			input, _ := end["input"].(map[string]any)
			if end["name"] == toolAsk {
				question, _ := input["question"].(string)
				r.finish(kit, t, StateNeeds, question, "", nil, "")
				return
			}
			f := readFinish(input)
			r.finish(kit, t, f.state, f.answer, f.notRead, f.files, f.detail)
			return
		}
	}
}

// finishInterrupted ends the interrupted loop with a report of state interrupted.
func (r *Runner) finishInterrupted(kit Kit, t *Task) {
	r.mu.Lock()
	reason := t.interruptedBy
	r.mu.Unlock()
	r.finish(kit, t, StateInterrupted, reason, "", nil, "")
}

// newReport makes t's next report and records it as its last. Callers hold r.mu.
func (r *Runner) newReport(t *Task, state, text string, files []string, detail string, hosts []string) Report {
	r.seq++
	report := Report{
		Seq: r.seq, Task: "task/" + t.Kind + "/" + t.ID, Kind: t.Kind, ID: t.ID, AgentID: t.SteeredBy, Tab: t.Tab,
		State: state, Text: strings.TrimSpace(text), Files: files, Detail: detail, Hosts: hosts, At: time.Now().UTC(),
	}
	if report.Files == nil {
		report.Files = []string{}
	}
	if report.Hosts == nil {
		report.Hosts = []string{}
	}
	t.LastReport = &report
	r.record(t, entryReport, &reportRow{State: state, Text: clipRunes(report.Text, logLongMax), Files: report.Files, Detail: report.Detail})
	return report
}

// finish ends a stretch of work with a report of state: answer, cut to about resultChars when
// longer, with the whole answer opening the detail file, then notRead, kept whole. t goes asking for needs, idle
// otherwise, or asleep when its resource was closed under the loop. Steers that arrived as the
// stretch ended start the next one.
func (r *Runner) finish(kit Kit, t *Task, state, answer, notRead string, files []string, detail string) {
	text := strings.TrimSpace(answer)
	if runes := []rune(text); len(runes) > resultChars+resultChars/6 {
		if strings.TrimSpace(detail) == "" {
			detail = text
		} else {
			detail = text + "\n\n" + detail
		}
		text = string(runes[:resultChars]) + "… (the rest is in the detail file)"
	}
	text += notRead
	path, err := r.writeDetail(t.ID, detail)
	if err != nil {
		slog.Error("helper detail not saved", "code", LogInternal, "task", "task/"+t.Kind+"/"+t.ID, "err", err)
		text += " (its detail could not be saved: " + err.Error() + ")"
	}
	hosts := kit.TakeHosts(t)
	kit.Drive(t, nil)
	r.mu.Lock()
	report := r.newReport(t, state, text, files, path, hosts)
	switch {
	case t.closing:
		t.Status = StatusAsleep
	case state == StateNeeds:
		t.Status = StatusAsking
	default:
		t.Status = StatusIdle
	}
	t.LastActivity = report.At
	var resume *Driving
	if !t.closing && len(t.Pending) > 0 {
		var steers []Block
		instruction := ""
		for _, s := range t.Pending {
			instruction = s.Message
			steers = append(steers, Block{"type": "text", "text": fmt.Sprintf("[Steer from %s]\n%s", s.From, s.Message)})
			t.SteeredBy = s.From
		}
		t.Pending = nil
		if n := len(t.History); n > 0 && t.History[n-1].Role == "user" {
			t.History[n-1].Content = append(t.History[n-1].Content, steers...)
		} else {
			t.History = append(t.History, Message{Role: "user", Content: steers})
		}
		resume = t.startLoop(instruction)
	}
	r.mu.Unlock()
	if resume != nil {
		kit.Drive(t, resume)
		go r.run(kit, t)
	}
	if err := r.save(t); err != nil {
		slog.Error("helper save failed", "code", LogInternal, "task", report.Task, "err", err)
	}
	if state == StateFailed {
		slog.Error("helper failed", "code", LogHelperFailed, "task", report.Task, "msg_detail", text)
	}
	r.publish(report)
}

// finishCall is what a finish call says.
type finishCall struct {
	state   string
	answer  string
	notRead string
	files   []string
	detail  string
}

// readFinish reads a finish call: its state (done when it names none the tool offers), its
// answer, one "\nNot read: <source>: <symptom>" line per source, the files to hand back and the
// detail.
func readFinish(input map[string]any) finishCall {
	f := finishCall{state: StateDone}
	if state, _ := input["state"].(string); state == StateNeeds || state == StateFailed {
		f.state = state
	}
	answer, _ := input["answer"].(string)
	f.answer = strings.TrimSpace(answer)
	if list, ok := input["not_read"].([]any); ok {
		for _, item := range list {
			entry, _ := item.(map[string]any)
			source, _ := entry["source"].(string)
			symptom, _ := entry["symptom"].(string)
			f.notRead += fmt.Sprintf("\nNot read: %s: %s", source, symptom)
		}
	}
	if list, ok := input["files"].([]any); ok {
		for _, item := range list {
			if path, ok := item.(string); ok {
				f.files = append(f.files, path)
			}
		}
	}
	f.detail, _ = input["detail"].(string)
	return f
}

// writeDetail saves a report's detail under the task's folder in the owner's home and returns its
// path; with no detail it returns "".
func (r *Runner) writeDetail(id, detail string) (string, error) {
	if strings.TrimSpace(detail) == "" {
		return "", nil
	}
	path := filepath.Join(r.work.Cache, id, fmt.Sprintf("detail-%d.txt", time.Now().UnixNano()))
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
// brought nothing.
func progressKey(result string, failed bool) string {
	if failed || strings.TrimSpace(result) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(result))
	return hex.EncodeToString(sum[:])
}

// noProgress is the fact that the helper's last turns brought nothing new. It is information for
// the helper's next move and ends nothing: the steer's outcome is still the job.
func noProgress() string {
	return fmt.Sprintf("[no progress] %d turns brought nothing new; what came back was already in front of you. Try another way and carry on with the steer.", noProgressAfter)
}

// rewriteRetiredBoxLinks replaces the retired Markdown link target "](box://" by "](file://" in a
// stored task file. BRIDGE: delete it, and its call in loadTasks, once every box has loaded its
// helper tasks once on a Nas version that has it.
func rewriteRetiredBoxLinks(raw []byte) []byte {
	return bytes.ReplaceAll(raw, []byte("](box://"), []byte("](file://"))
}
