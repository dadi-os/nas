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

// LogLegacyProfile is the log code of a legacy Chromium folder becoming an agent's workspace.
const LogLegacyProfile = "web_legacy_profile"

const (
	legacySitesFile   = "sites.json"
	legacyPendingFile = "legacy-profiles.json"
)

// MigrateLegacyProfiles gives each agent that has Chromium folders under browsersDir
// (<agent>/<n>) a workspace in the Agents group whose profile is the folder that most recently
// held a sign-in, or folder 1 when none is recorded, so existing helper sign-ins and remembered
// devices survive. The folder moves into the workspace's profile; the agent's other folders stay
// on disk untouched and are never launched. An agent that already has a workspace is skipped, so
// running it again changes nothing. dir is the web state directory, which holds the record of
// moves under way.
func MigrateLegacyProfiles(ctx context.Context, a *Agents, profiles web.Profiles, browsersDir, dir string) error {
	pending, err := readPending(dir)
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
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		agent := e.Name()
		if err := migrateAgent(ctx, a, profiles, filepath.Join(browsersDir, agent), agent, dir, pending); err != nil {
			return fmt.Errorf("migrate the browser folders of %s: %w", agent, err)
		}
	}
	return nil
}

func migrateAgent(ctx context.Context, a *Agents, profiles web.Profiles, base, agent, dir string, pending map[string]string) error {
	from, moving := pending[agent]
	if !moving {
		a.mu.Lock()
		err := a.load()
		_, has := a.rec.Workspaces[agent]
		a.mu.Unlock()
		if err != nil {
			return err
		}
		if has {
			return nil
		}
		if from, err = chooseLegacy(base); err != nil {
			return err
		}
		if from == "" {
			return nil
		}
		pending[agent] = from
		if err := writePending(dir, pending); err != nil {
			return err
		}
	}
	ws, err := a.Workspace(ctx, agent)
	if err != nil {
		return err
	}
	dest, err := profiles.Dir(ws)
	if err != nil {
		return err
	}
	if _, err := os.Stat(from); err == nil {
		if err := os.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the profile folder of workspace %s is not empty: %w", ws, err)
		}
		if err := os.Rename(from, dest); err != nil {
			return fmt.Errorf("move %s to %s: %w", from, dest, err)
		}
		slog.Info("legacy browser folder became a workspace profile", "code", LogLegacyProfile, "agent", agent, "from", from, "workspace", ws)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(pending, agent)
	return writePending(dir, pending)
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

func readPending(dir string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, legacyPendingFile))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Join(dir, legacyPendingFile), err)
	}
	return out, nil
}

func writePending(dir string, pending map[string]string) error {
	path := filepath.Join(dir, legacyPendingFile)
	if len(pending) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
