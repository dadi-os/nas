package web

import (
	"sync"
	"time"
)

// tabStateInterval is the least time between two tab_state events for one tab.
const tabStateInterval = 250 * time.Millisecond

// tabThrottle publishes the first tab_state of a tab at once and then at most one per
// interval, the latest state winning.
type tabThrottle struct {
	mu       sync.Mutex
	interval time.Duration
	publish  func(TabStateEvent)
	last     map[string]time.Time
	pending  map[string]TabStateEvent
}

func newTabThrottle(interval time.Duration, publish func(TabStateEvent)) *tabThrottle {
	return &tabThrottle{interval: interval, publish: publish, last: map[string]time.Time{}, pending: map[string]TabStateEvent{}}
}

func (t *tabThrottle) send(ev TabStateEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, waiting := t.pending[ev.Tab]; waiting {
		t.pending[ev.Tab] = ev
		return
	}
	since := time.Since(t.last[ev.Tab])
	if _, seen := t.last[ev.Tab]; !seen || since >= t.interval {
		t.last[ev.Tab] = time.Now()
		t.publish(ev)
		return
	}
	t.pending[ev.Tab] = ev
	time.AfterFunc(t.interval-since, func() { t.flush(ev.Tab) })
}

func (t *tabThrottle) flush(tab string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ev, ok := t.pending[tab]
	if !ok {
		return
	}
	delete(t.pending, tab)
	t.last[tab] = time.Now()
	t.publish(ev)
}

// forget drops what is held for a tab that no longer exists.
func (t *tabThrottle) forget(tab string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.pending, tab)
	delete(t.last, tab)
}
