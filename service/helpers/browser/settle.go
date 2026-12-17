package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	// settleQuiet is how long navigation, network and DOM must all be quiet for a page to count as
	// settled; settleCap is the longest an action waits for that.
	settleQuiet = 400 * time.Millisecond
	settleCap   = 8 * time.Second
	// settlePoll is how often the DOM probe is read.
	settlePoll = 50 * time.Millisecond
	// longRequest is how long a request may be in flight before it counts as a long poll that
	// no longer holds the page unsettled.
	longRequest = 3 * time.Second
	// domProbe watches the main frame for DOM changes and answers how many milliseconds ago the last
	// one happened. The observer is installed by the first call in a document.
	domProbe = `(() => { if (!window.__dadiSettle) { const s = { t: performance.now() };
 new MutationObserver(() => { s.t = performance.now(); }).observe(document, { subtree: true, childList: true, attributes: true, characterData: true });
 window.__dadiSettle = s; } return performance.now() - window.__dadiSettle.t; })()`
)

// settleTypes are the kinds of request that keep a page unsettled while they are in flight. A
// Document is left to the frame loading events: a frame in another process finishes its
// document on a session this one does not see.
var settleTypes = map[string]bool{"Script": true, "Stylesheet": true, "XHR": true, "Fetch": true}

// Settled says how the wait for a page to settle ended: Waited is how long it took, and Reason
// names what still moved when the cap passed (empty when the page settled).
type Settled struct {
	Waited time.Duration
	Reason string
}

// String is the line an action result carries.
func (s Settled) String() string {
	if s.Reason == "" {
		return fmt.Sprintf("settled after %d ms", s.Waited.Milliseconds())
	}
	return fmt.Sprintf("did not settle within %d ms: %s", s.Waited.Milliseconds(), s.Reason)
}

// noteActivity records that navigation or network moved now.
func (t *Tab) noteActivity() {
	t.mu.Lock()
	t.lastMove = time.Now()
	t.mu.Unlock()
}

// noteRequest tracks a request of a kind that counts: started adds it, finished drops it.
func (t *Tab) noteRequest(id, kind string, started bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastMove = time.Now()
	if started {
		if settleTypes[kind] {
			t.inflight[id] = time.Now()
		}
		return
	}
	delete(t.inflight, id)
}

// settle waits until the page has had no navigation, no counted request in flight and no DOM
// change for the quiet window, or until the cap. A wait that hits the cap is reported, never
// retried; a dialog opening ends it at once because nothing moves until it is answered.
func (t *Tab) settle(ctx context.Context) Settled {
	quiet, limit := t.settleQuiet, t.settleCap
	if quiet == 0 {
		quiet, limit = settleQuiet, settleCap
	}
	began := time.Now()
	t.noteActivity()
	for {
		if t.dialogNow() != nil {
			return Settled{Waited: time.Since(began)}
		}
		t.mu.Lock()
		inflight, since := 0, time.Since(t.lastMove)
		for _, started := range t.inflight {
			if time.Since(started) < longRequest {
				inflight++
			}
		}
		t.mu.Unlock()
		reason := ""
		switch {
		case inflight > 0:
			reason = fmt.Sprintf("%d requests are still loading", inflight)
			since = 0
		case since < quiet:
			reason = "the page was still navigating or loading"
		}
		if reason == "" {
			dom, ok := t.domQuietFor(ctx)
			switch {
			case !ok:
				reason, since = "the page could not be read while it changed", 0
			case dom < quiet:
				reason = "the page was still changing"
			}
		}
		if reason == "" {
			return Settled{Waited: time.Since(began)}
		}
		if time.Since(began) >= limit {
			return Settled{Waited: time.Since(began), Reason: reason}
		}
		select {
		case <-time.After(settlePoll):
		case <-ctx.Done():
			return Settled{Waited: time.Since(began), Reason: "the helper was stopped"}
		}
	}
}

// domQuietFor is how long the main frame's DOM has not changed.
func (t *Tab) domQuietFor(ctx context.Context) (time.Duration, bool) {
	frames, err := t.framesInOrder(ctx)
	if err != nil || len(frames) == 0 {
		return 0, false
	}
	var ms float64
	if err := t.eval(ctx, frames[0], domProbe, &ms); err != nil {
		return 0, false
	}
	return time.Duration(ms * float64(time.Millisecond)), true
}

// requestEvent reads the id and kind of a Network.requestWillBeSent event.
func requestEvent(raw json.RawMessage) (id, kind string) {
	var p struct {
		RequestID string `json:"requestId"`
		Type      string `json:"type"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return "", ""
	}
	return p.RequestID, strings.TrimSpace(p.Type)
}
