package web

import "time"

// touchEvery is the least time between two writes of a tab's UserTouchedAt, so a person
// driving a tab does not write the tree file on every key.
const touchEvery = 10 * time.Second

// Attach records that the helper task holds the tab with the given status, replacing the status
// the task had on it.
func (s *Store) Attach(tab string, a Attachment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commit(func(t *Tree) error {
		tb := t.tab(tab)
		if tb == nil {
			return missing("tab", tab)
		}
		for i := range tb.Attached {
			if tb.Attached[i].Task == a.Task {
				tb.Attached[i] = a
				return nil
			}
		}
		tb.Attached = append(tb.Attached, a)
		return nil
	})
}

// SetTaskStatus gives the task the status on every tab it holds. An empty status removes the
// task from them. It commits only when something changes.
func (s *Store) SetTaskStatus(task, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	changes := false
	for _, tb := range s.tree.Tabs {
		for _, a := range tb.Attached {
			changes = changes || a.Task == task && a.Status != status
		}
	}
	if !changes {
		return nil
	}
	return s.commit(func(t *Tree) error {
		for i := range t.Tabs {
			kept := t.Tabs[i].Attached[:0]
			for _, a := range t.Tabs[i].Attached {
				if a.Task == task {
					if status == "" {
						continue
					}
					a.Status = status
				}
				kept = append(kept, a)
			}
			t.Tabs[i].Attached = kept
		}
		return nil
	})
}

// Detach removes the task from one tab.
func (s *Store) Detach(task, tab string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tb := s.tree.tab(tab)
	if tb == nil {
		return nil
	}
	held := false
	for _, a := range tb.Attached {
		held = held || a.Task == task
	}
	if !held {
		return nil
	}
	return s.commit(func(t *Tree) error {
		tb := t.tab(tab)
		kept := tb.Attached[:0]
		for _, a := range tb.Attached {
			if a.Task != task {
				kept = append(kept, a)
			}
		}
		tb.Attached = kept
		return nil
	})
}

// TabsOf lists the tabs the task holds, in tree order.
func (s *Store) TabsOf(task string) []Tab {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Tab
	for _, tb := range s.view(s.tree).Tabs {
		for _, a := range tb.Attached {
			if a.Task == task {
				out = append(out, tb)
				break
			}
		}
	}
	return out
}

// HeldBy reports whether the task holds the tab.
func (s *Store) HeldBy(task, tab string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	tb := s.tree.tab(tab)
	if tb == nil {
		return false
	}
	for _, a := range tb.Attached {
		if a.Task == task {
			return true
		}
	}
	return false
}

// Touch records that a person drove the tab. It changes neither rev nor the tab's events.
func (s *Store) Touch(tab string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tb := s.tree.tab(tab)
	now := s.now().UTC()
	if tb == nil || tb.UserTouchedAt != nil && now.Sub(*tb.UserTouchedAt) < touchEvery {
		return
	}
	tb.UserTouchedAt = &now
	if s.dirty == nil {
		s.dirty = time.AfterFunc(s.flushIn, s.flush)
	}
}
