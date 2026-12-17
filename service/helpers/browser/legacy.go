package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/dadi-os/nas/service/web"
)

// BRIDGE: the one-time move of the old per-agent Chromium folders into workspaces. Delete this
// file, its test, the call in Nas's main and the README section "Legacy browser folders" once
// every appliance has started a Nas that has run it (tracked in the README step).

// Log codes of the migration.
const (
	// LogLegacyProfile is a legacy Chromium folder becoming an agent's workspace profile.
	LogLegacyProfile = "web_legacy_profile"
	// LogLegacyFailed is an agent whose folder could not be moved; the other agents go on.
	LogLegacyFailed = "web_legacy_profile_failed"
	// LogLegacySkipped is an agent whose workspace already holds data and no move was under way.
	LogLegacySkipped = "web_legacy_profile_skipped"
)

const (
	legacySitesFile   = "sites.json"
	legacyPendingFile = "legacy-profiles.json"
	legacyDoneFile    = "legacy-profiles-done.json"
)

// errLegacyBlocked says the destination profile holds data: nothing is overwritten and the
// legacy folder stays where it is.
var errLegacyBlocked = errors.New("the workspace profile holds data")

// MigrateLegacyProfiles gives each agent that has Chromium folders under browsersDir
// (<agent>/<n>) a workspace in the Agents group whose profile is the folder that most recently
// held a sign-in, or folder 1 when none is recorded, so existing helper sign-ins and remembered
// devices survive. It runs before any helper wakes. Each agent is handled on its own: an error
// is logged (web_legacy_profile_failed, saying whether the next start tries again) and the others
// go on; the errors come back joined.
//
// A move is recorded before it starts and an agent is recorded done only once its profile is in
// place, so a crash at any point is finished at the next start. A workspace the agent already has
// is used when its profile folder is empty, which is the case when a helper woke before the
// migration could run; a profile that holds data is never overwritten and nothing is deleted. The
// agent's other folders stay on disk untouched and are never launched. dir is the web state
// directory, which holds the records.
func MigrateLegacyProfiles(ctx context.Context, a *Agents, profiles web.Profiles, browsersDir, dir string) error {
	pending, err := readRecord(dir, legacyPendingFile)
	if err != nil {
		return err
	}
	done, err := readRecord(dir, legacyDoneFile)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(browsersDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", browsersDir, err)
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		agent := e.Name()
		m := &migration{a: a, profiles: profiles, base: filepath.Join(browsersDir, agent), agent: agent, dir: dir, pending: pending, done: done}
		if err := m.run(ctx); err != nil {
			slog.Error("legacy browser folder not moved into a workspace", "code", LogLegacyFailed, "agent", agent,
				"will_retry_next_start", !errors.Is(err, errLegacyBlocked), "err", err)
			errs = append(errs, fmt.Errorf("agent %s: %w", agent, err))
		}
	}
	return errors.Join(errs...)
}

type migration struct {
	a             *Agents
	profiles      web.Profiles
	base, agent   string
	dir           string
	pending, done map[string]string
}

func (m *migration) run(ctx context.Context) error {
	from, moving := m.pending[m.agent]
	if !moving {
		if _, finished := m.done[m.agent]; finished {
			return nil
		}
		var err error
		if from, err = chooseLegacy(m.base); err != nil {
			return err
		}
		if from == "" {
			return nil
		}
		if ws, has, err := m.a.existing(m.agent); err != nil {
			return err
		} else if has {
			dest, err := m.profiles.Dir(ws)
			if err != nil {
				return err
			}
			if empty, err := emptyDir(dest); err != nil {
				return err
			} else if !empty {
				slog.Warn("legacy browser folder left alone: the agent's workspace already holds data", "code", LogLegacySkipped, "agent", m.agent, "workspace", ws, "folder", from)
				return m.finish()
			}
		}
		m.pending[m.agent] = from
		if err := writeRecord(m.dir, legacyPendingFile, m.pending); err != nil {
			return err
		}
	}
	ws, err := m.a.Workspace(ctx, m.agent)
	if err != nil {
		return err
	}
	dest, err := m.profiles.Dir(ws)
	if err != nil {
		return err
	}
	if _, err := os.Stat(from); err == nil {
		empty, err := emptyDir(dest)
		if err != nil {
			return err
		}
		if !empty {
			return fmt.Errorf("%w: %s is left untouched, and so is %s", errLegacyBlocked, from, dest)
		}
		if err := os.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(from, dest); err != nil {
			return fmt.Errorf("move %s to %s: %w", from, dest, err)
		}
		slog.Info("legacy browser folder became a workspace profile", "code", LogLegacyProfile, "agent", m.agent, "from", from, "workspace", ws)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return m.finish()
}

// finish records the agent done and its move no longer under way, in that order, so a crash
// between them repeats nothing.
func (m *migration) finish() error {
	m.done[m.agent] = "done"
	if err := writeRecord(m.dir, legacyDoneFile, m.done); err != nil {
		return err
	}
	delete(m.pending, m.agent)
	return writeRecord(m.dir, legacyPendingFile, m.pending)
}

// emptyDir reports whether dir is missing or has no entry.
func emptyDir(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

// chooseLegacy is the agent's folder with the newest sign-in record, else folder 1, else the
// lowest numbered folder, or "" when it has none.
func chooseLegacy(base string) (string, error) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return "", err
	}
	exists := map[string]bool{}
	lowest := 0
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err == nil && e.IsDir() && n > 0 {
			exists[e.Name()] = true
			if lowest == 0 || n < lowest {
				lowest = n
			}
		}
	}
	if lowest == 0 {
		return "", nil
	}
	recorded, err := loadLegacySites(base)
	if err != nil {
		return "", err
	}
	var best string
	var bestAt time.Time
	for folder, held := range recorded {
		for _, at := range held {
			if exists[folder] && at.After(bestAt) {
				best, bestAt = folder, at
			}
		}
	}
	switch {
	case best != "":
	case exists["1"]:
		best = "1"
	default:
		best = strconv.Itoa(lowest)
	}
	return filepath.Join(base, best), nil
}

// loadLegacySites reads the record of when each folder last held each site; none is empty.
func loadLegacySites(base string) (map[string]map[string]time.Time, error) {
	raw, err := os.ReadFile(filepath.Join(base, legacySitesFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out map[string]map[string]time.Time
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Join(base, legacySitesFile), err)
	}
	return out, nil
}

func readRecord(dir, name string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Join(dir, name), err)
	}
	return out, nil
}

// writeRecord replaces the record at dir/name through a temporary file and a rename; an empty
// record removes the file.
func writeRecord(dir, name string, record map[string]string) error {
	path := filepath.Join(dir, name)
	if len(record) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
