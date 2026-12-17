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
	err := s.commit(func(t *Tree) error {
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
	if err == nil {
		s.notifyHold([]string{tab})
	}
	return err
}

// SetHoldObserver installs the function called, outside the store's lock, with the id of each
// tab whose attachments changed. Set it before the store serves requests.
func (s *Store) SetHoldObserver(fn func(tab string)) { s.holdObserver = fn }

func (s *Store) notifyHold(tabs []string) {
	if s.holdObserver == nil {
		return
	}
	go func() {
		for _, id := range tabs {
			s.holdObserver(id)
		}
	}()
}

// ActiveHold reports whether a task that is not paused holds the tab: one that is working,
// idle or asking, which expects the page to stay as it left it.
func (s *Store) ActiveHold(tab string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	tb := s.tree.tab(tab)
	if tb == nil {
		return false
	}
	for _, a := range tb.Attached {
		if a.Status == "working" || a.Status == "idle" || a.Status == "asking" {
			return true
		}
	}
	return false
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
	var touched []string
	err := s.commit(func(t *Tree) error {
		for i := range t.Tabs {
			kept := t.Tabs[i].Attached[:0]
			for _, a := range t.Tabs[i].Attached {
				if a.Task == task {
					touched = append(touched, t.Tabs[i].ID)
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
	if err == nil {
		s.notifyHold(touched)
	}
	return err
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
