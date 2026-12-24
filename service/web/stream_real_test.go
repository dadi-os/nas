package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const realClickPage = `<!doctype html><title>click</title><body style="margin:0;background:#fff"><div style="width:100vw;height:100vh;cursor:pointer"></div>
<script>let n=0;document.addEventListener('mousedown',()=>{n++;document.title='click '+n;document.body.style.background=n%2?'#f00':'#00f'})</script>`

const realFilePage = `<!doctype html><title>files</title><body style="margin:0"><input id=f type=file accept=".txt,image/png" style="position:absolute;left:0;top:0;width:300px;height:300px;font-size:60px">`

func countProcesses(pattern string) int {
	out, _ := exec.Command("pgrep", "-f", "--", pattern).Output()
	return len(strings.Fields(string(out)))
}

// classify names the dominant colour of one 8x8 rgb24 frame.
func classify(px []byte) string {
	var r, g, b int
	for i := 0; i+2 < len(px); i += 3 {
		r, g, b = r+int(px[i]), g+int(px[i+1]), b+int(px[i+2])
	}
	n := len(px) / 3
	r, g, b = r/n, g/n, b/n
	switch {
	case r > 200 && g < 70 && b < 70:
		return "red"
	case b > 200 && r < 70 && g < 70:
		return "blue"
	case r > 200 && g > 200 && b > 200:
		return "white"
	}
	return fmt.Sprintf("other(%d,%d,%d)", r, g, b)
}

// TestRealStreamAndInput drives a real Chromium and a real ffmpeg: a page that repaints on a
// click must show the change in the H.264 stream after an input, the stream must tear its
// ffmpeg down, and the prompts for authentication and files must reach the page. The server-side
// stage timings of every click are logged.
func TestRealStreamAndInput(t *testing.T) {
	bin := strings.TrimSpace(os.Getenv("CHROMIUM_BIN"))
	if bin == "" {
		t.Skip("SKIPPED: CHROMIUM_BIN is unset; the real stream test did not run")
	}
	encoder, err := SelectEncoder(context.Background(), Encoders, FFmpegProbe("ffmpeg"))
	if err != nil {
		t.Skipf("SKIPPED: no ffmpeg encoder opens here: %v", err)
	}
	t.Logf("encoder: %s", encoder.Name)
	baseline := countProcesses("-f mpjpeg")

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth":
			if u, p, ok := r.BasicAuth(); !ok || u != "ada" || p != "lovelace" {
				w.Header().Set("WWW-Authenticate", `Basic realm="vault"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `<!doctype html><title>authed</title>ok`)
		case "/files":
			fmt.Fprint(w, realFilePage)
		default:
			fmt.Fprint(w, realClickPage)
		}
	}))
	defer site.Close()

	dir, err := os.MkdirTemp("", "web-stream-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	upload := filepath.Join(dir, "upload.txt")
	if err := os.WriteFile(upload, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	var stagesMu sync.Mutex
	var stages []StageTimings
	m, err := NewManager(ManagerConfig{Store: store, Processes: sup, Memory: bigMemory{}, Sink: sink,
		DownloadsDir: filepath.Join(dir, "dl"), SnapshotDir: filepath.Join(dir, "snap"), FaviconDir: filepath.Join(dir, "fav"), ResolveFile: func(p string) (string, error) { return p, nil },
		Encoder: encoder, Stages: func(s StageTimings) { stagesMu.Lock(); stages = append(stages, s); stagesMu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		m.Shutdown(context.Background())
		sup.KillLeftovers(profiles)
		_ = store.Close()
	}()
	mux := http.NewServeMux()
	Register(mux, m, testWriteError, testWriteJSON)
	api := httptest.NewServer(mux)
	defer api.Close()
	g := &mgr{Manager: m, store: store, sink: sink}

	created, err := m.CreateWorkspace(context.Background(), WorkspaceCreate{Name: "stream", URL: site.URL + "/click"})
	if err != nil {
		t.Fatal(err)
	}
	tab := created.Tab.ID
	waitReal(t, "page loaded", func() bool { d, _ := m.Tab(tab); return d.Title == "click" && !d.Loading })
	do := func(method, path, body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, api.URL+path, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if v := evalString(t, g, tab, "window.innerWidth+'x'+window.innerHeight"); v != "1920x1080" {
		t.Fatalf("every tab renders at the browser default size: %s", v)
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var recMu sync.Mutex
	var recorded bytes.Buffer
	var firstByte time.Time
	started := time.Now()
	streamDone := make(chan struct{})
	req, _ := http.NewRequestWithContext(ctx, "GET", api.URL+"/web/tabs/"+tab+"/stream?fps=15&width=320&kbps=800", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "video/h264" {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream: %d %s", resp.StatusCode, b)
	}
	go func() {
		defer close(streamDone)
		buf := make([]byte, 32<<10)
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				recMu.Lock()
				if firstByte.IsZero() {
					firstByte = time.Now()
				}
				recorded.Write(buf[:n])
				recMu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	recorded0 := func() int { recMu.Lock(); defer recMu.Unlock(); return recorded.Len() }
	waitReal(t, "stream bytes", func() bool { return recorded0() > 0 })
	recMu.Lock()
	t.Logf("stream request to first byte: %v", firstByte.Sub(started))
	recMu.Unlock()
	if n := countProcesses("-f mpjpeg") - baseline; n != 1 {
		t.Fatalf("%d ffmpeg processes for one streamed tab", n)
	}

	post := func(body string) {
		t.Helper()
		resp := do("POST", "/web/tabs/"+tab+"/input", body)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("input: %d %s", resp.StatusCode, raw)
		}
	}
	time.Sleep(1500 * time.Millisecond)
	post(`{"events":[{"t":"move","seq":1,"ts":1,"x":0.5,"y":0.5,"button":"none","buttons":0,"click_count":0,"delta_x":0,"delta_y":0,"modifiers":0}]}`)
	waitReal(t, "cursor meta", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for _, e := range sink.events {
			if mv, ok := e.(TabMetaEvent); ok && mv.Cursor == "pointer" {
				return true
			}
		}
		return false
	})
	seq := int64(10)
	const clicks = 8
	for i := 0; i < clicks; i++ {
		seq += 2
		post(fmt.Sprintf(`{"events":[{"t":"down","seq":%d,"ts":1,"x":0.5,"y":0.5,"button":"left","buttons":1,"click_count":1,"delta_x":0,"delta_y":0,"modifiers":0},`+
			`{"t":"up","seq":%d,"ts":2,"x":0.5,"y":0.5,"button":"left","buttons":0,"click_count":1,"delta_x":0,"delta_y":0,"modifiers":0}]}`, seq-1, seq))
		time.Sleep(900 * time.Millisecond)
	}
	waitReal(t, "title set by script reaches the tab", func() bool { d, _ := m.Tab(tab); return d.Title == fmt.Sprintf("click %d", clicks) })
	waitReal(t, "stage timings", func() bool { stagesMu.Lock(); defer stagesMu.Unlock(); return len(stages) >= clicks })
	stagesMu.Lock()
	var totals []time.Duration
	for i, s := range stages {
		t.Logf("click %d (%s seq %d): dispatched %v, frame %v, fed %v, encoded %v, first byte %v", i, s.Type, s.Seq, s.Dispatched, s.Frame, s.Fed, s.Encoded, s.FirstByte)
		totals = append(totals, s.FirstByte)
	}
	stagesMu.Unlock()
	sort.Slice(totals, func(i, j int) bool { return totals[i] < totals[j] })
	t.Logf("received to first byte: p50 %v, max %v over %d clicks", totals[len(totals)/2], totals[len(totals)-1], len(totals))

	stop()
	<-streamDone
	waitReal(t, "ffmpeg gone after disconnect", func() bool { return countProcesses("-f mpjpeg") == baseline })

	recMu.Lock()
	h264 := append([]byte{}, recorded.Bytes()...)
	recMu.Unlock()
	// Each picture ends with its delimiter, so a viewer sees it whole the moment it arrives: the stream starts with the first picture's parameter sets, and ends on a delimiter.
	if !bytes.HasPrefix(h264, []byte{0, 0, 0, 1, 0x67}) && !bytes.HasPrefix(h264, []byte{0, 0, 1, 0x67}) {
		t.Fatalf("stream does not begin with the first picture's parameter sets: % x", h264[:min(16, len(h264))])
	}
	dec := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-f", "h264", "-i", "-", "-vf", "scale=8:8", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	dec.Stdin = bytes.NewReader(h264)
	raw, err := dec.Output()
	if err != nil {
		t.Fatalf("decode the recorded stream: %v", err)
	}
	var seen []string
	for i := 0; i+192 <= len(raw); i += 192 {
		c := classify(raw[i : i+192])
		if len(seen) == 0 || seen[len(seen)-1] != c {
			seen = append(seen, c)
		}
	}
	t.Logf("colours in the decoded stream: %v", seen)
	want := []string{"white", "red", "blue"}
	at := 0
	for _, c := range seen {
		if at < len(want) && c == want[at] {
			at++
		}
	}
	if at != len(want) {
		t.Fatalf("stream did not show the page repaint after the clicks: %v", seen)
	}

	if err := m.Navigate(context.Background(), tab, TabNavigate{URL: site.URL + "/auth"}); err != nil {
		t.Fatal(err)
	}
	prompt := waitPrompt(t, sink, PromptAuth)
	var auth AuthPayload
	_ = json.Unmarshal(prompt.Payload, &auth)
	if auth.Realm != "vault" || auth.Scheme != "basic" || auth.Proxy {
		t.Fatalf("auth payload %+v", auth)
	}
	user, pass := "ada", "lovelace"
	if err := m.AnswerPrompt(context.Background(), tab, prompt.ID, PromptAnswer{Username: &user, Password: &pass}); err != nil {
		t.Fatal(err)
	}
	waitReal(t, "authenticated page", func() bool { d, _ := m.Tab(tab); return d.Title == "authed" })

	if err := m.Navigate(context.Background(), tab, TabNavigate{URL: site.URL + "/files"}); err != nil {
		t.Fatal(err)
	}
	waitReal(t, "files page", func() bool { d, _ := m.Tab(tab); return d.Title == "files" && !d.Loading })
	if _, err := m.Input(context.Background(), tab, []InputEvent{
		{T: InputDown, Seq: 1, X: 0.1, Y: 0.1, Button: "left", Buttons: 1, ClickCount: 1},
		{T: InputUp, Seq: 2, X: 0.1, Y: 0.1, Button: "left", ClickCount: 1}}); err != nil {
		t.Fatal(err)
	}
	chooser := waitPrompt(t, sink, PromptFileChooser)
	var fc FileChooserPayload
	_ = json.Unmarshal(chooser.Payload, &fc)
	if fc.Multiple || strings.Join(fc.Accept, ",") != ".txt,image/png" {
		t.Fatalf("file chooser payload %+v", fc)
	}
	if err := m.AnswerPrompt(context.Background(), tab, chooser.ID, PromptAnswer{Paths: []string{upload}}); err != nil {
		t.Fatal(err)
	}
	if v := evalString(t, g, tab, "document.getElementById('f').files[0].name"); v != "upload.txt" {
		t.Fatalf("file not attached: %s", v)
	}

	if _, err := m.Freeze(context.Background(), tab); err != nil {
		t.Fatal(err)
	}
	if resp := do("GET", "/web/tabs/"+tab+"/stream", ""); resp.StatusCode != 409 {
		t.Fatalf("stream of a frozen tab: %d", resp.StatusCode)
	}
	if n := countProcesses("-f mpjpeg"); n != baseline {
		t.Fatalf("%d ffmpeg processes remain", n-baseline)
	}
}

func waitPrompt(t *testing.T, sink *recordingSink, kind string) Prompt {
	t.Helper()
	var found Prompt
	waitReal(t, kind+" prompt", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for i := len(sink.events) - 1; i >= 0; i-- {
			if p, ok := sink.events[i].(TabPromptEvent); ok && p.Prompt.Kind == kind {
				found = p.Prompt
				return true
			}
		}
		return false
	})
	return found
}
