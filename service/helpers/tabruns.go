package helpers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// BrowserKind is the kind of the tab-bound browser runs.
	BrowserKind = "browser"
	// StatusFinished is the status of a browser run that ended; its report says how.
	StatusFinished Status = "finished"
	// stepCeiling is how many model turns one run may take before it ends did_not_finish.
	stepCeiling = 60
	// resultChars is the longest a report's text is, about what an agent reads at a glance;
	// anything longer moves to the detail file.
	resultChars = 600
	// instructionChars is how much of a steer the tab's driving field carries.
	instructionChars = 500
	// actionLogKept is how many action lines a tab remembers for its next run.
	actionLogKept = 30
	// clearAbove and clearKeep bound the tool results of one run: once more than clearAbove stand
	// whole, all but the newest clearKeep read as a cleared receipt, in one jump so the cached
	// prefix holds until the next one.
	clearAbove = 24
	clearKeep  = 12
	// interruptWait is how long removing an agent's workspace waits for its interrupted run.
	interruptWait = 20 * time.Second
	// Report states of a browser run besides done and failed.
	StateNeeds        = "needs"
	StateDidNotFinish = "did_not_finish"
	StateInterrupted  = "interrupted"
	// ReasonInterrupted is the result an agent gets when Ankur interrupts its helper.
	ReasonInterrupted = "interrupted by Ankur"
)

// Codes of a browser steer that cannot start.
const (
	CodeTabGone    = "tab_gone"
	CodeTabWorking = "tab_working"
	// CodeNotYourTab refuses a steer naming an open tab that is not one of the agent's own: a
	// tab of another agent or of Ankur, or a popup, which belongs to the tab that opened it.
	CodeNotYourTab = "not_your_tab"
)

// Driving says which run works on a tab, for the tab view.
type Driving struct {
	Task        string
	Since       time.Time
	Instruction string
}

// TabSummary is one open agent tab as the agent lists it.
type TabSummary struct {
	Tab        string `json:"tab"`
	Domain     string `json:"domain"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	LastUsedAt time.Time
}

// TabKit is the browser behind the tab runs: tabs the agents own, and the tools a helper works
// one of them with.
type TabKit interface {
	Charter() string
	Tools() []ToolSpec
	// Open makes a new tab in agent's workspace and returns its id. It fails busy when the
	// browser is full.
	Open(ctx context.Context, agent string) (string, error)
	// Tabs lists agent's open tabs.
	Tabs(agent string) []TabSummary
	// Owns reports whether tab is open and agent's.
	Owns(agent, tab string) bool
	// Alive reports whether tab is open.
	Alive(tab string) bool
	// Use counts a steer's start or end as use of tab, which restarts its hour.
	Use(tab string)
	// Drive says run is working on tab, or with nil that none is.
	Drive(tab string, d *Driving)
	// Page is the page of tab now: its URL, title and outline.
	Page(ctx context.Context, tab string) (string, error)
	// Call runs one tool on tab for the run named runID. Its error is shown to the model.
	Call(ctx context.Context, tab, runID, name string, input json.RawMessage) (string, *Image, error)
	// Outline reports whether a result of tool is a whole page outline, which a newer one replaces.
	Outline(tool string) bool
	// TakeHosts is the host names the tab navigated since the last call.
	TakeHosts(tab string) []string
	// Forget lets go of what the kit holds for tab, which is gone.
	Forget(tab string)
}

// Run is one atomic browser job on one tab.
type Run struct {
	ID          string
	Tab         string
	Agent       string
	Instruction string
	Status      Status
	CreatedAt   time.Time
	Report      *Report
	steps       int
	reason      atomic.Value
	stop        atomic.Bool
	done        chan struct{}
}

// tabSession is what a tab remembers between runs while it lives: the last result, a short
// action log and the page outline of the end of the last run.
type tabSession struct {
	tab        string
	agent      string
	run        *Run
	lastResult string
	actions    []string
}

// tabRuns runs the helpers of the agents' browser tabs: one run at a time per tab, each one a
// model loop over the tab's tools that ends with a report.
type tabRuns struct {
	r        *Runner
	kit      TabKit
	steps    int
	mu       sync.Mutex
	sessions map[string]*tabSession
	// restarted are the runs an earlier Nas left unfinished, each reported did_not_finish; they stay
	// listed for forgetAfter so a Hath that reconnects late still reads their report.
	restarted []*Run
}

// BrowserSteer is the answer to a steer: the tab and the run that started on it.
type BrowserSteer struct {
	Tab  string `json:"tab"`
	Task string `json:"task"`
}

// BrowserTab is one entry of an agent's tab list.
type BrowserTab struct {
	Tab             string `json:"tab"`
	Domain          string `json:"domain"`
	Title           string `json:"title"`
	URL             string `json:"url"`
	MinutesSinceUse int    `json:"minutes_since_use"`
	Working         bool   `json:"working"`
}

func newTabRuns(r *Runner, kit TabKit) *tabRuns {
	return &tabRuns{r: r, kit: kit, steps: stepCeiling, sessions: map[string]*tabSession{}}
}

// Steer gives agent's helper a job on tab, or on a new tab when tab is empty. It returns at once;
// the result arrives as a report.
func (b *tabRuns) Steer(ctx context.Context, agent, message, tab string) (BrowserSteer, error) {
	if tab == "" {
		id, err := b.kit.Open(ctx, agent)
		if err != nil {
			return BrowserSteer{}, err
		}
		tab = id
	} else if !b.kit.Owns(agent, tab) {
		if b.kit.Alive(tab) {
			return BrowserSteer{}, Error{http.StatusForbidden, CodeNotYourTab, fmt.Sprintf("tab %s is not one of your tabs; steer one of yours, or steer without tab to open a new one", tab)}
		}
		b.drop(tab)
		return BrowserSteer{}, Error{http.StatusNotFound, CodeTabGone, fmt.Sprintf("tab %s is gone (it expired, was evicted or was closed); steer again without tab to open a new one", tab)}
	}
	b.mu.Lock()
	s := b.sessions[tab]
	if s == nil {
		s = &tabSession{tab: tab, agent: agent}
		b.sessions[tab] = s
	}
	if s.run != nil && s.run.Status == StatusWorking {
		b.mu.Unlock()
		return BrowserSteer{}, Error{http.StatusConflict, CodeTabWorking, fmt.Sprintf("tab %s is still working on an earlier steer; its result will arrive as a message", tab)}
	}
	id, err := newID()
	if err != nil {
		b.mu.Unlock()
		return BrowserSteer{}, err
	}
	run := &Run{ID: id, Tab: tab, Agent: agent, Instruction: strings.TrimSpace(message), Status: StatusWorking, CreatedAt: time.Now().UTC(), done: make(chan struct{})}
	s.run = run
	prior := *s
	b.mu.Unlock()
	if err := b.saveRecord(run); err != nil {
		slog.Error("browser run record not saved", "code", "internal_error", "task", "task/browser/"+run.ID, "err", err)
	}
	b.kit.Use(tab)
	b.kit.Drive(tab, &Driving{Task: "task/browser/" + id, Since: run.CreatedAt, Instruction: clipRunes(run.Instruction, instructionChars)})
	b.r.mu.Lock()
	b.r.recordRun(run, entrySteer, &steerRow{From: agent, Message: clipRunes(message, logLongMax), Start: true})
	b.r.recordRun(run, entryState, &stateRow{Status: string(StatusWorking), Reason: "steer"})
	b.r.mu.Unlock()
	go b.run(run, prior)
	return BrowserSteer{Tab: tab, Task: "task/browser/" + id}, nil
}

// drop forgets tab's session and what the kit holds for it.
func (b *tabRuns) drop(tab string) {
	b.mu.Lock()
	delete(b.sessions, tab)
	b.mu.Unlock()
	b.kit.Forget(tab)
}

// Tabs lists agent's open tabs.
func (b *tabRuns) Tabs(agent string) []BrowserTab {
	now := time.Now()
	out := []BrowserTab{}
	for _, t := range b.kit.Tabs(agent) {
		b.mu.Lock()
		s := b.sessions[t.Tab]
		working := s != nil && s.run != nil && s.run.Status == StatusWorking
		b.mu.Unlock()
		out = append(out, BrowserTab{Tab: t.Tab, Domain: t.Domain, Title: t.Title, URL: t.URL, MinutesSinceUse: int(now.Sub(t.LastUsedAt).Round(time.Minute).Minutes()), Working: working})
	}
	return out
}

// Interrupt ends the working run id once the action it is in completes. Its report to the agent
// says by. A run that is not working is a conflict.
func (b *tabRuns) Interrupt(id, by string) (View, error) {
	run := b.find(id)
	if run == nil {
		return View{}, Error{http.StatusNotFound, "not_found", fmt.Sprintf("task/browser/%s does not exist", id)}
	}
	b.mu.Lock()
	working := run.Status == StatusWorking
	b.mu.Unlock()
	if !working {
		return View{}, Error{http.StatusConflict, "conflict", fmt.Sprintf("task/browser/%s is finished; only a working run can be interrupted", id)}
	}
	run.reason.CompareAndSwap(nil, by)
	run.stop.Store(true)
	return b.view(run), nil
}

// InterruptAgent interrupts every working run of agent and waits for them to end, so none is left
// driving a workspace that is about to be removed.
func (b *tabRuns) InterruptAgent(agent string) {
	var runs []*Run
	b.mu.Lock()
	for _, s := range b.sessions {
		if s.agent == agent && s.run != nil && s.run.Status == StatusWorking {
			runs = append(runs, s.run)
		}
	}
	b.mu.Unlock()
	for _, run := range runs {
		run.reason.CompareAndSwap(nil, "interrupted: the agent was retired")
		run.stop.Store(true)
	}
	for _, run := range runs {
		select {
		case <-run.done:
		case <-time.After(interruptWait):
			slog.Error("browser run of a retired agent did not end", "code", "internal_error", "task", "task/browser/"+run.ID, "agent", agent)
		}
	}
}

// find is the latest run of some tab with id.
func (b *tabRuns) find(id string) *Run {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.sessions {
		if s.run != nil && s.run.ID == id {
			return s.run
		}
	}
	for _, run := range b.restarted {
		if run.ID == id {
			return run
		}
	}
	return nil
}

// views is the latest run of every open tab.
func (b *tabRuns) views() []View {
	b.mu.Lock()
	var runs []*Run
	for _, s := range b.sessions {
		if s.run != nil {
			runs = append(runs, s.run)
		}
	}
	runs = append(runs, b.restarted...)
	b.mu.Unlock()
	out := make([]View, len(runs))
	for i, run := range runs {
		out[i] = b.view(run)
	}
	return out
}

func (b *tabRuns) view(run *Run) View {
	b.mu.Lock()
	defer b.mu.Unlock()
	last := run.CreatedAt
	if run.Report != nil {
		last = run.Report.At
	}
	address := ""
	if run.Status == StatusWorking {
		for _, tab := range b.kit.Tabs(run.Agent) {
			if tab.Tab == run.Tab {
				address = tab.URL
			}
		}
	}
	return View{ActiveURL: address, Task: "task/browser/" + run.ID, Kind: BrowserKind, ID: run.ID, Owner: run.Agent, SteeredBy: run.Agent,
		Purpose: clip(run.Instruction, purposeChars), Status: run.Status, Tab: run.Tab, CreatedAt: run.CreatedAt, LastActivity: last, LastReport: run.Report}
}

// Sweep forgets the sessions of tabs that are gone.
func (b *tabRuns) Sweep() {
	b.mu.Lock()
	kept := b.restarted[:0]
	for _, run := range b.restarted {
		if time.Since(run.Report.At) < forgetAfter {
			kept = append(kept, run)
		}
	}
	b.restarted = kept
	var gone []string
	for tab, s := range b.sessions {
		if s.run != nil && s.run.Status == StatusWorking {
			continue
		}
		if !b.kit.Alive(tab) {
			gone = append(gone, tab)
		}
	}
	b.mu.Unlock()
	for _, tab := range gone {
		b.drop(tab)
	}
}

// intro is the first message of a run: the steer, what the tab remembers of the work on it, and
// the page as it is now.
func (b *tabRuns) intro(run *Run, prior tabSession, page string) Block {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[Steer from %s]\n%s\n", run.Agent, run.Instruction)
	if prior.lastResult != "" {
		fmt.Fprintf(&sb, "\n[Your last result on this tab]\n%s\n", prior.lastResult)
	}
	if len(prior.actions) > 0 {
		sb.WriteString("\n[Actions so far on this tab, newest last]\n" + strings.Join(prior.actions, "\n") + "\n")
	}
	sb.WriteString("\n[Page now]\n" + page)
	return Block{"type": "text", "text": sb.String()}
}

// run is the helper loop of one run: call the model, run its tools, until it finishes, reaches
// the step ceiling, is interrupted or fails.
func (b *tabRuns) run(run *Run, prior tabSession) {
	defer close(run.done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	page, err := b.kit.Page(ctx, run.Tab)
	if err != nil {
		page = "the page could not be read: " + err.Error()
	}
	introBlock := b.intro(run, prior, page)
	history := []Message{{Role: "user", Content: []Block{introBlock}}}
	tools := append(b.kit.Tools(), browserFinishSpec)
	system := b.kit.Charter()
	caller := "nas/helper/browser/" + run.Agent
	var outlineID string
	var actions []string
	var whole []string
	last := page
	for step := 0; ; step++ {
		switch {
		case run.stop.Load():
			b.end(run, StateInterrupted, b.reasonOf(run), "", nil, "", actions)
			return
		case !b.kit.Alive(run.Tab):
			b.end(run, "failed", "the tab was closed while the job ran", "", nil, "", actions)
			return
		case step >= b.steps:
			b.end(run, StateDidNotFinish, "did not finish: "+clip(strings.Join(strings.Fields(last), " "), 300), "", nil, "", actions)
			return
		}
		dropOldImages(history, keptImages)
		req := chatRequest{System: system, Messages: history, Tools: tools, ToolChoice: "auto"}
		began := time.Now()
		resp, err := b.r.dwar.complete(caller, req)
		if err != nil {
			b.end(run, "failed", err.Error(), "", nil, "", actions)
			return
		}
		b.r.mu.Lock()
		b.r.recordRun(run, entryTurn, newTurnRow(resp, time.Since(began)))
		b.r.mu.Unlock()
		if run.stop.Load() {
			b.end(run, StateInterrupted, b.reasonOf(run), "", nil, "", actions)
			return
		}
		history = append(history, Message{Role: "assistant", Content: resp.Content})
		var results []Block
		var finish Block
		uses := 0
		for _, blk := range resp.Content {
			if blk["type"] != "tool_use" {
				continue
			}
			uses++
			id, _ := blk["id"].(string)
			name, _ := blk["name"].(string)
			if run.stop.Load() || finish != nil {
				results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": "[not run]", "is_error": true})
				continue
			}
			if name == toolFinish {
				finish = blk
				results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": "delivered", "is_error": false})
				continue
			}
			input, err := json.Marshal(blk["input"])
			if err != nil {
				input = []byte("{}")
			}
			calledAt := time.Now()
			out, img, callErr := b.kit.Call(ctx, run.Tab, run.ID, name, input)
			isErr := callErr != nil
			if isErr {
				out, img = callErr.Error(), nil
			}
			last = name + ": " + out
			if !b.kit.Outline(name) {
				actions = append(actions, name+" "+compactJSON(blk["input"], 120))
			} else if !isErr {
				if outlineID != "" {
					replaceResult(history, outlineID, "[older page outline replaced by the newer one below]")
				} else if text, _ := introBlock["text"].(string); strings.Contains(text, "[Page now]\n"+page) {
					introBlock["text"] = strings.Replace(text, "[Page now]\n"+page, "[Page at the start; replaced by the newer outline below]", 1)
				}
				outlineID = id
			}
			results = append(results, Block{"type": "tool_result", "tool_use_id": id, "content": resultContent(out, img), "is_error": isErr})
			whole = append(whole, id)
			b.r.mu.Lock()
			b.r.recordRun(run, entryResult, &resultRow{ToolUseID: id, Name: name, IsError: isErr, Chars: len([]rune(out)), Head: clipRunes(out, logTextMax), Ms: time.Since(calledAt).Milliseconds()})
			b.r.mu.Unlock()
		}
		if uses == 0 {
			if resp.StopReason == "error" {
				b.end(run, "failed", "the helper's model stopped with an error and no tool call", "", nil, "", actions)
				return
			}
			results = append(results, Block{"type": "text", "text": browserTextTurn})
		}
		history = append(history, Message{Role: "user", Content: results})
		if len(whole) > clearAbove {
			for _, id := range whole[:len(whole)-clearKeep] {
				clearResult(history, id)
			}
			whole = whole[len(whole)-clearKeep:]
		}
		if finish != nil {
			b.finishRun(run, finish, actions)
			return
		}
	}
}

// replaceResult sets the content of the tool result answering id in history.
func replaceResult(history []Message, id, text string) {
	for _, m := range history {
		for _, blk := range m.Content {
			if blk["type"] == "tool_result" && blk["tool_use_id"] == id {
				blk["content"] = text
			}
		}
	}
}

// clearResult turns the result answering id into a short receipt.
func clearResult(history []Message, id string) {
	for _, m := range history {
		for _, blk := range m.Content {
			if blk["type"] == "tool_result" && blk["tool_use_id"] == id {
				if text := resultText(blk); !strings.HasPrefix(text, "[") {
					blk["content"] = "[cleared] " + clip(text, 160)
				}
			}
		}
	}
}

func (b *tabRuns) reasonOf(run *Run) string {
	if reason, _ := run.reason.Load().(string); reason != "" {
		return reason
	}
	return ReasonInterrupted
}

// finishRun ends run with what the helper's finish call says.
func (b *tabRuns) finishRun(run *Run, call Block, actions []string) {
	input, _ := call["input"].(map[string]any)
	withoutNotRead := map[string]any{}
	for k, v := range input {
		if k != "not_read" {
			withoutNotRead[k] = v
		}
	}
	answer, _, _ := finishInput(withoutNotRead)
	full, files, detail := finishInput(input)
	notRead := strings.TrimPrefix(full, answer)
	state, _ := input["state"].(string)
	switch state {
	case "done", "needs", "failed":
	default:
		state = "done"
	}
	b.end(run, state, answer, notRead, files, detail, actions)
}

// end makes the report, saves what the tab remembers, lets go of the tab and publishes.
func (b *tabRuns) end(run *Run, state, text, notRead string, files []string, detail string, actions []string) {
	if runes := []rune(strings.TrimSpace(text)); len(runes) > resultChars+resultChars/6 {
		if strings.TrimSpace(detail) == "" {
			detail = strings.TrimSpace(text)
		}
		text = string(runes[:resultChars]) + "… (the rest is in the detail file)"
	}
	text += notRead
	path, err := b.r.writeDetail(run.ID, detail)
	if err != nil {
		slog.Error("helper detail not saved", "code", "internal_error", "task", "task/browser/"+run.ID, "err", err)
		text += " (its detail could not be saved: " + err.Error() + ")"
	}
	hosts := b.kit.TakeHosts(run.Tab)
	b.r.mu.Lock()
	b.r.seq++
	report := Report{Seq: b.r.seq, Task: "task/browser/" + run.ID, Kind: BrowserKind, ID: run.ID, AgentID: run.Agent, Tab: run.Tab, State: state,
		Text: strings.TrimSpace(text), Files: files, Detail: path, Hosts: hosts, At: time.Now().UTC()}
	if report.Files == nil {
		report.Files = []string{}
	}
	if report.Hosts == nil {
		report.Hosts = []string{}
	}
	b.r.recordRun(run, entryReport, &reportRow{State: state, Text: clipRunes(report.Text, logLongMax), Files: report.Files, Detail: report.Detail})
	b.r.recordRun(run, entryState, &stateRow{Status: string(StatusFinished), Reason: state})
	b.r.mu.Unlock()
	b.kit.Drive(run.Tab, nil)
	b.mu.Lock()
	run.Status, run.Report = StatusFinished, &report
	if s := b.sessions[run.Tab]; s != nil && s.run == run {
		s.lastResult = report.Text
		s.actions = append(s.actions, actions...)
		if over := len(s.actions) - actionLogKept; over > 0 {
			s.actions = s.actions[over:]
		}
	}
	b.mu.Unlock()
	b.removeRecord(run)
	b.kit.Use(run.Tab)
	if state == "failed" {
		slog.Error("helper failed", "code", "helper_failed", "task", report.Task, "msg_detail", text)
	}
	b.r.publish(report)
}

const browserTextTurn = "[continue] Text you write reaches no one. Take the next step with a tool, or call finish with the result."

var browserFinishSpec = ToolSpec{
	Name:        toolFinish,
	Description: "End the job with its result. answer is read by the agent inline and must be plain and about 600 characters: \"done\" or exactly the facts the steer asked for, nothing narrated. not_read lists each source you did not read and the symptom. detail is anything long (lists, page text), handed back as a file. files are absolute paths to hand back. state is done, needs (only the agent can supply something: say what) or failed.",
	InputSchema: map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"state", "answer"},
		"properties": map[string]any{
			"state":  map[string]any{"type": "string", "enum": []string{"done", "needs", "failed"}},
			"answer": map[string]any{"type": "string", "description": "The result, as the agent should read it"},
			"not_read": map[string]any{"type": "array", "description": "Sources you did not read", "items": map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"source", "symptom"},
				"properties": map[string]any{"source": map[string]any{"type": "string"}, "symptom": map[string]any{"type": "string"}},
			}},
			"detail": map[string]any{"type": "string", "description": "Long material of any length, handed back as a file"},
			"files":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Absolute paths of files to hand back"},
		},
	},
}

// dropStoredBrowserTasks removes the browser tasks the earlier Nas saved in dir, histories and
// all, and logs how many. Their logs stay.
func dropStoredBrowserTasks(dir string, names []os.DirEntry) (tasks, messages int, err error) {
	for _, entry := range names {
		if !strings.HasPrefix(entry.Name(), BrowserKind+"-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		var t struct {
			History []json.RawMessage `json:"history"`
		}
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, &t)
		}
		if err != nil {
			slog.Error("stored browser task unreadable; dropped", "code", "helper_task_corrupt", "file", entry.Name(), "err", err)
		}
		if err := os.Remove(path); err != nil {
			return tasks, messages, fmt.Errorf("drop task %s: %w", entry.Name(), err)
		}
		tasks, messages = tasks+1, messages+len(t.History)
	}
	return tasks, messages, nil
}

// runRecord is what Nas keeps of a browser run while it works, so that a restart can tell the
// agent the run did not finish.
type runRecord struct {
	ID          string    `json:"id"`
	Agent       string    `json:"agent_id"`
	Tab         string    `json:"tab"`
	Instruction string    `json:"instruction"`
	At          time.Time `json:"at"`
}

func (b *tabRuns) recordPath(id string) string {
	return filepath.Join(b.r.dir, runsDir, id+".json")
}

func (b *tabRuns) saveRecord(run *Run) error {
	if err := os.MkdirAll(filepath.Join(b.r.dir, runsDir), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(runRecord{ID: run.ID, Agent: run.Agent, Tab: run.Tab, Instruction: clipRunes(run.Instruction, instructionChars), At: run.CreatedAt})
	if err != nil {
		return err
	}
	return os.WriteFile(b.recordPath(run.ID), raw, 0o600)
}

func (b *tabRuns) removeRecord(run *Run) {
	if err := os.Remove(b.recordPath(run.ID)); err != nil && !os.IsNotExist(err) {
		slog.Error("browser run record not removed", "code", "internal_error", "task", "task/browser/"+run.ID, "err", err)
	}
}

// reportRestarted turns each record an earlier Nas left into a did_not_finish report, publishes
// it and keeps the run listed. A record that cannot be read is logged and removed.
func (b *tabRuns) reportRestarted() {
	dir := filepath.Join(b.r.dir, runsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("browser run records unreadable", "code", "internal_error", "err", err)
		}
		return
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		var rec runRecord
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, &rec)
		}
		if err != nil || rec.ID == "" || rec.Agent == "" {
			slog.Error("browser run record unreadable; dropped", "code", "helper_task_corrupt", "file", entry.Name(), "err", err)
			_ = os.Remove(path)
			continue
		}
		b.r.mu.Lock()
		b.r.seq++
		report := Report{Seq: b.r.seq, Task: "task/browser/" + rec.ID, Kind: BrowserKind, ID: rec.ID, AgentID: rec.Agent, Tab: rec.Tab, State: StateDidNotFinish,
			Text: restartText, Files: []string{}, Hosts: []string{}, At: time.Now().UTC()}
		run := &Run{ID: rec.ID, Tab: rec.Tab, Agent: rec.Agent, Instruction: rec.Instruction, Status: StatusFinished, CreatedAt: rec.At, Report: &report, done: make(chan struct{})}
		b.r.recordRun(run, entryReport, &reportRow{State: report.State, Text: report.Text, Files: report.Files})
		b.r.mu.Unlock()
		b.mu.Lock()
		b.restarted = append(b.restarted, run)
		b.mu.Unlock()
		slog.Info("browser run unfinished at restart reported", "code", "helper_run_restarted", "task", report.Task, "agent", rec.Agent)
		b.r.publish(report)
		_ = os.Remove(path)
	}
}

// restartText is what the agent hears of a run a restart cut short.
const restartText = "did not finish: Nas restarted while the job ran and its tab is gone; the result is unknown, so look at the site before repeating anything"

// runsDir holds the records of working browser runs under the helpers directory.
const runsDir = "runs"

var errBrowserUnavailable = errors.New("the browser is unavailable")

// registerBrowser mounts the browser's routes. Without a browser they answer web_unavailable.
func (r *Runner) registerBrowser(mux *http.ServeMux, writeError func(http.ResponseWriter, *http.Request, int, string, string), writeJSON func(http.ResponseWriter, int, any), fail func(http.ResponseWriter, *http.Request, error)) {
	up := func(w http.ResponseWriter, req *http.Request) bool {
		if r.tabs == nil {
			writeError(w, req, http.StatusServiceUnavailable, "web_unavailable", errBrowserUnavailable.Error())
		}
		return r.tabs != nil
	}
	mux.HandleFunc("POST /tasks/browser", func(w http.ResponseWriter, req *http.Request) {
		if !up(w, req) {
			return
		}
		var body struct {
			AgentID string `json:"agent_id"`
			Message string `json:"message"`
			Tab     string `json:"tab"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.AgentID == "" || strings.TrimSpace(body.Message) == "" {
			writeError(w, req, http.StatusBadRequest, "invalid_request", "body must be {agent_id, message, tab?}")
			return
		}
		out, err := r.tabs.Steer(req.Context(), body.AgentID, body.Message, body.Tab)
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /tasks/browser/tabs", func(w http.ResponseWriter, req *http.Request) {
		if !up(w, req) {
			return
		}
		agent := req.URL.Query().Get("agent_id")
		if agent == "" {
			writeError(w, req, http.StatusBadRequest, "invalid_request", "agent_id is required")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tabs": r.tabs.Tabs(agent)})
	})
	mux.HandleFunc("POST /tasks/browser/{id}/interrupt", func(w http.ResponseWriter, req *http.Request) {
		if !up(w, req) {
			return
		}
		view, err := r.tabs.Interrupt(req.PathValue("id"), ReasonInterrupted)
		if err != nil {
			fail(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
}

// InterruptAgent interrupts the browser runs of agent and waits for them to end. It is a no-op
// without a browser.
func (r *Runner) InterruptAgent(agent string) {
	if r.tabs != nil {
		r.tabs.InterruptAgent(agent)
	}
}
