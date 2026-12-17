package web

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// TabDriver is told when the person drives a tab: a click, key or other discrete input, a
// navigation, a prompt answered or a viewport change, but never a pointer move or a stream being
// watched. An implementation pauses every task that holds the tab and counts the input as
// activity; it is called for every such input, so it must be cheap. Until one is configured
// nothing is paused.
type TabDriver interface {
	Drive(tab string)
}

// Masker hides what must not be stored in a picture of a tab, such as vault values, before a
// snapshot is written. It returns the picture to store or an error, in which case nothing is
// stored.
type Masker interface {
	Mask(ctx context.Context, tab string, jpeg []byte) ([]byte, error)
}

type noMask struct{}

func (noMask) Mask(_ context.Context, _ string, jpeg []byte) ([]byte, error) { return jpeg, nil }

// streamState is the manager's streaming and input state, kept apart from the tab lifecycle's.
type streamState struct {
	smu        sync.Mutex
	streams    map[string]*tabStream
	maxStreams int
	ffmpeg     string
	encoder    Encoder
	masker     Masker
	driver     TabDriver
	resolve    func(string) (string, error)
	stages     func(StageTimings)
	imu        sync.Mutex
	inputs     map[string]*tabInput
}

func (m *Manager) initStreams(c ManagerConfig) {
	m.streamState = streamState{streams: map[string]*tabStream{}, maxStreams: c.MaxStreams, ffmpeg: c.FFmpeg, encoder: c.Encoder,
		masker: c.Masker, driver: c.Driver, resolve: c.ResolveFile, stages: c.Stages, inputs: map[string]*tabInput{}}
	if m.maxStreams == 0 {
		m.maxStreams = MaxStreamedTabs
	}
	if m.ffmpeg == "" {
		m.ffmpeg = "ffmpeg"
	}
	if m.masker == nil {
		m.masker = noMask{}
	}
	if m.stages == nil {
		m.stages = logStages
	}
}

func logStages(t StageTimings) {
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	slog.Info("web input stages", "code", LogInputStages, "tab", t.Tab, "seq", t.Seq, "type", t.Type,
		"session", t.Session, "dispatched_ms", ms(t.Dispatched), "frame_ms", ms(t.Frame), "fed_ms", ms(t.Fed), "encoded_ms", ms(t.Encoded), "first_byte_ms", ms(t.FirstByte))
}

func (m *Manager) streamOf(tab string) *tabStream {
	m.smu.Lock()
	defer m.smu.Unlock()
	return m.streams[tab]
}

func (m *Manager) dropStream(tab string, s *tabStream) {
	m.smu.Lock()
	if m.streams[tab] == s {
		delete(m.streams, tab)
	}
	m.smu.Unlock()
}

// closeStream ends a tab's stream and forgets its input state; a tab that left its page has
// neither.
func (m *Manager) closeStream(tab string, reason error) {
	m.imu.Lock()
	delete(m.inputs, tab)
	m.imu.Unlock()
	if s := m.streamOf(tab); s != nil {
		s.close(reason)
	}
}

// Subscribe joins the stream of a live tab, starting its capture and encoder when no one is
// watching it. frozen when the tab has no page, encoder_unavailable when no encoder opened at
// start, stream_limit when the tab is not streamed and MaxStreamedTabs others are. The tab is
// kept from being frozen for the governor's sake until the viewer is closed.
func (m *Manager) Subscribe(ctx context.Context, id string, p StreamParams) (*StreamViewer, error) {
	if m.encoder.Name == "" {
		return nil, Error{503, CodeEncoderUnavailable, ErrNoEncoder.Error()}
	}
	h, target, err := m.requireLive(id)
	if err != nil {
		return nil, err
	}
	v := &StreamViewer{params: p, ch: make(chan chunk, viewerBuffer), release: m.Retain(id)}
	m.smu.Lock()
	s := m.streams[id]
	fresh := s == nil
	if fresh {
		if len(m.streams) >= m.maxStreams {
			m.smu.Unlock()
			v.release()
			return nil, Error{429, CodeStreamLimit, fmt.Sprintf("%d tabs are already streamed; close one first", m.maxStreams)}
		}
		if s, err = m.newTabStream(ctx, id, h, target); err != nil {
			m.smu.Unlock()
			v.release()
			return nil, internal("start the screencast of tab %s: %v", id, err)
		}
		m.streams[id] = s
	}
	m.smu.Unlock()
	v.s = s
	if err := s.addViewer(v); err != nil {
		v.release()
		return nil, Error{409, CodeFrozen, fmt.Sprintf("tab %s stopped streaming; try again", id)}
	}
	if fresh {
		go s.run()
	}
	return v, nil
}

// cursorChanged records the cursor under the pointer for the viewers' meta.
func (m *Manager) cursorChanged(h *Hub, target, cursor string) {
	if lt := m.lookup(h, target); lt != nil {
		if s := m.streamOf(lt.id); s != nil {
			s.noteCursor(cursor)
		}
	}
}

// SetViewport resizes a live tab's page to the viewer's size and makes its stream follow.
func (m *Manager) SetViewport(ctx context.Context, id string, vp Viewport) error {
	if vp.Width < 100 || vp.Width > 7680 || vp.Height < 100 || vp.Height > 4320 || vp.DPR < 0.5 || vp.DPR > 4 {
		return invalid("viewport width and height must be 100 to 7680 and 4320, dpr 0.5 to 4")
	}
	h, target, err := m.requireLive(id)
	if err != nil {
		return err
	}
	if m.store.ActiveHold(id) {
		return Error{409, CodeConflict, fmt.Sprintf("tab %s is being worked on and keeps its size; scale the picture instead", id)}
	}
	if d, err := m.store.Tab(id); err == nil && len(d.Attached) > 0 {
		m.mu.Lock()
		m.resized[id] = true
		m.mu.Unlock()
	}
	m.store.Touch(id)
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	if err := h.SetViewport(ctx, target, vp); err != nil {
		return internal("resize tab %s: %v", id, err)
	}
	if s := m.streamOf(id); s != nil {
		s.viewportChanged(vp)
	}
	return nil
}

// holdChanged gives a tab its helper's size back when a task takes it up again after the
// viewer resized it while the task was paused.
func (m *Manager) holdChanged(id string) {
	m.mu.Lock()
	was := m.resized[id]
	m.mu.Unlock()
	if !was || !m.store.ActiveHold(id) {
		return
	}
	m.mu.Lock()
	delete(m.resized, id)
	m.mu.Unlock()
	h, target, err := m.requireLive(id)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	if err := h.SetViewport(ctx, target, DefaultViewport); err != nil {
		slog.Warn("revert tab size failed", "code", CodeInternal, "tab", id, "err", err)
		return
	}
	if s := m.streamOf(id); s != nil {
		s.viewportChanged(DefaultViewport)
	}
}

func (m *Manager) drive(id string) {
	m.store.Touch(id)
	if m.driver != nil {
		m.driver.Drive(id)
	}
}

// snapshotImage is a live tab's picture and scroll for a snapshot: the stream's cached last
// frame when the tab is watched, else one screenshot, passed through the masker.
func (m *Manager) snapshotImage(ctx context.Context, id string, h *Hub, target string) ([]byte, frozenPage, error) {
	var img []byte
	var page frozenPage
	if s := m.streamOf(id); s != nil {
		if f := s.cap.Last(); f != nil {
			img, page = f.JPEG, frozenPage{ScrollX: f.ScrollX, ScrollY: f.ScrollY}
		}
	}
	if img == nil {
		var err error
		if img, page, err = m.capture(ctx, h, target); err != nil {
			return nil, frozenPage{}, err
		}
	}
	masked, err := m.masker.Mask(ctx, id, img)
	if err != nil {
		return nil, frozenPage{}, fmt.Errorf("mask snapshot: %w", err)
	}
	return masked, page, nil
}

// keepLastFrame stores the last frame the tab's stream carried as its snapshot, so a tab that
// crashes keeps showing its last picture. It returns the snapshot version to record, or nil
// when the tab was not streamed (it then keeps the snapshot it had) or the frame could not be
// stored (logged web_snapshot_failed).
func (m *Manager) keepLastFrame(id string) *int {
	s := m.streamOf(id)
	if s == nil {
		return nil
	}
	f := s.cap.Last()
	if f == nil {
		return nil
	}
	d, err := m.store.Tab(id)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), captureTimeout)
	defer cancel()
	img, err := m.masker.Mask(ctx, id, f.JPEG)
	if err == nil {
		err = m.snaps.write(id, img, frozenPage{ScrollX: f.ScrollX, ScrollY: f.ScrollY})
	}
	if err != nil {
		slog.Warn("web snapshot failed", "code", LogSnapshotFailed, "tab", id, "err", err)
		return nil
	}
	version := d.SnapshotVersion + 1
	return &version
}

// LiveSnapshot is the picture of a live tab now, masked like a stored snapshot.
func (m *Manager) LiveSnapshot(ctx context.Context, id string) ([]byte, error) {
	h, target, err := m.requireLive(id)
	if err != nil {
		return nil, err
	}
	img, _, err := m.snapshotImage(ctx, id, h, target)
	if err != nil {
		return nil, internal("snapshot of tab %s: %v", id, err)
	}
	return img, nil
}

// authRequired makes an HTTP authentication challenge a prompt; the request stays paused.
func (m *Manager) authRequired(h *Hub, target string, a AuthEvent) {
	m.raisePrompt(h, target, PromptAuth, AuthPayload{Origin: a.Origin, Scheme: a.Scheme, Realm: a.Realm, Proxy: a.Proxy},
		func(r *promptRec) { r.request = a.RequestID })
}

// fileChooserOpened makes a page's request for files a prompt. The accept list is read from
// the input behind it.
func (m *Manager) fileChooserOpened(h *Hub, target string, f FileChooserEvent) {
	payload := FileChooserPayload{Multiple: f.Multiple, Accept: []string{}}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	var node struct {
		Object struct {
			ObjectID string `json:"objectId"`
		} `json:"object"`
	}
	if err := h.Call(ctx, target, "DOM.resolveNode", map[string]any{"backendNodeId": f.Node}, &node); err == nil {
		var out struct {
			Result struct {
				Value []string `json:"value"`
			} `json:"result"`
		}
		fn := `function(){return (this.getAttribute('accept')||'').split(',').map(s=>s.trim()).filter(Boolean)}`
		if err := h.Call(ctx, target, "Runtime.callFunctionOn", map[string]any{"objectId": node.Object.ObjectID, "functionDeclaration": fn, "returnByValue": true}, &out); err == nil {
			payload.Accept = append(payload.Accept, out.Result.Value...)
		} else {
			slog.Warn("read file input accept list failed", "code", CodeInternal, "target", target, "err", err)
		}
	} else {
		slog.Warn("resolve file input failed", "code", CodeInternal, "target", target, "err", err)
	}
	m.raisePrompt(h, target, PromptFileChooser, payload, func(r *promptRec) { r.node = f.Node })
}
