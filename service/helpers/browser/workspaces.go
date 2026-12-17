package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/dadi-os/nas/service/web"
)

// agentsGroup is the name of the group an agent's workspaces are filed in. The group and the
// workspaces are ordinary: Ankur may rename, move or delete them like any other.
const agentsGroup = "Agents"

// Agents finds the workspace each agent's helpers work in, creating it, and the Agents group it
// is filed in, on first use. It remembers them by id, so a renamed or moved workspace stays the
// agent's and a deleted one is made again.
type Agents struct {
	m    *web.Manager
	path string
	mu   sync.Mutex
	rec  agentRecord
	read bool
}

type agentRecord struct {
	Group      string            `json:"group,omitempty"`
	Workspaces map[string]string `json:"workspaces"`
}

// NewAgents returns the registry kept in the file at path.
func NewAgents(m *web.Manager, path string) *Agents {
	return &Agents{m: m, path: path}
}

func (a *Agents) load() error {
	if a.read {
		return nil
	}
	raw, err := os.ReadFile(a.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		a.rec = agentRecord{Workspaces: map[string]string{}}
	case err != nil:
		return fmt.Errorf("read %s: %w", a.path, err)
	default:
		if err := json.Unmarshal(raw, &a.rec); err != nil {
			return fmt.Errorf("parse %s: %w", a.path, err)
		}
		if a.rec.Workspaces == nil {
			a.rec.Workspaces = map[string]string{}
		}
	}
	a.read = true
	return nil
}

func (a *Agents) save() error {
	raw, err := json.Marshal(a.rec)
	if err != nil {
		return err
	}
	tmp := a.path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(a.path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, a.path)
}

// Workspace is the id of agent's workspace, made when the agent has none.
func (a *Agents) Workspace(ctx context.Context, agent string) (string, error) {
	if agent == "" || agent == "." || agent == ".." {
		return "", fmt.Errorf("owner %q cannot name a workspace", agent)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.load(); err != nil {
		return "", err
	}
	store := a.m.Store()
	if id, ok := a.rec.Workspaces[agent]; ok {
		if _, found := store.Workspace(id); found {
			return id, nil
		}
	}
	group, err := a.ensureGroup()
	if err != nil {
		return "", err
	}
	created, err := a.m.CreateWorkspace(ctx, web.WorkspaceCreate{Name: web.FitName(agent), GroupID: &group})
	if err != nil {
		return "", err
	}
	a.rec.Workspaces[agent] = created.Workspace.ID
	if err := a.save(); err != nil {
		return "", err
	}
	return created.Workspace.ID, nil
}

// existing is the id of agent's workspace when it has one that still exists.
func (a *Agents) existing(agent string) (string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.load(); err != nil {
		return "", false, err
	}
	id, ok := a.rec.Workspaces[agent]
	if !ok {
		return "", false, nil
	}
	_, found := a.m.Store().Workspace(id)
	return id, found, nil
}

// ensureGroup returns the Agents group, making it when it is gone. The caller holds a.mu.
func (a *Agents) ensureGroup() (string, error) {
	for _, g := range a.m.Store().Tree().Groups {
		if g.ID == a.rec.Group {
			return g.ID, nil
		}
	}
	g, err := a.m.Store().CreateGroup(web.GroupCreate{Name: agentsGroup})
	if err != nil {
		return "", err
	}
	a.rec.Group = g.ID
	return g.ID, a.save()
}
