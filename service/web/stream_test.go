package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func (f *fakeChromium) screencastFrame(tg *fakeTarget, session int, jpg []byte) {
	f.event(tg.sid, "Page.screencastFrame", map[string]any{"data": base64.StdEncoding.EncodeToString(jpg), "sessionId": session,
		"metadata": map[string]any{"pageScaleFactor": 1, "scrollOffsetX": 3, "scrollOffsetY": 40, "deviceWidth": 64, "deviceHeight": 48}})
}

func (f *fakeChromium) acks() []int {
	var out []int
	for _, c := range f.called("Page.screencastFrameAck") {
		var p struct {
			SessionID int `json:"sessionId"`
		}
		_ = json.Unmarshal(c.Params, &p)
		out = append(out, p.SessionID)
	}
	return out
}

// liveFake opens a tab on a fake Chromium and returns it with the fake page.
func liveFake(t *testing.T) (*mgr, Tab, *fakeChromium, *fakeTarget) {
	t.Helper()
	g := newMgr(t)
	ws := g.workspace(t, "w")
	tab := g.tab(t, ws.ID, "https://example.com/")
	f := g.procs.chromium(ws.ID)
	_, target, _ := g.Target(tab.ID)
	var tg *fakeTarget
	f.mu.Lock()
	tg = f.targets[target]
	f.mu.Unlock()
	return g, tab, f, tg
}

func TestCaptureAcknowledgesWhenTheConsumerIsDoneAndDropsWhatItMissed(t *testing.T) {
	g, tab, f, tg := liveFake(t)
	h, target, _ := g.Target(tab.ID)
	c, err := startCapture(context.Background(), h, tab.ID, target, Viewport{Width: 64, Height: 48, DPR: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.stop()
	var start struct {
		MaxWidth  int `json:"maxWidth"`
		MaxHeight int `json:"maxHeight"`
	}
	if calls := f.called("Page.startScreencast"); len(calls) != 1 || json.Unmarshal(calls[0].Params, &start) != nil || start.MaxWidth != 128 || start.MaxHeight != 96 {
		t.Fatalf("startScreencast %+v", calls)
	}
	jpg := testJPEG(t, 64, 48)
	for id := 1; id <= 3; id++ {
		f.screencastFrame(tg, id, jpg)
	}
	eventually(t, "frames 1 and 2 dropped and acknowledged at once", func() bool { return len(f.acks()) == 2 })
	if a := f.acks(); !(a[0] == 1 && a[1] == 2 || a[0] == 2 && a[1] == 1) {
		t.Fatalf("acks %v", a)
	}
	fr := c.take()
	if fr == nil || fr.id != 3 || fr.Seq != 3 || fr.ScrollY != 40 || fr.Width != 64 || fr.Height != 48 || c.take() != nil {
		t.Fatalf("taken %+v", fr)
	}
	time.Sleep(50 * time.Millisecond)
	if len(f.acks()) != 2 {
		t.Fatal("a taken frame must wait for done before Chromium is told to send the next")
	}
	c.done(fr)
	eventually(t, "frame 3 acknowledged", func() bool { return len(f.acks()) == 3 })
	if last := c.Last(); last == nil || last.Seq != 3 {
		t.Fatal("the last frame stays cached for posters, snapshots and seeds")
	}
}

func TestSelectEncoderProbesInOrder(t *testing.T) {
	var tried []string
	probe := func(_ context.Context, e Encoder) error {
		tried = append(tried, e.Name)
		if e.Name != "libx264" {
			return errors.New("cannot open")
		}
		return nil
	}
	enc, err := SelectEncoder(context.Background(), Encoders, probe)
	if err != nil || enc.Name != "libx264" || strings.Join(tried, ",") != "libopenh264,libx264" {
		t.Fatalf("%v %v %v", enc, err, tried)
	}
	if _, err := SelectEncoder(context.Background(), Encoders, func(context.Context, Encoder) error { return errors.New("no") }); !errors.Is(err, ErrNoEncoder) {
		t.Fatalf("%v", err)
	}
	if err := FFmpegProbe("/nonexistent/ffmpeg")(context.Background(), Encoders[0]); err == nil {
		t.Fatal("a missing ffmpeg must fail the probe")
	}
}

func TestEncoderCommandShape(t *testing.T) {
	args := strings.Join(ffmpegArgs(Encoders[0], StreamParams{FPS: 10, Width: 960, Kbps: 600}, 960), " ")
	for _, want := range []string{"-f mpjpeg", "-c:v libopenh264", "-profile:v constrained_baseline", "scale=960:-2", "-b:v 600k", "-g 20", "-force_key_frames expr:gte(t,n_forced*2)", "h264_metadata=aud=insert", "-f h264 pipe:1"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing %q in %s", want, args)
		}
	}
	if evenWidth(960, 641) != 640 || evenWidth(320, 1920) != 320 || lowest([]StreamParams{{30, 960, 800}, {5, 1280, 600}}) != (StreamParams{5, 960, 600}) {
		t.Fatal("width and tier arithmetic")
	}
}

func TestInputCoalescingKeepsOrderAndSumsWheels(t *testing.T) {
	in := []InputEvent{
		{T: InputMove, Seq: 1, X: .1}, {T: InputMove, Seq: 2, X: .2},
		{T: InputDown, Seq: 3, X: .2, Button: "left"},
		{T: InputWheel, Seq: 4, X: .2, DeltaY: 10}, {T: InputWheel, Seq: 5, X: .2, DeltaY: 5}, {T: InputWheel, Seq: 6, X: .9, DeltaY: 1},
		{T: InputMove, Seq: 7, X: .3},
	}
	out := coalesce(in)
	var got []string
	for _, e := range out {
		got = append(got, e.T+":"+strconv.FormatInt(e.Seq, 10)+":"+strconv.FormatFloat(e.DeltaY, 'f', -1, 64))
	}
	if strings.Join(got, " ") != "move:2:0 down:3:0 wheel:5:15 wheel:6:1 move:7:0" {
		t.Fatalf("%v", got)
	}
}

func mouseCalls(f *fakeChromium) (types []string, xs []float64) {
	for _, c := range f.called("Input.dispatchMouseEvent") {
		var p struct {
			Type string  `json:"type"`
			X    float64 `json:"x"`
		}
		_ = json.Unmarshal(c.Params, &p)
		types, xs = append(types, p.Type), append(xs, p.X)
	}
	return
}

func TestInputIsReplayedInOrderAsFractionsOfTheViewport(t *testing.T) {
	g, tab, f, _ := liveFake(t)
	used := g.get(t, tab.ID).LastUsedAt
	g.clock.advance(time.Minute)
	ack, err := g.Input(context.Background(), tab.ID, []InputEvent{
		{T: InputMove, Seq: 1, X: .25, Y: .5, Button: "none"},
		{T: InputMove, Seq: 2, X: .5, Y: .5, Button: "none"},
		{T: InputDown, Seq: 3, X: .5, Y: .5, Button: "left", Buttons: 1, ClickCount: 1},
		{T: InputUp, Seq: 4, X: .5, Y: .5, Button: "left", ClickCount: 1},
		{T: InputKeyDown, Seq: 5, Key: "a", Code: "KeyA", KeyCode: 65, Text: "a"},
		{T: InputKeyUp, Seq: 6, Key: "a", Code: "KeyA", KeyCode: 65},
		{T: InputText, Seq: 7, Text: "héllo"},
		{T: InputComposition, Seq: 8, Text: "にほ", SelStart: 2, SelEnd: 2},
		{T: InputWheel, Seq: 9, X: .5, Y: .5, Button: "none", DeltaY: 120},
	})
	if err != nil || ack.AckSeq != 9 {
		t.Fatalf("%v %v", ack, err)
	}
	types, xs := mouseCalls(f)
	if strings.Join(types, ",") != "mouseMoved,mousePressed,mouseReleased,mouseWheel" || xs[0] != 960 {
		t.Fatalf("%v %v", types, xs)
	}
	var order []string
	for _, c := range f.allCalls() {
		if strings.HasPrefix(c.Method, "Input.") {
			order = append(order, c.Method)
		}
	}
	if strings.Join(order, ",") != "Input.dispatchMouseEvent,Input.dispatchMouseEvent,Input.dispatchMouseEvent,Input.dispatchKeyEvent,Input.dispatchKeyEvent,Input.insertText,Input.imeSetComposition,Input.dispatchMouseEvent" {
		t.Fatalf("one ordered replay on the kept session: %v", order)
	}
	var key struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(f.called("Input.dispatchKeyEvent")[0].Params, &key)
	if key.Type != "keyDown" {
		t.Fatalf("a key with text is keyDown: %s", key.Type)
	}
	if len(f.called("Target.getTargets")) != 1 {
		t.Fatal("input must not list targets again")
	}
	if !g.get(t, tab.ID).LastUsedAt.After(used) {
		t.Fatal("a batch with discrete events counts as use")
	}
	after := g.get(t, tab.ID).LastUsedAt
	g.clock.advance(time.Minute)
	if _, err := g.Input(context.Background(), tab.ID, []InputEvent{{T: InputMove, Seq: 10, X: .1, Y: .1, Button: "none"}}); err != nil || !g.get(t, tab.ID).LastUsedAt.Equal(after) {
		t.Fatalf("moves are not use: %v", err)
	}
}

func TestInvalidInputAppliesNothingAndFrozenTabsRefuseIt(t *testing.T) {
	g, tab, f, _ := liveFake(t)
	_, err := g.Input(context.Background(), tab.ID, []InputEvent{{T: InputDown, X: .5, Y: .5, Button: "left"}, {T: "tap"}})
	var e Error
	if !errors.As(err, &e) || e.Code != CodeInvalidRequest || len(f.called("Input.dispatchMouseEvent")) != 0 {
		t.Fatalf("%v", err)
	}
	if _, err := g.Input(context.Background(), tab.ID, []InputEvent{{T: InputDown, Button: "thumb"}}); !errors.As(err, &e) || e.Code != CodeInvalidRequest {
		t.Fatalf("%v", err)
	}
	if _, err := g.Freeze(context.Background(), tab.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Input(context.Background(), tab.ID, []InputEvent{{T: InputMove, Button: "none"}}); !errors.As(err, &e) || e.Code != CodeFrozen {
		t.Fatalf("%v", err)
	}
}

func TestMovesAreLatestWinsWhileAnotherRequestWrites(t *testing.T) {
	g, tab, f, _ := liveFake(t)
	ti := g.inputOf(tab.ID)
	ti.mu.Lock()
	for i, x := range []float64{.1, .5, .9} {
		if _, err := g.Input(context.Background(), tab.ID, []InputEvent{{T: InputMove, Seq: int64(i), X: x, Y: .5, Button: "none"}}); err != nil {
			t.Fatal(err)
		}
	}
	if types, _ := mouseCalls(f); len(types) != 0 {
		t.Fatalf("a move must wait for the writer: %v", types)
	}
	ti.mu.Unlock()
	h, target, _ := g.Target(tab.ID)
	if err := g.flushMove(context.Background(), ti, h, target, tab.ID); err != nil {
		t.Fatal(err)
	}
	if types, xs := mouseCalls(f); len(types) != 1 || xs[0] != .9*1920 {
		t.Fatalf("only the newest position is written: %v %v", types, xs)
	}
}

func TestAuthAndFileChooserPromptsReachChromium(t *testing.T) {
	g, tab, f, tg := liveFake(t)
	var chosen string
	g.resolve = func(p string) (string, error) {
		if p == "/etc/passwd" {
			return "", errors.New("outside the home folder")
		}
		chosen = "/home/dadi" + p
		return chosen, nil
	}
	f.event(tg.sid, "Fetch.authRequired", map[string]any{"requestId": "REQ1", "authChallenge": map[string]any{"source": "Server", "origin": "https://example.com", "scheme": "basic", "realm": "vault"}})
	eventually(t, "auth prompt", func() bool { d, _ := g.Tab(tab.ID); return len(d.Prompts) == 1 })
	d, _ := g.Tab(tab.ID)
	var ap AuthPayload
	_ = json.Unmarshal(d.Prompts[0].Payload, &ap)
	if d.Prompts[0].Kind != PromptAuth || ap != (AuthPayload{Origin: "https://example.com", Scheme: "basic", Realm: "vault"}) {
		t.Fatalf("%+v", d.Prompts[0])
	}
	var e Error
	if err := g.AnswerPrompt(context.Background(), tab.ID, d.Prompts[0].ID, PromptAnswer{Accept: true}); !errors.As(err, &e) || e.Code != CodeInvalidRequest {
		t.Fatalf("an answer of another kind must be refused without consuming the prompt: %v", err)
	}
	user, pass := "ada", "pw"
	if err := g.AnswerPrompt(context.Background(), tab.ID, d.Prompts[0].ID, PromptAnswer{Username: &user, Password: &pass}); err != nil {
		t.Fatal(err)
	}
	var auth struct {
		RequestID string `json:"requestId"`
		Response  struct {
			Response string `json:"response"`
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"authChallengeResponse"`
	}
	_ = json.Unmarshal(f.called("Fetch.continueWithAuth")[0].Params, &auth)
	if auth.RequestID != "REQ1" || auth.Response.Response != "ProvideCredentials" || auth.Response.Username != "ada" || auth.Response.Password != "pw" {
		t.Fatalf("%+v", auth)
	}
	if err := g.AnswerPrompt(context.Background(), tab.ID, d.Prompts[0].ID, PromptAnswer{Cancel: true}); !errors.As(err, &e) || e.Code != CodePromptClosed {
		t.Fatalf("first answer wins: %v", err)
	}

	f.event(tg.sid, "Page.fileChooserOpened", map[string]any{"mode": "selectSingle", "backendNodeId": 77})
	eventually(t, "file chooser prompt", func() bool { d, _ := g.Tab(tab.ID); return len(d.Prompts) == 1 })
	d, _ = g.Tab(tab.ID)
	id := d.Prompts[0].ID
	if err := g.AnswerPrompt(context.Background(), tab.ID, id, PromptAnswer{Paths: []string{"/Documents/a.txt", "/Documents/b.txt"}}); !errors.As(err, &e) || e.Code != CodeInvalidRequest {
		t.Fatalf("one file only: %v", err)
	}
	if err := g.AnswerPrompt(context.Background(), tab.ID, id, PromptAnswer{Paths: []string{"/etc/passwd"}}); !errors.As(err, &e) || e.Code != CodeInvalidRequest {
		t.Fatalf("paths are box paths: %v", err)
	}
	if err := g.AnswerPrompt(context.Background(), tab.ID, id, PromptAnswer{Paths: []string{"/Documents/a.txt"}}); err != nil {
		t.Fatal(err)
	}
	var files struct {
		Files []string `json:"files"`
		Node  int64    `json:"backendNodeId"`
	}
	_ = json.Unmarshal(f.called("DOM.setFileInputFiles")[0].Params, &files)
	if len(files.Files) != 1 || files.Files[0] != "/home/dadi/Documents/a.txt" || files.Node != 77 {
		t.Fatalf("%+v", files)
	}
	if len(f.called("Page.setInterceptFileChooserDialog")) == 0 {
		t.Fatal("file choosers must always be intercepted")
	}
	var fe struct {
		Patterns []struct {
			ResourceType string `json:"resourceType"`
		} `json:"patterns"`
		Handle bool `json:"handleAuthRequests"`
	}
	_ = json.Unmarshal(f.called("Fetch.enable")[0].Params, &fe)
	if !fe.Handle || len(fe.Patterns) != 1 || fe.Patterns[0].ResourceType != "Document" {
		t.Fatalf("Fetch must match documents only: %+v", fe)
	}
	f.event(tg.sid, "Fetch.requestPaused", map[string]any{"requestId": "DOC1"})
	eventually(t, "a paused document is continued at once", func() bool { return len(f.called("Fetch.continueRequest")) == 1 })
}

func fakeFFmpeg(t *testing.T) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "starts")
	bin = filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\necho $$ >> " + log + "\nprintf '\\000\\000\\000\\001\\t\\360\\000\\000\\000\\001eAAAA'\nexec cat >/dev/null\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func starts(log string) []int {
	raw, _ := os.ReadFile(log)
	var out []int
	for _, f := range strings.Fields(string(raw)) {
		n, _ := strconv.Atoi(f)
		out = append(out, n)
	}
	return out
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func streamingMgr(t *testing.T) (*mgr, Tab, *fakeChromium, *fakeTarget, string) {
	g, tab, f, tg := liveFake(t)
	bin, log := fakeFFmpeg(t)
	g.ffmpeg, g.encoder = bin, Encoder{Name: "fake"}
	f.mu.Lock()
	f.frameJPEG = testJPEG(t, 64, 48)
	f.mu.Unlock()
	return g, tab, f, tg, log
}

func TestStreamSharesOneEncoderRestartsForANewViewerAndLeavesNothingRunning(t *testing.T) {
	g, tab, f, _, log := streamingMgr(t)

	v1, err := g.Subscribe(context.Background(), tab.ID, StreamParams{FPS: 10, Width: 640, Kbps: 600})
	if err != nil {
		t.Fatal(err)
	}
	c, err := v1.next(context.Background())
	if err != nil || !bytes.HasPrefix(c.data, []byte{0, 0, 0, 1, 0x09}) {
		t.Fatalf("%v % x", err, c.data)
	}
	eventually(t, "one encoder", func() bool { return len(starts(log)) == 1 })
	v2, err := g.Subscribe(context.Background(), tab.ID, StreamParams{FPS: 5, Width: 320, Kbps: 300})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "a new viewer restarts the encoder so it starts on a keyframe", func() bool { return len(starts(log)) == 2 })
	if _, err := v2.next(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(f.called("Page.startScreencast")); n != 1 {
		t.Fatalf("viewers share one capture: %d", n)
	}
	v1.Close()
	pids := starts(log)
	v2.Close()
	eventually(t, "the last viewer takes the stream down", func() bool { return g.streamOf(tab.ID) == nil })
	eventually(t, "no encoder left running", func() bool {
		for _, pid := range pids {
			if alive(pid) {
				return false
			}
		}
		return true
	})
	if len(f.called("Page.stopScreencast")) == 0 {
		t.Fatal("the screencast must stop with the last viewer")
	}
}

func TestStreamRefusals(t *testing.T) {
	g, tab, _, _, _ := streamingMgr(t)

	var e Error
	g.maxStreams = 1
	v, err := g.Subscribe(context.Background(), tab.ID, StreamParams{FPS: 5, Width: 640, Kbps: 600})
	if err != nil {
		t.Fatal(err)
	}
	other := g.tab(t, tab.WorkspaceID, "https://example.org/")
	if _, err := g.Subscribe(context.Background(), other.ID, StreamParams{FPS: 5, Width: 640, Kbps: 600}); !errors.As(err, &e) || e.Code != CodeStreamLimit || e.Status != 429 {
		t.Fatalf("%v", err)
	}
	if v2, err := g.Subscribe(context.Background(), tab.ID, StreamParams{FPS: 5, Width: 640, Kbps: 600}); err != nil {
		t.Fatalf("another viewer of a streamed tab is not another stream: %v", err)
	} else {
		v2.Close()
	}
	frozen, err := g.Freeze(context.Background(), tab.ID)
	if err != nil || frozen.State != TabFrozen {
		t.Fatal(err)
	}
	if _, err := v.next(context.Background()); err == nil {
		for err == nil {
			_, err = v.next(context.Background())
		}
	}
	if _, err := g.Subscribe(context.Background(), tab.ID, StreamParams{FPS: 5, Width: 640, Kbps: 600}); !errors.As(err, &e) || e.Code != CodeFrozen {
		t.Fatalf("%v", err)
	}
	g.encoder = Encoder{}
	if _, err := g.Subscribe(context.Background(), other.ID, StreamParams{FPS: 5, Width: 640, Kbps: 600}); !errors.As(err, &e) || e.Code != CodeEncoderUnavailable || e.Status != 503 {
		t.Fatalf("%v", err)
	}
}

func TestStreamHandlerValidatesAndServesChunkedH264(t *testing.T) {
	g, tab, _, _, log := streamingMgr(t)
	mux := http.NewServeMux()
	Register(mux, g.Manager, testWriteError, testWriteJSON)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, q := range []string{"fps=0", "fps=31", "width=100", "kbps=50000", "fps=x"} {
		resp, err := http.Get(srv.URL + "/web/tabs/" + tab.ID + "/stream?" + q)
		if err != nil || resp.StatusCode != 400 {
			t.Fatalf("%s: %v %v", q, resp, err)
		}
	}
	if resp, _ := http.Get(srv.URL + "/web/tabs/t-missing/stream"); resp.StatusCode != 404 {
		t.Fatalf("%d", resp.StatusCode)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/web/tabs/"+tab.ID+"/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "video/h264" {
		t.Fatalf("%v %v", resp, err)
	}
	frame := []byte{0, 0, 0, 1, 'e', 'A', 'A', 'A', 'A', 0, 0, 0, 1, 0x09, 0xf0}
	buf := make([]byte, len(frame))
	if _, err := io.ReadFull(resp.Body, buf); err != nil || !bytes.Equal(buf, frame) {
		t.Fatalf("the frame first, its delimiter after it: %v % x", err, buf)
	}
	pids := starts(log)
	cancel()
	eventually(t, "disconnect tears the encoder down", func() bool { return g.streamOf(tab.ID) == nil && len(pids) == 1 && !alive(pids[0]) })
}

func TestDelimitAfterMovesTheDelimiterToTheEnd(t *testing.T) {
	aud := []byte{0, 0, 0, 1, 0x09, 0xf0}
	idr := []byte{0, 0, 0, 1, 0x65, 1, 2}
	for _, in := range [][]byte{append(append([]byte{}, aud...), idr...), append([]byte{0, 0, 1, 0x09, 0x10}, idr...), idr} {
		if out := delimitAfter(in); !bytes.Equal(out, append(append([]byte{}, idr...), aud...)) {
			t.Fatalf("% x -> % x", in, out)
		}
	}
}

// A viewer that leaves frees the tab's stream at once: the encoder is killed, not left to
// finish, the slot counts for another tab straight away, and a viewer that reconnects while the
// old capture is still stopping gets a fresh stream rather than frozen or stream_limit.
func TestLastViewerLeavingReleasesTheStreamAtOnce(t *testing.T) {
	g, tab, _, _, log := streamingMgr(t)
	g.maxStreams = 1
	p := StreamParams{FPS: 5, Width: 640, Kbps: 600}
	other := g.tab(t, tab.WorkspaceID, "https://example.org/")

	for round := 0; round < 3; round++ {
		v, err := g.Subscribe(context.Background(), tab.ID, p)
		if err != nil {
			t.Fatalf("round %d: reconnecting right after leaving: %v", round, err)
		}
		if _, err := v.next(context.Background()); err != nil {
			t.Fatal(err)
		}
		v.Close()
	}
	v, err := g.Subscribe(context.Background(), other.ID, p)
	if err != nil {
		t.Fatalf("a tab no one watches holds no stream slot: %v", err)
	}
	defer v.Close()
	eventually(t, "only the watched tab's encoder runs", func() bool {
		running := 0
		for _, pid := range starts(log) {
			if alive(pid) {
				running++
			}
		}
		return running == 1
	})
	if s := g.streamOf(tab.ID); s != nil {
		t.Fatal("the left tab's stream is gone")
	}
}

func TestCursorAndFrameMetaArePublishedOnTheEventStream(t *testing.T) {
	g, tab, f, tg, _ := streamingMgr(t)
	v, err := g.Subscribe(context.Background(), tab.ID, StreamParams{FPS: 5, Width: 640, Kbps: 600})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	metas := func() (out []TabMetaEvent) {
		g.sink.mu.Lock()
		defer g.sink.mu.Unlock()
		for _, e := range g.sink.events {
			if m, ok := e.(TabMetaEvent); ok {
				out = append(out, m)
			}
		}
		return
	}
	eventually(t, "meta on join", func() bool { return len(metas()) > 0 })
	f.event(tg.sid, "Runtime.bindingCalled", map[string]any{"name": metaBinding, "payload": "pointer"})
	f.event(tg.sid, "Runtime.bindingCalled", map[string]any{"name": "pageOwned", "payload": "crosshair"})
	if _, err := g.Input(context.Background(), tab.ID, []InputEvent{{T: InputKeyUp, Seq: 42, Key: "a"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "cursor, scroll and ack in the meta", func() bool {
		ms := metas()
		last := ms[len(ms)-1]
		return last.Cursor == "pointer" && last.AckSeq == 42 && last.ScrollY == 40 && last.Tab == tab.ID && last.Type == EventTabMeta
	})
	for _, m := range metas() {
		if m.Cursor == "crosshair" {
			t.Fatal("only the isolated-world binding may report the cursor")
		}
	}
}

func TestMetaThrottleCoalescesToTheLatest(t *testing.T) {
	var mu sync.Mutex
	var got []int64
	th := newMetaThrottle(40*time.Millisecond, func(ev TabMetaEvent) { mu.Lock(); got = append(got, ev.AckSeq); mu.Unlock() })
	defer th.close()
	for i := int64(1); i <= 5; i++ {
		th.send(TabMetaEvent{AckSeq: i})
	}
	eventually(t, "the first at once and the latest after the interval", func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 2 })
	mu.Lock()
	defer mu.Unlock()
	if got[0] != 1 || got[1] != 5 {
		t.Fatalf("%v", got)
	}
}

type maskRecorder struct {
	fail bool
}

func (m maskRecorder) Mask(_ context.Context, tab string, jpg []byte) ([]byte, error) {
	if m.fail {
		return nil, errors.New("masking failed")
	}
	return append([]byte("masked:"), jpg...), nil
}

func TestSnapshotsPassThroughTheMaskerAndAFailedMaskStoresNothing(t *testing.T) {
	g, tab, _, _ := liveFake(t)
	g.masker = maskRecorder{}
	frozen, err := g.Freeze(context.Background(), tab.ID)
	if err != nil || frozen.SnapshotVersion != 1 {
		t.Fatalf("%+v %v", frozen, err)
	}
	if img, _, err := g.Snapshot(tab.ID); err != nil || !bytes.HasPrefix(img, []byte("masked:")) {
		t.Fatalf("%q %v", img, err)
	}
	g2, tab2, _, _ := liveFake(t)
	g2.masker = maskRecorder{fail: true}
	frozen, err = g2.Freeze(context.Background(), tab2.ID)
	if err != nil || frozen.SnapshotVersion != 0 {
		t.Fatalf("an unmasked picture must never be stored: %+v %v", frozen, err)
	}
	img, err := g.LiveSnapshot(context.Background(), tab.ID)
	var e Error
	if !errors.As(err, &e) || e.Code != CodeFrozen || img != nil {
		t.Fatalf("%v", err)
	}
}

func testJPEGFilled(t *testing.T, w, h int, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = r, g, b, 255
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCrashedTabKeepsAndServesItsLastStreamedFrame(t *testing.T) {
	for name, crash := range map[string]func(g *mgr, f *fakeChromium, tg *fakeTarget){
		"renderer": func(g *mgr, f *fakeChromium, tg *fakeTarget) {
			f.event("", "Target.targetCrashed", map[string]any{"targetId": tg.id, "status": "oom"})
		},
		"browser": func(g *mgr, f *fakeChromium, tg *fakeTarget) { f.kill() },
	} {
		t.Run(name, func(t *testing.T) {
			g, tab, f, tg, _ := streamingMgr(t)
			last := testJPEGFilled(t, 64, 48, 200, 30, 30)
			f.mu.Lock()
			f.frameJPEG = last
			f.mu.Unlock()
			v, err := g.Subscribe(context.Background(), tab.ID, StreamParams{FPS: 10, Width: 640, Kbps: 600})
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			if _, err := v.next(context.Background()); err != nil {
				t.Fatal(err)
			}
			eventually(t, "a frame arrived", func() bool { return g.streamOf(tab.ID).cap.Last() != nil })
			before := g.get(t, tab.ID).SnapshotVersion
			crash(g, f, tg)
			eventually(t, "crashed", func() bool { return g.get(t, tab.ID).State == TabCrashed })
			if d := g.get(t, tab.ID); d.SnapshotVersion != before+1 {
				t.Fatalf("snapshot version %d, want %d", d.SnapshotVersion, before+1)
			}
			img, version, err := g.Snapshot(tab.ID)
			if err != nil || !bytes.Equal(img, last) || version != before+1 {
				t.Fatalf("snapshot of a crashed tab: %d bytes, version %d, %v", len(img), version, err)
			}
		})
	}
}

func TestCrashedTabThatWasNotStreamedKeepsItsEarlierSnapshot(t *testing.T) {
	g, tab, _, _ := liveFake(t)
	if _, err := g.Freeze(context.Background(), tab.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Wake(context.Background(), tab.ID); err != nil {
		t.Fatal(err)
	}
	_, target, _ := g.Target(tab.ID)
	g.chromium(tab.WorkspaceID).event("", "Target.targetCrashed", map[string]any{"targetId": target, "status": "process_exit"})
	eventually(t, "crashed", func() bool { return g.get(t, tab.ID).State == TabCrashed })
	if _, version, err := g.Snapshot(tab.ID); err != nil || version != 1 {
		t.Fatalf("the snapshot from the freeze stays: %d %v", version, err)
	}
}

func lastMetrics(f *fakeChromium) map[string]any {
	calls := f.called("Emulation.setDeviceMetricsOverride")
	var p map[string]any
	_ = json.Unmarshal(calls[len(calls)-1].Params, &p)
	return p
}

func TestOpeningAViewIsUseOfTheTabButWatchingIsNot(t *testing.T) {
	g, tab, _, _, _ := streamingMgr(t)
	used := g.get(t, tab.ID).LastUsedAt
	g.clock.advance(10 * time.Minute)
	v, err := g.Subscribe(context.Background(), tab.ID, StreamParams{FPS: 5, Width: 320, Kbps: 300})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	opened := g.get(t, tab.ID).LastUsedAt
	if !opened.Equal(used.Add(10 * time.Minute)) {
		t.Fatalf("opening a view restarts the clock: used %s, after open %s", used, opened)
	}
	g.clock.advance(10 * time.Minute)
	if _, err := v.next(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !g.get(t, tab.ID).LastUsedAt.Equal(opened) {
		t.Fatal("frames reaching a viewer are not use")
	}
}
