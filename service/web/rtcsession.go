package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

const (
	// rtcKeyGap is the least time between two keyframe requests a session passes on.
	rtcKeyGap = 500 * time.Millisecond
	// rtcTick is how often the ladder looks at the estimate.
	rtcTick = 500 * time.Millisecond
	// videoMessageMax is the largest message of the video channel, under the 64 KiB every SCTP
	// stack takes.
	videoMessageMax = 60 << 10
	// videoBacklog is how many bytes may wait on the video channel before pictures are dropped.
	videoBacklog = 256 << 10
	// rejectGap spaces the error messages sent for refused input.
	rejectGap = time.Second
	// closeFlush bounds how long the closing message gets to leave before the connection ends.
	closeFlush   = 300 * time.Millisecond
	stageHistory = 32
)

// Channel ids and labels, the same on both sides (negotiated).
const (
	chInput = iota
	chMove
	chMeta
	chVideo
)

// rtcSession is one viewer's WebRTC connection to a tab's stream.
type rtcSession struct {
	m      *Manager
	id     string
	tab    string
	path   string
	v      *StreamViewer
	ceil   StreamParams
	ctx    context.Context
	cancel context.CancelFunc
	t0     time.Time

	pc     *webrtc.PeerConnection
	track  *webrtc.TrackLocalStaticRTP
	sender *webrtc.RTPSender
	input  *webrtc.DataChannel
	move   *webrtc.DataChannel
	meta   *webrtc.DataChannel
	video  *webrtc.DataChannel
	pack   rtp.Packetizer

	ladder   *ladder
	tier     atomic.Int32
	estimate atomic.Int64
	lastDrop atomic.Int64

	ready    atomic.Bool
	needKey  atomic.Bool
	ackSeq   atomic.Int64
	auSeq    uint32
	lastKey  atomic.Int64
	lastRej  atomic.Int64
	pictures atomic.Int64
	dropped  atomic.Int64
	keys     atomic.Int64
	bytes    atomic.Int64

	pendingMove atomic.Pointer[InputEvent]
	moveWake    chan struct{}

	smu    sync.Mutex
	stages []InputStages

	wg          sync.WaitGroup
	once        sync.Once
	done        chan struct{}
	releaseSlot func()
}

func (s *rtcSession) openChannels() ([]DataChannel, error) {
	negotiated := true
	zero := uint16(0)
	open := func(label string, id uint16, ordered bool, maxRetransmits *uint16) (*webrtc.DataChannel, error) {
		return s.pc.CreateDataChannel(label, &webrtc.DataChannelInit{Negotiated: &negotiated, ID: &id, Ordered: &ordered, MaxRetransmits: maxRetransmits})
	}
	var err error
	if s.input, err = open("input", chInput, true, nil); err != nil {
		return nil, err
	}
	if s.move, err = open("move", chMove, false, &zero); err != nil {
		return nil, err
	}
	if s.meta, err = open("meta", chMeta, true, nil); err != nil {
		return nil, err
	}
	s.input.OnMessage(s.onInput)
	s.move.OnMessage(s.onMove)
	s.meta.OnOpen(s.onMetaOpen)
	out := []DataChannel{{Label: "input", ID: chInput, Ordered: true}, {Label: "move", ID: chMove, MaxRetransmits: new(int)}, {Label: "meta", ID: chMeta, Ordered: true}}
	if s.path == PathDataChannel {
		if s.video, err = open("video", chVideo, true, &zero); err != nil {
			return nil, err
		}
		s.video.OnOpen(s.setReady)
		out = append(out, DataChannel{Label: "video", ID: chVideo, Ordered: true, MaxRetransmits: new(int)})
	}
	return out, nil
}

// start runs the session's goroutines.
func (s *rtcSession) start() {
	if s.track != nil {
		s.pack = rtp.NewPacketizer(rtcMTU, 0, 0, &codecs.H264Payloader{}, rtp.NewRandomSequencer(), 90000)
	}
	loops := []func(){s.run, s.tune, s.watchMeta, s.moveLoop}
	if s.sender != nil {
		loops = append(loops, s.readRTCP)
	}
	for _, f := range loops {
		s.wg.Add(1)
		go func() { defer s.wg.Done(); f() }()
	}
}

func (s *rtcSession) onConnectionState(st webrtc.PeerConnectionState) {
	slog.Info("web rtc session", "code", LogRTCSession, "event", "state", "session", s.id, "tab", s.tab, "state", st.String())
	switch st {
	case webrtc.PeerConnectionStateConnected:
		if s.path == PathVideo {
			s.setReady()
		}
	case webrtc.PeerConnectionStateFailed:
		go s.close(ClosedICEFailed, "")
	case webrtc.PeerConnectionStateClosed:
		go s.close(ClosedClient, "")
	}
}

// setReady lets media flow: it starts on a keyframe, which it asks the encoder for.
func (s *rtcSession) setReady() {
	s.needKey.Store(true)
	s.ready.Store(true)
	s.v.s.requestKeyframe()
}

func (s *rtcSession) onMetaOpen() {
	s.sendMeta(ReadyMeta{T: MetaReady})
	s.sendMeta(CursorMeta{T: MetaCursor, Cursor: s.v.s.metaNow().Cursor})
}

// sendMeta sends one message on the meta channel unless it is not open.
func (s *rtcSession) sendMeta(msg any) {
	if s.meta.ReadyState() != webrtc.DataChannelStateOpen {
		return
	}
	raw, err := json.Marshal(msg)
	if err == nil {
		err = s.meta.SendText(string(raw))
	}
	if err != nil && s.ctx.Err() == nil {
		slog.Warn("web rtc meta not sent", "code", LogRTCSession, "event", "meta_failed", "session", s.id, "err", err)
	}
}

// keyRequest passes a client's request for a keyframe to the encoder, at most every rtcKeyGap.
func (s *rtcSession) keyRequest() {
	now := time.Now().UnixNano()
	last := s.lastKey.Load()
	if now-last < int64(rtcKeyGap) || !s.lastKey.CompareAndSwap(last, now) {
		return
	}
	s.v.s.requestKeyframe()
}

// readRTCP turns the receiver's picture loss and full intra requests into keyframes.
func (s *rtcSession) readRTCP() {
	for {
		pkts, _, err := s.sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, p := range pkts {
			switch p.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				s.keyRequest()
			}
		}
	}
}

// run carries the stream to the viewer until the stream or the session ends.
func (s *rtcSession) run() {
	for {
		c, err := s.v.next(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil {
				reason, msg := s.endReason(err)
				s.close(reason, msg)
			}
			return
		}
		s.deliver(c)
	}
}

// endReason says why the stream ended: the tab froze, crashed or closed, the viewer could not
// keep up, or the encoder failed.
func (s *rtcSession) endReason(err error) (string, string) {
	switch {
	case errors.Is(err, errStreamFrozen):
		return ClosedFrozen, ""
	case errors.Is(err, errStreamCrashed):
		return ClosedCrashed, ""
	case errors.Is(err, errStreamClosed):
		return ClosedTabClosed, ""
	case errors.Is(err, errStreamSlow):
		return ClosedTooSlow, err.Error()
	}
	return ClosedFailed, err.Error()
}

// deliver sends one access unit once the connection is up and a keyframe has been asked for.
func (s *rtcSession) deliver(c chunk) {
	if !s.ready.Load() {
		return
	}
	if s.needKey.Load() {
		if !c.key {
			return
		}
		s.needKey.Store(false)
	}
	if s.video != nil && s.video.BufferedAmount() > videoBacklog {
		s.dropPicture()
		return
	}
	s.auSeq++
	tm := s.v.s.metaNow()
	s.sendMeta(FrameMeta{T: MetaFrame, Seq: int64(s.auSeq), AckSeq: s.ackSeq.Load(), ScrollX: tm.ScrollX, ScrollY: tm.ScrollY, Scale: tm.Scale,
		Viewport: tm.Viewport, ServerTs: float64(time.Now().UnixMicro()) / 1000})
	var err error
	if s.video != nil {
		err = s.sendVideo(c)
	} else {
		err = s.sendTrack(c)
	}
	if err != nil {
		if s.ctx.Err() == nil {
			slog.Warn("web rtc media not sent", "code", LogRTCSession, "event", "media_failed", "session", s.id, "err", err)
		}
		return
	}
	s.pictures.Add(1)
	if c.key {
		s.keys.Add(1)
	}
	s.bytes.Add(int64(len(c.data)))
	if c.cause != nil {
		c.cause.firstByte(time.Now())
	}
}

func (s *rtcSession) sendTrack(c chunk) error {
	ts := uint32(c.at.Sub(s.t0).Seconds() * 90000)
	for _, p := range s.pack.Packetize(c.data, 0) {
		p.Timestamp = ts
		if err := s.track.WriteRTP(p); err != nil {
			return err
		}
	}
	return nil
}

func (s *rtcSession) sendVideo(c chunk) error {
	for _, msg := range videoMessages(s.auSeq, uint32(c.at.Sub(s.t0).Milliseconds()), c.key, c.data, videoMessageMax) {
		if err := s.video.Send(msg); err != nil {
			return err
		}
	}
	return nil
}

// dropPicture drops a picture the video channel has no room for. The pictures after it cannot be
// decoded until the next keyframe, so deltas are skipped until one arrives, and the estimate
// falls so the ladder steps down.
func (s *rtcSession) dropPicture() {
	s.dropped.Add(1)
	s.needKey.Store(true)
	s.lastDrop.Store(time.Now().UnixNano())
	s.estimate.Store(max(s.estimate.Load()*7/10, StreamMinKbps))
	s.keyRequest()
}

// tune moves the viewer's tier on the ladder as the bandwidth estimate changes. The estimate of
// an RTP session is the congestion controller's; the video channel has none, so a dropped picture
// lowers it and a quiet spell lets it recover.
func (s *rtcSession) tune() {
	tick := time.NewTicker(rtcTick)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-tick.C:
			if s.video != nil && now.UnixNano()-s.lastDrop.Load() > int64(3*time.Second) {
				s.estimate.Store(min(s.estimate.Load()*11/10+1, int64(s.ceil.Kbps)*2))
			}
			tier, changed := s.ladder.observe(int(s.estimate.Load()), now)
			if !changed {
				continue
			}
			p := s.ladder.params(tier)
			s.tier.Store(int32(tier))
			s.v.s.setParams(s.v, p)
			slog.Info("web rtc session", "code", LogRTCSession, "event", "tier", "session", s.id, "tab", s.tab, "tier", tier,
				"estimate_kbps", s.estimate.Load(), "kbps", p.Kbps, "width", p.Width)
		}
	}
}

// watchMeta sends the cursor shape when it changes; the frame meta rides with each picture.
func (s *rtcSession) watchMeta() {
	ch, stop := s.v.s.watchMeta()
	defer stop()
	last := s.v.s.metaNow().Cursor
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ch:
			if cur := s.v.s.metaNow().Cursor; cur != last {
				last = cur
				s.sendMeta(CursorMeta{T: MetaCursor, Cursor: cur})
			}
		}
	}
}

func decodeInput(data []byte, into *InputEvent) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(into)
}

// onInput applies a message of the input channel through the same path as POST .../input, in
// the order the channel delivers them.
func (s *rtcSession) onInput(msg webrtc.DataChannelMessage) {
	recv := time.Now()
	var e InputEvent
	if err := decodeInput(msg.Data, &e); err != nil {
		s.reject(0, invalid("input message: %v", err))
		return
	}
	switch e.T {
	case InputKeyframe:
		s.keyRequest()
		return
	case InputMove:
		s.queueMove(e)
		return
	}
	if _, err := s.m.input(s.ctx, s.tab, []InputEvent{e}, s.id, recv); err != nil {
		s.reject(e.Seq, err)
		return
	}
	for {
		cur := s.ackSeq.Load()
		if e.Seq <= cur || s.ackSeq.CompareAndSwap(cur, e.Seq) {
			break
		}
	}
}

// onMove keeps only the newest move: it replaces any the page has not been given yet.
func (s *rtcSession) onMove(msg webrtc.DataChannelMessage) {
	var e InputEvent
	if err := decodeInput(msg.Data, &e); err != nil || e.T != InputMove {
		s.reject(e.Seq, invalid("the move channel carries move messages"))
		return
	}
	s.queueMove(e)
}

func (s *rtcSession) queueMove(e InputEvent) {
	s.pendingMove.Store(&e)
	select {
	case s.moveWake <- struct{}{}:
	default:
	}
}

func (s *rtcSession) moveLoop() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.moveWake:
			for e := s.pendingMove.Swap(nil); e != nil; e = s.pendingMove.Swap(nil) {
				if _, err := s.m.input(s.ctx, s.tab, []InputEvent{*e}, s.id, time.Now()); err != nil {
					s.reject(e.Seq, err)
				}
			}
		}
	}
}

// reject tells the viewer an input message was refused, at most once per rejectGap.
func (s *rtcSession) reject(seq int64, err error) {
	if s.ctx.Err() != nil {
		return
	}
	code, message := CodeInternal, err.Error()
	var e Error
	if errors.As(err, &e) {
		code, message = e.Code, e.Message
	}
	now := time.Now().UnixNano()
	if last := s.lastRej.Load(); now-last < int64(rejectGap) || !s.lastRej.CompareAndSwap(last, now) {
		return
	}
	slog.Warn("web rtc input refused", "code", LogRTCSession, "event", "input_refused", "session", s.id, "tab", s.tab, "error", code, "err", message)
	s.sendMeta(ErrorMeta{T: MetaError, Seq: seq, Code: code, Message: message})
}

// close ends the session once: the viewer is told why when the meta channel is up, the
// connection and the viewer's place on the stream are released, and done closes when every
// goroutine of the session has returned.
func (s *rtcSession) close(reason, message string) {
	s.once.Do(func() {
		slog.Info("web rtc session", "code", LogRTCSession, "event", "closed", "session", s.id, "tab", s.tab, "reason", reason, "message", message)
		if reason != ClosedClient && reason != ClosedICEFailed {
			s.sendMeta(ClosedMeta{T: MetaClosed, Reason: reason, Message: message})
			s.flushMeta()
		}
		s.cancel()
		if err := s.pc.Close(); err != nil {
			slog.Warn("web rtc session close failed", "code", LogRTCSession, "event", "close_failed", "session", s.id, "err", err)
		}
		s.v.Close()
		s.m.dropSession(s)
		go func() { s.wg.Wait(); close(s.done) }()
	})
}

func (s *rtcSession) flushMeta() {
	if s.meta.ReadyState() != webrtc.DataChannelStateOpen {
		return
	}
	deadline := time.Now().Add(closeFlush)
	for s.meta.BufferedAmount() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
}

func (s *rtcSession) addStages(t StageTimings) {
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	st := InputStages{Seq: t.Seq, T: t.Type, ClientTs: t.ClientTs, ReceivedAt: float64(t.Received.UnixMicro()) / 1000, DispatchedMs: ms(t.Dispatched),
		FrameMs: ms(t.Frame), FedMs: ms(t.Fed), EncodedMs: ms(t.Encoded), OutMs: ms(t.FirstByte)}
	s.smu.Lock()
	s.stages = append(s.stages, st)
	if len(s.stages) > stageHistory {
		s.stages = s.stages[len(s.stages)-stageHistory:]
	}
	s.smu.Unlock()
}

func (s *rtcSession) stats() RTCSessionStats {
	s.smu.Lock()
	inputs := append([]InputStages{}, s.stages...)
	s.smu.Unlock()
	return RTCSessionStats{Session: s.id, Tab: s.tab, Path: s.path, State: s.pc.ConnectionState().String(), Tier: int(s.tier.Load()),
		Params: s.ladder.params(int(s.tier.Load())), EstimateKbps: int(s.estimate.Load()), Pictures: s.pictures.Load(), Dropped: s.dropped.Load(),
		Keyframes: s.keys.Load(), Bytes: s.bytes.Load(), Inputs: inputs}
}
