package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// wantBoxRoutes pins the routes open to a caller on the box. Opening another means changing this
// list too, with the reason it is safe as the agent account.
var wantBoxRoutes = []string{
	"DELETE /terminals/{id}",
	"DELETE /web/agent-workspaces/{agent_id}",
	"GET /caller",
	"GET /events",
	"GET /health",
	"GET /status",
	"GET /tasks",
	"GET /tasks/browser/tabs",
	"GET /tasks/{kind}/{id}",
	"GET /tasks/{kind}/{id}/log",
	"GET /terminals",
	"GET /terminals/{id}/capture",
	"GET /web/agent-workspaces",
	"POST /access/users",
	"POST /fs/edit",
	"POST /fs/glob",
	"POST /fs/grep",
	"POST /fs/read",
	"POST /fs/read_bytes",
	"POST /fs/upload",
	"POST /fs/write",
	"POST /tasks/{kind}",
	"POST /tasks/{kind}/{id}/interrupt",
	"POST /tasks/{kind}/{id}/steer",
	"POST /terminals",
	"POST /terminals/{id}/exec",
	"POST /terminals/{id}/interrupt",
	"POST /terminals/{id}/keys",
}

// ownerOnly are routes whose reach is the owner's or root's, named so the scan below cannot
// silently lose them: a terminal of the owner, files as him, accounts, keys, updates, mesh keys.
var ownerOnly = []string{
	"POST /code/hover",
	"GET /web/tabs/{id}/pty",
	"POST /web/tabs/{id}/input",
	"POST /web/tabs/{id}/rtc/offer",
	"GET /web/tabs/{id}/rtc/{session}",
	"DELETE /web/tabs/{id}/rtc/{session}",
	"PATCH /web/tabs/{id}",
	"POST /web/tabs/{id}/become",
	"POST /web/tabs/{id}/opened",
	"POST /web/workspaces/{id}/tabs",
	"POST /web/workspaces",
	"PATCH /web/tabs/{id}/local",
	"PUT /web/workspaces/{id}/sync",
	"GET /web/workspaces/{id}/sync",
	"DELETE /web/workspaces/{id}/sync",
	"GET /web/tree",
	"GET /fs/raw",
	"GET /fs/list",
	"POST /fs/mkdir",
	"POST /fs/move",
	"POST /fs/trash",
	"POST /fs/find",
	"GET /git/status",
	"GET /git/branches",
	"POST /git/switch",
	"GET /git/staging",
	"POST /git/stage",
	"POST /provision",
	"GET /clients",
	"GET /access",
	"DELETE /access/users/{username}",
	"GET /modules/{name}/env",
	"PUT /modules/{name}/env",
	"POST /modules/{name}/restart",
	"GET /modules/dwar/settings",
	"PUT /modules/dwar/settings",
	"GET /modules/chaavi/settings",
	"PUT /modules/chaavi/settings",
	"POST /stack/up",
	"POST /stack/down",
	"POST /pull_updates",
	"POST /headscale/publish",
	"POST /tasks/{kind}/{id}/halt",
	"GET /logs",
}

var routePattern = regexp.MustCompile(`mux\.HandleFunc\("([A-Z]+ /[^"]*)"`)

// registeredRoutes reads every route pattern out of the service's source, so a route added
// anywhere is put through the gate by the tests below without being listed by hand.
func registeredRoutes(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{}
	err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range routePattern.FindAllStringSubmatch(string(src), -1) {
			seen[m[1]] = true
		}
		if n := strings.Count(string(src), "mux.Handle("); n > 0 && p != "main.go" {
			t.Errorf("%s mounts a handler with mux.Handle, which this scan does not read", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	routes := make([]string, 0, len(seen))
	for r := range seen {
		routes = append(routes, r)
	}
	sort.Strings(routes)
	if len(routes) < 90 {
		t.Fatalf("only %d routes found in the source; the scan no longer matches how routes are registered", len(routes))
	}
	return routes
}

var pathValue = regexp.MustCompile(`\{[^}]+\}`)

// requestFor builds a request that matches route pattern on base.
func requestFor(t *testing.T, base, pattern string) *http.Request {
	t.Helper()
	method, path, _ := strings.Cut(pattern, " ")
	req, err := http.NewRequest(method, base+pathValue.ReplaceAllString(path, "x"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// The box's own addresses in these tests: loopback, its mesh addresses, its LAN and bridge ones.
var testBoxAddrs = []netip.Addr{
	netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1"),
	netip.MustParseAddr("100.64.0.1"), netip.MustParseAddr("fd7a:115c:a1e0::1"),
	netip.MustParseAddr("192.168.1.5"), netip.MustParseAddr("10.89.0.1"),
}

// gatedServer serves a stub handler (it answers as GET /caller does) for every registered route behind the real gate on the real
// listeners, mounted as main mounts them (the /web routes on their own mux under webRoot).
// It returns a client per listener and the routes.
func gatedServer(t *testing.T, enforce bool) (local, edge, admin *http.Client, base string, routes []string) {
	t.Helper()
	local, edge, admin, base, _, routes = gatedServerIn(t, enforce)
	return local, edge, admin, base, routes
}

// gatedServerIn is gatedServer, also returning the folder its sockets are in.
func gatedServerIn(t *testing.T, enforce bool) (local, edge, admin *http.Client, base, socketDir string, routes []string) {
	t.Helper()
	routes = registeredRoutes(t)
	outer, inner := http.NewServeMux(), http.NewServeMux()
	ok := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen-Caller", string(callerFrom(r.Context()).Kind))
		handleCaller(w, r)
	}
	for _, p := range routes {
		if _, path, _ := strings.Cut(p, " "); strings.HasPrefix(path, webRoot) {
			inner.HandleFunc(p, ok)
		} else {
			outer.HandleFunc(p, ok)
		}
	}
	outer.Handle(webRoot, inner)
	gate := newCallerGate(outer, enforce)
	gate.boxAddrs = func() ([]netip.Addr, error) { return testBoxAddrs, nil }

	dir, err := os.MkdirTemp("/tmp", "nas-gate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketDir = filepath.Join(dir, "nas")
	listeners, err := listenCallers("127.0.0.1:0", socketDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, l := range listeners {
			_ = l.ln.Close()
		}
	})
	go func() { _ = serveCallers(listeners, gate.wrap(outer)) }()

	unixClient := func(name string) *http.Client {
		return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(socketDir, name))
		}}}
	}
	for _, l := range listeners {
		if l.via == viaLocal {
			base = "http://" + l.ln.Addr().String()
		}
	}
	return &http.Client{}, unixClient(edgeSocketName), unixClient(adminSocketName), base, socketDir, routes
}

func status(t *testing.T, c *http.Client, req *http.Request) (int, string) {
	t.Helper()
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header.Get("X-Seen-Caller")
}

func TestBoxRoutesArePinned(t *testing.T) {
	got := append(append([]string{}, boxRoutes...), boxWebRoutes...)
	sort.Strings(got)
	if !slices.Equal(got, wantBoxRoutes) {
		t.Fatalf("routes open to the box changed:\n got %q\nwant %q", got, wantBoxRoutes)
	}
	routes := registeredRoutes(t)
	for _, p := range append(append([]string{}, wantBoxRoutes...), ownerOnly...) {
		if !slices.Contains(routes, p) {
			t.Errorf("%q is not a registered route any more", p)
		}
	}
	for _, p := range ownerOnly {
		if slices.Contains(wantBoxRoutes, p) {
			t.Errorf("%q must stay an owner route", p)
		}
	}
	for _, p := range boxWebRoutes {
		if !strings.HasPrefix(strings.SplitN(p, " ", 2)[1], webRoot) {
			t.Errorf("%q is not under %s", p, webRoot)
		}
	}
	// Nothing registered may sit under a box route's path more specifically than the route itself,
	// or the gate would open it too.
	for _, p := range routes {
		if _, path, _ := strings.Cut(p, " "); strings.HasPrefix(path, "/web/agent-workspaces") && !slices.Contains(boxWebRoutes, p) {
			t.Errorf("%q is under the agent workspaces a box caller may reach", p)
		}
	}
}

// A process on the box, the agents' account included, reaches Nas on its loopback port, or
// through Caddy from loopback, the box's own mesh, LAN or bridge address, or from a container.
// Every such caller is refused every route but boxRoutes, whatever headers it sends.
func TestBoxCallerIsRefusedEveryOwnerRoute(t *testing.T) {
	local, edge, _, base, routes := gatedServer(t, true)
	type attempt struct {
		name   string
		client *http.Client
		peers  []string
	}
	attempts := []attempt{
		{"loopback port", local, nil},
		{"loopback port forging a device", local, []string{"100.64.0.8"}},
		{"caddy from loopback", edge, []string{"127.0.0.1"}},
		{"caddy from loopback v6", edge, []string{"::1"}},
		{"caddy from the box's mesh address", edge, []string{"100.64.0.1"}},
		{"caddy from the box's mesh address v6", edge, []string{"fd7a:115c:a1e0::1"}},
		{"caddy from the box's mesh address, mapped", edge, []string{"::ffff:100.64.0.1"}},
		{"caddy from the box's LAN address", edge, []string{"192.168.1.5"}},
		{"caddy from a LAN machine", edge, []string{"192.168.1.9"}},
		{"caddy from a container", edge, []string{"10.89.0.7"}},
		{"caddy from the bridge", edge, []string{"10.89.0.1"}},
		{"caddy without a peer", edge, nil},
		{"caddy with an unreadable peer", edge, []string{"100.64.0.8:4242"}},
		{"caddy with two peers", edge, []string{"100.64.0.8", "127.0.0.1"}},
		{"caddy with a list", edge, []string{"100.64.0.8, 127.0.0.1"}},
	}
	for _, a := range attempts {
		for _, p := range routes {
			req := requestFor(t, base, p)
			for _, peer := range a.peers {
				req.Header.Add(headerPeer, peer)
			}
			req.Header.Set(headerBy, "user")
			req.Header.Set("X-Forwarded-For", "100.64.0.8")
			code, seen := status(t, a.client, req)
			if slices.Contains(wantBoxRoutes, p) {
				if code != http.StatusOK || seen != string(callerBox) {
					t.Errorf("%s: %s is open to the box but answered %d as %q", a.name, p, code, seen)
				}
				continue
			}
			if code != http.StatusForbidden {
				t.Errorf("%s: %s answered %d, want 403", a.name, p, code)
			}
		}
	}
}

// One of the owner's devices comes through Caddy from a mesh address that is not the box's, and
// root's tools come in on the admin socket: both reach every route as the owner.
func TestOwnerDeviceAndAdminReachEveryRoute(t *testing.T) {
	_, edge, admin, base, routes := gatedServer(t, true)
	for _, p := range routes {
		for _, peer := range []string{"100.64.0.8", "fd7a:115c:a1e0::8", "::ffff:100.64.0.8"} {
			req := requestFor(t, base, p)
			req.Header.Set(headerPeer, peer)
			if code, seen := status(t, edge, req); code != http.StatusOK || seen != string(callerOwner) {
				t.Errorf("device %s: %s answered %d as %q", peer, p, code, seen)
			}
		}
		if code, seen := status(t, admin, requestFor(t, base, p)); code != http.StatusOK || seen != string(callerOwner) {
			t.Errorf("admin socket: %s answered %d as %q", p, code, seen)
		}
	}
}

// Off the appliance there is one container and no account to act as: every caller is the owner.
func TestGateIsOpenOffTheAppliance(t *testing.T) {
	local, _, _, base, routes := gatedServer(t, false)
	for _, p := range routes {
		if code, seen := status(t, local, requestFor(t, base, p)); code != http.StatusOK || seen != string(callerOwner) {
			t.Errorf("%s answered %d as %q", p, code, seen)
		}
	}
}

func TestGateFailsClosed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /access", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	gate := newCallerGate(mux, true)
	gate.boxAddrs = func() ([]netip.Addr, error) { return nil, errors.New("netlink down") }
	req := httptest.NewRequest(http.MethodGet, "/access", nil)
	req.Header.Set(headerPeer, "100.64.0.8")
	req = req.WithContext(context.WithValue(req.Context(), viaKey{}, viaEdge))
	if c := gate.classify(req); c.Kind != callerBox {
		t.Fatalf("with the box's addresses unreadable a mesh caller is %q, want box", c.Kind)
	}
	// A request no listener marked, and a context no gate filled in, are the box's.
	if c := gate.classify(httptest.NewRequest(http.MethodGet, "/access", nil)); c.Kind != callerBox {
		t.Fatalf("an unmarked request is %q, want box", c.Kind)
	}
	if c := callerFrom(context.Background()); c.Kind != callerBox {
		t.Fatalf("an ungated context is %q, want box", c.Kind)
	}
	// A route nobody registered is refused before the mux answers.
	rec := httptest.NewRecorder()
	gate.wrap(mux).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/not/a/route", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unknown route from the box answered %d, want 403", rec.Code)
	}
}

func TestCallerRouteReportsTheListener(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /caller", handleCaller)
	gate := newCallerGate(mux, true)
	gate.boxAddrs = func() ([]netip.Addr, error) { return testBoxAddrs, nil }
	for _, tc := range []struct {
		via  listenerKind
		peer string
		want caller
	}{
		{viaLocal, "", caller{callerBox, viaLocal}},
		{viaEdge, "127.0.0.1", caller{callerBox, viaEdge}},
		{viaEdge, "100.64.0.8", caller{callerOwner, viaEdge}},
		{viaAdmin, "", caller{callerOwner, viaAdmin}},
	} {
		req := httptest.NewRequest(http.MethodGet, "/caller", nil)
		if tc.peer != "" {
			req.Header.Set(headerPeer, tc.peer)
		}
		rec := httptest.NewRecorder()
		gate.wrap(mux).ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), viaKey{}, tc.via)))
		var got caller
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got != tc.want {
			t.Errorf("via %s peer %q: got %s (%v), want %+v", tc.via, tc.peer, rec.Body.String(), err, tc.want)
		}
	}
}

func TestSocketsArePrivate(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "nas-sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketDir := filepath.Join(dir, "nas")
	// A folder left wide open and a stale socket from a killed process are both put right.
	if err := os.Mkdir(socketDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(socketDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(socketDir, edgeSocketName), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	listeners, err := listenCallers("127.0.0.1:0", socketDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, l := range listeners {
			_ = l.ln.Close()
		}
	}()
	if info, err := os.Stat(socketDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("socket folder mode %v (%v), want 0700", info.Mode().Perm(), err)
	}
	for _, name := range []string{edgeSocketName, adminSocketName} {
		info, err := os.Stat(filepath.Join(socketDir, name))
		if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s is %v (%v), want a 0600 socket", name, info.Mode(), err)
		}
	}

	// A link where the folder should be is refused, and nothing listens.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(socketDir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := listenCallers("127.0.0.1:0", link); err == nil {
		t.Fatal("a symlinked socket folder was accepted")
	}
}

// X-Dadi-By: user makes a file route work as the owner, so only an owner caller may send it.
func TestAsCallerRefusesUserFromTheBox(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	f := &fsHost{host: &hostRuntime{switchUser: true, owner: me.Username, agent: account{name: dadiUsername}}}
	ran := false
	h := f.asCaller(func(http.ResponseWriter, *http.Request) { ran = true })
	for name, ctx := range map[string]context.Context{
		"ungated": context.Background(),
		"box":     withCaller(context.Background(), caller{Kind: callerBox, Via: viaLocal}),
		"edge":    withCaller(context.Background(), caller{Kind: callerBox, Via: viaEdge}),
	} {
		req := httptest.NewRequest(http.MethodPost, "/fs/write", nil).WithContext(ctx)
		req.Header.Set(headerBy, "user")
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != http.StatusForbidden || ran {
			t.Fatalf("%s caller naming the user: status %d, handler ran %v; want 403 and no run", name, rec.Code, ran)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/fs/write", nil).WithContext(withCaller(context.Background(), caller{Kind: callerOwner, Via: viaEdge}))
	req.Header.Set(headerBy, "user")
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatal("an owner caller naming the user was refused")
	}
}

func TestFirstSetupOnly(t *testing.T) {
	lookup := func(exists bool, err error) func(string) (passwdRecord, bool, error) {
		return func(string) (passwdRecord, bool, error) { return passwdRecord{}, exists, err }
	}
	if err := firstSetupOnly("owner", "owner", lookup(false, nil)); err != nil {
		t.Fatalf("first setup of the owner refused: %v", err)
	}
	for name, err := range map[string]error{
		"another account":        firstSetupOnly("mallory", "owner", lookup(false, nil)),
		"the owner once made":    firstSetupOnly("owner", "owner", lookup(true, nil)),
		"an unreadable database": firstSetupOnly("owner", "owner", lookup(false, errors.New("getent failed"))),
		"no owner configured":    firstSetupOnly("", "", lookup(false, nil)),
	} {
		if err == nil {
			t.Errorf("%s was allowed from the box", name)
		}
	}
}

// The account route is open to the box for first setup only: any other account is refused
// before a single command runs.
func TestAccessUsersFromTheBox(t *testing.T) {
	mux := http.NewServeMux()
	registerAccessRoutes(mux, stateConfig{runtime: "podman", owner: "no-such-owner-dadi-test"})
	gate := newCallerGate(mux, true)
	req := httptest.NewRequest(http.MethodPost, "/access/users", strings.NewReader(`{"username":"mallory","password":"long enough"}`))
	rec := httptest.NewRecorder()
	gate.wrap(mux).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a box caller making another account answered %d (%s), want 403", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	gate.wrap(mux).ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/access/users/someone", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a box caller removing an account answered %d, want 403", rec.Code)
	}
}

// relayAsCaddy stands in for Caddy's nas.dadi site: it relays to upstream (the edge socket, as the
// shipped Caddyfile does, or a URL) and states the peer's address in X-Dadi-Peer.
func relayAsCaddy(t *testing.T, edge *http.Client, upstream string) string {
	t.Helper()
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	if edge != nil {
		proxy.Transport = edge.Transport
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "nas.dadi" {
			http.NotFound(w, r)
			return
		}
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		r.Header.Set(headerPeer, host)
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// The OS health check (dadi-os nas-check, part of dadi-os check) runs against the real gate and
// listeners: healthy as shipped, and failing by name when Caddy does not relay to the edge socket
// (the owner's apps would be refused), when the gate does not refuse the box, and when the sockets
// are gone. A failing check on a freshly booted image is what rolls it back.
func TestOSHealthCheckProvesTheCallerGate(t *testing.T) {
	script, err := filepath.Abs("../os/usr/bin/dadi-os")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skip("the OS scripts are not beside the service (the test image holds the service alone)")
	}
	for _, bin := range []string{"bash", "curl", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is not installed", bin)
		}
	}
	stubs := t.TempDir()
	tailscale := "#!/bin/sh\necho '{\"Self\":{\"TailscaleIPs\":[\"100.64.0.1\"]},\"Peer\":{\"a\":{\"TailscaleIPs\":[\"100.64.0.8\"]}}}'\n"
	if err := os.WriteFile(filepath.Join(stubs, "tailscale"), []byte(tailscale), 0o755); err != nil {
		t.Fatal(err)
	}
	check := func(sockets, port, caddy string) string {
		cmd := exec.Command("bash", script, "nas-check")
		cmd.Env = append(os.Environ(), "PATH="+stubs+":"+os.Getenv("PATH"), "DADI_NAS_SOCKETS="+sockets, "DADI_NAS_PORT="+port, "DADI_CADDY_PORT="+caddy)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("dadi-os nas-check: %v\n%s", err, out)
		}
		return strings.Join(strings.Fields(string(out)), " ")
	}

	_, edge, _, base, sockets, _ := gatedServerIn(t, true)
	if got := check(sockets, base, relayAsCaddy(t, edge, "http://nas")); got != "" {
		t.Errorf("a healthy box fails: %s", got)
	}
	if got, want := check(sockets, base, relayAsCaddy(t, nil, base)), "caddy_nas_edge"; got != want {
		t.Errorf("Caddy relaying to the loopback port: got %q, want %q", got, want)
	}
	if got, want := check(filepath.Join(sockets, "gone"), base, relayAsCaddy(t, edge, "http://nas")), "nas_admin_socket nas_owner_path nas_box_mesh_address"; got != want {
		t.Errorf("without the sockets: got %q, want %q", got, want)
	}

	_, edge, _, base, sockets, _ = gatedServerIn(t, false)
	if got, want := check(sockets, base, relayAsCaddy(t, edge, "http://nas")), "caddy_nas_edge nas_box_mesh_address nas_box_not_refused caddy_box_not_refused"; got != want {
		t.Errorf("a gate that refuses nobody: got %q, want %q", got, want)
	}
}
