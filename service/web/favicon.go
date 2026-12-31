package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Log codes of the favicon pipeline.
const (
	LogFaviconFailed  = "web_favicon_failed"
	LogFaviconBlocked = "web_favicon_blocked"
)

const (
	maxIconBytes     = 256 << 10
	iconCacheBytes   = 16 << 20
	iconFreshFor     = 24 * time.Hour
	iconFailedFor    = 5 * time.Minute
	iconAttempts     = 3
	iconFetchTimeout = 30 * time.Second
	iconKeyLen       = 16
)

// iconTypes are the content types the box serves, by the file extension they are cached under.
var iconTypes = map[string]string{
	".png": "image/png", ".ico": "image/x-icon", ".svg": "image/svg+xml", ".jpg": "image/jpeg",
}

// faviconPath is the relative address of a tab's icon; key identifies the icon's source.
func faviconPath(tab, key string) string {
	return "/web/tabs/" + tab + "/favicon?v=" + key
}

// faviconKey returns the version in a path made by faviconPath, or "".
func faviconKey(path string) string {
	_, key, _ := strings.Cut(path, "?v=")
	return key
}

// movedFavicon is a tab's favicon path under the id the tab is reopened with; the icon itself
// is cached by key, not by tab.
func movedFavicon(path, tab string) string {
	if path == "" {
		return ""
	}
	return faviconPath(tab, faviconKey(path))
}

func iconKey(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])[:iconKeyLen]
}

func validIconKey(key string) bool {
	if len(key) != iconKeyLen {
		return false
	}
	_, err := hex.DecodeString(key)
	return err == nil
}

// Icon is a tab's favicon as served.
type Icon struct {
	Data        []byte
	ContentType string
	// ETag is the quoted hash of Data.
	ETag string
}

// iconCache keeps fetched icons on disk, one file per icon source, and evicts the least recently
// used when the directory outgrows its cap.
type iconCache struct {
	dir string
	max int64
	mu  sync.Mutex
	// used is when each icon was last served; an icon not in it counts from its file's time.
	used map[string]time.Time
}

func (c *iconCache) get(key string) (Icon, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for ext, typ := range iconTypes {
		path := filepath.Join(c.dir, key+ext)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if c.used == nil {
			c.used = map[string]time.Time{}
		}
		c.used[key] = time.Now()
		return Icon{Data: data, ContentType: typ, ETag: iconETag(data)}, info.ModTime(), true
	}
	return Icon{}, time.Time{}, false
}

func iconETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func (c *iconCache) put(key, contentType string, data []byte) error {
	ext := ""
	for e, typ := range iconTypes {
		if typ == contentType {
			ext = e
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	for e := range iconTypes {
		if e != ext {
			_ = os.Remove(filepath.Join(c.dir, key+e))
		}
	}
	if err := writeFileAtomic(filepath.Join(c.dir, key+ext), data); err != nil {
		return err
	}
	return c.evict()
}

func (c *iconCache) evict() error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	type file struct {
		path string
		size int64
		at   time.Time
	}
	var files []file
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() && iconTypes[filepath.Ext(e.Name())] != "" {
			at := info.ModTime()
			if used := c.used[strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))]; used.After(at) {
				at = used
			}
			files = append(files, file{filepath.Join(c.dir, e.Name()), info.Size(), at})
			total += info.Size()
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].at.Before(files[j].at) })
	for _, f := range files {
		if total <= c.max {
			break
		}
		if err := os.Remove(f.path); err != nil {
			return err
		}
		total -= f.size
	}
	return nil
}

// iconSource is the address of the icon to fetch for a page: its declared icon, or
// /favicon.ico of its origin once the page has finished loading without declaring one. "" means
// no icon can be named yet: the page has not been probed for its declared icon.
func iconSource(pageURL, declared string, probed, loading bool) string {
	page, err := url.Parse(pageURL)
	if !probed || err != nil || (page.Scheme != "http" && page.Scheme != "https") || page.Host == "" {
		return ""
	}
	if declared != "" {
		return declared
	}
	if loading {
		return ""
	}
	return (&url.URL{Scheme: page.Scheme, Host: page.Host, Path: "/favicon.ico"}).String()
}

// privateIP reports an address a page on the open internet has no business making the box reach.
func privateIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || netip.MustParsePrefix("100.64.0.0/10").Contains(addr)
}

var errIconBlocked = errors.New("icon is at a private address the page is not on")

// allowIconHost refuses an icon whose host resolves to a private or internal address unless the
// tab's own page is on that host.
func (m *Manager) allowIconHost(ctx context.Context, source, pageURL string) error {
	u, err := url.Parse(source)
	if err != nil {
		return fmt.Errorf("icon address: %w", err)
	}
	if page, err := url.Parse(pageURL); err == nil && strings.EqualFold(page.Hostname(), u.Hostname()) {
		return nil
	}
	host := u.Hostname()
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else if ips, err = m.iconResolve(ctx, host); err != nil {
		return fmt.Errorf("resolve %s: %w", host, err)
	}
	for _, ip := range ips {
		if privateIP(ip) {
			return fmt.Errorf("%w: %s", errIconBlocked, host)
		}
	}
	return nil
}

type iconRetryable struct{ error }

func (e iconRetryable) Unwrap() error { return e.error }

// loadIcon reads the icon at source through the tab's own session, so the profile's cookies and
// proxy apply.
func (m *Manager) loadIcon(ctx context.Context, h *Hub, target, source string) ([]byte, error) {
	if rest, ok := strings.CutPrefix(source, "data:"); ok {
		return decodeDataURL(rest)
	}
	var tree struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := h.Call(ctx, target, "Page.getFrameTree", nil, &tree); err != nil {
		return nil, iconRetryable{fmt.Errorf("frame tree: %w", err)}
	}
	var loaded struct {
		Resource struct {
			Success    bool   `json:"success"`
			NetError   string `json:"netErrorName"`
			Status     int    `json:"httpStatusCode"`
			StreamName string `json:"stream"`
		} `json:"resource"`
	}
	params := map[string]any{"frameId": tree.FrameTree.Frame.ID, "url": source, "options": map[string]any{"disableCache": false, "includeCredentials": true}}
	if err := h.Call(ctx, target, "Network.loadNetworkResource", params, &loaded); err != nil {
		return nil, iconRetryable{fmt.Errorf("load: %w", err)}
	}
	res := loaded.Resource
	switch {
	case !res.Success && res.Status == 0:
		return nil, iconRetryable{fmt.Errorf("network error %s", res.NetError)}
	case res.Status >= 500:
		return nil, iconRetryable{fmt.Errorf("http status %d", res.Status)}
	case res.Status >= 400 || !res.Success:
		return nil, fmt.Errorf("http status %d", res.Status)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		defer cancel()
		_ = h.Call(cctx, target, "IO.close", map[string]any{"handle": res.StreamName}, nil)
	}()
	var data []byte
	for {
		var chunk struct {
			Data   string `json:"data"`
			Base64 bool   `json:"base64Encoded"`
			EOF    bool   `json:"eof"`
		}
		if err := h.Call(ctx, target, "IO.read", map[string]any{"handle": res.StreamName, "size": 64 << 10}, &chunk); err != nil {
			return nil, iconRetryable{fmt.Errorf("read: %w", err)}
		}
		part := []byte(chunk.Data)
		if chunk.Base64 {
			var err error
			if part, err = base64.StdEncoding.DecodeString(chunk.Data); err != nil {
				return nil, fmt.Errorf("decode icon: %w", err)
			}
		}
		if data = append(data, part...); len(data) > maxIconBytes {
			return nil, fmt.Errorf("icon is larger than %d bytes", maxIconBytes)
		}
		if chunk.EOF {
			return data, nil
		}
	}
}

func decodeDataURL(rest string) ([]byte, error) {
	meta, payload, ok := strings.Cut(rest, ",")
	if !ok {
		return nil, errors.New("malformed data url")
	}
	var data []byte
	if strings.HasSuffix(meta, ";base64") {
		var err error
		if data, err = base64.StdEncoding.DecodeString(payload); err != nil {
			return nil, fmt.Errorf("decode data url: %w", err)
		}
	} else {
		text, err := url.PathUnescape(payload)
		if err != nil {
			return nil, fmt.Errorf("decode data url: %w", err)
		}
		data = []byte(text)
	}
	if len(data) > maxIconBytes {
		return nil, fmt.Errorf("icon is larger than %d bytes", maxIconBytes)
	}
	return data, nil
}

// sniffIcon returns the served content type of image bytes: png, ico, svg or jpeg.
func sniffIcon(data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("icon is empty")
	}
	switch typ := http.DetectContentType(data); typ {
	case "image/png", "image/x-icon", "image/jpeg":
		return typ, nil
	}
	head := bytes.ToLower(bytes.TrimSpace(data[:min(len(data), 1024)]))
	if bytes.HasPrefix(head, []byte("<svg")) || (bytes.HasPrefix(head, []byte("<?xml")) || bytes.HasPrefix(head, []byte("<!doctype svg"))) && bytes.Contains(head, []byte("<svg")) {
		return "image/svg+xml", nil
	}
	return "", errors.New("icon is not a png, ico, svg or jpeg image")
}

// fetchIcon loads, checks and caches the icon at source, retrying transient failures with
// backoff. A permanent failure (blocked address, wrong type, too large, a 4xx answer) is not
// retried.
func (m *Manager) fetchIcon(ctx context.Context, h *Hub, target, source, pageURL, key string) error {
	if err := m.allowIconHost(ctx, source, pageURL); err != nil {
		return err
	}
	var err error
	for attempt := 0; attempt < iconAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(m.iconBackoff[attempt-1]):
			}
		}
		var data []byte
		if data, err = m.loadIcon(ctx, h, target, source); err == nil {
			var typ string
			if typ, err = sniffIcon(data); err != nil {
				return err
			}
			return m.icons.put(key, typ, data)
		}
		var retry iconRetryable
		if !errors.As(err, &retry) {
			return err
		}
	}
	return err
}

// noteIcon starts bringing a live tab's favicon up to date when its page's icon address
// changed. The address is the page's declared icon; the box fetches it, never the client.
func (m *Manager) noteIcon(lt *liveTab, h *Hub, s TargetState) {
	source := iconSource(s.URL, s.FaviconURL, s.IconProbed, s.Loading)
	if source == "" {
		return
	}
	ask := source + " from " + hostOf(s.URL)
	m.mu.Lock()
	if m.iconSources[lt.id] == ask {
		m.mu.Unlock()
		return
	}
	m.iconSources[lt.id] = ask
	m.mu.Unlock()
	go m.refreshIcon(lt, h, source, s.URL, ask)
}

// hostOf is the host of a page address, which the private-address rule depends on.
func hostOf(pageURL string) string {
	u, err := url.Parse(pageURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func (m *Manager) iconCurrent(id, ask string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.iconSources[id] == ask
}

func (m *Manager) refreshIcon(lt *liveTab, h *Hub, source, pageURL, ask string) {
	id, target := lt.id, lt.target
	key := iconKey(source)
	path := faviconPath(id, key)
	_, at, cached := m.icons.get(key)
	if !cached || m.now().Sub(at) > iconFreshFor {
		if err := m.fetchCoalesced(h, target, source, pageURL, key); err != nil {
			if errors.Is(err, errIconBlocked) {
				slog.Warn("web favicon blocked", "code", LogFaviconBlocked, "tab", id, "source", source, "err", err)
			} else {
				slog.Warn("web favicon failed", "code", LogFaviconFailed, "tab", id, "source", source, "err", err)
			}
			if !cached && m.iconCurrent(id, ask) {
				m.report(lt, TabUpdate{FaviconURL: to("")})
			}
			return
		}
	}
	if m.iconCurrent(id, ask) {
		m.report(lt, TabUpdate{FaviconURL: &path})
	}
}

// fetchCoalesced runs one fetch per icon at a time and remembers a failure for a few minutes,
// so a site's pages do not each retry an icon that cannot be had.
func (m *Manager) fetchCoalesced(h *Hub, target, source, pageURL, key string) error {
	m.imuIcons.Lock()
	if until, bad := m.iconFailed[key]; bad && m.now().Before(until) {
		m.imuIcons.Unlock()
		return errors.New("icon failed recently")
	}
	if call, running := m.iconCalls[key]; running {
		m.imuIcons.Unlock()
		<-call.done
		return call.err
	}
	call := &iconCall{done: make(chan struct{})}
	m.iconCalls[key] = call
	m.imuIcons.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), iconFetchTimeout)
	call.err = m.fetchIcon(ctx, h, target, source, pageURL, key)
	cancel()

	m.imuIcons.Lock()
	delete(m.iconCalls, key)
	if call.err != nil && !errors.Is(call.err, errIconBlocked) {
		m.iconFailed[key] = m.now().Add(iconFailedFor)
	} else if call.err == nil {
		delete(m.iconFailed, key)
	}
	m.imuIcons.Unlock()
	close(call.done)
	return call.err
}

type iconCall struct {
	done chan struct{}
	err  error
}

// Favicon returns an icon of a tab: the version named by key, or the tab's current one when key
// is empty. A tab without an icon, and an icon the cache no longer holds, are favicon_not_found.
func (m *Manager) Favicon(id, key string) (Icon, error) {
	d, err := m.store.Tab(id)
	if err != nil {
		return Icon{}, err
	}
	if key == "" {
		key = faviconKey(d.FaviconURL)
	} else if !validIconKey(key) {
		return Icon{}, invalid("v must be %d hex characters", iconKeyLen)
	}
	if key != "" {
		if icon, _, ok := m.icons.get(key); ok {
			return icon, nil
		}
	}
	return Icon{}, Error{404, CodeFaviconNotFound, fmt.Sprintf("tab %s has no favicon", id)}
}

// SetFavicon stores the icon a device uploaded for a local tab (the box cannot fetch the icon of
// a page it does not run) and points the tab at it. contentType must be one of the served icon
// types; the bytes are checked against it.
func (m *Manager) SetFavicon(id, contentType string, data []byte) (Tab, error) {
	if len(data) > maxIconBytes {
		return Tab{}, Error{413, CodeFaviconTooLarge, fmt.Sprintf("the icon is over %d bytes", maxIconBytes)}
	}
	typ, err := sniffIcon(data)
	if err != nil {
		return Tab{}, invalid("%v", err)
	}
	declared := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	if declared == "image/vnd.microsoft.icon" {
		declared = "image/x-icon"
	}
	if declared != typ {
		return Tab{}, invalid("Content-Type %q does not match the image, which is %s", contentType, typ)
	}
	d, err := m.store.Tab(id)
	if err != nil {
		return Tab{}, err
	}
	if d.Where != WhereLocal {
		return Tab{}, notLocal(id)
	}
	key := iconKey(string(data))
	if err := m.icons.put(key, typ, data); err != nil {
		return Tab{}, internal("store icon of tab %s: %v", id, err)
	}
	return m.store.SetLocalIcon(id, key)
}
