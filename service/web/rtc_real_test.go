package web

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/web/rtcprobe"
)

// TestRealRTCClickToPhoton runs a real Chromium and ffmpeg behind a pion client over loopback,
// for both paths: a click on a page that repaints must arrive as a changed picture, and the
// stage timings of twenty clicks are logged. It is the measurement tool's own test; the numbers
// are loopback and encoder cost only.
func TestRealRTCClickToPhoton(t *testing.T) {
	bin := strings.TrimSpace(os.Getenv("CHROMIUM_BIN"))
	if bin == "" {
		t.Skip("SKIPPED: CHROMIUM_BIN is unset; the real RTC test did not run")
	}
	encoder, err := SelectEncoder(context.Background(), Encoders, FFmpegProbe("ffmpeg"))
	if err != nil {
		t.Skipf("SKIPPED: no ffmpeg encoder opens here: %v", err)
	}
	t.Logf("encoder: %s", encoder.Name)
	baseline := countProcesses("-f mpjpeg")
	pageURL, stopPage, err := rtcprobe.ServePage("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stopPage()

	dir, err := os.MkdirTemp("", "web-rtc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sup, err := NewSupervisor(ProcessConfig{Bin: bin, WebDir: dir, NoSandbox: os.Getenv("CHROMIUM_NO_SANDBOX") != "", ExtraArgs: []string{"--use-mock-keychain"}})
	if err != nil {
		t.Fatal(err)
	}
	profiles := filepath.Join(dir, "profiles")
	sink := &recordingSink{}
	store, err := Open(Options{Dir: dir, Profiles: NewDirProfiles(profiles), Sink: sink, Now: time.Now, TabStateInterval: time.Millisecond, FlushDelay: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := NewRTCTransport(RTCConfig{UDPPort: freeUDPPort(t), Interfaces: []string{loopbackName(t)}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(ManagerConfig{Store: store, Processes: sup, Memory: bigMemory{}, Sink: sink,
		DownloadsDir: filepath.Join(dir, "dl"), SnapshotDir: filepath.Join(dir, "snap"), FaviconDir: filepath.Join(dir, "fav"), ResolveFile: func(p string) (string, error) { return p, nil },
		Encoder: encoder, RTC: tr})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		m.Shutdown(context.Background())
		_ = tr.Close()
		sup.KillLeftovers(profiles)
		_ = store.Close()
	}()
	mux := http.NewServeMux()
	Register(mux, m, testWriteError, testWriteJSON)
	api := httptest.NewServer(mux)
	defer api.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	for _, path := range []string{PathVideo, PathDataChannel} {
		rep, err := rtcprobe.Measure(ctx, rtcprobe.Config{
			Options: rtcprobe.Options{BaseURL: api.URL, Path: path, Loopback: true, KbpsMax: 2500, FpsMax: 30, WidthMax: 1280},
			URL:     pageURL, Clicks: 20, Interval: 600 * time.Millisecond,
		}, t.Logf)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		t.Logf("\n%s", rep.Table())
		if len(rep.Samples) < 15 {
			t.Fatalf("%s: only %d of 20 clicks produced a measured picture", path, len(rep.Samples))
		}
		if p50 := rtcprobe.Percentile(rep.Samples, func(s rtcprobe.Sample) float64 { return s.TotalMs }, .5); p50 > 1000 {
			t.Fatalf("%s: click to photon p50 %.0f ms", path, p50)
		}
		for _, s := range rep.Samples {
			if !(s.DispatchedMs > 0 && s.FedMs >= s.FrameMs && s.EncodedMs >= s.FedMs && s.OutMs >= s.EncodedMs && s.TotalMs > s.OutMs) {
				t.Fatalf("%s: stages out of order: %+v", path, s)
			}
		}
	}

	created, err := m.CreateWorkspace(ctx, WorkspaceCreate{Name: "photon", URL: pageURL})
	if err != nil {
		t.Fatal(err)
	}
	waitReal(t, "page loaded", func() bool { d, _ := m.Tab(created.Tab.ID); return d.Title == "click" && !d.Loading })
	c, err := rtcprobe.Dial(ctx, rtcprobe.Options{BaseURL: api.URL, Tab: created.Tab.ID, Path: PathVideo, Loopback: true, KbpsMax: 2500, WidthMax: 640})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	before := pictures(t, c, 3)
	for _, msg := range []map[string]any{
		c.Stamp(map[string]any{"t": "down", "x": 0.5, "y": 0.5, "button": "left", "buttons": 1, "click_count": 1}),
		c.Stamp(map[string]any{"t": "up", "x": 0.5, "y": 0.5, "button": "left", "click_count": 1}),
	} {
		if err := c.Send(msg); err != nil {
			t.Fatal(err)
		}
	}
	after := collectFor(c, time.Second)
	colors := decodedColors(t, append(before, after...))
	if len(colors) < 2 || colors[0] != "white" || colors[len(colors)-1] != "red" {
		t.Fatalf("the click must turn the page red in the stream: %v", colors)
	}
	_ = c.Close()
	if err := m.ForceClose(ctx, created.Tab.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "no ffmpeg left", func() bool { return countProcesses("-f mpjpeg") <= baseline })
}

func collectFor(c *rtcprobe.Client, d time.Duration) []rtcprobe.Picture {
	var out []rtcprobe.Picture
	end := time.After(d)
	for {
		select {
		case p := <-c.Pictures:
			out = append(out, p)
		case <-c.Metas:
		case <-end:
			return out
		}
	}
}

// decodedColors names the dominant colour of each decoded picture, collapsing repeats.
func decodedColors(t *testing.T, pics []rtcprobe.Picture) []string {
	t.Helper()
	var all []byte
	for _, p := range pics {
		all = append(all, p.Data...)
	}
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "h264", "-i", "-", "-vf", "scale=8:8", "-f", "rawvideo", "-pix_fmt", "rgb24", "-")
	cmd.Stdin = bytes.NewReader(all)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil || stderr.Len() > 0 {
		t.Fatalf("decode: %v %s", err, stderr.String())
	}
	var out []string
	for i := 0; i+192 <= len(raw); i += 192 {
		if c := classify(raw[i : i+192]); len(out) == 0 || out[len(out)-1] != c {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		t.Fatal(fmt.Sprintf("no frame decoded from %d pictures", len(pics)))
	}
	return out
}
