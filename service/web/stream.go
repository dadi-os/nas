package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Stream limits and timings.
const (
	// MaxStreamedTabs is how many tabs may be streamed at once. An encoder is a process and a
	// core's worth of CPU, and the box encodes about 98 fps at 1080p.
	MaxStreamedTabs = 2
	// restartGap is the least time between two encoder starts of one tab.
	restartGap = 250 * time.Millisecond
	// idleRefeed re-sends the last picture when the page has been still this long, so a viewer
	// that treats a silent stream as stalled keeps seeing it alive. It costs one small frame.
	idleRefeed = 2 * time.Second
	// encoderStall is how long fed frames may go without output before the encoder counts as
	// hung.
	encoderStall = 5 * time.Second
	// firstFrameWait bounds how long a new stream waits for its first picture.
	firstFrameWait = 5 * time.Second
	// viewerBuffer is how many output chunks a viewer may lag behind before it is dropped.
	viewerBuffer = 256
	chunkSize    = 64 << 10
)

// Reasons a viewer's stream ended, for the client to tell from a clean close.
var (
	errStreamSlow    = errors.New("viewer too slow to keep up")
	errStreamClosed  = errors.New("stream closed")
	errStreamFrozen  = errors.New("tab frozen")
	errStreamCrashed = errors.New("tab crashed")
)

// StageTimings is where one input's time went on the server, in the order its effect travels:
// the request arrived, the events were written to Chromium, Chromium sent the first screencast
// frame after them, the frame went into the encoder, the encoder began its access unit, and the
// first viewer's response carried it. Each is a duration since Received; a stage that never
// happened is zero.
type StageTimings struct {
	Tab  string
	Seq  int64
	Type string
	// Session is the WebRTC session the input came through, empty for the REST route, and
	// ClientTs the client clock the message was stamped with.
	Session  string
	ClientTs float64
	// Received is when the server received the message.
	Received   time.Time
	Dispatched time.Duration
	Frame      time.Duration
	Fed        time.Duration
	Encoded    time.Duration
	FirstByte  time.Duration
}

// inputCause follows one input through the stream's stages.
type inputCause struct {
	tab      string
	seq      int64
	kind     string
	session  string
	clientTs float64
	mu       sync.Mutex
	recv     time.Time
	at       [5]time.Time
	// onDone receives the timings once the first byte has gone out.
	onDone func(*inputCause)
}

const (
	stageDispatched = iota
	stageFrame
	stageFed
	stageEncoded
	stageFirstByte
)

func (c *inputCause) mark(stage int, t time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at[stage].IsZero() {
		return false
	}
	c.at[stage] = t
	return true
}

func (c *inputCause) firstByte(t time.Time) {
	if c.mark(stageFirstByte, t) && c.onDone != nil {
		c.onDone(c)
	}
}

func (c *inputCause) timings() StageTimings {
	c.mu.Lock()
	defer c.mu.Unlock()
	since := func(i int) time.Duration {
		if c.at[i].IsZero() {
			return 0
		}
		return c.at[i].Sub(c.recv)
	}
	return StageTimings{Tab: c.tab, Seq: c.seq, Type: c.kind, Session: c.session, ClientTs: c.clientTs, Received: c.recv, Dispatched: since(stageDispatched), Frame: since(stageFrame),
		Fed: since(stageFed), Encoded: since(stageEncoded), FirstByte: since(stageFirstByte)}
}

// chunk is one access unit of a tab's stream, the cause that made its picture if an input did.
type chunk struct {
	data  []byte
	key   bool
	at    time.Time
	cause *inputCause
}

type feedRecord struct{ cause *inputCause }

// StreamViewer is one viewer's subscription to a tab's encoded stream.
type StreamViewer struct {
	s       *tabStream
	params  StreamParams
	ch      chan chunk
	release func()
	err     error
	closed  bool
}

// next waits for the next chunk of H.264. It returns the stream's error when the stream ended.
func (v *StreamViewer) next(ctx context.Context) (chunk, error) {
	select {
	case c, ok := <-v.ch:
		if !ok {
			v.s.mu.Lock()
			err := v.err
			v.s.mu.Unlock()
			return chunk{}, err
		}
		return c, nil
	case <-ctx.Done():
		return chunk{}, ctx.Err()
	}
}

// Close leaves the stream; the encoder stops with its last viewer.
func (v *StreamViewer) Close() {
	v.s.removeViewer(v, errStreamClosed)
	v.release()
}

// tabStream is a tab's capture and encoder, shared by every viewer of the tab.
type tabStream struct {
	m      *Manager
	tab    string
	target string
	h      *Hub
	cap    *capture

	mu       sync.Mutex
	viewers  map[*StreamViewer]struct{}
	current  StreamParams
	restart  bool
	vpDirty  bool
	ended    bool
	wake     chan struct{}
	stop     chan struct{}
	finished chan struct{}

	meta     TabMetaEvent
	metaSent TabMetaEvent
	metaOut  *metaThrottle
	watchers map[chan struct{}]struct{}
}

func (m *Manager) newTabStream(ctx context.Context, tab string, h *Hub, target string) (*tabStream, error) {
	s := &tabStream{m: m, tab: tab, target: target, h: h, viewers: map[*StreamViewer]struct{}{},
		wake: make(chan struct{}, 1), stop: make(chan struct{}), finished: make(chan struct{}),
		watchers: map[chan struct{}]struct{}{}}
	vp, _ := h.Viewport(target)
	s.meta = TabMetaEvent{Type: EventTabMeta, Tab: tab, Cursor: h.Cursor(target), Scale: 1, Viewport: vp}
	s.metaOut = newMetaThrottle(MetaInterval, func(ev TabMetaEvent) { m.sink.Publish(ev) })
	c, err := startCapture(ctx, h, tab, target, vp, s.noteFrame)
	if err != nil {
		return nil, err
	}
	s.cap = c
	return s, nil
}

func (s *tabStream) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// addViewer joins a viewer. A new viewer restarts the encoder so its first output is a
// keyframe.
func (s *tabStream) addViewer(v *StreamViewer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return errStreamClosed
	}
	s.viewers[v] = struct{}{}
	s.restart = true
	s.signal()
	s.publishMetaLocked(true)
	return nil
}

// removeViewer ends one viewer's stream with reason. The last viewer takes the stream down.
func (s *tabStream) removeViewer(v *StreamViewer, reason error) {
	s.mu.Lock()
	if _, ok := s.viewers[v]; ok {
		delete(s.viewers, v)
		if !v.closed {
			v.closed, v.err = true, reason
			close(v.ch)
		}
		s.signal()
	}
	s.mu.Unlock()
}

// setParams changes what one viewer asks of the stream; the encoder follows at its next
// restart.
func (s *tabStream) setParams(v *StreamViewer, p StreamParams) {
	s.mu.Lock()
	v.params = p
	s.signal()
	s.mu.Unlock()
}

// requestKeyframe restarts the encoder so every viewer's next output is a keyframe made from
// the cached last picture; restarts are spaced by restartGap.
func (s *tabStream) requestKeyframe() {
	s.mu.Lock()
	if !s.ended {
		s.restart = true
		s.signal()
	}
	s.mu.Unlock()
}

// watchMeta returns a channel that receives when the tab's cursor, scroll, scale, viewport or
// applied input changes, and a function that stops watching.
func (s *tabStream) watchMeta() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	s.watchers[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.watchers, ch)
		s.mu.Unlock()
	}
}

// metaNow is the tab's meta as last published.
func (s *tabStream) metaNow() TabMetaEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta
}

func (s *tabStream) viewerParams() []StreamParams {
	out := make([]StreamParams, 0, len(s.viewers))
	for v := range s.viewers {
		out = append(out, v.params)
	}
	return out
}

// close ends the stream for every viewer with reason and waits for its encoder to exit.
func (s *tabStream) close(reason error) {
	s.mu.Lock()
	if !s.ended {
		s.ended = true
		for v := range s.viewers {
			delete(s.viewers, v)
			if !v.closed {
				v.closed, v.err = true, reason
				close(v.ch)
			}
		}
		close(s.stop)
	}
	s.mu.Unlock()
	<-s.finished
}

// broadcast hands output to every viewer; one that has fallen far behind is dropped, and
// reconnects to a fresh keyframe.
func (s *tabStream) broadcast(c chunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for v := range s.viewers {
		select {
		case v.ch <- c:
		default:
			slog.Warn("web stream viewer dropped", "code", LogStreamSlow, "tab", s.tab)
			delete(s.viewers, v)
			v.closed, v.err = true, errStreamSlow
			close(v.ch)
			s.signal()
		}
	}
}

// failAll ends every viewer's stream because the encoder could not run.
func (s *tabStream) failAll(err error) {
	slog.Error("web stream failed", "code", LogStreamFailed, "tab", s.tab, "err", err)
	s.mu.Lock()
	for v := range s.viewers {
		delete(s.viewers, v)
		if !v.closed {
			v.closed, v.err = true, err
			close(v.ch)
		}
	}
	s.mu.Unlock()
}

type cycleEnd int

const (
	endRestart cycleEnd = iota
	endStop
	endFailed
)

func (s *tabStream) run() {
	defer close(s.finished)
	defer s.m.dropStream(s.tab, s)
	defer s.cap.stop()
	defer s.metaOut.close()
	lastStart := time.Time{}
	for {
		s.mu.Lock()
		if len(s.viewers) == 0 || s.ended {
			s.ended = true
			s.mu.Unlock()
			return
		}
		p := lowest(s.viewerParams())
		s.restart, s.current = false, p
		dirty := s.vpDirty
		s.vpDirty = false
		s.mu.Unlock()
		if wait := restartGap - time.Since(lastStart); wait > 0 {
			select {
			case <-time.After(wait):
			case <-s.stop:
				return
			}
		}
		lastStart = time.Now()
		if dirty {
			vp, _ := s.h.Viewport(s.target)
			ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
			err := s.cap.restart(ctx, vp)
			cancel()
			if err != nil {
				s.failAll(fmt.Errorf("follow the viewport: %w", err))
				return
			}
		}
		end, err := s.cycle(p)
		switch end {
		case endStop:
			return
		case endFailed:
			s.failAll(err)
			return
		}
	}
}

// feeder is the state of one encoder run.
type feeder struct {
	s       *tabStream
	enc     *encoderProc
	feedsMu sync.Mutex
	feeds   []feedRecord
	lastOut time.Time
	lastFed *frame
	width   int
	srcW    int
	srcH    int
}

func (f *feeder) push(rec feedRecord) {
	f.feedsMu.Lock()
	f.feeds = append(f.feeds, rec)
	if len(f.feeds) == 1 {
		f.lastOut = time.Now()
	}
	f.feedsMu.Unlock()
}

func (f *feeder) pop() (feedRecord, bool) {
	f.feedsMu.Lock()
	defer f.feedsMu.Unlock()
	f.lastOut = time.Now()
	if len(f.feeds) == 0 {
		return feedRecord{}, false
	}
	rec := f.feeds[0]
	f.feeds = f.feeds[1:]
	return rec, true
}

func (f *feeder) stalled() bool {
	f.feedsMu.Lock()
	defer f.feedsMu.Unlock()
	return len(f.feeds) > 0 && time.Since(f.lastOut) > encoderStall
}

// write sends one picture to the encoder, noting what caused it for the stage timings.
func (f *feeder) write(fr *frame, cause *inputCause) error {
	now := time.Now()
	if cause != nil {
		cause.mark(stageFrame, fr.At)
		cause.mark(stageFed, now)
	}
	f.push(feedRecord{cause: cause})
	f.lastFed = fr
	_, err := f.enc.stdin.Write(mpjpeg(fr.JPEG))
	return err
}

// pump reads the encoder's output, cuts it into access units, counts them against what was fed
// and hands them to the viewers.
func (f *feeder) pump() {
	reads := make(chan []byte)
	go func() {
		defer close(reads)
		buf := make([]byte, chunkSize)
		for {
			n, err := f.enc.out.Read(buf)
			if n > 0 {
				reads <- append([]byte{}, buf[:n]...)
			}
			if err != nil {
				return
			}
		}
	}()
	var asm auAssembler
	quiet := time.NewTimer(auSettle)
	quiet.Stop()
	defer quiet.Stop()
	emit := func(units []accessUnit) {
		for _, u := range units {
			var cause *inputCause
			if rec, ok := f.pop(); ok && rec.cause != nil {
				rec.cause.mark(stageEncoded, u.at)
				cause = rec.cause
			}
			f.s.broadcast(chunk{data: u.data, key: u.key, at: u.at, cause: cause})
		}
	}
	for {
		select {
		case data, ok := <-reads:
			if !ok {
				emit(asm.settle())
				return
			}
			emit(asm.feed(data, time.Now()))
			quiet.Reset(auSettle)
		case <-quiet.C:
			emit(asm.settle())
		}
	}
}

// cycle runs one encoder from a keyframe until the viewers change, the page changes size or
// the encoder fails.
func (s *tabStream) cycle(p StreamParams) (cycleEnd, error) {
	seed := s.cap.Last()
	if seed == nil {
		ctx, cancel := context.WithTimeout(context.Background(), firstFrameWait)
		defer cancel()
		select {
		case <-s.cap.ready:
			seed = s.cap.Last()
		case <-time.After(250 * time.Millisecond):
		case <-s.stop:
			return endStop, nil
		}
		if seed == nil {
			var err error
			if seed, err = s.cap.grab(ctx); err != nil {
				return endFailed, fmt.Errorf("first picture of the tab: %w", err)
			}
		}
	}
	f := &feeder{s: s, srcW: seed.Width, srcH: seed.Height, width: evenWidth(p.Width, seed.Width)}
	enc, err := startEncoder(s.m.ffmpeg, s.m.encoder, p, f.width)
	if err != nil {
		return endFailed, fmt.Errorf("start %s: %w", s.m.encoder.Name, err)
	}
	f.enc = enc
	graceful := true
	pumped := make(chan struct{})
	go func() { f.pump(); close(pumped) }()
	finished := make(chan struct{})
	go func() {
		select {
		case <-s.stop:
			_ = enc.cmd.Process.Kill()
		case <-finished:
		}
	}()
	defer func() {
		close(finished)
		enc.stop(graceful)
		<-pumped
	}()
	slog.Info("web stream started", "code", LogStreamStarted, "tab", s.tab, "encoder", s.m.encoder.Name, "fps", p.FPS, "width", f.width, "kbps", p.Kbps)

	fail := func(err error) (cycleEnd, error) {
		select {
		case <-s.stop:
			return endStop, nil
		default:
		}
		graceful = false
		return endFailed, fmt.Errorf("%s: %w (%s)", s.m.encoder.Name, err, enc.stderr.String())
	}
	if err := f.write(seed, nil); err != nil {
		return fail(err)
	}
	if queued := s.cap.peek(); queued == seed {
		s.cap.done(s.cap.take())
	}
	needFlush := true
	lastReal := time.Now()
	interval := time.Second / time.Duration(p.FPS)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		queued := s.cap.peek() != nil
		if needFlush && !queued {
			if err := f.write(f.lastFed, nil); err != nil {
				return fail(err)
			}
			needFlush = false
		}
		var pace <-chan time.Time
		switch {
		case queued:
			pace = time.After(max(0, interval-time.Since(lastReal)))
		default:
			pace = nil
		}
		var idle <-chan time.Time
		if !queued {
			idle = time.After(max(0, idleRefeed-time.Since(lastReal)))
		}
		var ready <-chan struct{}
		if !queued {
			ready = s.cap.ready
		}
		select {
		case <-pace:
			fr := s.cap.take()
			if fr == nil {
				continue
			}
			if fr.Width != f.srcW || fr.Height != f.srcH {
				s.cap.done(fr)
				return endRestart, nil
			}
			if err := f.write(fr, fr.cause); err != nil {
				return fail(err)
			}
			s.cap.done(fr)
			needFlush, lastReal = true, time.Now()
		case <-ready:
		case <-idle:
			if err := f.write(f.lastFed, nil); err != nil {
				return fail(err)
			}
			lastReal = time.Now()
		case <-s.stop:
			return endStop, nil
		case <-s.wake:
			if end, ok := s.reconsider(p); ok {
				return end, nil
			}
		case <-enc.done:
			return fail(errors.New("exited"))
		case <-tick.C:
			if f.stalled() {
				return fail(errors.New("produced no output"))
			}
		}
	}
}

// reconsider decides what a change in the viewers means for the running encoder: stop when
// none are left, restart when one joined, the viewport moved or the lowest parameters changed.
func (s *tabStream) reconsider(running StreamParams) (cycleEnd, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended || len(s.viewers) == 0 {
		s.ended = true
		return endStop, true
	}
	if s.restart || s.vpDirty || lowest(s.viewerParams()) != running {
		return endRestart, true
	}
	return 0, false
}

// viewportChanged makes the capture and encoder follow the page's new size.
func (s *tabStream) viewportChanged(vp Viewport) {
	s.mu.Lock()
	s.vpDirty = true
	s.meta.Viewport = vp
	s.signal()
	s.publishMetaLocked(false)
	s.mu.Unlock()
}

func (s *tabStream) noteFrame(fr *frame) {
	s.mu.Lock()
	if fr.Seq < s.meta.FrameSeq {
		s.mu.Unlock()
		return
	}
	s.meta.ScrollX, s.meta.ScrollY, s.meta.Scale, s.meta.FrameSeq = fr.ScrollX, fr.ScrollY, fr.Scale, fr.Seq
	s.publishMetaLocked(false)
	s.mu.Unlock()
}

func (s *tabStream) noteCursor(cursor string) {
	s.mu.Lock()
	s.meta.Cursor = cursor
	s.publishMetaLocked(false)
	s.mu.Unlock()
}

func (s *tabStream) noteAck(seq int64) {
	s.mu.Lock()
	if seq > s.meta.AckSeq {
		s.meta.AckSeq = seq
		s.publishMetaLocked(false)
	}
	s.mu.Unlock()
}

// publishMetaLocked sends the meta when it differs from the last one sent, or always when
// force is set.
func (s *tabStream) publishMetaLocked(force bool) {
	if s.ended {
		return
	}
	cmp := s.meta
	cmp.ServerTs = s.metaSent.ServerTs
	if !force && cmp == s.metaSent {
		return
	}
	s.meta.ServerTs = float64(time.Now().UnixMicro()) / 1000
	s.metaSent = s.meta
	s.metaOut.send(s.meta)
	for w := range s.watchers {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}
