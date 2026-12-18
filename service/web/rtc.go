package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

// Limits and timings of RTC sessions.
const (
	// RTCDefaultKbps, RTCDefaultFPS and RTCDefaultWidth are the ceilings of an offer that names
	// none; the server's range is that of the chunked stream.
	RTCDefaultKbps  = 2500
	RTCDefaultFPS   = 30
	RTCDefaultWidth = 1280
	// MaxRTCPerTab is how many sessions may watch one tab; they share its encoder, which runs at
	// the lowest ceiling among them.
	MaxRTCPerTab = 4
	// rtcGatherWait bounds how long an offer waits for the server's candidates.
	rtcGatherWait  = 5 * time.Second
	rtcPayloadH264 = 102
	rtcH264Fmtp    = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"
	rtcMTU         = 1200
)

// RTCConfig names where the WebRTC transport listens: one UDP port, on the addresses of the
// named network interfaces. Appliance: tailscale0.
type RTCConfig struct {
	UDPPort    int
	Interfaces []string
}

// RTCTransport is the UDP socket set every RTC session shares: one port on each address of the
// configured interfaces, so the server is ICE-lite with fixed host candidates and needs no
// trickle, TURN or STUN.
type RTCTransport struct {
	mux      *ice.MultiUDPMuxDefault
	keep     map[string]bool
	loopback bool
}

// NewRTCTransport binds the port on the interfaces' IPv4 addresses. It fails when the port is
// out of range, an interface does not exist or has no address, or the port is in use, so a
// misconfigured Nas stops at start.
func NewRTCTransport(c RTCConfig) (*RTCTransport, error) {
	if c.UDPPort < 1 || c.UDPPort > 65535 {
		return nil, fmt.Errorf("WEB_RTC_UDP_PORT must be a port from 1 to 65535, got %d", c.UDPPort)
	}
	if len(c.Interfaces) == 0 {
		return nil, errors.New("WEB_RTC_INTERFACES names no interface")
	}
	t := &RTCTransport{keep: map[string]bool{}}
	for _, name := range c.Interfaces {
		ifc, err := net.InterfaceByName(name)
		if err != nil {
			return nil, fmt.Errorf("WEB_RTC_INTERFACES: %w", err)
		}
		t.keep[name] = true
		t.loopback = t.loopback || ifc.Flags&net.FlagLoopback != 0
	}
	opts := []ice.UDPMuxFromPortOption{ice.UDPMuxFromPortWithInterfaceFilter(func(n string) bool { return t.keep[n] }),
		ice.UDPMuxFromPortWithNetworks(ice.NetworkTypeUDP4)}
	if t.loopback {
		opts = append(opts, ice.UDPMuxFromPortWithLoopback())
	}
	mux, err := ice.NewMultiUDPMuxFromPort(c.UDPPort, opts...)
	if err != nil {
		return nil, fmt.Errorf("listen on udp %d of %s: %w", c.UDPPort, strings.Join(c.Interfaces, ","), err)
	}
	if len(mux.GetListenAddresses()) == 0 {
		_ = mux.Close()
		return nil, fmt.Errorf("WEB_RTC_INTERFACES %s have no IPv4 address", strings.Join(c.Interfaces, ","))
	}
	t.mux = mux
	return t, nil
}

// Close releases the port; sessions must be closed first.
func (t *RTCTransport) Close() error { return t.mux.Close() }

func (t *RTCTransport) settings() webrtc.SettingEngine {
	var se webrtc.SettingEngine
	se.SetLite(true)
	se.SetICEUDPMux(t.mux)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetInterfaceFilter(func(n string) bool { return t.keep[n] })
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetIncludeLoopbackCandidate(t.loopback)
	se.SetICETimeouts(5*time.Second, 15*time.Second, 2*time.Second)
	_ = se.SetAnsweringDTLSRole(webrtc.DTLSRoleServer)
	return se
}

// rtcState is the manager's WebRTC state.
type rtcState struct {
	transport *RTCTransport
	// cause says why transport is nil, when it is; both are under mu.
	cause    string
	bind     func(RTCConfig) (*RTCTransport, error)
	backoff  time.Duration
	mu       sync.Mutex
	sessions map[string]*rtcSession
	perTab   map[string]int
}

func newSessionID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "r-" + hex.EncodeToString(b[:]), nil
}

func rtcFailed(format string, args ...any) error {
	err := Error{502, CodeRTCFailed, fmt.Sprintf(format, args...)}
	slog.Warn("web rtc failed", "code", LogRTCFailed, "err", err.Message)
	return err
}

// rtcLimits turns the offer's ceilings into the stream parameters of the ladder's top tier.
func rtcLimits(req RTCOfferRequest) (StreamParams, error) {
	if req.KbpsMax < 0 || req.FpsMax < 0 || req.WidthMax < 0 {
		return StreamParams{}, invalid("kbps_max, fps_max and width_max must not be negative")
	}
	pick := func(v, def, lo, hi int) int {
		if v == 0 {
			v = def
		}
		return min(max(v, lo), hi)
	}
	return StreamParams{
		FPS:   pick(req.FpsMax, RTCDefaultFPS, 1, StreamMaxFPS),
		Width: pick(req.WidthMax, RTCDefaultWidth, StreamMinWidth, StreamMaxWidth),
		Kbps:  pick(req.KbpsMax, RTCDefaultKbps, StreamMinKbps, StreamMaxKbps)}, nil
}

// OfferRTC answers a viewer's SDP offer for a live tab with a session on the tab's shared
// stream. The session streams from the tab's encoder like GET .../stream, over RTP or the video
// channel as the offer's path says, and takes input on its data channels.
func (m *Manager) OfferRTC(ctx context.Context, tab string, req RTCOfferRequest) (RTCOfferResponse, error) {
	if err := m.refuseLocal(tab); err != nil {
		return RTCOfferResponse{}, err
	}
	transport, cause := m.rtcTransport()
	if transport == nil {
		return RTCOfferResponse{}, Error{503, CodeWebUnavailable, "WebRTC is unavailable: " + cause}
	}
	path := req.Path
	switch path {
	case "":
		path = PathVideo
	case PathVideo, PathDataChannel:
	default:
		return RTCOfferResponse{}, invalid("path must be %s or %s", PathVideo, PathDataChannel)
	}
	if len(req.Codecs) > 0 && !slices.ContainsFunc(req.Codecs, func(c string) bool { return strings.EqualFold(c, "H264") }) {
		return RTCOfferResponse{}, invalid("only H264 is served")
	}
	var parsed sdp.SessionDescription
	if req.SDP == "" || parsed.Unmarshal([]byte(req.SDP)) != nil {
		return RTCOfferResponse{}, invalid("sdp must be a session description offer")
	}
	ceil, err := rtcLimits(req)
	if err != nil {
		return RTCOfferResponse{}, err
	}
	if _, err := m.store.Tab(tab); err != nil {
		return RTCOfferResponse{}, err
	}
	m.rtc.mu.Lock()
	if m.rtc.perTab[tab] >= MaxRTCPerTab {
		m.rtc.mu.Unlock()
		return RTCOfferResponse{}, Error{429, CodeStreamLimit, fmt.Sprintf("tab %s already has %d sessions; close one first", tab, MaxRTCPerTab)}
	}
	m.rtc.perTab[tab]++
	m.rtc.mu.Unlock()
	release := func() {
		m.rtc.mu.Lock()
		if m.rtc.perTab[tab]--; m.rtc.perTab[tab] <= 0 {
			delete(m.rtc.perTab, tab)
		}
		m.rtc.mu.Unlock()
	}
	v, err := m.Subscribe(ctx, tab, ceil)
	if err != nil {
		release()
		return RTCOfferResponse{}, err
	}
	s, resp, err := m.newSession(ctx, tab, path, req.SDP, ceil, v, release)
	if err != nil {
		v.Close()
		release()
		return RTCOfferResponse{}, err
	}
	s.start()
	return resp, nil
}

// CloseRTC ends a session of a tab and waits for its goroutines.
func (m *Manager) CloseRTC(tab, session string) error {
	s := m.sessionOf(tab, session)
	if s == nil {
		return missing("rtc session", session)
	}
	s.close(ClosedClient, "")
	<-s.done
	return nil
}

// RTCStats is the state and recent input timings of a session.
func (m *Manager) RTCStats(tab, session string) (RTCSessionStats, error) {
	s := m.sessionOf(tab, session)
	if s == nil {
		return RTCSessionStats{}, missing("rtc session", session)
	}
	return s.stats(), nil
}

func (m *Manager) sessionOf(tab, session string) *rtcSession {
	m.rtc.mu.Lock()
	defer m.rtc.mu.Unlock()
	if s := m.rtc.sessions[session]; s != nil && s.tab == tab {
		return s
	}
	return nil
}

func (m *Manager) dropSession(s *rtcSession) {
	m.rtc.mu.Lock()
	delete(m.rtc.sessions, s.id)
	m.rtc.mu.Unlock()
	if s.releaseSlot != nil {
		s.releaseSlot()
	}
}

// closeSessions ends every session with reason and waits for them.
func (m *Manager) closeSessions(reason string) {
	m.rtc.mu.Lock()
	all := make([]*rtcSession, 0, len(m.rtc.sessions))
	for _, s := range m.rtc.sessions {
		all = append(all, s)
	}
	m.rtc.mu.Unlock()
	for _, s := range all {
		s.close(reason, "")
	}
	for _, s := range all {
		<-s.done
	}
}

// noteSessionStages files the timings of an input a session sent under its stats.
func (m *Manager) noteSessionStages(t StageTimings) {
	if t.Session == "" {
		return
	}
	m.rtc.mu.Lock()
	s := m.rtc.sessions[t.Session]
	m.rtc.mu.Unlock()
	if s != nil {
		s.addStages(t)
	}
}

// newSession negotiates a peer connection for the offer and returns the session, not yet
// running, and the answer.
func (m *Manager) newSession(ctx context.Context, tab, path, offer string, ceil StreamParams, v *StreamViewer, release func()) (*rtcSession, RTCOfferResponse, error) {
	transport, _ := m.rtcTransport()
	id, err := newSessionID()
	if err != nil {
		return nil, RTCOfferResponse{}, internal("session id: %v", err)
	}
	sctx, cancel := context.WithCancel(context.Background())
	s := &rtcSession{m: m, id: id, tab: tab, path: path, v: v, ceil: ceil, ctx: sctx, cancel: cancel,
		ladder: newLadder(ceil, time.Now()), releaseSlot: release, done: make(chan struct{}), moveWake: make(chan struct{}, 1), t0: time.Now()}
	s.estimate.Store(int64(ceil.Kbps) * 5 / 4)
	fail := func(format string, args ...any) (*rtcSession, RTCOfferResponse, error) {
		cancel()
		if s.pc != nil {
			_ = s.pc.Close()
		}
		return nil, RTCOfferResponse{}, rtcFailed(format, args...)
	}

	me := &webrtc.MediaEngine{}
	ir := &interceptor.Registry{}
	if path == PathVideo {
		video := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: rtcH264Fmtp,
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "transport-cc"}, {Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}}}
		if err := me.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: video, PayloadType: rtcPayloadH264}, webrtc.RTPCodecTypeVideo); err != nil {
			return fail("register H.264: %v", err)
		}
		gccFactory, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
			return gcc.NewSendSideBWE(gcc.SendSideBWEInitialBitrate(int(s.estimate.Load())*1000),
				gcc.SendSideBWEMinBitrate(StreamMinKbps*1000), gcc.SendSideBWEMaxBitrate(ceil.Kbps*2*1000))
		})
		if err != nil {
			return fail("congestion control: %v", err)
		}
		gccFactory.OnNewPeerConnection(func(_ string, est cc.BandwidthEstimator) {
			est.OnTargetBitrateChange(func(bps int) { s.estimate.Store(int64(bps / 1000)) })
		})
		ir.Add(gccFactory)
		if err := webrtc.ConfigureTWCCHeaderExtensionSender(me, ir); err != nil {
			return fail("transport-wide congestion control: %v", err)
		}
		s.track, err = webrtc.NewTrackLocalStaticRTP(video, "video", "dadi")
		if err != nil {
			return fail("video track: %v", err)
		}
	}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		return fail("interceptors: %v", err)
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(transport.settings()), webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir))
	if s.pc, err = api.NewPeerConnection(webrtc.Configuration{}); err != nil {
		return fail("peer connection: %v", err)
	}
	channels, err := s.openChannels()
	if err != nil {
		return fail("data channels: %v", err)
	}
	if s.track != nil {
		sender, err := s.pc.AddTrack(s.track)
		if err != nil {
			return fail("add video track: %v", err)
		}
		s.sender = sender
	}
	s.pc.OnConnectionStateChange(s.onConnectionState)
	if err := s.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return fail("apply the offer: %v", err)
	}
	answer, err := s.pc.CreateAnswer(nil)
	if err != nil {
		return fail("create the answer: %v", err)
	}
	gathered := webrtc.GatheringCompletePromise(s.pc)
	if err := s.pc.SetLocalDescription(answer); err != nil {
		return fail("set the answer: %v", err)
	}
	select {
	case <-gathered:
	case <-time.After(rtcGatherWait):
		return fail("no candidates within %s", rtcGatherWait)
	case <-ctx.Done():
		return fail("offer cancelled: %v", ctx.Err())
	}
	local := s.pc.LocalDescription()
	var cands []string
	for _, line := range strings.Split(local.SDP, "\r\n") {
		if c, ok := strings.CutPrefix(line, "a="); ok && strings.HasPrefix(c, "candidate:") {
			cands = append(cands, c)
		}
	}
	if len(cands) == 0 {
		return fail("no candidate on %d interfaces", len(transport.keep))
	}
	m.rtc.mu.Lock()
	m.rtc.sessions[id] = s
	m.rtc.mu.Unlock()
	slog.Info("web rtc session", "code", LogRTCSession, "event", "offered", "session", id, "tab", tab, "path", path,
		"kbps", ceil.Kbps, "fps", ceil.FPS, "width", ceil.Width)
	return s, RTCOfferResponse{Session: id, Path: path, SDP: local.SDP, ICE: ICE{Candidates: cands}, DataChannels: channels,
		Limits: RTCLimits{KbpsMax: ceil.Kbps, FpsMax: ceil.FPS, WidthMax: ceil.Width}}, nil
}

// rtcTransport is the transport sessions use, or nil with the reason there is none.
func (m *Manager) rtcTransport() (*RTCTransport, string) {
	m.rtc.mu.Lock()
	defer m.rtc.mu.Unlock()
	if m.rtc.transport == nil && m.rtc.cause == "" {
		return nil, "WebRTC is not configured on this Nas"
	}
	return m.rtc.transport, m.rtc.cause
}

// Log codes of the WebRTC transport coming up.
const (
	LogRTCUnavailable = "web_rtc_unavailable"
	LogRTCStarted     = "web_rtc_started"
)

const (
	rtcRetryFirst = 5 * time.Second
	rtcRetryMax   = 5 * time.Minute
)

// StartRTC binds the WebRTC transport. A failure to bind (the interface has no address yet, the
// port is taken) does not stop the browser: it is logged web_rtc_unavailable, offers answer
// web_unavailable with the cause, and the bind is retried in the background with a doubling
// delay up to five minutes until it works or stop closes.
func (m *Manager) StartRTC(c RTCConfig, stop <-chan struct{}) {
	bind := m.rtc.bind
	if bind == nil {
		bind = NewRTCTransport
	}
	t, err := bind(c)
	if err == nil {
		m.setRTC(t, "")
		slog.Info("web rtc started", "code", LogRTCStarted)
		return
	}
	delay := m.rtc.backoff
	if delay == 0 {
		delay = rtcRetryFirst
	}
	m.setRTC(nil, err.Error())
	slog.Error("web rtc unavailable; retrying", "code", LogRTCUnavailable, "err", err, "retry_in", delay.String())
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(delay):
			}
			t, err := bind(c)
			if err == nil {
				m.setRTC(t, "")
				slog.Info("web rtc started", "code", LogRTCStarted)
				return
			}
			delay = min(delay*2, rtcRetryMax)
			m.setRTC(nil, err.Error())
			slog.Error("web rtc unavailable; retrying", "code", LogRTCUnavailable, "err", err, "retry_in", delay.String())
		}
	}()
}

func (m *Manager) setRTC(t *RTCTransport, cause string) {
	m.rtc.mu.Lock()
	defer m.rtc.mu.Unlock()
	m.rtc.transport, m.rtc.cause = t, cause
}

// CloseTransport releases the WebRTC port, if one is bound.
func (m *Manager) CloseTransport() {
	if t, _ := m.rtcTransport(); t != nil {
		_ = t.Close()
	}
}
