package web

import (
	"context"
	"encoding/json"
	"math"
	"sync"
	"time"
)

// maxInputBatch bounds the events of one POST /web/tabs/{id}/input.
const maxInputBatch = 256

// InputEvent is one message of POST /web/tabs/{id}/input: the union of the data-channel
// messages in media.go, tagged by T. X and Y are fractions of the tab viewport, present on every
// pointer event. Seq counts the client's messages; the answer echoes the highest applied.
// Composition is an IME composition in progress: Text is the uncommitted text and
// SelectionStart and SelectionEnd the caret within it; a text event commits.
type InputEvent struct {
	T          string  `json:"t"`
	Seq        int64   `json:"seq"`
	Ts         float64 `json:"ts"`
	X          float64 `json:"x,omitempty"`
	Y          float64 `json:"y,omitempty"`
	Button     string  `json:"button,omitempty"`
	Buttons    int     `json:"buttons,omitempty"`
	ClickCount int     `json:"click_count,omitempty"`
	DeltaX     float64 `json:"delta_x,omitempty"`
	DeltaY     float64 `json:"delta_y,omitempty"`
	Modifiers  int     `json:"modifiers,omitempty"`
	Key        string  `json:"key,omitempty"`
	Code       string  `json:"code,omitempty"`
	KeyCode    int     `json:"key_code,omitempty"`
	Text       string  `json:"text,omitempty"`
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	DPR        float64 `json:"dpr,omitempty"`
	SelStart   int     `json:"selection_start,omitempty"`
	SelEnd     int     `json:"selection_end,omitempty"`
}

// InputRequest is the body of POST /web/tabs/{id}/input.
type InputRequest struct {
	Events []InputEvent `json:"events"`
}

// InputAck is the answer to input: AckSeq is the highest Seq of the batch, all of which Chromium
// has applied (a move replaced by a newer one counts as applied).
type InputAck struct {
	AckSeq int64 `json:"ack_seq"`
}

func (e InputEvent) discrete() bool { return e.T != InputMove && e.T != InputViewport }

func (e InputEvent) pointer() bool {
	return e.T == InputMove || e.T == InputDown || e.T == InputUp || e.T == InputWheel
}

func validInput(e InputEvent) error {
	switch e.T {
	case InputMove, InputDown, InputUp, InputWheel:
		switch e.Button {
		case "none", "left", "middle", "right":
		default:
			return invalid("unknown button %q", e.Button)
		}
		for _, v := range []float64{e.X, e.Y, e.DeltaX, e.DeltaY} {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return invalid("pointer coordinates must be finite")
			}
		}
	case InputKeyDown, InputKeyUp, InputText, InputViewport, InputComposition:
	default:
		return invalid("unknown event type %q", e.T)
	}
	return nil
}

func clamp01(v float64) float64 { return math.Min(1, math.Max(0, v)) }

// inputCommands is the protocol commands for e on a page of viewport vp.
func inputCommands(e InputEvent, vp Viewport) []Command {
	switch e.T {
	case InputKeyDown, InputKeyUp:
		kind := "keyUp"
		if e.T == InputKeyDown {
			kind = "rawKeyDown"
			if e.Text != "" {
				kind = "keyDown"
			}
		}
		return []Command{{"Input.dispatchKeyEvent", map[string]any{"type": kind, "key": e.Key, "code": e.Code, "text": e.Text,
			"unmodifiedText": e.Text, "windowsVirtualKeyCode": e.KeyCode, "nativeVirtualKeyCode": e.KeyCode, "modifiers": e.Modifiers}}}
	case InputText:
		return []Command{{"Input.insertText", map[string]any{"text": e.Text}}}
	case InputComposition:
		return []Command{{"Input.imeSetComposition", map[string]any{"text": e.Text, "selectionStart": e.SelStart, "selectionEnd": e.SelEnd}}}
	}
	params := map[string]any{"x": clamp01(e.X) * float64(vp.Width), "y": clamp01(e.Y) * float64(vp.Height),
		"button": e.Button, "buttons": e.Buttons, "modifiers": e.Modifiers}
	switch e.T {
	case InputMove:
		params["type"] = "mouseMoved"
	case InputDown:
		params["type"], params["clickCount"] = "mousePressed", e.ClickCount
	case InputUp:
		params["type"], params["clickCount"] = "mouseReleased", e.ClickCount
	case InputWheel:
		params["type"], params["deltaX"], params["deltaY"] = "mouseWheel", e.DeltaX, e.DeltaY
	}
	return []Command{{"Input.dispatchMouseEvent", params}}
}

// coalesce keeps a batch's order but folds what can stand for each other: of consecutive moves
// only the last is sent, and consecutive wheels at one point and with one set of modifiers add.
func coalesce(events []InputEvent) []InputEvent {
	out := make([]InputEvent, 0, len(events))
	for _, e := range events {
		if n := len(out); n > 0 {
			last := &out[n-1]
			switch {
			case e.T == InputMove && last.T == InputMove:
				*last = e
				continue
			case e.T == InputWheel && last.T == InputWheel && e.X == last.X && e.Y == last.Y && e.Modifiers == last.Modifiers:
				last.DeltaX += e.DeltaX
				last.DeltaY += e.DeltaY
				last.Seq, last.Ts = e.Seq, e.Ts
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

// tabInput serializes writes to one tab's page. A pointer move that arrives while another
// request is writing waits in a one-event slot, newer moves replacing it, and is written when
// that request is done: the page sees the newest position, not every one.
type tabInput struct {
	mu      sync.Mutex
	pmu     sync.Mutex
	pending *InputEvent
}

func (m *Manager) inputOf(tab string) *tabInput {
	m.imu.Lock()
	defer m.imu.Unlock()
	t := m.inputs[tab]
	if t == nil {
		t = &tabInput{}
		m.inputs[tab] = t
	}
	return t
}

func (t *tabInput) setPending(e *InputEvent) {
	t.pmu.Lock()
	t.pending = e
	t.pmu.Unlock()
}

func (t *tabInput) takePending() *InputEvent {
	t.pmu.Lock()
	defer t.pmu.Unlock()
	e := t.pending
	t.pending = nil
	return e
}

// Input replays a batch of the viewer's events on the tab's page, in order, on its kept
// session. A discrete event (anything but a move or a viewport change) is a takeover. The batch
// is refused whole when any event is invalid.
func (m *Manager) Input(ctx context.Context, id string, events []InputEvent) (InputAck, error) {
	return m.input(ctx, id, events, "", time.Now())
}

// input is Input for a batch that arrived at recv, through the WebRTC session when session is
// set.
func (m *Manager) input(ctx context.Context, id string, events []InputEvent, session string, recv time.Time) (InputAck, error) {
	if len(events) == 0 || len(events) > maxInputBatch {
		return InputAck{}, invalid("a batch carries 1 to %d events", maxInputBatch)
	}
	var ack int64
	for _, e := range events {
		if err := validInput(e); err != nil {
			return InputAck{}, err
		}
		ack = max(ack, e.Seq)
	}
	h, target, err := m.requireLive(id)
	if err != nil {
		return InputAck{}, err
	}
	var first *InputEvent
	for i := range events {
		if events[i].discrete() {
			first = &events[i]
			break
		}
	}
	if first != nil {
		m.drive(id)
	}
	ti := m.inputOf(id)
	events = coalesce(events)
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	if first == nil && len(events) == 1 && events[0].T == InputMove {
		ti.setPending(&events[0])
		err = m.flushMove(ctx, ti, h, target, id)
	} else {
		err = m.writeInput(ctx, ti, h, target, id, events, first, session, recv)
	}
	if err != nil {
		return InputAck{}, err
	}
	if s := m.streamOf(id); s != nil {
		s.noteAck(ack)
	}
	return InputAck{AckSeq: ack}, nil
}

func (m *Manager) viewportOf(h *Hub, target string) Viewport {
	if vp, ok := h.Viewport(target); ok {
		return vp
	}
	return DefaultViewport
}

// flushMove writes the waiting move unless a request is writing, which then does it.
func (m *Manager) flushMove(ctx context.Context, ti *tabInput, h *Hub, target, id string) error {
	for {
		if !ti.mu.TryLock() {
			return nil
		}
		e := ti.takePending()
		var err error
		if e != nil {
			err = h.CallBatch(ctx, target, inputCommands(*e, m.viewportOf(h, target)))
		}
		ti.mu.Unlock()
		if err != nil {
			return internal("input to tab %s: %v", id, err)
		}
		ti.pmu.Lock()
		more := ti.pending != nil
		ti.pmu.Unlock()
		if !more {
			return nil
		}
	}
}

func (m *Manager) writeInput(ctx context.Context, ti *tabInput, h *Hub, target, id string, events []InputEvent, first *InputEvent, session string, recv time.Time) error {
	ti.mu.Lock()
	ti.takePending()
	var cause *inputCause
	if first != nil {
		cause = &inputCause{tab: id, seq: first.Seq, kind: first.T, session: session, clientTs: first.Ts, recv: recv}
		if s := m.streamOf(id); s != nil {
			s.cap.expectCause(cause)
			cause.onDone = func(c *inputCause) {
				t := c.timings()
				m.stages(t)
				m.noteSessionStages(t)
			}
		}
	}
	err := m.dispatch(ctx, h, target, id, events)
	if cause != nil {
		cause.mark(stageDispatched, time.Now())
	}
	ti.mu.Unlock()
	if err != nil {
		return err
	}
	return m.flushMove(ctx, ti, h, target, id)
}

// dialogOpen reports whether a JavaScript dialog or beforeunload prompt of the tab is waiting.
func (m *Manager) dialogOpen(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.prompts[id] {
		if p.Kind == PromptDialog || p.Kind == PromptBeforeUnload {
			return true
		}
	}
	return false
}

// dispatch writes a batch. Chromium does not answer an input command until the page has handled
// it, and a page stopped at alert, confirm, prompt or beforeunload handles nothing, so a
// command that opens a dialog (a click on a button that calls alert) would otherwise wait out
// the whole timeout and fail. Such a command counts as delivered once the dialog opens, and
// input to a tab that is already at a dialog is dropped, since the person has to answer the
// dialog first and a click replayed after it would land on whatever the page shows then.
func (m *Manager) dispatch(ctx context.Context, h *Hub, target, id string, events []InputEvent) error {
	if m.dialogOpen(id) {
		return nil
	}
	opened := make(chan struct{}, 1)
	stop, err := h.Listen(target, func(method string, _ json.RawMessage) {
		if method == "Page.javascriptDialogOpening" {
			select {
			case opened <- struct{}{}:
			default:
			}
		}
	})
	if err != nil {
		return internal("input to tab %s: %v", id, err)
	}
	defer stop()
	vp := m.viewportOf(h, target)
	var calls []Command
	flush := func() error {
		if len(calls) == 0 {
			return nil
		}
		batch := append([]Command(nil), calls...)
		calls = calls[:0]
		done := make(chan error, 1)
		go func() { done <- h.CallBatch(ctx, target, batch) }()
		select {
		case err := <-done:
			if err != nil {
				return internal("input to tab %s: %v", id, err)
			}
		case <-opened:
		}
		return nil
	}
	for _, e := range events {
		if e.T != InputViewport {
			calls = append(calls, inputCommands(e, vp)...)
			continue
		}
		if err := flush(); err != nil {
			return err
		}
		if err := m.SetViewport(ctx, id, Viewport{Width: e.Width, Height: e.Height, DPR: e.DPR}); err != nil {
			return err
		}
		vp = m.viewportOf(h, target)
	}
	return flush()
}
