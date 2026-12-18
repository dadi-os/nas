package web

import (
	"log/slog"
	"math"
	"unicode/utf8"
)

// localPage is the validated stored page of a local tab.
type localPage struct {
	title        string
	scroll       *Scroll
	history      []HistoryEntry
	historyIndex *int
}

func (p localPage) apply(t *Tab) {
	t.Title, t.Scroll, t.History, t.HistoryIndex = p.title, p.scroll, p.history, p.historyIndex
}

func cleanTitle(title string) (string, error) {
	if utf8.RuneCountInString(title) > maxTitleRunes {
		return "", invalid("title is longer than %d characters", maxTitleRunes)
	}
	return title, nil
}

func cleanScroll(s *Scroll) error {
	if s == nil {
		return nil
	}
	for _, v := range []float64{s.X, s.Y} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1e9 {
			return invalid("scroll must be finite, 0 to 1e9")
		}
	}
	return nil
}

// cleanHistory validates a back-forward list and its current index; with no index the current
// entry is the last. A nil list leaves index to the caller.
func cleanHistory(h []HistoryEntry, index *int) ([]HistoryEntry, *int, error) {
	if h == nil {
		return nil, index, nil
	}
	if len(h) == 0 || len(h) > MaxLocalHistory {
		return nil, nil, invalid("history must have 1 to %d entries", MaxLocalHistory)
	}
	for i, e := range h {
		if _, err := cleanURL(e.URL); err != nil {
			return nil, nil, invalid("history entry %d: %v", i, err)
		}
		if _, err := cleanTitle(e.Title); err != nil {
			return nil, nil, invalid("history entry %d: %v", i, err)
		}
	}
	if index == nil {
		last := len(h) - 1
		index = &last
	}
	if *index < 0 || *index >= len(h) {
		return nil, nil, invalid("history_index must be 0 to %d", len(h)-1)
	}
	return h, index, nil
}

func cleanLocalPage(title string, scroll *Scroll, history []HistoryEntry, index *int) (localPage, error) {
	title, err := cleanTitle(title)
	if err != nil {
		return localPage{}, err
	}
	if err := cleanScroll(scroll); err != nil {
		return localPage{}, err
	}
	if history == nil && index != nil {
		return localPage{}, invalid("history_index needs history")
	}
	history, index, err = cleanHistory(history, index)
	if err != nil {
		return localPage{}, err
	}
	return localPage{title: title, scroll: scroll, history: history, historyIndex: index}, nil
}

func notLocal(id string) error {
	return Error{409, CodeTabNotLocal, "tab " + id + " runs on the box; this is for local tabs"}
}

// UpdateLocal records what a device reports about the page of a local tab. A box tab is
// tab_not_local. It publishes tab_state and does not change rev.
func (s *Store) UpdateLocal(id string, p LocalPatch) (Tab, error) {
	if p.URL == nil && p.Title == nil && p.CanBack == nil && p.CanForward == nil && p.Loading == nil &&
		p.Scroll == nil && p.History == nil && p.HistoryIndex == nil {
		return Tab{}, invalid("nothing to change")
	}
	u := TabUpdate{URL: p.URL, Title: p.Title, CanBack: p.CanBack, CanForward: p.CanForward, Loading: p.Loading, Scroll: p.Scroll}
	if p.URL != nil {
		if _, err := cleanURL(*p.URL); err != nil {
			return Tab{}, err
		}
	}
	if p.Title != nil {
		if _, err := cleanTitle(*p.Title); err != nil {
			return Tab{}, err
		}
	}
	if err := cleanScroll(p.Scroll); err != nil {
		return Tab{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tab := s.tree.tab(id)
	if tab == nil {
		return Tab{}, missing("tab", id)
	}
	if tab.Where != WhereLocal {
		return Tab{}, notLocal(id)
	}
	history, index, err := cleanHistory(p.History, p.HistoryIndex)
	if err != nil {
		return Tab{}, err
	}
	switch {
	case p.History != nil:
		u.History, u.HistoryIndex = &history, index
	case p.HistoryIndex != nil:
		if len(tab.History) == 0 || *p.HistoryIndex < 0 || *p.HistoryIndex >= len(tab.History) {
			return Tab{}, invalid("history_index is outside the stored history")
		}
		u.HistoryIndex = p.HistoryIndex
	}
	s.applyUpdate(tab, u)
	return exposeTab(*tab), nil
}

// MarkOpened records that a device opened (lit) a local tab: its 36 hours start afresh.
func (s *Store) MarkOpened(id string) (Tab, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tab := s.tree.tab(id)
	if tab == nil {
		return Tab{}, missing("tab", id)
	}
	if tab.Where != WhereLocal {
		return Tab{}, notLocal(id)
	}
	s.applyUpdate(tab, TabUpdate{Opened: true})
	return exposeTab(*tab), nil
}

// SetLocalIcon points a local tab at the cached icon key a device uploaded.
func (s *Store) SetLocalIcon(id, key string) (Tab, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tab := s.tree.tab(id)
	if tab == nil {
		return Tab{}, missing("tab", id)
	}
	if tab.Where != WhereLocal {
		return Tab{}, notLocal(id)
	}
	path := faviconPath(id, key)
	s.applyUpdate(tab, TabUpdate{FaviconURL: &path})
	return exposeTab(*tab), nil
}

// syncWorkspace is nil when id names a user workspace that is not being deleted: the only
// workspaces with a sync blob.
func (s *Store) syncWorkspace(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.tree.workspace(id)
	switch {
	case w == nil:
		return missing("workspace", id)
	case w.Owner != nil:
		return systemOwned("workspace " + id)
	}
	return s.refuseDeleting(id)
}

// SyncGet returns the workspace's sync blob, or sync_not_found.
func (s *Store) SyncGet(id string) (SyncBlob, error) {
	if err := s.syncWorkspace(id); err != nil {
		return SyncBlob{}, err
	}
	return s.sync.get(id)
}

// SyncPut stores the blob when the version on disk is expect (0: none) and publishes
// workspace_sync_changed. A moved-on blob is sync_conflict, and current is its version (0 when
// there is none).
func (s *Store) SyncPut(id, device string, expect int64, data []byte) (v SyncVersion, current int64, err error) {
	if err := s.syncWorkspace(id); err != nil {
		return SyncVersion{}, 0, err
	}
	v, err = s.sync.put(id, device, expect, data)
	if err != nil {
		if c, ok := err.(SyncConflict); ok {
			return SyncVersion{}, c.Current, Error{412, CodeSyncConflict, c.Error()}
		}
		return SyncVersion{}, 0, err
	}
	s.sink.Publish(WorkspaceSyncChangedEvent{Type: EventWorkspaceSyncChanged, ID: id, Version: v.Version})
	return v, v.Version, nil
}

// SyncDelete removes the blob; a missing one is sync_not_found. It publishes
// workspace_sync_changed with version 0.
func (s *Store) SyncDelete(id string) error {
	if err := s.syncWorkspace(id); err != nil {
		return err
	}
	removed, err := s.sync.remove(id)
	if err != nil {
		return internal("remove sync blob of %s: %v", id, err)
	}
	if !removed {
		return Error{404, CodeSyncNotFound, "workspace " + id + " has no sync blob"}
	}
	slog.Info("web sync blob deleted", "code", LogSyncDeleted, "workspace", id)
	s.sink.Publish(WorkspaceSyncChangedEvent{Type: EventWorkspaceSyncChanged, ID: id, Version: 0})
	return nil
}
