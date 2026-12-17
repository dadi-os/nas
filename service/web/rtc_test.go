package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/web/rtcprobe"
)

func loopbackName(t *testing.T) string {
	t.Helper()
	ifs, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 && i.Flags&net.FlagUp != 0 {
			return i.Name
		}
	}
	t.Skip("SKIPPED: no loopback interface")
	return ""
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// rtcEnv is a fake Chromium page with a real ffmpeg encoder, served over HTTP with the RTC
// transport on loopback, and a source of screencast frames that change every 100 ms.
type rtcEnv struct {
	g       *mgr
	tab     Tab
	f       *fakeChromium
	api     *httptest.Server
	stop    chan struct{}
	pushed  atomic.Int32
	ffmpegs int
}

func newRTCEnv(t *testing.T) *rtcEnv {
	t.Helper()
	enc, err := SelectEncoder(context.Background(), Encoders, FFmpegProbe("ffmpeg"))
	if err != nil {
		t.Skipf("SKIPPED: no ffmpeg encoder opens here: %v", err)
	}
	g, tab, f, tg := liveFake(t)
	g.ffmpeg, g.encoder = "ffmpeg", enc
	tr, err := NewRTCTransport(RTCConfig{UDPPort: freeUDPPort(t), Interfaces: []string{loopbackName(t)}})
	if err != nil {
		t.Fatal(err)
	}
	g.rtc.transport = tr
	mux := http.NewServeMux()
	Register(mux, g.Manager, testWriteError, testWriteJSON)
	e := &rtcEnv{g: g, tab: tab, f: f, api: httptest.NewServer(mux), stop: make(chan struct{}), ffmpegs: countProcesses("-f mpjpeg")}
	frames := [][]byte{colorJPEG(t, 640, 360, 255, 0, 0), colorJPEG(t, 640, 360, 0, 0, 255)}
	f.mu.Lock()
	f.frameJPEG = frames[0]
	f.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-e.stop:
				return
			case <-time.After(100 * time.Millisecond):
				f.screencastFrame(tg, 10000+i, frames[i%2])
				e.pushed.Add(1)
			}
		}
	}()
	t.Cleanup(func() {
		close(e.stop)
		<-done
		e.api.Close()
		g.closeSessions(ClosedShutdown)
		_ = tr.Close()
	})
	return e
}

func colorJPEG(t *testing.T, w, h int, r, g, b uint8) []byte {
	t.Helper()
	return testJPEGFilled(t, w, h, r, g, b)
}

func (e *rtcEnv) dial(t *testing.T, path string) *rtcprobe.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := rtcprobe.Dial(ctx, rtcprobe.Options{BaseURL: e.api.URL, Tab: e.tab.ID, Path: path, KbpsMax: 1500, FpsMax: 10, WidthMax: 640, Loopback: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	return c
}

// pictures collects n pictures, the first a keyframe.
func pictures(t *testing.T, c *rtcprobe.Client, n int) []rtcprobe.Picture {
	t.Helper()
	var out []rtcprobe.Picture
	deadline := time.After(15 * time.Second)
	for len(out) < n {
		select {
		case p := <-c.Pictures:
			if len(out) == 0 && !p.Key {
				t.Fatalf("the first picture must be a keyframe: %d bytes", len(p.Data))
			}
			out = append(out, p)
		case <-deadline:
			t.Fatalf("only %d of %d pictures arrived", len(out), n)
		}
	}
	return out
}

func assertDecodes(t *testing.T, pics []rtcprobe.Picture, wantW int) {
	t.Helper()
	var all []byte
	for _, p := range pics {
		all = append(all, p.Data...)
	}
	file := filepath.Join(t.TempDir(), "rtc.h264")
	if err := os.WriteFile(file, all, 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd := exec.Command("ffmpeg", "-v", "error", "-i", file, "-f", "framecrc", "-")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() > 0 {
		t.Fatalf("ffmpeg could not decode what the client received: %v %s", err, stderr.String())
	}
	frames := 0
	for _, line := range strings.Split(string(out), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			frames++
		}
	}
	if frames < len(pics)-1 {
		t.Fatalf("%d pictures arrived but %d decoded", len(pics), frames)
	}
}

func waitMeta(t *testing.T, c *rtcprobe.Client, what string, ok func(rtcprobe.Meta) bool) rtcprobe.Meta {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case m := <-c.Metas:
			if ok(m) {
				return m
			}
		case <-c.Pictures:
		case <-deadline:
			t.Fatalf("no meta message: %s", what)
		}
	}
}

func goroutinesOf(patterns ...string) string {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var out []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		for _, p := range patterns {
			if strings.Contains(g, p) {
				out = append(out, g)
				break
			}
		}
	}
	return strings.Join(out, "\n\n")
}

var ownGoroutines = []string{"web.(*rtcSession)", "web.(*tabStream)", "web.(*feeder)", "web/rtcprobe"}

func (e *rtcEnv) assertNothingLeft(t *testing.T) {
	t.Helper()
	eventually(t, "the stream to go down with its last viewer", func() bool { return e.g.streamOf(e.tab.ID) == nil })
	eventually(t, "no session, goroutine or ffmpeg of ours left", func() bool {
		e.g.rtc.mu.Lock()
		n := len(e.g.rtc.sessions) + len(e.g.rtc.perTab)
		e.g.rtc.mu.Unlock()
		return n == 0 && goroutinesOf(ownGoroutines...) == "" && countProcesses("-f mpjpeg") <= e.ffmpegs
	})
}

func TestRTCSessionsCarryDecodableVideoAndInputOnBothPaths(t *testing.T) {
	for _, path := range []string{PathVideo, PathDataChannel} {
		t.Run(path, func(t *testing.T) {
			e := newRTCEnv(t)
			c := e.dial(t, path)
			pics := pictures(t, c, 6)
			assertDecodes(t, pics, 640)

			waitMeta(t, c, "ready", func(m rtcprobe.Meta) bool { return m.T == MetaReady })

			if _, err := e.g.Input(context.Background(), e.tab.ID, nil); err == nil {
				t.Fatal("an empty batch is invalid")
			}
			down := c.Stamp(map[string]any{"t": "down", "x": 0.5, "y": 0.25, "button": "left", "buttons": 1, "click_count": 1})
			up := c.Stamp(map[string]any{"t": "up", "x": 0.5, "y": 0.25, "button": "left", "click_count": 1})
			key := c.Stamp(map[string]any{"t": "key_down", "key": "a", "code": "KeyA", "key_code": 65, "text": "a"})
			text := c.Stamp(map[string]any{"t": "text", "text": "héllo"})
			wheel := c.Stamp(map[string]any{"t": "wheel", "x": 0.5, "y": 0.25, "button": "none", "delta_y": 120})
			for _, m := range []map[string]any{down, up, key, text, wheel} {
				if err := c.Send(m); err != nil {
					t.Fatal(err)
				}
			}
			lastSeq := wheel["seq"].(int64)
			eventually(t, "every reliable message applied, in order", func() bool {
				var order []string
				for _, call := range e.f.allCalls() {
					if strings.HasPrefix(call.Method, "Input.") {
						order = append(order, call.Method)
					}
				}
				return strings.Join(order, ",") == "Input.dispatchMouseEvent,Input.dispatchMouseEvent,Input.dispatchKeyEvent,Input.insertText,Input.dispatchMouseEvent"
			})
			types, _ := mouseCalls(e.f)
			if strings.Join(types, ",") != "mousePressed,mouseReleased,mouseWheel" {
				t.Fatalf("%v", types)
			}

			for i := 1; i <= 40; i++ {
				if err := c.Send(c.Stamp(map[string]any{"t": "move", "x": float64(i) / 100, "y": 0.5, "button": "none"})); err != nil {
					t.Fatal(err)
				}
			}
			eventually(t, "the last move reaches the page, none out of order", func() bool {
				_, xs := mouseCalls(e.f)
				return len(xs) > 3 && xs[len(xs)-1] == 0.4*1920
			})
			_, xs := mouseCalls(e.f)
			for i := 4; i < len(xs); i++ {
				if xs[i] < xs[i-1] {
					t.Fatalf("moves went backwards: %v", xs)
				}
			}
			if len(xs)-3 > 40 {
				t.Fatalf("more moves than sent: %v", xs)
			}

			fm := waitMeta(t, c, "a frame that acknowledges the last reliable message", func(m rtcprobe.Meta) bool {
				var f rtcprobe.Frame
				return m.T == MetaFrame && json.Unmarshal(m.Raw, &f) == nil && f.AckSeq >= lastSeq
			})
			var fr FrameMeta
			if err := json.Unmarshal(fm.Raw, &fr); err != nil || fr.ServerTs == 0 || fr.Scale != 1 || fr.Viewport.Width == 0 {
				t.Fatalf("%v %s", err, fm.Raw)
			}

			var stats RTCSessionStats
			eventually(t, "stage timings of the last discrete message", func() bool {
				if err := c.Stats(context.Background(), &stats); err != nil {
					t.Fatal(err)
				}
				for _, in := range stats.Inputs {
					if in.Seq == lastSeq && in.OutMs > 0 {
						if !(in.DispatchedMs > 0 && in.FrameMs > 0 && in.FedMs >= in.FrameMs && in.EncodedMs >= in.FedMs && in.OutMs >= in.EncodedMs && in.ClientTs == wheel["ts"]) {
							t.Fatalf("stages out of order: %+v (sent ts %v)", in, wheel["ts"])
						}
						return true
					}
				}
				return false
			})
			if stats.Path != path || stats.Pictures < 6 || stats.Keyframes < 1 || stats.Bytes == 0 || stats.State != "connected" {
				t.Fatalf("%+v", stats)
			}

			if err := c.RequestKeyframe(); err != nil {
				t.Fatal(err)
			}
			deadline := time.After(5 * time.Second)
			for got := false; !got; {
				select {
				case p := <-c.Pictures:
					got = p.Key
				case <-deadline:
					t.Fatal("a keyframe request must produce a keyframe")
				}
			}

			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			var gone Error
			_, err := e.g.RTCStats(e.tab.ID, c.Session)
			if !errors.As(err, &gone) || gone.Code != CodeNotFound {
				t.Fatalf("a closed session is gone: %v", err)
			}
			e.assertNothingLeft(t)
		})
	}
}

func TestRTCSessionEndsWithAReasonWhenTheTabFreezes(t *testing.T) {
	e := newRTCEnv(t)
	c := e.dial(t, PathVideo)
	pictures(t, c, 2)
	if _, err := e.g.Freeze(context.Background(), e.tab.ID); err != nil {
		t.Fatal(err)
	}
	m := waitMeta(t, c, "closed", func(m rtcprobe.Meta) bool { return m.T == MetaClosed })
	var closed ClosedMeta
	if err := json.Unmarshal(m.Raw, &closed); err != nil || closed.Reason != ClosedFrozen {
		t.Fatalf("%v %s", err, m.Raw)
	}
	eventually(t, "the session to be gone", func() bool { _, err := e.g.RTCStats(e.tab.ID, c.Session); return err != nil })
	_ = c.Close()
	e.assertNothingLeft(t)
}

func TestRTCOfferRefusals(t *testing.T) {
	e := newRTCEnv(t)
	post := func(tab, body string) (int, string) {
		resp, err := http.Post(e.api.URL+"/web/tabs/"+tab+"/rtc/offer", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b ErrorBody
		_ = json.NewDecoder(resp.Body).Decode(&b)
		return resp.StatusCode, b.Error.Type
	}
	offer := string(fixture(t, "rtc_offer_request.json"))
	for _, c := range []struct {
		name, tab, body string
		status          int
		code            string
	}{
		{"no body", e.tab.ID, `{}`, 400, CodeInvalidRequest},
		{"not an sdp", e.tab.ID, `{"sdp":"hello"}`, 400, CodeInvalidRequest},
		{"unknown path", e.tab.ID, strings.Replace(offer, `"video"`, `"carrier-pigeon"`, 1), 400, CodeInvalidRequest},
		{"another codec", e.tab.ID, strings.Replace(offer, `"H264"`, `"VP8"`, 1), 400, CodeInvalidRequest},
		{"negative limit", e.tab.ID, strings.Replace(offer, `"kbps_max": 4000`, `"kbps_max": -1`, 1), 400, CodeInvalidRequest},
		{"unknown tab", "t-00000000", offer, 404, CodeNotFound},
	} {
		if status, code := post(c.tab, c.body); status != c.status || code != c.code {
			t.Errorf("%s: %d %s", c.name, status, code)
		}
	}
	e.g.rtc.mu.Lock()
	e.g.rtc.perTab[e.tab.ID] = MaxRTCPerTab
	e.g.rtc.mu.Unlock()
	if status, code := post(e.tab.ID, offer); status != 429 || code != CodeStreamLimit {
		t.Errorf("a full tab: %d %s", status, code)
	}
	e.g.rtc.mu.Lock()
	delete(e.g.rtc.perTab, e.tab.ID)
	e.g.rtc.mu.Unlock()
	if _, err := e.g.Freeze(context.Background(), e.tab.ID); err != nil {
		t.Fatal(err)
	}
	if status, code := post(e.tab.ID, offer); status != 409 || code != CodeFrozen {
		t.Errorf("a frozen tab: %d %s", status, code)
	}
	req, _ := http.NewRequest(http.MethodDelete, e.api.URL+"/web/tabs/"+e.tab.ID+"/rtc/r-nope", nil)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 404 {
		t.Errorf("unknown session: %v %v", resp, err)
	}
	e.assertNothingLeft(t)
}

func TestRTCIsRefusedWithoutATransport(t *testing.T) {
	g, tab, _, _ := liveFake(t)
	_, err := g.OfferRTC(context.Background(), tab.ID, RTCOfferRequest{SDP: "v=0\r\ns=-\r\nt=0 0\r\n"})
	var e Error
	if !errors.As(err, &e) || e.Code != CodeWebUnavailable || e.Status != 503 {
		t.Fatalf("%v", err)
	}
}

func TestRTCBindFailureLeavesTheBrowserUpAndIsRetried(t *testing.T) {
	logs := captureLogs(t)
	g, tab, _, _ := liveFake(t)
	var mu sync.Mutex
	attempts, fail := 0, true
	g.rtc.bind = func(RTCConfig) (*RTCTransport, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if fail {
			return nil, errors.New("interface tailscale0 has no IPv4 address")
		}
		return &RTCTransport{keep: map[string]bool{}}, nil
	}
	g.rtc.backoff = time.Millisecond
	stop := make(chan struct{})
	defer close(stop)
	g.StartRTC(RTCConfig{UDPPort: 1, Interfaces: []string{"x"}}, stop)
	_, err := g.OfferRTC(context.Background(), tab.ID, RTCOfferRequest{SDP: "v=0\r\n"})
	var e Error
	if !errors.As(err, &e) || e.Code != CodeWebUnavailable || !strings.Contains(e.Message, "no IPv4 address") {
		t.Fatalf("the cause must be named: %v", err)
	}
	if !strings.Contains(logs.String(), "code=web_rtc_unavailable") {
		t.Fatal("a failed bind is logged loudly")
	}
	eventually(t, "retried", func() bool { mu.Lock(); defer mu.Unlock(); return attempts >= 3 })
	mu.Lock()
	fail = false
	mu.Unlock()
	eventually(t, "bound", func() bool { tr, _ := g.rtcTransport(); return tr != nil })
}

func TestRTCTransportValidatesItsConfig(t *testing.T) {
	lo := loopbackName(t)
	for name, c := range map[string]RTCConfig{
		"no port":      {Interfaces: []string{lo}},
		"big port":     {UDPPort: 70000, Interfaces: []string{lo}},
		"no interface": {UDPPort: 40100},
		"unknown":      {UDPPort: freeUDPPort(t), Interfaces: []string{"nonexistent0"}},
	} {
		if tr, err := NewRTCTransport(c); err == nil {
			_ = tr.Close()
			t.Errorf("%s: want an error", name)
		}
	}
	port := freeUDPPort(t)
	tr, err := NewRTCTransport(RTCConfig{UDPPort: port, Interfaces: []string{lo}})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	if _, err := NewRTCTransport(RTCConfig{UDPPort: port, Interfaces: []string{lo}}); err == nil {
		t.Fatal("a port in use must stop the start")
	}
}

func TestRTCLadderStepsDownWhenTheEstimateFallsAndTheEncoderFollows(t *testing.T) {
	e := newRTCEnv(t)
	c := e.dial(t, PathDataChannel)
	pictures(t, c, 2)
	s := e.g.sessionOf(e.tab.ID, c.Session)
	top := s.ladder.params(0)
	if st := e.g.streamOf(e.tab.ID); st == nil || func() StreamParams { st.mu.Lock(); defer st.mu.Unlock(); return st.current }() != top {
		t.Fatalf("the stream runs at the ceiling %+v", top)
	}
	s.estimate.Store(int64(top.Kbps / 5))
	low := s.ladder.params(ladderTiers - 1)
	eventually(t, "the encoder to restart at the lowest tier", func() bool {
		st := e.g.streamOf(e.tab.ID)
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.current == low
	})
	var stats RTCSessionStats
	if err := c.Stats(context.Background(), &stats); err != nil || stats.Tier != ladderTiers-1 || stats.Params != low {
		t.Fatalf("%v %+v", err, stats)
	}
	p := pictures(t, c, 1)
	if !p[0].Key {
		t.Fatal("a tier change restarts on a keyframe")
	}
}

func TestLadderHasHysteresis(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	at := func(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }
	l := newLadder(StreamParams{FPS: 30, Width: 1280, Kbps: 2000}, t0)
	if p := l.params(0); p.Kbps != 2000 || p.Width != 1280 {
		t.Fatalf("%+v", p)
	}
	if p := l.params(1); p.Kbps != 1000 || p.Width != 960 {
		t.Fatalf("%+v", p)
	}
	if p := l.params(2); p.Kbps != 500 || p.Width != 640 || p.FPS != 30 {
		t.Fatalf("%+v", p)
	}
	if tier, changed := l.observe(3000, at(0.1)); tier != 0 || changed {
		t.Fatal("a plentiful estimate keeps the top tier")
	}
	if _, changed := l.observe(900, at(0.5)); changed {
		t.Fatal("a step costs a restart, so it waits out the hold after the last change")
	}
	if tier, changed := l.observe(900, at(1.2)); !changed || tier != 2 {
		t.Fatalf("an estimate under the half tier drops to the lowest: %d %v", tier, changed)
	}
	if _, changed := l.observe(2000, at(2)); changed {
		t.Fatal("recovery is not immediate")
	}
	l.observe(2000, at(4))
	if _, changed := l.observe(1200, at(9)); changed {
		t.Fatal("a dip resets the climb")
	}
	if tier, changed := l.observe(2000, at(10.5)); changed || tier != 2 {
		t.Fatalf("the climb starts over: %d %v", tier, changed)
	}
	if tier, changed := l.observe(2000, at(17)); !changed || tier != 1 {
		t.Fatalf("one tier up after the estimate has stayed high: %d %v", tier, changed)
	}
	if tier, changed := l.observe(500, at(17.5)); changed || tier != 1 {
		t.Fatal("no change inside the hold")
	}
	if tier, changed := l.observe(500, at(19)); !changed || tier != 2 {
		t.Fatalf("%d %v", tier, changed)
	}
}

func TestAccessUnitsAreCutAtDelimitersAndKeyframesCarryTheirParameterSets(t *testing.T) {
	sps, pps := []byte{0, 0, 0, 1, 0x67, 1, 2}, []byte{0, 0, 0, 1, 0x68, 3}
	aud := []byte{0, 0, 0, 1, 0x09, 0xf0}
	idr := []byte{0, 0, 0, 1, 0x65, 9, 9, 9}
	delta := []byte{0, 0, 1, 0x41, 7, 7}
	first := append(append(append(append([]byte{}, aud...), sps...), pps...), idr...)
	stream := append(append(append([]byte{}, first...), aud...), delta...)
	stream = append(append(stream, aud...), idr...)

	var a auAssembler
	now := time.Now()
	var got []accessUnit
	for i := 0; i < len(stream); i += 3 {
		got = append(got, a.feed(stream[i:min(len(stream), i+3)], now)...)
	}
	got = append(got, a.settle()...)
	if len(got) != 3 {
		t.Fatalf("%d units", len(got))
	}
	if !bytes.Equal(got[0].data, first) || !got[0].key {
		t.Fatalf("% x", got[0].data)
	}
	if got[1].key || !bytes.Equal(got[1].data, append(append([]byte{}, aud...), delta...)) {
		t.Fatalf("% x", got[1].data)
	}
	wantThird := append(append(append(append(append([]byte{}, aud...), startCode4...), sps[4:]...), startCode4...), pps[4:]...)
	wantThird = append(append(wantThird, startCode4...), idr[4:]...)
	if !got[2].key || !bytes.Equal(got[2].data, wantThird) {
		t.Fatalf("a keyframe without parameter sets gets the last ones:\n% x\n% x", got[2].data, wantThird)
	}
	if units := a.feed(aud[:3], now); units != nil || a.settle() != nil {
		t.Fatal("a lone delimiter is not a picture")
	}
}

func TestVideoChannelFramingRoundTrips(t *testing.T) {
	au := bytes.Repeat([]byte{1, 2, 3, 4, 5}, 100)
	msgs := videoMessages(7, 1234, true, au, VideoHeaderSize+128)
	if len(msgs) != 4 {
		t.Fatalf("%d messages", len(msgs))
	}
	var back []byte
	for i, m := range msgs {
		h, payload, err := ParseVideoHeader(m)
		if err != nil || h.Seq != 7 || h.TsMs != 1234 || h.Flags&VideoFlagKey == 0 || int(h.Index) != i || h.Count != 4 || h.Len != 500 {
			t.Fatalf("%v %+v", err, h)
		}
		back = append(back, payload...)
	}
	if !bytes.Equal(back, au) {
		t.Fatal("payload differs")
	}
	if len(videoMessages(1, 0, false, au[:10], 1000)) != 1 {
		t.Fatal("a small picture is one message")
	}
	if _, _, err := ParseVideoHeader([]byte{2, 0}); err == nil {
		t.Fatal("a short or foreign message is not a picture")
	}
}
