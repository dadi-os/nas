package web

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const defaultIconSource = "https://icons.example/favicon.ico"

func (g *mgr) iconState(t *testing.T, id string) string {
	t.Helper()
	return g.get(t, id).FaviconURL
}

func (g *mgr) navigateTo(t *testing.T, tab, url string) {
	t.Helper()
	if err := g.Navigate(context.Background(), tab, TabNavigate{URL: url}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "navigated", func() bool { d := g.get(t, tab); return d.URL == url && !d.Loading })
}

type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func captureLogs(t *testing.T) *logCapture {
	t.Helper()
	c := &logCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(c, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

func TestFaviconIsFetchedOnTheBoxAndServedWithItsETag(t *testing.T) {
	a := newAPI(t)
	ws := a.h.workspace(t, "W")
	tab := a.h.tab(t, ws.ID, "https://a.example/")
	want := faviconPath(tab.ID, iconKey(defaultIconSource))
	eventually(t, "favicon url", func() bool { return a.h.iconState(t, tab.ID) == want })
	if loads := a.h.chromium(ws.ID).loads(); len(loads) != 1 || loads[0] != defaultIconSource {
		t.Fatalf("loads %v: the box fetches the icon once, through the tab's session", loads)
	}
	eventually(t, "tab_state carries the path", func() bool {
		for _, ev := range a.h.sink.tabStates() {
			if ev.FaviconURL == want {
				return true
			}
		}
		return false
	})

	rec := a.call("GET", want, "", nil)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), tinyPNG) {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	etag := rec.Header().Get("ETag")
	if etag == "" || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers %v", rec.Header())
	}
	req := httptest.NewRequest("GET", want, nil)
	req.Header.Set("If-None-Match", etag)
	cached := httptest.NewRecorder()
	a.mux.ServeHTTP(cached, req)
	if cached.Code != http.StatusNotModified || cached.Body.Len() != 0 {
		t.Fatalf("revalidation: %d", cached.Code)
	}
	if rec := a.call("GET", "/web/tabs/"+tab.ID+"/favicon", "", nil); rec.Code != 200 || rec.Header().Get("Cache-Control") == rec.Header().Get("X-Never") || strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("without v the answer must be revalidated: %d %v", rec.Code, rec.Header())
	}
}

func TestFaviconNotFoundHasAStableCode(t *testing.T) {
	a := newAPI(t)
	ws := a.h.workspace(t, "W")
	tab, err := a.h.store.CreateTab(ws.ID, TabCreate{URL: "https://a.example/"})
	if err != nil {
		t.Fatal(err)
	}
	a.expectError("GET", "/web/tabs/"+tab.ID+"/favicon", "", 404, CodeFaviconNotFound)
	a.expectError("GET", "/web/tabs/t-00000000/favicon", "", 404, CodeNotFound)
	a.expectError("GET", "/web/tabs/"+tab.ID+"/favicon?v=0123456789abcdef", "", 404, CodeFaviconNotFound)
	a.expectError("GET", "/web/tabs/"+tab.ID+"/favicon?v=../etc", "", 400, CodeInvalidRequest)
}

func TestFaviconFallsBackToTheOriginsFaviconIcoOnlyOnceLoaded(t *testing.T) {
	cases := []struct {
		page, declared  string
		probed, loading bool
		want            string
	}{
		{"https://a.example/x", "https://cdn.example/i.png", true, false, "https://cdn.example/i.png"},
		{"https://a.example/x", "https://cdn.example/i.png", true, true, "https://cdn.example/i.png"},
		{"https://a.example:8443/x?q=1", "", true, false, "https://a.example:8443/favicon.ico"},
		{"https://a.example/x", "", true, true, ""},
		{"https://a.example/x", "", false, false, ""},
		{"https://a.example/x", "https://cdn.example/i.png", false, false, ""},
		{"about:blank", "", true, false, ""},
		{"chrome-error://chromewebdata/", "", true, false, ""},
		{"", "https://cdn.example/i.png", true, false, ""},
	}
	for _, c := range cases {
		if got := iconSource(c.page, c.declared, c.probed, c.loading); got != c.want {
			t.Errorf("iconSource(%q, %q, %v, %v) = %q, want %q", c.page, c.declared, c.probed, c.loading, got, c.want)
		}
	}
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	f := g.chromium(ws.ID)
	eventually(t, "first icon", func() bool { return g.iconState(t, tab.ID) != "" })
	f.mu.Lock()
	f.noDeclaredIcon = true
	f.iconBytes["https://b.example/favicon.ico"] = tinyPNG
	f.mu.Unlock()
	g.navigateTo(t, tab.ID, "https://b.example/")
	want := faviconPath(tab.ID, iconKey("https://b.example/favicon.ico"))
	eventually(t, "origin icon", func() bool { return g.iconState(t, tab.ID) == want })
}

func TestFaviconTransientFailuresRetryWithBackoff(t *testing.T) {
	g := newMgr(t)
	ws := g.workspace(t, "W")
	first := g.tab(t, ws.ID, "https://a.example/")
	eventually(t, "first icon", func() bool { return g.iconState(t, first.ID) != "" })
	f := g.chromium(ws.ID)
	f.mu.Lock()
	f.iconNetErrors = 2
	f.declaredIcon = "https://icons.example/other.png"
	f.iconBytes["https://icons.example/other.png"] = tinyPNG
	f.mu.Unlock()
	g.navigateTo(t, first.ID, "https://b.example/")
	want := faviconPath(first.ID, iconKey("https://icons.example/other.png"))
	eventually(t, "icon after retries", func() bool { return g.iconState(t, first.ID) == want })
	if loads := f.loads(); len(loads) != 4 {
		t.Fatalf("loads %v, want the first icon and three attempts at the second", loads)
	}
}

func TestFaviconFailureIsLoggedAndClearsTheTabsIcon(t *testing.T) {
	logs := captureLogs(t)
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	eventually(t, "first icon", func() bool { return g.iconState(t, tab.ID) != "" })
	f := g.chromium(ws.ID)
	f.mu.Lock()
	f.iconNetErrors = 100
	f.declaredIcon = "https://icons.example/broken.png"
	before := len(f.iconLoads)
	f.mu.Unlock()
	g.navigateTo(t, tab.ID, "https://b.example/")
	eventually(t, "icon cleared", func() bool { return g.iconState(t, tab.ID) == "" })
	if n := len(f.loads()) - before; n != iconAttempts {
		t.Fatalf("%d attempts, want %d", n, iconAttempts)
	}
	eventually(t, "failure logged", func() bool { return strings.Contains(logs.String(), "code=web_favicon_failed") })
	f.mu.Lock()
	f.iconNetErrors = 0
	f.mu.Unlock()
	g.navigateTo(t, tab.ID, "https://c.example/")
	g.navigateTo(t, tab.ID, "https://b.example/")
	time.Sleep(50 * time.Millisecond)
	if n := len(f.loads()) - before; n != iconAttempts || g.iconState(t, tab.ID) != "" {
		t.Fatalf("a failed icon is not retried at once: %d loads", n)
	}
}

func TestFaviconPermanentFailuresAreNotRetried(t *testing.T) {
	cases := map[string]func(f *fakeChromium){
		"status": func(f *fakeChromium) {
			f.iconBytes["https://icons.example/x.png"] = tinyPNG
			f.iconStatus["https://icons.example/x.png"] = 403
		},
		"missing":      func(f *fakeChromium) {},
		"not an image": func(f *fakeChromium) { f.iconBytes["https://icons.example/x.png"] = []byte("<html>hello</html>") },
		"too large": func(f *fakeChromium) {
			f.iconBytes["https://icons.example/x.png"] = append(append([]byte{}, tinyPNG...), make([]byte, maxIconBytes)...)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			g := newMgr(t)
			ws := g.workspace(t, "W")
			tab := g.tab(t, ws.ID, "https://a.example/")
			eventually(t, "first icon", func() bool { return g.iconState(t, tab.ID) != "" })
			f := g.chromium(ws.ID)
			f.mu.Lock()
			f.declaredIcon = "https://icons.example/x.png"
			setup(f)
			before := len(f.iconLoads)
			f.mu.Unlock()
			g.navigateTo(t, tab.ID, "https://b.example/")
			eventually(t, "icon cleared", func() bool { return g.iconState(t, tab.ID) == "" })
			if n := len(f.loads()) - before; n > 1 {
				t.Fatalf("%d loads of an icon that cannot be had", n)
			}
		})
	}
}

func TestFaviconAtAPrivateAddressIsNotFetchedUnlessTheTabIsThere(t *testing.T) {
	logs := captureLogs(t)
	g := newMgr(t)
	ws := g.workspace(t, "W")
	tab := g.tab(t, ws.ID, "https://a.example/")
	eventually(t, "first icon", func() bool { return g.iconState(t, tab.ID) != "" })
	f := g.chromium(ws.ID)
	f.mu.Lock()
	f.declaredIcon = "http://192.168.1.10/icon.png"
	f.iconBytes["http://192.168.1.10/icon.png"] = tinyPNG
	before := len(f.iconLoads)
	f.mu.Unlock()
	g.navigateTo(t, tab.ID, "https://b.example/")
	eventually(t, "blocked", func() bool { return strings.Contains(logs.String(), "code=web_favicon_blocked") })
	if len(f.loads()) != before || g.iconState(t, tab.ID) != "" {
		t.Fatal("a private icon address must not be fetched")
	}
	f.mu.Lock()
	f.declaredIcon = "http://192.168.1.10/icon.png"
	f.mu.Unlock()
	g.navigateTo(t, tab.ID, "http://192.168.1.10/home")
	want := faviconPath(tab.ID, iconKey("http://192.168.1.10/icon.png"))
	eventually(t, "own address allowed", func() bool { return g.iconState(t, tab.ID) == want })
}

func TestIconHostPolicy(t *testing.T) {
	g := newMgr(t)
	g.iconResolve = func(_ context.Context, host string) ([]net.IP, error) {
		if host == "internal.example" {
			return []net.IP{net.ParseIP("10.1.2.3")}, nil
		}
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	cases := []struct {
		source, page string
		blocked      bool
	}{
		{"https://cdn.example/i.png", "https://a.example/", false},
		{"https://internal.example/i.png", "https://a.example/", true},
		{"https://internal.example/i.png", "https://internal.example/page", false},
		{"http://127.0.0.1:8080/i.png", "https://a.example/", true},
		{"http://[::1]/i.png", "https://a.example/", true},
		{"http://100.101.102.103/i.png", "https://a.example/", true},
		{"http://169.254.169.254/latest", "https://a.example/", true},
		{"http://[::ffff:10.0.0.1]/i.png", "https://a.example/", true},
		{"http://8.8.8.8/i.png", "https://a.example/", false},
	}
	for _, c := range cases {
		err := g.allowIconHost(context.Background(), c.source, c.page)
		if (err != nil) != c.blocked {
			t.Errorf("%s from %s: %v", c.source, c.page, err)
		}
	}
}

func TestFaviconIsCachedPerIconAndFrozenTabsKeepIt(t *testing.T) {
	a := newAPI(t)
	ws := a.h.workspace(t, "W")
	one := a.h.tab(t, ws.ID, "https://a.example/")
	want := faviconPath(one.ID, iconKey(defaultIconSource))
	eventually(t, "icon", func() bool { return a.h.iconState(t, one.ID) == want })
	two := a.h.tab(t, ws.ID, "https://a.example/other")
	eventually(t, "second icon", func() bool { return a.h.iconState(t, two.ID) != "" })
	if loads := a.h.chromium(ws.ID).loads(); len(loads) != 1 {
		t.Fatalf("loads %v: the same icon is fetched once", loads)
	}
	if _, err := a.h.Freeze(context.Background(), one.ID); err != nil {
		t.Fatal(err)
	}
	if got := a.h.iconState(t, one.ID); got != want {
		t.Fatalf("a frozen tab keeps its icon: %q", got)
	}
	if rec := a.call("GET", want, "", nil); rec.Code != 200 {
		t.Fatalf("frozen tab icon: %d", rec.Code)
	}
	if _, err := a.h.Wake(context.Background(), one.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := a.h.iconState(t, one.ID); got != want || len(a.h.chromium(ws.ID).loads()) != 1 {
		t.Fatalf("waking re-fetched or lost the icon: %q", got)
	}
}

func TestMovedFavoriteTabStillServesItsIcon(t *testing.T) {
	a := newAPI(t)
	one, two := a.h.workspace(t, "one"), a.h.workspace(t, "two")
	tab := a.h.tab(t, one.ID, "https://a.example/")
	eventually(t, "icon", func() bool { return a.h.iconState(t, tab.ID) != "" })
	var patched TabPatched
	if rec := a.call("PATCH", "/web/tabs/"+tab.ID, `{"workspace_id":"`+two.ID+`","favorite":true}`, &patched); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := a.call("GET", patched.Tab.FaviconURL, "", nil); rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), tinyPNG) {
		t.Fatalf("moved tab icon %q: %d", patched.Tab.FaviconURL, rec.Code)
	}
}

func TestIconCacheEvictsTheLeastRecentlyUsed(t *testing.T) {
	c := &iconCache{dir: t.TempDir(), max: int64(3 * len(tinyPNG))}
	for _, key := range []string{"aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", "cccccccccccccccc"} {
		if err := c.put(key, "image/png", tinyPNG); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, _, ok := c.get("aaaaaaaaaaaaaaaa"); !ok {
		t.Fatal("a was just written")
	}
	time.Sleep(5 * time.Millisecond)
	if err := c.put("dddddddddddddddd", "image/png", tinyPNG); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.get("bbbbbbbbbbbbbbbb"); ok {
		t.Fatal("b is the least recently used and must be evicted")
	}
	for _, key := range []string{"aaaaaaaaaaaaaaaa", "cccccccccccccccc", "dddddddddddddddd"} {
		if _, _, ok := c.get(key); !ok {
			t.Fatalf("%s must stay", key)
		}
	}
}

func TestSniffIcon(t *testing.T) {
	ico := []byte{0, 0, 1, 0, 1, 0, 16, 16, 0, 0, 1, 0, 32, 0, 40, 0, 0, 0, 22, 0, 0, 0}
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"png", tinyPNG, "image/png"},
		{"ico", ico, "image/x-icon"},
		{"jpeg", []byte{0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 'J', 'F', 'I', 'F', 0}, "image/jpeg"},
		{"svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), "image/svg+xml"},
		{"svg with prolog", []byte("<?xml version=\"1.0\"?>\n<svg></svg>"), "image/svg+xml"},
		{"html", []byte("<!doctype html><html></html>"), ""},
		{"gif", []byte("GIF89a\x01\x00\x01\x00"), ""},
		{"empty", nil, ""},
	}
	for _, c := range cases {
		got, err := sniffIcon(c.data)
		if got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%s: %q %v", c.name, got, err)
		}
	}
}

func TestDataURLIcons(t *testing.T) {
	data, err := decodeDataURL("image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==")
	if err != nil || !bytes.Equal(data, tinyPNG) {
		t.Fatalf("%v", err)
	}
	if svg, err := decodeDataURL("image/svg+xml,%3Csvg%3E%3C/svg%3E"); err != nil || string(svg) != "<svg></svg>" {
		t.Fatalf("%q %v", svg, err)
	}
	if _, err := decodeDataURL("garbage"); err == nil {
		t.Fatal("malformed data url")
	}
}
