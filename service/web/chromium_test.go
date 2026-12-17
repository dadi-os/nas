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
)

type bigMemory struct{}

func (bigMemory) Read() (MemoryUsage, error) { return MemoryUsage{Unlimited: true}, nil }

// waitReal is eventually with the time a cold Chromium on a busy laptop needs.
func waitReal(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(180 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func evalString(t *testing.T, g *mgr, tab, expr string) string {
	t.Helper()
	h, target, ok := g.Target(tab)
	if !ok {
		t.Fatalf("tab %s is not live", tab)
	}
	var out struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Call(ctx, target, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "userGesture": true}, &out); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(out.Result.Value)
}

// TestRealChromium drives the supervisor, hub and manager against the Chromium in CHROMIUM_BIN.
func TestRealChromium(t *testing.T) {
	bin := strings.TrimSpace(os.Getenv("CHROMIUM_BIN"))
	if bin == "" {
		t.Skip("SKIPPED: CHROMIUM_BIN is unset; the real-Chromium web test did not run")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fav.ico" {
			if c, err := r.Cookie("sid"); err != nil || c.Value != "ok" {
				http.Error(w, "the icon needs the session's cookie", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(tinyPNG)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "ok", Path: "/"})
		fmt.Fprintf(w, `<!doctype html><title>page %s</title><body style="height:4000px"><link rel="icon" href="/fav.ico">hello<div id="box" style="height:100px;overflow:auto"><div style="height:1000px"></div></div>`, r.URL.Path)
	}))
	defer site.Close()

	dir, err := os.MkdirTemp("", "web-real-")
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
	m, err := NewManager(ManagerConfig{Store: store, Processes: sup, Memory: bigMemory{}, Sink: sink,
		DownloadsDir: filepath.Join(dir, "dl"), SnapshotDir: filepath.Join(dir, "snap"), FaviconDir: filepath.Join(dir, "fav"), ResolveFile: func(p string) (string, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	g := &mgr{Manager: m, store: store, procs: nil, sink: sink}
	defer func() {
		m.Shutdown(context.Background())
		sup.KillLeftovers(profiles)
		_ = store.Close()
	}()
	ctx := context.Background()

	created, err := m.CreateWorkspace(ctx, WorkspaceCreate{Name: "real", URL: site.URL + "/one"})
	if err != nil {
		t.Fatal(err)
	}
	ws, tab := created.Workspace.ID, created.Tab.ID
	waitReal(t, "title", func() bool { d, _ := m.Tab(tab); return d.Title == "page /one" && !d.Loading && d.FaviconURL != "" })

	icon, err := m.Favicon(tab, "")
	if err != nil || !bytes.Equal(icon.Data, tinyPNG) || icon.ContentType != "image/png" {
		t.Fatalf("favicon fetched with the tab's session cookie: %+v %v", icon, err)
	}
	if want := faviconPath(tab, iconKey(site.URL+"/fav.ico")); created.Tab.ID != tab || func() string { d, _ := m.Tab(tab); return d.FaviconURL }() != want {
		t.Fatalf("favicon_url is not the box's relative path")
	}

	if ua := evalString(t, g, tab, "navigator.userAgent"); strings.Contains(ua, "Headless") {
		t.Fatalf("user agent leaks headless: %s", ua)
	}
	if v := evalString(t, g, tab, "matchMedia('(hover: hover)').matches && matchMedia('(pointer: fine)').matches"); v != "true" {
		t.Fatalf("hover/pointer media: %s", v)
	}
	if v := evalString(t, g, tab, "window.innerWidth+'x'+window.innerHeight"); v != "1920x1080" {
		t.Fatalf("viewport %s", v)
	}
	if v := evalString(t, g, tab, "JSON.stringify(navigator.userAgentData.brands)"); strings.Contains(v, "Headless") {
		t.Fatalf("brands %s", v)
	}
	evalString(t, g, tab, "document.cookie='keep=1; max-age=3600'")

	if err := m.Navigate(ctx, tab, TabNavigate{URL: site.URL + "/two"}); err != nil {
		t.Fatal(err)
	}
	waitReal(t, "back available", func() bool { d, _ := m.Tab(tab); return d.URL == site.URL+"/two" && d.CanBack && !d.Loading })

	evalString(t, g, tab, "window.scrollTo(0,321); document.getElementById('box').scrollTop = 77")
	evalString(t, g, tab, "window.open('/popup'); 1")
	waitReal(t, "popup tab", func() bool { return len(store.Tree().Tabs) == 2 })
	if p := store.Tree().Tabs[1]; p.OpenedBy != tab {
		t.Fatalf("popup %+v", p)
	}
	waitReal(t, "popup url", func() bool { return store.Tree().Tabs[1].URL == site.URL+"/popup" })
	popup := store.Tree().Tabs[1].ID

	if _, err := m.Freeze(ctx, popup); err != nil {
		t.Fatal(err)
	}
	frozen, err := m.Freeze(ctx, tab)
	if err != nil || frozen.SnapshotVersion != 1 {
		t.Fatalf("freeze %+v %v", frozen, err)
	}
	if img, _, err := m.Snapshot(tab); err != nil || len(img) < 4 || img[0] != 0xff || img[1] != 0xd8 {
		t.Fatalf("snapshot is not a jpeg: %v", err)
	}
	if len(sup.Running()) != 0 || len(findPIDs("--user-data-dir="+profiles+"/")) != 0 {
		t.Fatal("no Chromium may remain when the last live tab is frozen")
	}

	if _, err := m.Wake(ctx, tab); err != nil {
		t.Fatal(err)
	}
	waitReal(t, "woken page", func() bool { d, _ := m.Tab(tab); return d.URL == site.URL+"/two" && d.Title == "page /two" })
	if v := evalString(t, g, tab, "document.cookie"); !strings.Contains(v, "keep=1") {
		t.Fatalf("sign-ins live in the profile and must survive a stop: %q", v)
	}
	waitReal(t, "scroll restored", func() bool { return evalString(t, g, tab, "String(Math.round(window.scrollY))") == "321" })
	waitReal(t, "inner scroll restored", func() bool {
		return evalString(t, g, tab, "String(Math.round(document.getElementById('box').scrollTop))") == "77"
	})

	if err := exec.Command("pkill", "-9", "-f", "--", "--user-data-dir="+profiles+"/"+ws).Run(); err != nil {
		t.Fatal(err)
	}
	waitReal(t, "crash recorded", func() bool { d, _ := m.Tab(tab); return d.State == TabCrashed && d.CrashReason == "process_exit" })
	if _, err := m.Wake(ctx, tab); err != nil {
		t.Fatalf("wake after crash: %v", err)
	}

	if _, err := store.DeleteWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	if n := len(findPIDs("--user-data-dir=" + profiles + "/")); n != 0 {
		t.Fatalf("%d Chromium processes remain after deleting the workspace", n)
	}
	if _, err := os.Stat(filepath.Join(profiles, ws)); !os.IsNotExist(err) {
		t.Fatal("profile folder must be gone")
	}
}
