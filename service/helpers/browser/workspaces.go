package browser

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/dadi-os/nas/service/web"
)

// Agents finds the workspace each agent's helpers work in. The workspace is the agent's own and
// system-owned (the tree names the agent as its owner); Nas makes it the first time the agent
// browses.
type Agents struct {
	m *web.Manager
}

// NewAgents returns the registry over m's tree.
func NewAgents(m *web.Manager) *Agents {
	return &Agents{m: m}
}

// Workspace is the id of agent's workspace, made when the agent has none.
func (a *Agents) Workspace(agent string) (string, error) {
	if agent == "" || agent == "." || agent == ".." {
		return "", fmt.Errorf("owner %q cannot name a workspace", agent)
	}
	return a.m.Store().EnsureAgentWorkspace(agent, web.FitName(agent))
}

// existing is the id of agent's workspace when it has one.
func (a *Agents) existing(agent string) (string, bool) {
	return a.m.Store().AgentWorkspace(agent)
}

// AdoptLegacyOwners gives the workspaces the pre-owner Nas recorded in the file at path (agents.json,
// agent to workspace id) their owner, then removes the file. It is idempotent: a workspace that has
// its owner is counted as already adopted, and the file stays until every entry is settled. No
// profile folder is touched.
//
// BRIDGE: delete with the schema 1 tree reader (web.flattenLegacy) once every box has started the
// owner-aware Nas.
func (a *Agents) AdoptLegacyOwners(path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	var rec struct {
		Workspaces map[string]string `json:"workspaces"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	adopted, already, missing, err := a.m.Store().AdoptAgentOwners(rec.Workspaces)
	if err != nil {
		return err
	}
	slog.Info("legacy agent workspaces took their owner", "code", web.LogAgentOwnersAdopted, "adopted", adopted, "already_owned", already, "workspace_missing", missing)
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}
