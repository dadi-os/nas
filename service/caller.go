package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"syscall"
)

// listenerKind is the listener a request arrived on, which is what Nas knows about its caller
// that the caller cannot forge.
type listenerKind string

const (
	// viaLocal is the TCP listener (LISTEN_ADDR, loopback on the appliance): any process on the box
	// can connect to it, so nothing that arrives there is the owner.
	viaLocal listenerKind = "local"
	// viaEdge is the unix socket only Caddy's account (Nas's own) can open. Caddy relays requests
	// from everywhere and states each one's peer address in headerPeer.
	viaEdge listenerKind = "edge"
	// viaAdmin is the unix socket only Nas's own account (root on the appliance) can open: the
	// dadi CLI and the OS scripts.
	viaAdmin listenerKind = "admin"
)

// callerKind is what a caller may act as.
type callerKind string

const (
	// callerOwner is one of the owner's devices, or root on the box: every route, and work as the
	// owner (X-Dadi-By: user).
	callerOwner callerKind = "owner"
	// callerBox is anything that originates on the box, the agents' account included: only
	// boxRoutes, and work as the agent account at most.
	callerBox callerKind = "box"
)

// caller is who a request is from, as GET /caller reports it.
type caller struct {
	Kind callerKind   `json:"caller"`
	Via  listenerKind `json:"via"`
}

const (
	// headerPeer carries the address of the peer of Caddy's connection. Caddy sets it on every
	// request it relays (os/etc/dadi/Caddyfile), replacing whatever the client sent, and Nas reads
	// it only on the edge socket.
	headerPeer = "X-Dadi-Peer"
	// edgeSocketName and adminSocketName are the sockets in the socket folder; the Caddyfile, the
	// dadi CLI and the OS scripts name the same paths.
	edgeSocketName  = "edge.sock"
	adminSocketName = "admin.sock"
	// socketDirName is the socket folder under the run dir (/run/dadi/nas on the appliance).
	socketDirName = "nas"
)

// meshPrefixes are the addresses Headscale gives mesh nodes (prefixes in
// os/etc/headscale/config.yaml, the same ranges Caddy's mesh_only admits). Only the owner's
// devices and the box itself are nodes: a node joins with a key from POST /provision, which is
// an owner route.
var meshPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
}

// boxRoutes are the routes a caller on the box may use, by mux pattern; every other route,
// present or future, is the owner's. They are what Hath (through Caddy, from the container
// network), Nas's own helpers and the OS health check call, and each works as the agent account:
// the helpers' terminals, files as dadi (asCaller refuses X-Dadi-By: user), the helper tasks.
// POST /access/users is here for first setup only and refuses a box caller itself once the owner
// account exists.
var boxRoutes = []string{
	"GET /health",
	"GET /caller",
	"GET /status",
	"GET /events",
	"POST /access/users",
	"POST /terminals",
	"GET /terminals",
	"POST /terminals/{id}/exec",
	"GET /terminals/{id}/capture",
	"POST /terminals/{id}/keys",
	"POST /terminals/{id}/interrupt",
	"DELETE /terminals/{id}",
	"POST /fs/read",
	"POST /fs/read_bytes",
	"POST /fs/write",
	"POST /fs/edit",
	"POST /fs/glob",
	"POST /fs/grep",
	"POST /fs/upload",
	"POST /tasks/{kind}",
	"POST /tasks/{kind}/{id}/steer",
	"POST /tasks/{kind}/{id}/interrupt",
	"GET /tasks",
	"GET /tasks/browser/tabs",
	"GET /tasks/{kind}/{id}",
	"GET /tasks/{kind}/{id}/log",
}

// webRoot is the pattern the /web routes are mounted under; boxWebRoutes are the ones among
// them a caller on the box may use: Hath reads and retires the agents' browser workspaces.
const webRoot = "/web/"

var boxWebRoutes = []string{
	"GET /web/agent-workspaces",
	"DELETE /web/agent-workspaces/{agent_id}",
}

type callerKey struct{}
type viaKey struct{}

// callerFrom is the caller the gate put in ctx. A request that did not pass the gate is from the
// box, so a handler reached some other way fails closed.
func callerFrom(ctx context.Context) caller {
	if c, ok := ctx.Value(callerKey{}).(caller); ok {
		return c
	}
	return caller{Kind: callerBox, Via: viaLocal}
}

// withCaller returns ctx carrying c, as the gate does for the handlers behind it.
func withCaller(ctx context.Context, c caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// callerGate decides who each request is from and keeps callers on the box to boxRoutes.
type callerGate struct {
	// enforce is false off the appliance (Compose, one container with no accounts to act as):
	// every caller there is the owner.
	enforce bool
	mesh    []netip.Prefix
	// boxAddrs lists the addresses of the box's own interfaces, read per request: a connection
	// from the box to its own mesh, LAN or bridge address carries one of them as its source.
	boxAddrs func() ([]netip.Addr, error)
	// routes is the mux the gate fronts; box holds its patterns open to the box, and webBox the
	// open routes under webRoot, whose own mux sits behind one pattern of routes.
	routes *http.ServeMux
	box    map[string]bool
	webBox *http.ServeMux
}

// newCallerGate returns the gate in front of routes. enforce is whether the box has accounts to
// protect (the appliance).
func newCallerGate(routes *http.ServeMux, enforce bool) *callerGate {
	g := &callerGate{enforce: enforce, mesh: meshPrefixes, boxAddrs: interfaceAddrs, routes: routes, box: map[string]bool{}, webBox: http.NewServeMux()}
	for _, p := range boxRoutes {
		g.box[p] = true
	}
	for _, p := range boxWebRoutes {
		g.webBox.HandleFunc(p, func(http.ResponseWriter, *http.Request) {})
	}
	return g
}

// interfaceAddrs returns every address assigned to an interface of this machine.
func interfaceAddrs() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ip, ok := netip.AddrFromSlice(ipnet.IP); ok {
			out = append(out, ip.Unmap())
		}
	}
	return out, nil
}

// classify says who r is from. The owner is a request on the admin socket, or one Caddy relayed
// on the edge socket from a mesh address that is not the box's own. Everything else, and
// anything that cannot be decided, is the box.
func (g *callerGate) classify(r *http.Request) caller {
	via, ok := r.Context().Value(viaKey{}).(listenerKind)
	if !ok {
		via = viaLocal
	}
	c := caller{Kind: callerBox, Via: via}
	if !g.enforce || via == viaAdmin {
		c.Kind = callerOwner
		return c
	}
	if via != viaEdge {
		return c
	}
	peers := r.Header.Values(headerPeer)
	if len(peers) != 1 {
		return c
	}
	peer, err := netip.ParseAddr(peers[0])
	if err != nil {
		return c
	}
	peer = peer.Unmap().WithZone("")
	inMesh := false
	for _, p := range g.mesh {
		if p.Contains(peer) {
			inMesh = true
		}
	}
	if !inMesh {
		return c
	}
	own, err := g.boxAddrs()
	if err != nil {
		slog.Error("the box's own addresses could not be read; treating a mesh caller as the box", "code", CodeInternal, "err", err)
		return c
	}
	for _, a := range own {
		if a == peer {
			return c
		}
	}
	c.Kind = callerOwner
	return c
}

// boxMay reports whether a caller on the box may use the route r resolves to.
func (g *callerGate) boxMay(r *http.Request) bool {
	_, pattern := g.routes.Handler(r)
	if pattern == webRoot {
		_, open := g.webBox.Handler(r)
		return open != ""
	}
	return g.box[pattern]
}

// wrap serves next behind the gate: the caller goes into the request's context, and a caller on
// the box gets 403 forbidden on any route outside boxRoutes.
func (g *callerGate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := g.classify(r)
		if c.Kind != callerOwner && !g.boxMay(r) {
			slog.Warn("a caller on the box was refused an owner route", "code", CodeForbidden, "method", r.Method, "path", r.URL.Path, "via", string(c.Via))
			writeError(w, r, http.StatusForbidden, CodeForbidden, "this route is for the owner's devices; a caller on the box may not use it")
			return
		}
		next.ServeHTTP(w, r.WithContext(withCaller(r.Context(), c)))
	})
}

// handleCaller is GET /caller: who Nas takes the request to be from and the listener it came
// in on. The OS health check reads it to prove the owner's path is up.
func handleCaller(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, callerFrom(r.Context()))
}

// callerListener is one listener and the kind its requests are marked with.
type callerListener struct {
	via listenerKind
	ln  net.Listener
}

// listenCallers opens the listeners Nas serves on: the TCP address, and when socketDir is set
// (the appliance) the edge and admin sockets in it. socketDir is made 0700 and must be the
// process user's own, so only that user (root, as Caddy and the OS scripts are) can connect.
func listenCallers(listen, socketDir string) ([]callerListener, error) {
	var out []callerListener
	closeAll := func() {
		for _, l := range out {
			_ = l.ln.Close()
		}
	}
	if socketDir != "" {
		if err := privateDir(socketDir); err != nil {
			return nil, err
		}
		for _, s := range []struct {
			name string
			via  listenerKind
		}{{edgeSocketName, viaEdge}, {adminSocketName, viaAdmin}} {
			path := filepath.Join(socketDir, s.name)
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				closeAll()
				return nil, fmt.Errorf("remove stale socket %s: %w", path, err)
			}
			ln, err := net.Listen("unix", path)
			if err != nil {
				closeAll()
				return nil, fmt.Errorf("listen on %s: %w", path, err)
			}
			out = append(out, callerListener{via: s.via, ln: ln})
			if err := os.Chmod(path, 0o600); err != nil {
				closeAll()
				return nil, fmt.Errorf("chmod %s: %w", path, err)
			}
		}
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("listen on %s: %w", listen, err)
	}
	return append(out, callerListener{via: viaLocal, ln: ln}), nil
}

// privateDir makes dir when missing and leaves it a real directory of the process user with mode
// 0700; anything else there (a link, another owner's folder) is an error.
func privateDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s must be a directory owned by uid %d", dir, os.Geteuid())
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod %s: %w", dir, err)
	}
	return nil
}

// serveCallers serves handler on every listener, marking each request with the listener it came
// in on, and returns the first listener's failure.
func serveCallers(listeners []callerListener, handler http.Handler) error {
	failed := make(chan error, len(listeners))
	for _, l := range listeners {
		srv := &http.Server{
			Handler: handler,
			BaseContext: func(net.Listener) context.Context {
				return context.WithValue(context.Background(), viaKey{}, l.via)
			},
		}
		go func() { failed <- fmt.Errorf("%s listener: %w", l.via, srv.Serve(l.ln)) }()
	}
	return <-failed
}
