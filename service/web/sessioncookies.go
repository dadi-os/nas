package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// Chromium keeps a session cookie (one with no expiry, which is what most sign-ins are) only in
// memory, so a workspace whose Chromium stopped when its last tab froze would come back signed
// out. The cookies are written beside the profile as the process stops and put back as it
// starts. They live in the profile folder, so deleting the workspace deletes them, and in a file
// only Nas can read, as the profile's own cookie store is.
// LogSessionCookies is the log code of a session-cookie save or restore that failed.
const LogSessionCookies = "web_session_cookies_failed"

const sessionCookiesFile = "dadi-session-cookies.json"

// sessionCookie is the part of a cookie the protocol accepts back.
type sessionCookie struct {
	Name         string          `json:"name"`
	Value        string          `json:"value"`
	Domain       string          `json:"domain"`
	Path         string          `json:"path"`
	Secure       bool            `json:"secure"`
	HTTPOnly     bool            `json:"httpOnly"`
	SameSite     string          `json:"sameSite,omitempty"`
	Priority     string          `json:"priority,omitempty"`
	SourceScheme string          `json:"sourceScheme,omitempty"`
	SourcePort   int             `json:"sourcePort,omitempty"`
	PartitionKey json.RawMessage `json:"partitionKey,omitempty"`
}

// SessionCookies reads the session cookies of every site the workspace's Chromium holds.
func (h *Hub) SessionCookies(ctx context.Context) ([]sessionCookie, error) {
	var out struct {
		Cookies []struct {
			sessionCookie
			Session bool `json:"session"`
		} `json:"cookies"`
	}
	if err := h.browser(ctx, "Storage.getCookies", nil, &out); err != nil {
		return nil, err
	}
	var cookies []sessionCookie
	for _, c := range out.Cookies {
		if c.Session {
			cookies = append(cookies, c.sessionCookie)
		}
	}
	return cookies, nil
}

// RestoreCookies sets cookies in the workspace's Chromium.
func (h *Hub) RestoreCookies(ctx context.Context, cookies []sessionCookie) error {
	if len(cookies) == 0 {
		return nil
	}
	return h.browser(ctx, "Storage.setCookies", map[string]any{"cookies": cookies}, nil)
}

// saveSessionCookies writes the session cookies of a running workspace into its profile folder;
// with none, any earlier file goes. A failure is logged and never stops the workspace.
func (m *Manager) saveSessionCookies(ctx context.Context, h *Hub, ws string) {
	dir, err := m.store.profiles.Dir(ws)
	if err != nil {
		return
	}
	path := filepath.Join(dir, sessionCookiesFile)
	cookies, err := h.SessionCookies(ctx)
	if err != nil {
		slog.Warn("save web session cookies failed", "code", LogSessionCookies, "workspace", ws, "err", err)
		return
	}
	if len(cookies) == 0 {
		_ = os.Remove(path)
		return
	}
	raw, err := json.Marshal(cookies)
	if err == nil {
		err = writeFileAtomic(path, raw)
	}
	if err != nil {
		slog.Warn("save web session cookies failed", "code", LogSessionCookies, "workspace", ws, "err", err)
	}
}

// restoreSessionCookies puts back what saveSessionCookies wrote.
func (m *Manager) restoreSessionCookies(ctx context.Context, h *Hub, ws, dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, sessionCookiesFile))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read session cookies: %w", err)
	}
	var cookies []sessionCookie
	if err := json.Unmarshal(raw, &cookies); err != nil {
		return fmt.Errorf("parse session cookies: %w", err)
	}
	return h.RestoreCookies(ctx, cookies)
}
