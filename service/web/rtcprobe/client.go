// Package rtcprobe is a WebRTC client of Nas's browser tabs, written against the HTTP contract
// alone: the tests of package web drive a server with it, and cmd/rtcprobe measures
// click-to-photon with it against a running Nas.
package rtcprobe

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

// Options say which tab to watch and how.
type Options struct {
	// BaseURL is Nas, such as http://127.0.0.1:8092.
	BaseURL string
	Tab     string
	// Path is "video" (RTP) or "datachannel".
	Path                      string
	KbpsMax, FpsMax, WidthMax int
	HTTP                      *http.Client
	// Loopback lets the client gather loopback candidates, for a Nas on the same host.
	Loopback bool
}

// Picture is one decoded-ready access unit as the client received it.
type Picture struct {
	// Seq counts the pictures received since the session began, from 1.
	Seq uint32
	Key bool
	// Data is Annex B.
	Data []byte
	// At is when its last byte arrived.
	At time.Time
}

// Meta is one message of the meta channel and when it arrived.
type Meta struct {
	At  time.Time
	T   string
	Raw json.RawMessage
}

// Frame is the meta channel's frame message.
type Frame struct {
	Seq      int64   `json:"seq"`
	AckSeq   int64   `json:"ack_seq"`
	ScrollY  float64 `json:"scroll_y"`
	ServerTs float64 `json:"server_ts"`
	Viewport struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"viewport"`
}

// Client is a connected session.
type Client struct {
	opt     Options
	Session string
	// Limits and Channels are what the server answered.
	Limits   map[string]int
	Pictures chan Picture
	Metas    chan Meta
	pc       *webrtc.PeerConnection
	input    *webrtc.DataChannel
	move     *webrtc.DataChannel
	connect  chan struct{}
	once     sync.Once
	opened   sync.WaitGroup
	mu       sync.Mutex
	ssrc     uint32
	seq      int64
	closed   chan struct{}
}

func (o Options) http() *http.Client {
	if o.HTTP != nil {
		return o.HTTP
	}
	return &http.Client{Timeout: 90 * time.Second}
}

func (o Options) call(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.BaseURL+path, rd)
	if err != nil {
		return err
	}
	resp, err := o.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, bytes.TrimSpace(raw))
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// Dial negotiates a session on the tab and returns once the offer is answered; the connection
// comes up behind it (see Ready).
func Dial(ctx context.Context, o Options) (*Client, error) {
	if o.Path == "" {
		o.Path = "video"
	}
	c := &Client{opt: o, Pictures: make(chan Picture, 512), Metas: make(chan Meta, 512), connect: make(chan struct{}), closed: make(chan struct{})}
	me := &webrtc.MediaEngine{}
	h264 := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
		RTCPFeedback: []webrtc.RTCPFeedback{{Type: "transport-cc"}, {Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}}}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: h264, PayloadType: 102}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		return nil, err
	}
	var se webrtc.SettingEngine
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetIncludeLoopbackCandidate(o.Loopback)
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se), webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	c.pc = pc
	fail := func(err error) (*Client, error) {
		_ = pc.Close()
		return nil, err
	}
	negotiated := true
	open := func(label string, id uint16, ordered bool, rtx *uint16) (*webrtc.DataChannel, error) {
		return pc.CreateDataChannel(label, &webrtc.DataChannelInit{Negotiated: &negotiated, ID: &id, Ordered: &ordered, MaxRetransmits: rtx})
	}
	zero := uint16(0)
	if c.input, err = open("input", 0, true, nil); err != nil {
		return fail(err)
	}
	if c.move, err = open("move", 1, false, &zero); err != nil {
		return fail(err)
	}
	meta, err := open("meta", 2, true, nil)
	if err != nil {
		return fail(err)
	}
	meta.OnMessage(func(m webrtc.DataChannelMessage) {
		var head struct {
			T string `json:"t"`
		}
		_ = json.Unmarshal(m.Data, &head)
		select {
		case c.Metas <- Meta{At: time.Now(), T: head.T, Raw: append([]byte{}, m.Data...)}:
		default:
		}
	})
	if o.Path == "datachannel" {
		video, err := open("video", 3, true, &zero)
		if err != nil {
			return fail(err)
		}
		video.OnMessage(c.onVideoMessage())
	} else {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			return fail(err)
		}
		pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			c.mu.Lock()
			c.ssrc = uint32(t.SSRC())
			c.mu.Unlock()
			c.readTrack(t)
		})
	}
	c.opened.Add(3)
	for _, dc := range []*webrtc.DataChannel{c.input, c.move, meta} {
		dc.OnOpen(func() { c.opened.Done() })
	}
	go func() {
		c.opened.Wait()
		c.once.Do(func() { close(c.connect) })
	}()
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return fail(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return fail(err)
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return fail(ctx.Err())
	}
	var answer struct {
		Session string         `json:"session"`
		SDP     string         `json:"sdp"`
		Limits  map[string]int `json:"limits"`
	}
	err = o.call(ctx, http.MethodPost, "/web/tabs/"+o.Tab+"/rtc/offer", map[string]any{"sdp": pc.LocalDescription().SDP, "kbps_max": o.KbpsMax,
		"fps_max": o.FpsMax, "width_max": o.WidthMax, "codecs": []string{"H264"}, "path": o.Path}, &answer)
	if err != nil {
		return fail(err)
	}
	c.Session, c.Limits = answer.Session, answer.Limits
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.SDP}); err != nil {
		_ = o.call(context.Background(), http.MethodDelete, "/web/tabs/"+o.Tab+"/rtc/"+c.Session, nil, nil)
		return fail(err)
	}
	return c, nil
}

// Ready waits until the data channels are open.
func (c *Client) Ready(ctx context.Context) error {
	select {
	case <-c.connect:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("session %s did not connect: %w", c.Session, ctx.Err())
	}
}

// Send sends a message on the input channel, or on the move channel for a move.
func (c *Client) Send(msg map[string]any) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if msg["t"] == "move" {
		return c.move.SendText(string(raw))
	}
	return c.input.SendText(string(raw))
}

// Stamp numbers a message with the next seq and the client clock, both of which every message
// carries, and returns it.
func (c *Client) Stamp(msg map[string]any) map[string]any {
	c.mu.Lock()
	c.seq++
	msg["seq"] = c.seq
	c.mu.Unlock()
	msg["ts"] = float64(time.Now().UnixMicro()) / 1000
	return msg
}

// RequestKeyframe asks the server for a keyframe the way the path allows: a picture loss
// indication on the RTP path, a keyframe message on the video channel path.
func (c *Client) RequestKeyframe() error {
	if c.opt.Path == "datachannel" {
		return c.Send(map[string]any{"t": "keyframe"})
	}
	c.mu.Lock()
	ssrc := c.ssrc
	c.mu.Unlock()
	return c.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
}

// Stats is the server's view of the session.
func (c *Client) Stats(ctx context.Context, into any) error {
	return c.opt.call(ctx, http.MethodGet, "/web/tabs/"+c.opt.Tab+"/rtc/"+c.Session, nil, into)
}

// Close ends the session on both sides.
func (c *Client) Close() error {
	select {
	case <-c.closed:
		return nil
	default:
		close(c.closed)
	}
	err := c.opt.call(context.Background(), http.MethodDelete, "/web/tabs/"+c.opt.Tab+"/rtc/"+c.Session, nil, nil)
	if cerr := c.pc.Close(); err == nil {
		err = cerr
	}
	return err
}

func (c *Client) deliver(p Picture) {
	select {
	case c.Pictures <- p:
	default:
	}
}

// readTrack puts RTP packets back together into pictures: a picture ends at the packet with the
// marker bit.
func (c *Client) readTrack(t *webrtc.TrackRemote) {
	var pk codecs.H264Packet
	var au []byte
	var n uint32
	for {
		p, _, err := t.ReadRTP()
		if err != nil {
			return
		}
		out, err := pk.Unmarshal(p.Payload)
		if err == nil {
			au = append(au, out...)
		}
		if p.Marker && len(au) > 0 {
			n++
			c.deliver(Picture{Seq: n, Key: hasIDR(au), Data: au, At: time.Now()})
			au = nil
		}
	}
}

type partial struct {
	seq   uint32
	key   bool
	want  uint32
	count int
	have  int
	parts map[uint16][]byte
}

// onVideoMessage reassembles pictures from the video channel's messages. A picture missing a
// fragment is dropped, and the next keyframe is asked for.
func (c *Client) onVideoMessage() func(webrtc.DataChannelMessage) {
	var cur *partial
	var last uint32
	return func(m webrtc.DataChannelMessage) {
		if len(m.Data) < 18 || m.Data[0] != 1 {
			return
		}
		seq := binary.BigEndian.Uint32(m.Data[2:])
		idx, count, size := binary.BigEndian.Uint16(m.Data[10:]), int(binary.BigEndian.Uint16(m.Data[12:])), binary.BigEndian.Uint32(m.Data[14:])
		if cur == nil || cur.seq != seq {
			if cur != nil {
				_ = c.RequestKeyframe()
			}
			cur = &partial{seq: seq, key: m.Data[1]&1 != 0, want: size, count: count, parts: map[uint16][]byte{}}
		}
		cur.parts[idx] = append([]byte{}, m.Data[18:]...)
		cur.have++
		if cur.have < cur.count {
			return
		}
		au := make([]byte, 0, cur.want)
		for i := 0; i < cur.count; i++ {
			au = append(au, cur.parts[uint16(i)]...)
		}
		if seq != last+1 && last != 0 {
			_ = c.RequestKeyframe()
		}
		last = seq
		c.deliver(Picture{Seq: seq, Key: cur.key, Data: au, At: time.Now()})
		cur = nil
	}
}

func hasIDR(au []byte) bool {
	for i := 0; i+3 < len(au); i++ {
		if au[i] == 0 && au[i+1] == 0 && au[i+2] == 1 && au[i+3]&0x1f == 5 {
			return true
		}
	}
	return false
}

// ErrNoPicture means no picture arrived in time.
var ErrNoPicture = errors.New("no picture arrived")
