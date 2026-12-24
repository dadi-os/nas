package helpers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// unreadableText is what the agent hears of a task whose saved state Nas could not read.
const unreadableText = "did not finish: Nas restarted and could not read this task's saved state, which is kept for repair; its history is gone, so look before repeating anything."

// unreadableSuffix is added to the name of a stored file Nas could not read; the loader skips it.
const unreadableSuffix = ".unreadable"

// loadTasks loads every task saved in r.dir. Each comes back asleep; one saved while it worked
// was cut short by the restart, so its steers that were waiting are dropped and its agent gets a
// did_not_finish report. Any other idle past forgetAfter is forgotten. Only a helpers directory
// that cannot be listed stops the start: a file that cannot be read or parsed is logged (see
// quarantine) and a failed write is logged and tried again at the next start. It returns the
// reports to publish.
func (r *Runner) loadTasks() ([]Report, error) {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return nil, fmt.Errorf("read helpers dir: %w", err)
	}
	var reports []Report
	upgraded := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(r.dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			slog.Error("stored helper task unreadable; left in place for the next start", "code", LogTaskUnreadable, "file", name, "err", err)
			continue
		}
		if migrated := rewriteRetiredBoxLinks(raw); !bytes.Equal(migrated, raw) {
			if err := writeFileAtomic(r.dir, path, migrated); err != nil {
				slog.Error("stored helper task's links not rewritten; it loads as it is", "code", LogInternal, "file", name, "err", err)
			}
			raw = migrated
		}
		t, err := decodeTask(raw)
		if err != nil {
			if report := r.quarantine(path, raw, err); report != nil {
				reports = append(reports, *report)
			}
			continue
		}
		if t.Status != StatusWorking && time.Since(t.LastActivity) > forgetAfter {
			if err := os.Remove(path); err != nil {
				slog.Error("helper forget failed", "code", LogInternal, "file", name, "err", err)
			}
			continue
		}
		changed := upgradeReportState(t.LastReport)
		if changed {
			upgraded++
		}
		r.tasks[t.Kind+"/"+t.ID] = t
		if kept, dropped := repairHistory(t.History); dropped > 0 {
			slog.Error("helper history cut back to its last sound message", "code", LogHistoryRepaired, "task", t.Kind+"/"+t.ID, "dropped", dropped, "kept", len(kept))
			t.History = kept
			changed = true
		}
		if t.Status == StatusWorking {
			changed = true
			text := restartText
			if n := len(t.Pending); n > 0 {
				text += fmt.Sprintf(" %d steer(s) that arrived while it worked were not read.", n)
			}
			t.Pending = nil
			r.mu.Lock()
			report := r.newReport(t, StateDidNotFinish, text, nil, "", nil)
			r.mu.Unlock()
			t.LastActivity = report.At
			reports = append(reports, report)
			slog.Info("helper work cut short by the restart reported", "code", LogHelperRestarted, "task", report.Task, "agent", report.AgentID)
		}
		t.Status = StatusAsleep
		if !changed {
			continue
		}
		if err := r.save(t); err != nil {
			slog.Error("loaded helper task not saved; it is loaded again at the next start", "code", LogInternal, "file", name, "err", err)
		}
	}
	if upgraded > 0 {
		slog.Info("stored helper reports of an earlier Nas converted", "code", LogTasksUpgraded, "reports", upgraded)
	}
	return reports, nil
}

// decodeTask parses a stored task: it must have an id, a known kind and an owner.
func decodeTask(raw []byte) (*Task, error) {
	var t Task
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, err
	}
	if t.ID == "" || !knownKinds[t.Kind] || t.Owner == "" {
		return nil, fmt.Errorf("task has id %q, kind %q and owner %q; it needs an id, a kind of browser or terminal and an owner", t.ID, t.Kind, t.Owner)
	}
	if t.SteeredBy == "" {
		t.SteeredBy = t.Owner
	}
	if t.Memo == nil {
		t.Memo = map[string]string{}
	}
	if t.ResultSizes == nil {
		t.ResultSizes = map[string]int{}
	}
	if t.Cleared == nil {
		t.Cleared = map[string]bool{}
	}
	if t.LastReport != nil && t.LastReport.Hosts == nil {
		t.LastReport.Hosts = []string{}
	}
	return &t, nil
}

// upgradeReportState renames the report states an earlier Nas gave terminal tasks to the ones
// every task has now (needs_input is needs, stopped is interrupted) and reports whether it changed
// one; the report keeps its time, so Hath does not deliver it again. BRIDGE: delete it and its
// call once every box has loaded its helper tasks on a Nas that has it.
func upgradeReportState(report *Report) bool {
	if report == nil {
		return false
	}
	switch report.State {
	case "needs_input":
		report.State = StateNeeds
	case "stopped":
		report.State = StateInterrupted
	default:
		return false
	}
	return true
}

// quarantine keeps a stored task file Nas cannot load as <name>.unreadable, logged with the cause,
// so that it is neither lost nor read again. When the file still names a task id, a known kind and
// an owner, a task stands in for it, asleep and without history, and its agent gets a
// did_not_finish report, which it returns; otherwise nobody can be told and it returns nil.
func (r *Runner) quarantine(path string, raw []byte, cause error) *Report {
	kept := path + unreadableSuffix
	if err := os.Rename(path, kept); err != nil {
		slog.Error("stored helper task unreadable and not set aside; it is read again at the next start", "code", LogTaskUnreadable, "file", filepath.Base(path), "err", errors.Join(cause, err))
		return nil
	}
	var head struct {
		ID        string `json:"id"`
		Kind      string `json:"kind"`
		Owner     string `json:"owner"`
		SteeredBy string `json:"steered_by"`
		Purpose   string `json:"purpose"`
	}
	if err := json.Unmarshal(raw, &head); err != nil || head.ID == "" || !knownKinds[head.Kind] || head.Owner == "" {
		slog.Error("stored helper task unreadable; kept, and it names no agent to tell", "code", LogTaskUnreadable, "file", filepath.Base(kept), "err", cause)
		return nil
	}
	now := time.Now().UTC()
	t := &Task{ID: head.ID, Kind: head.Kind, Owner: head.Owner, SteeredBy: head.SteeredBy, Purpose: head.Purpose, Status: StatusAsleep,
		Memo: map[string]string{}, ResultSizes: map[string]int{}, Cleared: map[string]bool{}, CreatedAt: now, LastActivity: now}
	if t.SteeredBy == "" {
		t.SteeredBy = t.Owner
	}
	r.mu.Lock()
	r.tasks[t.Kind+"/"+t.ID] = t
	report := r.newReport(t, StateDidNotFinish, unreadableText, nil, "", nil)
	r.mu.Unlock()
	if err := r.save(t); err != nil {
		slog.Error("task standing in for an unreadable one not saved", "code", LogInternal, "task", report.Task, "err", err)
	}
	slog.Error("stored helper task unreadable; kept, and its agent is told it did not finish", "code", LogTaskUnreadable, "file", filepath.Base(kept), "task", report.Task, "agent", report.AgentID, "err", cause)
	return &report
}

// runRecord is what an earlier Nas kept of a browser run while it worked, in runs/<id>.json.
type runRecord struct {
	ID          string    `json:"id"`
	Agent       string    `json:"agent_id"`
	Tab         string    `json:"tab"`
	Instruction string    `json:"instruction"`
	At          time.Time `json:"at"`
}

// runsDir held the records of working browser runs under the helpers directory.
const runsDir = "runs"

// upgradeRunRecords turns each record of a browser run an earlier Nas left working into a
// browser task of the run's id that holds the run's tab, asleep, whose report is did_not_finish
// (a start naming the tab then steers it), and removes the record, then the empty folder. A
// record that cannot be read is set aside as <name>.unreadable and logged. It returns the reports
// to publish. The folder is removed once it is empty. BRIDGE: delete it, runRecord, runsDir and their test once every box has started a
// Nas that has it.
func (r *Runner) upgradeRunRecords() []Report {
	dir := filepath.Join(r.dir, runsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("browser run records unreadable; left in place for the next start", "code", LogTaskUnreadable, "err", err)
		}
		return nil
	}
	var reports []Report
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		var rec runRecord
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, &rec)
		}
		if err == nil && (rec.ID == "" || rec.Agent == "") {
			err = fmt.Errorf("record has id %q and agent %q", rec.ID, rec.Agent)
		}
		if err != nil {
			if renameErr := os.Rename(path, path+unreadableSuffix); renameErr != nil {
				err = errors.Join(err, renameErr)
			}
			slog.Error("browser run record unreadable; kept", "code", LogTaskUnreadable, "file", entry.Name(), "err", err)
			continue
		}
		now := time.Now().UTC()
		t := &Task{ID: rec.ID, Kind: BrowserKind, Owner: rec.Agent, SteeredBy: rec.Agent, Purpose: rec.Instruction, Status: StatusAsleep, Resource: rec.Tab,
			Memo: map[string]string{}, ResultSizes: map[string]int{}, Cleared: map[string]bool{}, CreatedAt: rec.At, LastActivity: now}
		r.mu.Lock()
		if _, exists := r.tasks[BrowserKind+"/"+rec.ID]; exists {
			r.mu.Unlock()
			_ = os.Remove(path)
			continue
		}
		r.tasks[BrowserKind+"/"+rec.ID] = t
		t.Tab = rec.Tab
		report := r.newReport(t, StateDidNotFinish, restartText, nil, "", nil)
		t.Tab = ""
		r.mu.Unlock()
		if err := r.save(t); err != nil {
			slog.Error("browser run record not converted; kept for the next start", "code", LogInternal, "task", report.Task, "err", err)
			continue
		}
		if err := os.Remove(path); err != nil {
			slog.Error("converted browser run record not removed", "code", LogInternal, "file", entry.Name(), "err", err)
		}
		reports = append(reports, report)
		slog.Info("browser run cut short by the restart reported", "code", LogHelperRestarted, "task", report.Task, "agent", rec.Agent)
	}
	if len(reports) > 0 {
		slog.Info("browser run records of an earlier Nas converted", "code", LogTasksUpgraded, "records", len(reports))
	}
	_ = os.Remove(dir)
	return reports
}
