package web

import (
	"sync"
	"time"
)

// The cursor reporter runs in an isolated world of every page so the page cannot see or spoof
// it. metaBinding is the function it calls with the CSS cursor under the pointer.
const (
	metaWorld   = "dadi-meta"
	metaBinding = "dadiMeta"
)

// authPattern is the one request pattern Fetch is enabled with. Chromium raises an
// authentication challenge only for a request an interception pattern matched, and a challenge
// is raised only for documents and frames in practice, so only those are matched; each is paused
// for the one command that continues it.
var authPattern = map[string]any{"urlPattern": "*", "resourceType": "Document", "requestStage": "Request"}

// cursorScript reports the computed cursor of the element under the pointer when it changes.
// A cursor with url() images reports its fallback keyword; auto over a link, text field or
// editable area reports what the browser would draw there. It also reports (as "title:") that the
// document title changed, because Chromium headless sends no target event for a title set by script.
const cursorScript = `(()=>{if(window.__dadiCursor||typeof window.` + metaBinding + `!=="function")return;window.__dadiCursor=1;let last="";const report=(e)=>{const el=e.target;if(!(el instanceof Element))return;let c=getComputedStyle(el).cursor||"auto";if(c.includes(",")){c=c.split(",").pop().trim()}if(c==="auto"){if(el.closest("a[href]"))c="pointer";else if(el.closest("textarea,[contenteditable=''],[contenteditable='true']")||(el.closest("input")&&!/^(button|submit|reset|checkbox|radio|range|color|file|image)$/.test(el.closest("input").type)))c="text"}if(c!==last){last=c;window.` + metaBinding + `(c)}};addEventListener("mousemove",report,true);addEventListener("mouseover",report,true);let title=document.title;new MutationObserver(()=>{if(document.title!==title){title=document.title;window.` + metaBinding + `("title:")}}).observe(document,{subtree:true,childList:true,characterData:true})})()`

// MetaInterval is the least time between two tab_meta events for one tab.
const MetaInterval = 100 * time.Millisecond

// metaThrottle coalesces a tab's meta into at most one event per interval, the latest winning.
// Unlike tab_state it is held in memory only and dropped with the tab's stream.
type metaThrottle struct {
	mu       sync.Mutex
	interval time.Duration
	publish  func(TabMetaEvent)
	last     time.Time
	pending  *TabMetaEvent
	timer    *time.Timer
	closed   bool
}

func newMetaThrottle(interval time.Duration, publish func(TabMetaEvent)) *metaThrottle {
	return &metaThrottle{interval: interval, publish: publish}
}

func (t *metaThrottle) send(ev TabMetaEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	if t.timer != nil {
		t.pending = &ev
		return
	}
	if since := time.Since(t.last); !t.last.IsZero() && since < t.interval {
		t.pending = &ev
		t.timer = time.AfterFunc(t.interval-since, t.flush)
		return
	}
	t.last = time.Now()
	t.publish(ev)
}

func (t *metaThrottle) flush() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.timer = nil
	if t.closed || t.pending == nil {
		return
	}
	ev := *t.pending
	t.pending = nil
	t.last = time.Now()
	t.publish(ev)
}

func (t *metaThrottle) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	if t.timer != nil {
		t.timer.Stop()
	}
}
