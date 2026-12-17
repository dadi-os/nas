package web

import (
	"context"
	"encoding/json"
	"log/slog"
)

// The Manager is the hubs' handler: it turns what Chromium reports into tab records.

func (m *Manager) targetUpdated(h *Hub, target string, s TargetState) {
	if lt := m.lookup(h, target); lt != nil {
		m.setState(lt.id, m.stateUpdate(lt, s))
		m.noteIcon(lt, h, s)
	}
}

func (m *Manager) targetOpened(h *Hub, target, opener string, s TargetState) {
	ol := m.lookup(h, opener)
	if ol == nil {
		return
	}
	od, err := m.store.Tab(ol.id)
	if err != nil {
		return
	}
	url := s.URL
	if url == "" {
		url = "about:blank"
	}
	tab, err := m.store.AdoptTab(od.WorkspaceID, TabSeed{URL: url, CreatedBy: od.CreatedBy, OpenedBy: ol.id, State: TabLive, Attached: od.Attached}, ol.id)
	if err != nil {
		slog.Error("adopt popup failed", "code", CodeInternal, "workspace", h.workspace, "target", target, "err", err)
		go h.CloseTarget(context.Background(), target)
		return
	}
	lt := &liveTab{id: tab.ID, workspace: h.workspace, target: target, blankOK: url == "about:blank"}
	m.register(lt)
	if cur, ok := h.State(target); ok {
		m.setState(tab.ID, m.stateUpdate(lt, cur))
		m.noteIcon(lt, h, cur)
	}
}

func (m *Manager) targetClosed(h *Hub, target string) {
	lt := m.lookup(h, target)
	if lt == nil {
		return
	}
	m.unregister(lt, errStreamClosed)
	m.dropPrompts(lt.id, ClosedByPage)
	m.snaps.remove(lt.id)
	if err := m.store.DeleteTab(lt.id); err != nil {
		slog.Error("remove closed web tab failed", "code", CodeInternal, "tab", lt.id, "err", err)
	}
	m.stopIfIdle(lt.workspace)
}

func (m *Manager) targetCrashed(h *Hub, target, reason string) {
	lt := m.lookup(h, target)
	if lt == nil {
		return
	}
	version := m.keepLastFrame(lt.id)
	m.unregister(lt, errStreamCrashed)
	m.dropPrompts(lt.id, ClosedByFrozen)
	m.setState(lt.id, TabUpdate{State: to(TabCrashed), Loading: to(false), CrashReason: &reason, SnapshotVersion: version})
	cctx, cancel := context.WithTimeout(context.Background(), forcedCloseMax)
	defer cancel()
	if err := h.CloseTarget(cctx, target); err != nil {
		slog.Warn("close crashed page failed", "code", CodeInternal, "target", target, "err", err)
	}
	m.stopIfIdle(lt.workspace)
}

func (m *Manager) dialogOpened(h *Hub, target string, d DialogEvent) {
	if d.Type == "beforeunload" {
		m.raisePrompt(h, target, PromptBeforeUnload, BeforeUnloadPayload{Message: d.Message}, nil)
		return
	}
	m.raisePrompt(h, target, PromptDialog, DialogPayload{Type: d.Type, Message: d.Message, Default: d.Default}, nil)
}

// raisePrompt records a prompt of a live tab and tells clients. fill sets what the answer
// needs to reach Chromium.
func (m *Manager) raisePrompt(h *Hub, target, kind string, payload any, fill func(*promptRec)) {
	lt := m.lookup(h, target)
	if lt == nil {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	rec := promptRec{Prompt: Prompt{ID: newID("p", func(string) bool { return false }), Kind: kind, CreatedAt: m.now().UTC(), Payload: raw}, tab: lt.id}
	if fill != nil {
		fill(&rec)
	}
	m.mu.Lock()
	m.prompts[lt.id] = append(m.prompts[lt.id], rec)
	m.mu.Unlock()
	m.sink.Publish(TabPromptEvent{Type: EventTabPrompt, Tab: lt.id, Prompt: rec.Prompt})
}

// dialogClosed runs when Chromium reports a dialog gone. A dialog answered through AnswerPrompt
// is already forgotten; one still held was closed by the page, such as by navigating away.
func (m *Manager) dialogClosed(h *Hub, target string) {
	if lt := m.lookup(h, target); lt != nil {
		m.dropPrompts(lt.id, ClosedByPage)
	}
}

// hubClosed runs when a workspace's DevTools connection ends unasked: Chromium died. Its live
// tabs become crashed with their last snapshots and the process is cleaned up.
func (m *Manager) hubClosed(h *Hub) {
	ws := h.workspace
	l := m.wsLock(ws)
	l.Lock()
	m.mu.Lock()
	current := m.hubs[ws] == h
	if current {
		delete(m.hubs, ws)
		m.crashed[ws] = true
	}
	m.mu.Unlock()
	if !current {
		l.Unlock()
		return
	}
	slog.Error("web profile crashed", "code", LogProfileCrashed, "workspace", ws)
	if err := m.procs.Stop(ws); err != nil {
		slog.Error("clean up crashed web profile failed", "code", CodeInternal, "workspace", ws, "err", err)
	}
	l.Unlock()
	m.crashWorkspaceTabs(ws, "process_exit")
}

// crashWorkspaceTabs records every live tab of ws crashed, keeping the last frame each was
// streaming as its snapshot.
func (m *Manager) crashWorkspaceTabs(ws, reason string) {
	m.mu.Lock()
	var ids []string
	for id, lt := range m.live {
		if lt.workspace == ws {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	versions := map[string]*int{}
	for _, id := range ids {
		versions[id] = m.keepLastFrame(id)
	}
	for _, lt := range m.takeLive(ws, errStreamCrashed) {
		m.dropPrompts(lt.id, ClosedByFrozen)
		m.setState(lt.id, TabUpdate{State: to(TabCrashed), Loading: to(false), CrashReason: &reason, SnapshotVersion: versions[lt.id]})
	}
}
