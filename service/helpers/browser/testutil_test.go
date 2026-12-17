package browser

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/web"
)

// chromiumBin is the Chromium to drive: CHROMIUM_BIN, or the first of the usual names on
// PATH. A test that needs a browser skips, saying so, when there is none.
func chromiumBin(t *testing.T) string {
	t.Helper()
	if bin := strings.TrimSpace(os.Getenv("CHROMIUM_BIN")); bin != "" {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("CHROMIUM_BIN %q is not runnable: %v", bin, err)
		}
		return bin
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	t.Skip("SKIPPED: no Chromium on PATH and CHROMIUM_BIN unset; the browser regression tests did not run (CI must run them)")
	return ""
}

type unlimitedMemory struct{}

func (unlimitedMemory) Read() (web.MemoryUsage, error) { return web.MemoryUsage{Unlimited: true}, nil }

type quietSink struct{}

func (quietSink) TreeChanged(int64, time.Time) {}
func (quietSink) Publish(any)                  {}

// harness is a real browser tree on a headless Chromium: a store, a supervisor and a manager.
type harness struct {
	m         *web.Manager
	store     *web.Store
	dir       string
	home      string
	downloads string
	ws        string
	profiles  web.Profiles
}

// newTree is a browser tree over the Chromium at bin; nothing starts until a tab opens. Its
// Chromium is stopped and its folder removed at cleanup.
func newTree(t *testing.T, bin string) *harness {
	t.Helper()
	dir := t.TempDir()
	home := t.TempDir()
	sup, err := web.NewSupervisor(web.ProcessConfig{Bin: bin, WebDir: dir, NoSandbox: os.Getenv("CHROMIUM_NO_SANDBOX") != "", ExtraArgs: []string{"--use-mock-keychain"}})
	if err != nil {
		t.Fatal(err)
	}
	profiles := filepath.Join(dir, "profiles")
	store, err := web.Open(web.Options{Dir: dir, Profiles: web.NewDirProfiles(profiles), Sink: quietSink{}, Now: time.Now, TabStateInterval: time.Millisecond, FlushDelay: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	downloads := filepath.Join(home, helpers.DownloadsDir)
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := web.NewManager(web.ManagerConfig{Store: store, Processes: sup, Memory: unlimitedMemory{}, Sink: quietSink{},
		DownloadsDir: downloads, SnapshotDir: filepath.Join(dir, "snapshots"), FaviconDir: filepath.Join(dir, "favicons"), ResolveFile: func(p string) (string, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		m.Shutdown(context.Background())
		sup.KillLeftovers(profiles)
		_ = store.Close()
	})
	return &harness{m: m, store: store, dir: dir, home: home, downloads: downloads, profiles: web.NewDirProfiles(profiles)}
}

// newHarness is a browser tree on the real Chromium, with one workspace.
func newHarness(t *testing.T) *harness {
	t.Helper()
	h := newTree(t, chromiumBin(t))
	created, err := h.m.CreateWorkspace(context.Background(), web.WorkspaceCreate{Name: "tests"})
	if err != nil {
		t.Fatal(err)
	}
	h.ws = created.Workspace.ID
	return h
}

// browser opens a browser on a new blank agent tab in the harness's workspace; it is closed at cleanup.
func (h *harness) browser(t *testing.T, label string) *Browser {
	t.Helper()
	tab, err := h.m.CreateTabBy(context.Background(), h.ws, web.TabCreate{URL: "about:blank"}, "agent:agent-a")
	if err != nil {
		t.Fatal(err)
	}
	b := Open(h.m, tab.ID, h.downloads)
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// newBrowser starts a browser tree and opens a task's browser in it; downloads land in the
// returned directory.
func newBrowser(t *testing.T) (*Browser, string) {
	t.Helper()
	h := newHarness(t)
	return h.browser(t, "task/browser/test"), h.downloads
}

// testCtx is a context that ends with the test or after two minutes.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// serve starts a server of fixture pages by path.
func serve(t *testing.T, pages map[string]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for path, body := range pages {
		body := body
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(body))
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// openPage opens url in the browser's front tab and waits for it to load.
func openPage(t *testing.T, ctx context.Context, b *Browser, url string) *Tab {
	t.Helper()
	tab, err := b.Tab(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := tab.Navigate(ctx, url, "load"); err != nil || d != nil {
		t.Fatalf("navigate %s: %v %v", url, d, err)
	}
	return tab
}

var refPattern = regexp.MustCompile(`\[(e\d+)\]`)

// refOn is the ref on the first outline line containing every one of the fragments.
func refOn(t *testing.T, outline string, fragments ...string) string {
	t.Helper()
	for _, line := range strings.Split(outline, "\n") {
		ok := true
		for _, f := range fragments {
			ok = ok && strings.Contains(line, f)
		}
		if m := refPattern.FindStringSubmatch(line); ok && m != nil {
			return m[1]
		}
	}
	t.Fatalf("no outline line with %q in:\n%s", fragments, outline)
	return ""
}

// jsIn evaluates expression in the main frame, or in the frame whose URL ends with frameSuffix
// when that is not empty, and returns its value.
func jsIn(t *testing.T, ctx context.Context, tab *Tab, frameSuffix, expression string) any {
	t.Helper()
	frames, err := tab.framesInOrder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range frames {
		if frameSuffix == "" && f.id == tab.main || frameSuffix != "" && strings.HasSuffix(f.url, frameSuffix) {
			var out any
			if err := tab.eval(ctx, f, expression, &out); err != nil {
				t.Fatalf("eval %s: %v", expression, err)
			}
			return out
		}
	}
	t.Fatalf("no frame ending in %q", frameSuffix)
	return nil
}

// newPasskey makes a passkey for localhost the way Chaavi hands one out.
func newPasskey(t *testing.T) Passkey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return Passkey{
		CredentialID: base64.StdEncoding.EncodeToString(id), RPID: "localhost", PrivateKey: base64.StdEncoding.EncodeToString(der),
		UserHandle: base64.StdEncoding.EncodeToString([]byte("user")), SignCount: 1, Resident: true,
	}
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// captureLogs sends slog output to the returned buffer until the test ends.
func captureLogs(t *testing.T) *logBuffer {
	t.Helper()
	l := &logBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return l
}
