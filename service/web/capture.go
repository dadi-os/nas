package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"log/slog"
	"sync"
	"time"
)

// screencastQuality is the JPEG quality of the frames Chromium sends; the encoder reads them
// once, so it trades bytes on the loopback for fidelity.
const screencastQuality = 80

// frame is one screencast picture and what Chromium said about it. The cache of the last one
// seeds the encoder, a poster and a snapshot.
type frame struct {
	JPEG []byte
	// Width and Height are the picture's pixels.
	Width, Height int
	ScrollX       float64
	ScrollY       float64
	Scale         float64
	// Seq counts the frames of one capture.
	Seq int64
	// At is when Nas received the frame.
	At time.Time

	id    int
	cause *inputCause
}

type frameMetadata struct {
	OffsetTop           float64 `json:"offsetTop"`
	PageScaleFactor     float64 `json:"pageScaleFactor"`
	DeviceWidth         float64 `json:"deviceWidth"`
	DeviceHeight        float64 `json:"deviceHeight"`
	ScrollOffsetX       float64 `json:"scrollOffsetX"`
	ScrollOffsetY       float64 `json:"scrollOffsetY"`
	ScreencastTimestamp float64 `json:"timestamp"`
}

// capture is the screencast of one tab. Chromium sends a frame only when the page's pixels
// change and sends no more until the previous one is acknowledged, so the consumer's pace is
// the capture's: a frame that arrives while the last one is still unclaimed replaces it, and
// is acknowledged at once.
type capture struct {
	h      *Hub
	target string
	tab    string

	mu      sync.Mutex
	last    *frame
	slot    *frame
	seq     int64
	cause   *inputCause
	stopped bool
	cancel  func()
	ready   chan struct{}
	// onFrame is told of each frame that arrives, on the connection's read loop's behalf but
	// not on it.
	onFrame func(*frame)
}

func startCapture(ctx context.Context, h *Hub, tab, target string, vp Viewport, onFrame func(*frame)) (*capture, error) {
	c := &capture{h: h, target: target, tab: tab, ready: make(chan struct{}, 1), onFrame: onFrame}
	cancel, err := h.Listen(target, c.event)
	if err != nil {
		return nil, err
	}
	c.cancel = cancel
	if err := h.ReportCursor(ctx, target); err != nil {
		cancel()
		return nil, err
	}
	if err := c.start(ctx, vp); err != nil {
		cancel()
		return nil, err
	}
	return c, nil
}

func (c *capture) start(ctx context.Context, vp Viewport) error {
	w, h := int(float64(vp.Width)*vp.DPR), int(float64(vp.Height)*vp.DPR)
	return c.h.Call(ctx, c.target, "Page.startScreencast", map[string]any{"format": "jpeg", "quality": screencastQuality, "maxWidth": w, "maxHeight": h, "everyNthFrame": 1}, nil)
}

// restart makes the screencast follow a new viewport.
func (c *capture) restart(ctx context.Context, vp Viewport) error {
	if err := c.h.Call(ctx, c.target, "Page.stopScreencast", nil, nil); err != nil {
		return err
	}
	return c.start(ctx, vp)
}

func (c *capture) event(method string, raw json.RawMessage) {
	if method != "Page.screencastFrame" {
		return
	}
	var p struct {
		Data      string        `json:"data"`
		Metadata  frameMetadata `json:"metadata"`
		SessionID int           `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Warn("screencast frame undecodable", "code", CodeInternal, "tab", c.tab, "err", err)
		return
	}
	jpg, err := base64.StdEncoding.DecodeString(p.Data)
	if err != nil {
		slog.Warn("screencast frame undecodable", "code", CodeInternal, "tab", c.tab, "err", err)
		c.ackID(p.SessionID)
		return
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpg))
	if err != nil {
		slog.Warn("screencast frame is not a jpeg", "code", CodeInternal, "tab", c.tab, "err", err)
		c.ackID(p.SessionID)
		return
	}
	scale := p.Metadata.PageScaleFactor
	if scale == 0 {
		scale = 1
	}
	f := &frame{JPEG: jpg, Width: cfg.Width, Height: cfg.Height, ScrollX: p.Metadata.ScrollOffsetX, ScrollY: p.Metadata.ScrollOffsetY,
		Scale: scale, At: time.Now(), id: p.SessionID}
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.seq++
	f.Seq = c.seq
	f.cause, c.cause = c.cause, nil
	dropped := c.slot
	c.slot, c.last = f, f
	c.mu.Unlock()
	if dropped != nil {
		if dropped.cause != nil && f.cause == nil {
			f.cause = dropped.cause
		}
		c.ackID(dropped.id)
	}
	select {
	case c.ready <- struct{}{}:
	default:
	}
	if c.onFrame != nil {
		go c.onFrame(f)
	}
}

// Last is the most recent frame, or nil before the first.
func (c *capture) Last() *frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// peek is the frame take would claim, without claiming it.
func (c *capture) peek() *frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.slot
}

// take claims the newest frame that has not been taken; the caller acknowledges it with done.
func (c *capture) take() *frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.slot
	c.slot = nil
	return f
}

// done acknowledges a taken frame, which lets Chromium send the next.
func (c *capture) done(f *frame) {
	if f.id >= 0 {
		c.ackID(f.id)
	}
}

// expectCause attributes the next frame to an input, for the stage timings.
func (c *capture) expectCause(cause *inputCause) {
	c.mu.Lock()
	c.cause = cause
	c.mu.Unlock()
}

func (c *capture) ackID(id int) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		defer cancel()
		if err := c.h.Call(ctx, c.target, "Page.screencastFrameAck", map[string]any{"sessionId": id}, nil); err != nil {
			c.mu.Lock()
			stopped := c.stopped
			c.mu.Unlock()
			if !stopped {
				slog.Warn("screencast acknowledgement failed", "code", CodeInternal, "tab", c.tab, "err", err)
			}
		}
	}()
}

// stop ends the screencast. A tab that is already gone has nothing to stop.
func (c *capture) stop() {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.stopped = true
	c.mu.Unlock()
	c.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	if err := c.h.Call(ctx, c.target, "Page.stopScreencast", nil, nil); err != nil {
		if _, attached := c.h.State(c.target); attached {
			slog.Warn("stop screencast failed", "code", CodeInternal, "tab", c.tab, "err", err)
		}
	}
}

// grab takes one picture of the page now, for a tab whose screencast has sent nothing yet.
func (c *capture) grab(ctx context.Context) (*frame, error) {
	var shot struct {
		Data string `json:"data"`
	}
	if err := c.h.Call(ctx, c.target, "Page.captureScreenshot", map[string]any{"format": "jpeg", "quality": screencastQuality}, &shot); err != nil {
		return nil, err
	}
	jpg, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		return nil, fmt.Errorf("decode screenshot: %w", err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(jpg))
	if err != nil {
		return nil, fmt.Errorf("screenshot is not an image: %w", err)
	}
	return &frame{JPEG: jpg, Width: cfg.Width, Height: cfg.Height, Scale: 1, At: time.Now(), id: -1}, nil
}
