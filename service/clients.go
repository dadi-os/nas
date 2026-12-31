package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

type meshClient struct {
	NodeName    string   `json:"node_name"`
	Online      bool     `json:"online"`
	Pending     bool     `json:"pending"`
	LastSeen    *string  `json:"last_seen"`
	IPAddresses []string `json:"ip_addresses"`
	// OS, Relay and Tags come from the host tailscaled and are omitted for a device it cannot see
	// (or does not report the field for). The peer client version is not exposed by LocalAPI, so
	// there is no version field.
	OS    string    `json:"os,omitempty"`
	Relay *meshPath `json:"relay,omitempty"`
	Tags  []string  `json:"tags,omitempty"`
	// box marks the box's own node, which listings leave out; provisioning still counts its name.
	box bool
}

// meshPath says how traffic reaches a peer: Relay is the DERP region of a relayed path and empty
// for a direct one, which is sent as null.
type meshPath struct{ Relay string }

func (p meshPath) MarshalJSON() ([]byte, error) {
	if p.Relay == "" {
		return []byte("null"), nil
	}
	return json.Marshal(p.Relay)
}

type headscaleNode struct {
	Name        string   `json:"name"`
	GivenName   string   `json:"givenName"`
	Online      bool     `json:"online"`
	LastSeen    *string  `json:"lastSeen"`
	IPAddresses []string `json:"ipAddresses"`
}

// handleListClients returns Headscale mesh nodes plus unexpired pending setup names. The box's own
// node is not a connected device and is left out.
func handleListClients(w http.ResponseWriter, r *http.Request, stateDir string) {
	provisionMu.Lock()
	defer provisionMu.Unlock()

	clients, err := listMeshClients()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	now := time.Now()
	pending, err := loadPendingNodes(stateDir, now)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	pruneJoinedPending(pending, clients)
	if err := savePendingNodes(stateDir, pending, now); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	devices := []meshClient{}
	for _, c := range withPendingClients(clients, pending, now) {
		if !c.box {
			devices = append(devices, c)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"clients": devices})
}

// listMeshClients runs `headscale nodes list -o json` for every user and maps
// nodes to meshClient values. Host tailscaled LocalAPI then enriches online/IPs:
// Headscale "online" tracks control-plane map sessions, which go false off-LAN
// even while DERP/peer traffic still works.
func listMeshClients() ([]meshClient, error) {
	out, err := exec.Command("headscale", "nodes", "list", "-o", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	nodes, err := parseHeadscaleNodes(out)
	if err != nil {
		return nil, err
	}
	clients := make([]meshClient, 0, len(nodes))
	for _, node := range nodes {
		name := strings.TrimSpace(node.GivenName)
		if name == "" {
			name = strings.TrimSpace(node.Name)
		}
		if name == "" {
			continue
		}
		ips := node.IPAddresses
		if ips == nil {
			ips = []string{}
		}
		var lastSeen *string
		if node.LastSeen != nil {
			trimmed := strings.TrimSpace(*node.LastSeen)
			if trimmed != "" {
				lastSeen = &trimmed
			}
		}
		clients = append(clients, meshClient{
			NodeName:    name,
			Online:      node.Online,
			LastSeen:    lastSeen,
			IPAddresses: ips,
		})
	}
	peers, err := optionalHostMeshPeers()
	if err != nil {
		return nil, err
	}
	return enrichClientsWithHostMesh(clients, peers), nil
}

// optionalHostMeshPeers loads Self + Peer from the host tailscaled LocalAPI when
// the socket exists. Missing socket (compose without host mount) skips enrichment;
// any other Stat or LocalAPI error fails the request.
func optionalHostMeshPeers() ([]hostMeshPeer, error) {
	if _, err := os.Stat(hostTailscaledSock); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("host tailscaled socket: %w", err)
	}
	return readHostMeshPeers()
}

// parseHeadscaleNodes decodes a JSON array from `headscale nodes list -o json`.
func parseHeadscaleNodes(out []byte) ([]headscaleNode, error) {
	var nodes []headscaleNode
	if err := json.Unmarshal(out, &nodes); err != nil {
		return nil, fmt.Errorf("parse nodes: %w", err)
	}
	return nodes, nil
}

const hostTailscaledSock = "/var/run/tailscale/tailscaled.sock"

type hostMeshPeer struct {
	HostName     string
	Online       bool
	Active       bool
	TailscaleIPs []string
	LastSeen     string
	// Self is true for the box's own node, the Self entry of the host tailscaled status.
	Self    bool
	OS      string
	Relay   string
	CurAddr string
	Tags    []string
}

// path is how traffic reaches the peer: direct (CurAddr set), relayed through a DERP region while
// it is active without a direct address, and unknown (nil) otherwise, as an idle peer has no
// current path.
func (p hostMeshPeer) path() *meshPath {
	switch {
	case p.Self:
		return nil
	case p.CurAddr != "":
		return &meshPath{}
	case p.Active && p.Relay != "":
		return &meshPath{Relay: p.Relay}
	}
	return nil
}

// enrichClientsWithHostMesh marks a client online when the host data plane still
// has an active or online peer (or self), and fills missing IPs/last_seen.
func enrichClientsWithHostMesh(clients []meshClient, peers []hostMeshPeer) []meshClient {
	if len(peers) == 0 {
		return clients
	}
	byName := make(map[string]hostMeshPeer, len(peers))
	for _, p := range peers {
		byName[strings.ToLower(p.HostName)] = p
	}
	selfIPs := map[string]bool{}
	for _, p := range peers {
		if p.Self {
			for _, ip := range p.TailscaleIPs {
				selfIPs[ip] = true
			}
		}
	}
	seen := make(map[string]struct{}, len(clients))
	for i := range clients {
		key := strings.ToLower(clients[i].NodeName)
		seen[key] = struct{}{}
		for _, ip := range clients[i].IPAddresses {
			clients[i].box = clients[i].box || selfIPs[ip]
		}
		p, ok := byName[key]
		if !ok {
			continue
		}
		clients[i].box = p.Self
		clients[i].OS, clients[i].Tags = p.OS, p.Tags
		clients[i].Relay = p.path()
		if p.Online || p.Active {
			clients[i].Online = true
		}
		if len(clients[i].IPAddresses) == 0 && len(p.TailscaleIPs) > 0 {
			clients[i].IPAddresses = append([]string{}, p.TailscaleIPs...)
		}
		if clients[i].LastSeen == nil && p.LastSeen != "" && p.LastSeen != "0001-01-01T00:00:00Z" {
			ls := p.LastSeen
			clients[i].LastSeen = &ls
		}
	}
	for _, p := range peers {
		key := strings.ToLower(p.HostName)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		var lastSeen *string
		if p.LastSeen != "" && p.LastSeen != "0001-01-01T00:00:00Z" {
			ls := p.LastSeen
			lastSeen = &ls
		}
		ips := p.TailscaleIPs
		if ips == nil {
			ips = []string{}
		}
		clients = append(clients, meshClient{
			NodeName:    p.HostName,
			Online:      p.Online || p.Active,
			LastSeen:    lastSeen,
			IPAddresses: ips,
			OS:          p.OS,
			Relay:       p.path(),
			Tags:        p.Tags,
			box:         p.Self,
		})
	}
	sort.SliceStable(clients, func(i, j int) bool {
		return clients[i].NodeName < clients[j].NodeName
	})
	return clients
}

// hostTailscaledClient is the one LocalAPI client for the process. A Transport per call
// leaves its keep-alive connection open forever, leaking a socket in both Nas and tailscaled.
var hostTailscaledClient = &http.Client{
	Timeout: 3 * time.Second,
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", hostTailscaledSock)
		},
	},
}

// readHostMeshPeers loads Self + Peer entries from the host tailscaled LocalAPI.
func readHostMeshPeers() ([]hostMeshPeer, error) {
	req, err := http.NewRequest(http.MethodGet, "http://local-tailscaled.sock/localapi/v0/status", nil)
	if err != nil {
		return nil, err
	}
	resp, err := hostTailscaledClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("localapi status %d", resp.StatusCode)
	}
	type localPeer struct {
		HostName     string   `json:"HostName"`
		Online       bool     `json:"Online"`
		Active       bool     `json:"Active"`
		TailscaleIPs []string `json:"TailscaleIPs"`
		LastSeen     string   `json:"LastSeen"`
		OS           string   `json:"OS"`
		Relay        string   `json:"Relay"`
		CurAddr      string   `json:"CurAddr"`
		Tags         []string `json:"Tags"`
	}
	var payload struct {
		Self *localPeer           `json:"Self"`
		Peer map[string]localPeer `json:"Peer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	peer := func(p localPeer, self bool) hostMeshPeer {
		return hostMeshPeer{HostName: p.HostName, Online: p.Online, Active: p.Active || self, TailscaleIPs: p.TailscaleIPs, LastSeen: p.LastSeen,
			Self: self, OS: p.OS, Relay: p.Relay, CurAddr: p.CurAddr, Tags: p.Tags}
	}
	out := make([]hostMeshPeer, 0, 1+len(payload.Peer))
	if payload.Self != nil && strings.TrimSpace(payload.Self.HostName) != "" {
		out = append(out, peer(*payload.Self, true))
	}
	for _, p := range payload.Peer {
		if strings.TrimSpace(p.HostName) != "" {
			out = append(out, peer(p, false))
		}
	}
	return out, nil
}
