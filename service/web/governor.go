package web

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Memory planning, measured on the appliance with headless Chromium 159 (spike/box-findings.md):
// an empty profile is about 330 MiB of PSS and a typical tab about 120 MiB, so a start is
// admitted against profileBase and a tab against tabReserve.
const (
	profileBase = 350 << 20
	tabReserve  = 150 << 20
	// maxRunningWorkspaces bounds the Chromium processes that run at once: the browsers slice
	// holds about eight profiles with a few tabs each.
	maxRunningWorkspaces = 8
	// governorInterval is how often the watcher compares the slice with its limit.
	governorInterval = 5 * time.Second
	// pressureRatio is the share of the limit above which the watcher freezes a tab.
	pressureRatio = 0.9
	// settleWait is how long admission waits for freed memory to show in the slice before
	// reclaiming more; memory returns to the cgroup a moment after a process exits.
	settleWait = 2 * time.Second
	// maxReclaimSteps bounds the reclaim attempts of one admission.
	maxReclaimSteps = 32
)

// msgBrowserFull is the message of the busy error that says nothing more can be reclaimed.
const msgBrowserFull = "browser is full"

// Log codes of the governor.
const (
	LogMemoryReclaimed = "web_memory_reclaimed"
	LogTabFrozen       = "web_tab_frozen"
	LogTabEvicted      = "web_tab_evicted"
)

// MemoryUsage is the browsers slice's memory use against its limit, in bytes. Limit is the
// lower of memory.high, past which the kernel throttles the slice, and memory.max, past which it
// kills; Unlimited means neither is set.
type MemoryUsage struct {
	Current   int64
	Limit     int64
	Unlimited bool
}

// hasRoom reports whether need more bytes fit under the limit.
func (u MemoryUsage) hasRoom(need int64) bool { return u.Unlimited || u.Current+need <= u.Limit }

// underPressure reports whether use has passed pressureRatio of the limit.
func (u MemoryUsage) underPressure() bool {
	return !u.Unlimited && float64(u.Current) > float64(u.Limit)*pressureRatio
}

// MemoryReader reads the browsers slice's memory.
type MemoryReader interface {
	Read() (MemoryUsage, error)
}

// CgroupMemory reads the working set of the cgroup directory it names (BROWSER_CGROUP):
// memory.current minus inactive_file from memory.stat, so page cache the kernel can drop is not
// counted as pressure, and the limit from memory.high and memory.max.
type CgroupMemory string

// Read implements MemoryReader.
func (c CgroupMemory) Read() (MemoryUsage, error) {
	var out MemoryUsage
	read := func(name string) (string, error) {
		raw, err := os.ReadFile(filepath.Join(string(c), name))
		if err != nil {
			return "", fmt.Errorf("read cgroup %s: %w", name, err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	cur, err := read("memory.current")
	if err != nil {
		return out, err
	}
	if out.Current, err = strconv.ParseInt(cur, 10, 64); err != nil {
		return out, fmt.Errorf("parse %s/memory.current: %w", c, err)
	}
	stat, err := read("memory.stat")
	if err != nil {
		return out, err
	}
	inactive, err := statValue(stat, "inactive_file")
	if err != nil {
		return out, fmt.Errorf("%s/memory.stat: %w", c, err)
	}
	out.Current = max(0, out.Current-inactive)
	out.Unlimited = true
	for _, name := range []string{"memory.high", "memory.max"} {
		v, err := read(name)
		if err != nil {
			return out, err
		}
		if v == "max" {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return out, fmt.Errorf("parse %s/%s: %w", c, name, err)
		}
		if out.Unlimited || n < out.Limit {
			out.Limit, out.Unlimited = n, false
		}
	}
	return out, nil
}

// Admission and reclaim. Before a Chromium starts or a tab opens or wakes, admit makes room under
// the slice's limit: it freezes the least recently used of Ankur's tabs that nobody views, then
// stops workspaces left without a live tab, then closes the least recently used agent tab no
// helper is working on, and reports busy ("browser is full") when nothing more can be taken.
// When the cap on running workspaces is full a start also needs one workspace to go.

func (m *Manager) readMemory() (MemoryUsage, error) {
	u, err := m.mem.Read()
	if err != nil {
		return u, internal("read browser memory: %v", err)
	}
	return u, nil
}

func (m *Manager) admit(ctx context.Context, ws string, startsProcess bool, exempt string) error {
	need := int64(tabReserve)
	if startsProcess {
		need += profileBase
	}
	for step := 0; step < maxReclaimSteps; step++ {
		u, err := m.readMemory()
		if err != nil {
			return err
		}
		capFull := startsProcess && len(m.procs.Running()) >= maxRunningWorkspaces
		if u.hasRoom(need) && !capFull {
			return nil
		}
		if !m.reclaimOne(ctx, exempt, capFull) {
			return Error{409, CodeBusy, msgBrowserFull}
		}
		if err := m.settle(ctx, need, capFull); err != nil {
			return err
		}
	}
	return Error{409, CodeBusy, msgBrowserFull}
}

// settle waits up to settleWait for the slice to show the memory a reclaim freed.
func (m *Manager) settle(ctx context.Context, need int64, capFull bool) error {
	deadline := time.Now().Add(settleWait)
	for {
		u, err := m.readMemory()
		if err != nil {
			return err
		}
		if u.hasRoom(need) || capFull || time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// reclaimOne takes back one step of memory and reports whether it could. With capFull it frees
// a workspace: an idle one, else the least recently active whose tabs may all be frozen.
func (m *Manager) reclaimOne(ctx context.Context, exempt string, capFull bool) bool {
	if capFull {
		if m.stopIdleWorkspace() {
			return true
		}
		return m.evictWorkspace(ctx, exempt)
	}
	if m.freezeLRU(ctx, exempt, "memory") || m.stopIdleWorkspace() {
		return true
	}
	return m.evictAgentLRU(ctx, exempt)
}

// eligible lists live tabs that may be frozen or, for an agent's, closed, least recently used
// first: not worked on by a helper, not viewed, and not exempt.
func (m *Manager) eligible(exempt string) []Tab {
	tree := m.store.Tree()
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Tab
	for _, t := range tree.Tabs {
		if _, live := m.live[t.ID]; live && t.ID != exempt && m.viewers[t.ID] == 0 && !jobDriven(tree.Tabs, t) {
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastUsedAt.Before(out[j].LastUsedAt) })
	return out
}

// freezeLRU freezes the least recently active eligible tab whose lock is free.
func (m *Manager) freezeLRU(ctx context.Context, exempt, reason string) bool {
	for _, t := range m.eligible(exempt) {
		if !isAgentTab(t) && m.tryFreeze(ctx, t.ID, reason) {
			return true
		}
	}
	return false
}

// evictAgentLRU closes the least recently used agent tab whose lock is free. The agent finds out
// when it next steers the tab: the handle is gone.
func (m *Manager) evictAgentLRU(ctx context.Context, exempt string) bool {
	for _, t := range m.eligible(exempt) {
		if isAgentTab(t) && m.tryEvict(ctx, t) {
			return true
		}
	}
	return false
}

func (m *Manager) tryEvict(ctx context.Context, t Tab) bool {
	l := m.tabLock(t.ID)
	if !l.TryLock() {
		return false
	}
	defer l.Unlock()
	if err := m.removeAgentTab(ctx, t.ID, t.WorkspaceID); err != nil {
		slog.Error("evict web tab for memory failed", "code", CodeInternal, "tab", t.ID, "err", err)
		return false
	}
	slog.Info("web memory reclaimed", "code", LogTabEvicted, "tab", t.ID, "how", "closed")
	return true
}

func (m *Manager) tryFreeze(ctx context.Context, id, reason string) bool {
	l := m.tabLock(id)
	if !l.TryLock() {
		return false
	}
	defer l.Unlock()
	if _, err := m.freeze(ctx, id, reason); err != nil {
		slog.Error("freeze web tab for memory failed", "code", CodeInternal, "tab", id, "err", err)
		return false
	}
	slog.Info("web memory reclaimed", "code", LogMemoryReclaimed, "tab", id, "how", "froze")
	return true
}

// stopIdleWorkspace stops a running workspace that has no live tab and none opening.
func (m *Manager) stopIdleWorkspace() bool {
	for _, ws := range m.procs.Running() {
		if m.liveCount(ws) == 0 {
			if err := m.stopProcess(ws); err != nil {
				slog.Error("stop idle web profile failed", "code", CodeInternal, "workspace", ws, "err", err)
				continue
			}
			slog.Info("web memory reclaimed", "code", LogMemoryReclaimed, "workspace", ws, "how", "stopped")
			return true
		}
	}
	return false
}

// evictWorkspace freezes (Ankur's tabs) or closes (an agent's) every tab of the least recently
// used workspace whose live tabs may all go, which stops its Chromium.
func (m *Manager) evictWorkspace(ctx context.Context, exempt string) bool {
	byWS := map[string][]Tab{}
	for _, t := range m.eligible(exempt) {
		byWS[t.WorkspaceID] = append(byWS[t.WorkspaceID], t)
	}
	var best string
	var bestAt time.Time
	for ws, tabs := range byWS {
		if m.liveCount(ws) != len(tabs) {
			continue
		}
		if at := tabs[len(tabs)-1].LastUsedAt; best == "" || at.Before(bestAt) {
			best, bestAt = ws, at
		}
	}
	if best == "" {
		return false
	}
	froze := false
	for _, t := range byWS[best] {
		if isAgentTab(t) {
			froze = m.tryEvict(ctx, t) || froze
		} else {
			froze = m.tryFreeze(ctx, t.ID, "workspace limit") || froze
		}
	}
	return froze
}

// RunGovernor checks the slice every governorInterval until stop closes and, above
// pressureRatio of its limit, freezes one tab (or stops an idle workspace) per check, before the
// kernel throttles the slice.
func (m *Manager) RunGovernor(stop <-chan struct{}) {
	t := time.NewTicker(governorInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			m.relieve(context.Background())
		}
	}
}

func (m *Manager) relieve(ctx context.Context) {
	u, err := m.mem.Read()
	if err != nil {
		slog.Error("read browser memory failed", "code", CodeInternal, "err", err)
		return
	}
	if u.underPressure() {
		m.reclaimOne(ctx, "", false)
	}
}

// statValue returns the value of key in the text of a memory.stat file.
func statValue(stat, key string) (int64, error) {
	for _, line := range strings.Split(stat, "\n") {
		if name, value, ok := strings.Cut(line, " "); ok && name == key {
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse %s: %w", key, err)
			}
			return n, nil
		}
	}
	return 0, fmt.Errorf("no %s key", key)
}
