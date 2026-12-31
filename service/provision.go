package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const pendingNodesFile = "pending-nodes.json"
const pendingNodeTTL = time.Hour

var provisionMu sync.Mutex

// rollbackPendingNode removes a reserved name after a failed mint and persists the map.
func rollbackPendingNode(stateDir string, pending map[string]time.Time, key string) {
	delete(pending, key)
	if err := savePendingNodes(stateDir, pending, time.Now()); err != nil {
		slog.Error("rollback pending node", "err", err)
	}
}

// nodeNameTaken reports whether name collides with an existing or pending node.
func nodeNameTaken(name string, taken []string) bool {
	want := strings.ToLower(strings.TrimSpace(name))
	if want == "" {
		return false
	}
	for _, n := range taken {
		if strings.ToLower(strings.TrimSpace(n)) == want {
			return true
		}
	}
	return false
}

// takenNodeNames is registered mesh names plus unexpired pending setup names.
func takenNodeNames(clients []meshClient, pending map[string]time.Time, now time.Time) []string {
	seen := map[string]struct{}{}
	var names []string
	add := func(raw string) {
		n := strings.ToLower(strings.TrimSpace(raw))
		if n == "" {
			return
		}
		if _, ok := seen[n]; ok {
			return
		}
		seen[n] = struct{}{}
		names = append(names, n)
	}
	for _, c := range clients {
		add(c.NodeName)
	}
	for name, until := range pending {
		if !until.After(now) {
			continue
		}
		add(name)
	}
	return names
}

// pruneJoinedPending drops reservations for names that already exist on the mesh.
func pruneJoinedPending(pending map[string]time.Time, clients []meshClient) {
	have := map[string]struct{}{}
	for _, c := range clients {
		n := strings.ToLower(strings.TrimSpace(c.NodeName))
		if n != "" {
			have[n] = struct{}{}
		}
	}
	for name := range pending {
		if _, ok := have[name]; ok {
			delete(pending, name)
		}
	}
}

// withPendingClients appends unexpired pending names that are not already mesh nodes.
func withPendingClients(clients []meshClient, pending map[string]time.Time, now time.Time) []meshClient {
	have := map[string]struct{}{}
	for _, c := range clients {
		have[strings.ToLower(strings.TrimSpace(c.NodeName))] = struct{}{}
	}
	var extra []string
	for name, until := range pending {
		if name == "" || !until.After(now) {
			continue
		}
		if _, ok := have[name]; ok {
			continue
		}
		extra = append(extra, name)
	}
	sort.Strings(extra)
	out := make([]meshClient, 0, len(clients)+len(extra))
	out = append(out, clients...)
	for _, name := range extra {
		out = append(out, meshClient{
			NodeName:    name,
			Online:      false,
			Pending:     true,
			IPAddresses: []string{},
		})
	}
	return out
}

// loadPendingNodes reads pending-nodes.json, dropping expired reservations.
// A missing or empty file is an empty map. Truncated or corrupt JSON still errors.
func loadPendingNodes(dir string, now time.Time) (map[string]time.Time, error) {
	path := filepath.Join(dir, pendingNodesFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]time.Time{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pending nodes: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]time.Time{}, nil
	}
	var encoded map[string]string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, fmt.Errorf("parse pending nodes: %w", err)
	}
	out := map[string]time.Time{}
	for name, stamp := range encoded {
		until, err := time.Parse(time.RFC3339, stamp)
		if err != nil {
			return nil, fmt.Errorf("parse pending node expiry: %w", err)
		}
		if until.After(now) {
			out[strings.ToLower(strings.TrimSpace(name))] = until
		}
	}
	return out, nil
}

// savePendingNodes writes unexpired pending names as RFC3339 timestamps (mode 0600).
// Uses a temp file + rename so a crash cannot leave a truncated pending-nodes.json.
func savePendingNodes(dir string, pending map[string]time.Time, now time.Time) error {
	encoded := map[string]string{}
	for name, until := range pending {
		if name == "" || !until.After(now) {
			continue
		}
		encoded[name] = until.UTC().Format(time.RFC3339)
	}
	raw, err := json.Marshal(encoded)
	if err != nil {
		return fmt.Errorf("encode pending nodes: %w", err)
	}
	path := filepath.Join(dir, pendingNodesFile)
	tmp, err := os.CreateTemp(dir, pendingNodesFile+".tmp.*")
	if err != nil {
		return fmt.Errorf("create pending nodes temp: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod pending nodes temp: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write pending nodes temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close pending nodes temp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("write pending nodes: %w", err)
	}
	return nil
}

type provisionRequest struct {
	NodeName string `json:"node_name"`
}

type provisionResponse struct {
	Bundle string `json:"bundle"`
}

// credentialsBundle is the QR/paste payload a device joins with. Mesh CA is omitted so
// the base64 fits a branded (ECC-H) QR; the device fetches GET /ca after join. Provision
// still requires the CA to exist so join is not handed a mesh that cannot trust HTTPS.
type credentialsBundle struct {
	ControlURL string `json:"control_url"`
	AuthKey    string `json:"auth_key"`
	NodeName   string `json:"node_name"`
}

// handleProvision is POST /provision: reserves node_name, mints a one-hour Headscale
// pre-auth key and returns the base64 credentials bundle a device joins with. The reservation
// is rolled back when a later step fails.
func handleProvision(w http.ResponseWriter, r *http.Request, controlURL, userName string, state stateConfig) {
	var req provisionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "invalid json body")
		return
	}
	nodeName := strings.TrimSpace(req.NodeName)
	if nodeName == "" {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "node_name is required")
		return
	}

	userID, err := resolveUserID(userName)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeProvisionFailed, err.Error())
		return
	}

	provisionMu.Lock()
	defer provisionMu.Unlock()

	now := time.Now()
	clients, err := listMeshClients()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeProvisionFailed, err.Error())
		return
	}
	pending, err := loadPendingNodes(state.dir, now)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	pruneJoinedPending(pending, clients)
	if err := savePendingNodes(state.dir, pending, now); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	if nodeNameTaken(nodeName, takenNodeNames(clients, pending, now)) {
		writeError(w, r, http.StatusConflict, CodeConflict, "a device named "+nodeName+" already exists")
		return
	}

	pendingKey := strings.ToLower(nodeName)
	pending[pendingKey] = now.Add(pendingNodeTTL)
	if err := savePendingNodes(state.dir, pending, now); err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}

	authKey, err := mintDeviceKey(userID)
	if err != nil {
		rollbackPendingNode(state.dir, pending, pendingKey)
		writeError(w, r, http.StatusInternalServerError, CodeProvisionFailed, err.Error())
		return
	}

	caPem, err := state.readChaaviCAPem()
	if err != nil {
		rollbackPendingNode(state.dir, pending, pendingKey)
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	if caPem == "" {
		rollbackPendingNode(state.dir, pending, pendingKey)
		writeError(w, r, http.StatusInternalServerError, CodeInternal, "mesh CA not generated")
		return
	}

	payload, err := json.Marshal(credentialsBundle{
		ControlURL: controlURL,
		AuthKey:    authKey,
		NodeName:   nodeName,
	})
	if err != nil {
		rollbackPendingNode(state.dir, pending, pendingKey)
		writeError(w, r, http.StatusInternalServerError, CodeProvisionFailed, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, provisionResponse{
		Bundle: base64.StdEncoding.EncodeToString(payload),
	})
}

// handleMeshCA serves the mesh CA PEM for device trust install (and re-join without re-provision).
func handleMeshCA(w http.ResponseWriter, r *http.Request, state stateConfig) {
	pem, err := state.readChaaviCAPem()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeInternal, err.Error())
		return
	}
	if pem == "" {
		writeError(w, r, http.StatusNotFound, CodeNotFound, "mesh CA not generated")
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, pem)
}

type headscaleUser struct {
	ID   uint64 `json:"id"`
	Name string `json:"name"`
}

type headscalePreAuthKey struct {
	Key string `json:"key"`
}

// resolveUserID returns the Headscale id of user name.
func resolveUserID(name string) (uint64, error) {
	out, err := exec.Command("headscale", "users", "list", "-o", "json").Output()
	if err != nil {
		return 0, fmt.Errorf("list users: %w", err)
	}
	var users []headscaleUser
	if err := json.Unmarshal(out, &users); err != nil {
		return 0, fmt.Errorf("parse users: %w", err)
	}
	for _, u := range users {
		if u.Name == name {
			return u.ID, nil
		}
	}
	return 0, fmt.Errorf("user %q not found", name)
}

// mintDeviceKey creates a one-hour pre-auth key for Headscale user userID.
func mintDeviceKey(userID uint64) (string, error) {
	out, err := exec.Command(
		"headscale", "preauthkeys", "create",
		"--user", strconv.FormatUint(userID, 10),
		"--expiration", "1h",
		"-o", "json",
	).Output()
	if err != nil {
		return "", fmt.Errorf("create preauthkey: %w", err)
	}
	var key headscalePreAuthKey
	if err := json.Unmarshal(out, &key); err != nil {
		return "", fmt.Errorf("parse preauthkey: %w", err)
	}
	if strings.TrimSpace(key.Key) == "" {
		return "", fmt.Errorf("preauthkey response missing key")
	}
	return key.Key, nil
}
