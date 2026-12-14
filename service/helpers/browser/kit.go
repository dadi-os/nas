// Package browser is the browser helper's kit: its charter (charter.md), its tools, and the
// Chromium it drives over the DevTools protocol on a per-agent Chromium folder. Nothing else
// in Dadi opens or drives a browser.
package browser

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/helpers/sites"
	"github.com/dadi-os/nas/service/helpers/vault"
)

//go:embed charter.md
var charter string

const (
	// idleSleep is how long a browser task may sit idle before its Chromium is stopped. Waking
	// reopens the saved tabs, so a form filled and not yet saved is lost; it is long enough for
	// an agent to wait on an emailed code, and the memory sweep sleeps the longest-idle browser
	// sooner when the pool is short.
	idleSleep = 30 * time.Minute
	// stateTimeout bounds reading the open tabs for a task listing, which the runner does for
	// each browser concurrently and outside its lock.
	stateTimeout = 3 * time.Second
	// callTimeout bounds one tool call; downloadCallTimeout bounds the download tool, which waits for a file.
	callTimeout         = 90 * time.Second
	downloadCallTimeout = 10 * time.Minute
	// maxScreenshotBytes is the most a screenshot's PNG may weigh to reach the model; Dwar refuses a
	// picture over 10 MiB, which would fail every later request of the task.
	maxScreenshotBytes = 8 << 20
	// failuresAfter is how many failed calls in a row on one site make a failures fact; the fact
	// lists the latest failuresAfter errors, each cut to failureChars.
	failuresAfter = 3
	failureChars  = 160
	// staleContext is the protocol error of a page command sent to an execution context a navigation just replaced.
	staleContext = "Cannot find context with specified id"
	// extractMaxChars is the most characters of extracted data a result carries; the helper cannot read files.
	extractMaxChars = 8_000
	// downloadWait is how long a download started by a click or a URL may take to finish.
	downloadWait = 120 * time.Second
	// tabsNote is the memo key holding the URLs of the tabs a sleeping task reopens.
	tabsNote = "tabs"
	// profiledNote is the prefix of the memo keys marking the hosts whose site profile the task
	// has already been shown.
	profiledNote = "profiled:"
	// hostsNote is the memo key holding the host names navigated since the task's last report,
	// comma-separated.
	hostsNote = "hosts"
	// toolNoteSite records a fact about a site in its profile.
	toolNoteSite = "note_site"
)

// Launch is a Chromium that a Host started: its slot number and its DevTools websocket URL.
type Launch struct {
	ID     int
	CDPURL string
}

// Host starts and stops Chromium (with its X display) for the kit.
type Host interface {
	// StartBrowser starts a browser on the Chromium folder at profileDir.
	StartBrowser(profileDir string) (Launch, error)
	// StopBrowser stops the browser started as id.
	StopBrowser(id int)
	// AsDadi runs fn with the filesystem identity of the user the terminal helper's shell runs
	// as, so what fn creates in the dadi home belongs to that user.
	AsDadi(fn func() error) error
}

// Kit is the browser helper kind.
type Kit struct {
	host        Host
	chaavi      *vault.Client
	home        string
	browsersDir string
	cgroup      string
	profiles    *sites.Store
	mu          sync.Mutex
	sessions    map[string]*session
	busy        map[string]bool
}

// session is one task's running browser.
type session struct {
	// tabsErrAt is when a failed tab read was last logged, and tabsErrSkipped how many were not
	// logged since; see logTabsUnread.
	tabsErrAt      atomic.Int64
	tabsErrSkipped atomic.Int64
	mu             sync.Mutex
	id             int
	b              *Browser
	agent          string
	folder         string
	// chaavi is the vault client acting as this task's helper.
	chaavi *vault.Client
	// failures lists the errors of the calls in a row that failed on each site.
	failures map[string][]string
	// rows is how many rows the last extract returned.
	rows int
	// secrets are the vault values this session put into pages; they never leave in a result.
	secrets []string
	// shot is the picture the last screenshot call took; CallImage hands it on.
	shot *helpers.Image
}

// New builds the browser kit. browsersDir holds the per-agent Chromium folders
// (<browsersDir>/<agent>/1..n), cgroup is the cgroup whose memory limits how many browsers
// run, and home is the dadi home (downloads land in <home>/Inbox/Downloads). profiles holds what is
// known of each site. It fails when the cgroup's memory cannot be read.
func New(host Host, chaaviURL, home, browsersDir, cgroup string, profiles *sites.Store) (*Kit, error) {
	if _, err := readCgroup(cgroup); err != nil {
		return nil, fmt.Errorf("BROWSER_CGROUP %s: %w", cgroup, err)
	}
	return &Kit{
		host: host, chaavi: vault.New(chaaviURL),
		home: home, browsersDir: browsersDir, cgroup: cgroup, profiles: profiles,
		sessions: map[string]*session{}, busy: map[string]bool{},
	}, nil
}

// Kind is "browser".
func (k *Kit) Kind() string { return "browser" }

// Charter is charter.md.
func (k *Kit) Charter() string { return charter }

// IdleSleep is 30 minutes.
func (k *Kit) IdleSleep() time.Duration { return idleSleep }

// Room reports whether the browser cgroup has memory for one more browser.
func (k *Kit) Room() (bool, error) {
	m, err := readCgroup(k.cgroup)
	if err != nil {
		return false, err
	}
	return m.hasRoom(browserReserve), nil
}

// downloadsDir is where downloads land.
func (k *Kit) downloadsDir() string { return filepath.Join(k.home, helpers.DownloadsDir) }

// Wake starts a browser for t on one of its owner's Chromium folders and reopens the tabs
// it had when it slept.
func (k *Kit) Wake(t *helpers.Task) error {
	if err := k.Sleep(t); err != nil {
		return err
	}
	sites := sitesIn(t.Purpose)
	var urls []string
	if raw := t.Notes()[tabsNote]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &urls); err != nil {
			return fmt.Errorf("saved tabs of task/browser/%s: %w", t.ID, err)
		}
		for _, u := range urls {
			sites = append(sites, siteOf(u))
		}
	}
	folder, err := k.takeFolder(t.Owner, t.Folder, sites)
	if err != nil {
		return err
	}
	launch, err := k.host.StartBrowser(filepath.Join(k.browsersDir, t.Owner, folder))
	if err != nil {
		k.release(t.Owner, folder)
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	b, err := Connect(ctx, launch.CDPURL, k.downloadsDir())
	if err != nil {
		k.host.StopBrowser(launch.ID)
		k.release(t.Owner, folder)
		return err
	}
	s := &session{id: launch.ID, b: b, agent: t.Owner, folder: folder, chaavi: k.chaavi.As("browser-helper:" + t.Owner)}
	k.mu.Lock()
	k.sessions[t.ID] = s
	k.mu.Unlock()
	t.Resource, t.Folder = strconv.Itoa(launch.ID), folder
	t.Note("restore", "")
	if failed := k.restoreTabs(ctx, b, urls); failed != "" {
		t.Note("restore", failed)
	}
	return nil
}

// takeFolder reserves the Chromium folder a new browser of agent runs on and creates it when
// it is new.
func (k *Kit) takeFolder(agent, own string, sites []string) (string, error) {
	if agent == "" || strings.ContainsAny(agent, "/\\") || agent == "." || agent == ".." {
		return "", fmt.Errorf("owner %q cannot name a browser folder", agent)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	folders, err := agentFolders(k.browsersDir, agent, func(f string) bool { return k.busy[agent+"/"+f] })
	if err != nil {
		return "", err
	}
	name, create := chooseFolder(folders, own, sites)
	if create {
		if err := os.MkdirAll(filepath.Join(k.browsersDir, agent, name), 0o755); err != nil {
			return "", err
		}
	}
	k.busy[agent+"/"+name] = true
	return name, nil
}

// release frees a Chromium folder for the next browser.
func (k *Kit) release(agent, folder string) {
	k.mu.Lock()
	delete(k.busy, agent+"/"+folder)
	k.mu.Unlock()
}

// restoreTabs reopens urls in the fresh browser and returns a note naming those that did
// not load.
func (k *Kit) restoreTabs(ctx context.Context, b *Browser, urls []string) string {
	var failed []string
	for i, u := range urls {
		var tab *Tab
		var err error
		if i == 0 {
			tab, err = b.Tab(ctx, "")
		} else {
			tab, err = b.NewTab(ctx, "about:blank")
		}
		if err == nil {
			_, err = tab.Navigate(ctx, u, "domcontentloaded")
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", u, err))
		}
	}
	if len(failed) == 0 {
		return ""
	}
	return "tabs that did not reopen: " + strings.Join(failed, "; ")
}

// Sleep records t's open tabs and the sites its folder held, then stops its browser. The
// Chromium folder stays with the agent.
func (k *Kit) Sleep(t *helpers.Task) error {
	k.mu.Lock()
	s := k.sessions[t.ID]
	delete(k.sessions, t.ID)
	k.mu.Unlock()
	if s == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	if err := k.saveTabs(ctx, t, s); err != nil && !s.b.Closed() {
		slog.Error("browser tabs not saved at sleep", "code", "internal_error", "task", "browser/"+t.ID, "err", err)
	}
	if err := s.b.Close(); err != nil {
		slog.Error("browser connection close failed", "code", "internal_error", "task", "browser/"+t.ID, "err", err)
	}
	k.host.StopBrowser(s.id)
	k.release(s.agent, s.folder)
	t.Resource = ""
	return nil
}

// Halt stops t's browser as Sleep does; Chromium and its child processes end with it.
func (k *Kit) Halt(t *helpers.Task) error { return k.Sleep(t) }

// State lists the open tabs with their URL and title, or the tabs a sleeping task reopens.
func (k *Kit) State(t *helpers.Task) string {
	k.mu.Lock()
	s := k.sessions[t.ID]
	k.mu.Unlock()
	var lines []string
	if s == nil {
		var urls []string
		if raw := t.Notes()[tabsNote]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &urls); err != nil {
				return "Saved tabs unreadable: " + err.Error()
			}
		}
		for _, u := range urls {
			lines = append(lines, "  "+u)
		}
		if len(lines) == 0 {
			return "No tabs open."
		}
		return "Tabs (reopened on wake):\n" + strings.Join(lines, "\n")
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	tabs, err := s.b.Tabs(ctx)
	if err != nil {
		return "Tabs unknown: " + err.Error()
	}
	for _, tab := range tabs {
		mark := " "
		if tab.Front {
			mark = "*"
		}
		lines = append(lines, fmt.Sprintf("%s %s %s %s", mark, tab.ID[:min(8, len(tab.ID))], tab.URL, jsonString(tab.Title)))
	}
	out := "Tabs (* is in front):\n" + strings.Join(lines, "\n")
	if note := t.Notes()["restore"]; note != "" {
		out += "\n" + note
	}
	return out
}

// FrontURL is the URL of the tab in front, which is the page the browser's screen shows; it is
// empty while the browser is asleep or no tab is in front.
func (k *Kit) FrontURL(t *helpers.Task) string {
	k.mu.Lock()
	s := k.sessions[t.ID]
	k.mu.Unlock()
	if s == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	tabs, err := s.b.Tabs(ctx)
	if err != nil {
		s.logTabsUnread(t, err)
		return ""
	}
	return frontURL(tabs)
}

// tabsErrLogEvery is the longest a browser's failed tab reads go unlogged.
const tabsErrLogEvery = time.Minute

// logTabsUnread logs a failed tab read at most once a minute per browser, with how many were
// skipped since the last line. A Chromium that stopped answering fails every task listing, and
// hundreds of identical lines would bury the rest of the log.
func (s *session) logTabsUnread(t *helpers.Task, err error) {
	now := time.Now().UnixNano()
	last := s.tabsErrAt.Load()
	if now-last < int64(tabsErrLogEvery) || !s.tabsErrAt.CompareAndSwap(last, now) {
		s.tabsErrSkipped.Add(1)
		return
	}
	slog.Error("front tab not read", "code", "internal_error", "task", "browser/"+t.ID, "err", err, "skipped", s.tabsErrSkipped.Swap(0))
}

// frontURL is the URL of the tab marked in front, or "" when none is.
func frontURL(tabs []TabInfo) string {
	for _, tab := range tabs {
		if tab.Front {
			return tab.URL
		}
	}
	return ""
}

// session returns t's running browser, starting it again first when its Chromium is gone
// (killed for memory or crashed). Nothing a tool was asked to do has run yet at that point.
func (k *Kit) session(t *helpers.Task) (*session, error) {
	k.mu.Lock()
	s := k.sessions[t.ID]
	k.mu.Unlock()
	if s != nil && !s.b.Closed() {
		return s, nil
	}
	if err := k.Wake(t); err != nil {
		return nil, fmt.Errorf("the browser had stopped and could not be started again: %w", err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.sessions[t.ID], nil
}

// Tools are look, act, find, extract, screenshot, tabs, navigate, vault_find, vault_fill, vault_save, vault_trash, download and upload.
func (k *Kit) Tools() []helpers.ToolSpec {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	obj := func(required []string, props map[string]any) map[string]any {
		props["tab"] = str("Tab id from tabs or the state; default the tab in front")
		return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": props}
	}
	action := map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"type"},
		"properties": map[string]any{
			"type":      map[string]any{"type": "string", "enum": []string{"click", "type", "select", "key", "scroll", "check", "upload", "wait", "dialog"}},
			"ref":       str("Element ref from look or find (click, type, select, check, upload; optional for key and scroll)"),
			"text":      str("type: the text; wait: text to wait for; dialog: answer to a prompt"),
			"value":     str("select: the option's value or label"),
			"key":       str("key: a key or chord such as Enter, Escape, Control+Enter"),
			"submit":    map[string]any{"type": "boolean", "description": "type: press Enter afterwards"},
			"double":    map[string]any{"type": "boolean", "description": "click: double click"},
			"checked":   map[string]any{"type": "boolean", "description": "check: the state to leave it in (default true)"},
			"paths":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "upload: absolute file paths on this machine"},
			"direction": str("scroll without a ref: up, down, top or bottom"),
			"amount":    map[string]any{"type": "integer", "description": "scroll: pixels (default 600)"},
			"ms":        map[string]any{"type": "integer", "description": "wait: milliseconds (default 10000 for text)"},
			"accept":    map[string]any{"type": "boolean", "description": "dialog: accept (default) or dismiss"},
		},
	}
	return []helpers.ToolSpec{
		{Name: "look", Description: "See a page: its URL, title and a compact outline of interactive elements and landmarks, each with a ref (e12) that stays with its element between looks. Frames and open shadow roots are included. scope (a ref, or text on the page) returns just that region. Never the whole DOM.", InputSchema: obj(nil, map[string]any{"scope": str("A ref or text naming the region to read")})},
		{Name: "act", Description: "Do a batch of actions in order on a tab (click, type, select, key, scroll, check, upload, wait, dialog), for example a whole form in one call. Each waits for its element to be visible, stable, enabled and uncovered, and scrolls it into view. Returns what changed: the new URL, new tabs, downloads, an open dialog and the new outline lines. It stops at the first action that fails and never repeats it; look before you try again.", InputSchema: obj([]string{"actions"}, map[string]any{"actions": map[string]any{"type": "array", "items": action, "description": "Actions to run in order"}})},
		{Name: "find", Description: "Refs of the elements anywhere on the page, frames and shadow roots included, whose text, role or label contains query.", InputSchema: obj([]string{"query"}, map[string]any{"query": str("Text, role or label to match")})},
		{Name: "extract", Description: "Read a table, list or the page's text into rows, following next-page or load-more controls for up to pages pages. format table gives CSV, json an array of objects, text the page text. A result over 8,000 characters is cut with a note; narrow what to read the rest.", InputSchema: obj([]string{"what", "format"}, map[string]any{
			"what":   str("What to read, such as \"the transactions table\""),
			"format": map[string]any{"type": "string", "enum": []string{"table", "json", "text"}},
			"pages":  map[string]any{"type": "integer", "description": "Most pages or load-more clicks to follow (default 1)"},
			"next":   str("Text of the next-page or load-more control, when it is not Next or Load more"),
		})},
		{Name: "screenshot", Description: "Take a PNG of the tab, or of the element at scope (a ref): the picture comes back in the result for you to look at, and its path with it. Use it for what an outline cannot show: canvas, charts, layout, captchas. Only your newest few screenshots stay in view; older ones read as their path.", InputSchema: obj(nil, map[string]any{"scope": str("A ref to capture just that element")})},
		{Name: "tabs", Description: "Manage tabs. With no arguments, list them. open loads a URL in a new tab, switch brings a tab to the front, close closes one.", InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"open": str("URL to open in a new tab"), "switch": str("Tab id to bring to the front"), "close": str("Tab id to close")}}},
		{Name: "navigate", Description: "Load a URL in a tab and wait for it (wait: load, domcontentloaded or networkidle). Returns the outline. A URL that turns into a file download returns the download.", InputSchema: obj([]string{"url"}, map[string]any{"url": str("Address to load"), "wait": map[string]any{"type": "string", "enum": []string{"load", "domcontentloaded", "networkidle"}}})},
		{Name: "vault_find", Description: "List the Chaavi folders and items: name, id, folder (or NO FOLDER), type, a login's username and sites, a card's, identity's, passport's, license's or bank account's non-secret values (name, address, expiry, brand), and the names of its secret fields, which are never shown. query matches names and text, site a login's address, kind an item type (login, card, identity, passport, driversLicense, bankAccount, sshKey, note).", InputSchema: obj(nil, map[string]any{
			"query": str("Text in the item's name or public values"), "site": str("A login's site, such as amazon.com"),
			"kind": map[string]any{"type": "string", "enum": []string{"login", "card", "identity", "passport", "driversLicense", "bankAccount", "sshKey", "note"}},
		})},
		{Name: "vault_fill", Description: "Fill the page from Chaavi; values go from the vault into the page and are never shown to you. With no item it signs in with the login for the tab's site (or site): passkey first (loaded into the tab, page reloaded), the single sign-on link, Okta's Next and Security Key row, then the username and password step by step, remember this device ticked, and an authenticator code when the login has a key; the result is the signed-in page or the page that blocks it, and needs_code when a code is texted or emailed (ask for it). With item (name or id) it uses that item: a login of any site, or a card, identity, address, passport, license or bank account, filling each control it recognizes by autocomplete token or label (selects pick the month or year option) and naming the controls left alone. fields maps given fields of the item to given refs (field, ref; field is password, totp, number, code, ssn, passportNumber, accountNumber, iban, custom:<name>, ...) for what a form fill misses. Look at the page again after, and call again for the next step.", InputSchema: obj(nil, map[string]any{
			"item": str("Item's name or id; default the login for the page's site"), "site": str("Domain to sign in to; default the tab's"),
			"use":   map[string]any{"type": "string", "enum": []string{"passkey", "login", "totp"}, "description": "Force the passkey, only the username and password (skip the passkey), or the authenticator code into the page's code field"},
			"scope": str("Ref of one form or region when the page has several (billing and shipping); turns a login into a plain form fill"),
			"only":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Fill only these fields (number, expMonth, address1, ...)"}, "skip": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Fields to leave alone"},
			"fields": map[string]any{"type": "array", "description": "Type these fields of item into these refs", "items": obj([]string{"field", "ref"}, map[string]any{"field": str("Which field of the item"), "ref": str("Ref of the control")})},
			"submit": map[string]any{"type": "boolean", "description": "With fields: press Enter after the last"}, "tab": str("Tab id; default the front tab"),
		})},
		{Name: "vault_save", Description: "Create or update one Chaavi item of any type, filed in a folder, in one call: logins, cards, identities and addresses, passports, driver's licenses, bank accounts, SSH keys, secure notes, custom fields. Without item it creates (kind and name required) after refusing a duplicate (same name, or a login for that site and username: update that one instead). With item (name or id) it edits: changed fields, rename, move to folder, rotate a password, add a site, remove custom fields. A secret field (password, totp, number, code, ssn, passportNumber, licenseNumber, accountNumber, pin, iban, privateKey, notes, hidden custom) takes its value from a page ref (the control's value or the element's text), never as text; plain fields (username, names, address lines, brand, expMonth, ...) may be given as value. generate has Chaavi make the login's password. Every item needs a folder: pass the existing folder that fits what it is (vault_find lists them), or new_folder to create one named in the same style. Values are never shown; the result says stored.", InputSchema: obj(nil, map[string]any{
			"item": str("Existing item's name or id to update; omit to create"), "kind": map[string]any{"type": "string", "enum": []string{"login", "card", "identity", "passport", "driversLicense", "bankAccount", "sshKey", "note"}},
			"name":   str("Name of the new item (or the new name), by the vault's convention: the site or thing as it is called, such as \"Amazon\", \"Capital One Quicksilver\"; \"Name (account)\" when a site has several"),
			"folder": str("Folder to file in or move to, such as Finance or Development/fliks-gg"), "new_folder": map[string]any{"type": "boolean", "description": "Create folder when it does not exist"},
			"site": str("A login's address, such as https://amazon.com"), "generate": map[string]any{"type": "boolean", "description": "Have Chaavi make the login's password"}, "length": map[string]any{"type": "integer"},
			"fields": map[string]any{"type": "array", "description": "Fields to store", "items": obj([]string{"field"}, map[string]any{
				"field": str("username, password, totp, number, code, address1, passportNumber, ..., notes or custom:<name>"), "type": str("A custom field's text or hidden (hidden when read from a ref)"), "value": str("A plain value; never for a secret"), "ref": str("Ref of the control or element on the page that holds the value"),
			})},
			"remove": map[string]any{"type": "array", "items": str("custom:<name> to delete"), "description": "Custom fields to delete"}, "tab": str("Tab id; default the front tab"),
		})},
		{Name: "vault_trash", Description: "Move a Chaavi item (name or id) to the trash, where a Chaavi client can restore it, such as a duplicate or a closed account.", InputSchema: obj([]string{"item"}, map[string]any{"item": str("The item's name or id")})},
		{Name: "download", Description: "Get a file: give url to load it, or ref to click the control that starts it. With neither, list the downloads so far. Files land in ~/Inbox/Downloads under their own names and come back as paths.", InputSchema: obj(nil, map[string]any{"url": str("Address of the file"), "ref": str("Ref of the control that downloads it")})},
		{Name: toolNoteSite, Description: "Record a fact you learned for certain about a site in its profile, which every later helper is shown the first time it loads that host. field is sign_in (value {method: passkey, login or decs, item: the Chaavi item's title, none for decs}), time_zone_shown (value: the zone the site shows, as a string) or blocks (value: the symptom that stops work there, as a string). One field per call.", InputSchema: obj([]string{"host", "field", "value"}, map[string]any{
			"host":  str("The host name, such as d2l.msu.edu"),
			"field": map[string]any{"type": "string", "enum": []string{sites.FieldSignIn, sites.FieldTimeZone, sites.FieldBlocks}},
			"value": map[string]any{"description": "The value for the field: an object for sign_in, a string for the others"},
		})},
		{Name: "upload", Description: "Attach files to a file input by absolute path. ref may be the file input itself (also in a frame or shadow root) or the control that opens the upload; the files go to the file chooser it opens or the input it adds.", InputSchema: obj([]string{"ref", "paths"}, map[string]any{"ref": str("Ref of the input or of the control that opens the upload"), "paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}})},
	}
}

type input struct {
	Tab       string          `json:"tab"`
	Scope     string          `json:"scope"`
	Actions   []Action        `json:"actions"`
	Query     string          `json:"query"`
	What      string          `json:"what"`
	Format    string          `json:"format"`
	Pages     int             `json:"pages"`
	Next      string          `json:"next"`
	Open      string          `json:"open"`
	Switch    string          `json:"switch"`
	Close     string          `json:"close"`
	URL       string          `json:"url"`
	Wait      string          `json:"wait"`
	Ref       string          `json:"ref"`
	Paths     []string        `json:"paths"`
	Site      string          `json:"site"`
	Item      string          `json:"item"`
	Use       string          `json:"use"`
	Host      string          `json:"host"`
	Field     string          `json:"field"`
	Value     json.RawMessage `json:"value"`
	Kind      string          `json:"kind"`
	Submit    bool            `json:"submit"`
	Username  string          `json:"username"`
	Length    int             `json:"length"`
	Name      string          `json:"name"`
	Folder    string          `json:"folder"`
	NewFolder bool            `json:"new_folder"`
	Generate  bool            `json:"generate"`
	Remove    []string        `json:"remove"`
	Only      []string        `json:"only"`
	Skip      []string        `json:"skip"`
	Fields    []saveField     `json:"fields"`
}

// Call is CallImage without the picture.
func (k *Kit) Call(t *helpers.Task, name string, raw json.RawMessage) (string, error) {
	out, _, err := k.CallImage(t, name, raw)
	return out, err
}

// CallImage runs one tool on t's browser, returning the picture a screenshot took. A failure is
// returned as the tool's error and is never retried.
func (k *Kit) CallImage(t *helpers.Task, name string, raw json.RawMessage) (string, *helpers.Image, error) {
	var in input
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", nil, fmt.Errorf("invalid input: %w", err)
	}
	if name == toolNoteSite {
		if err := k.profiles.Note(in.Host, in.Field, in.Value); err != nil {
			return "", nil, err
		}
		return "noted " + in.Field + " for " + in.Host, nil, nil
	}
	s, err := k.session(t)
	if err != nil {
		return "", nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	timeout := callTimeout
	if name == "download" {
		timeout = downloadCallTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := k.dispatch(ctx, t, s, name, in)
	out = vault.Scrub(out, s.secrets)
	if err != nil && len(s.secrets) > 0 {
		err = errors.New(vault.Scrub(err.Error(), s.secrets))
	}
	if saveErr := k.saveTabs(ctx, t, s); saveErr != nil {
		slog.Error("browser tabs not saved", "code", "internal_error", "task", "browser/"+t.ID, "err", saveErr)
	}
	if err != nil {
		err = fmt.Errorf("%w%s", err, k.noteFailure(ctx, s, in, err))
	} else {
		k.noteSuccess(ctx, s, in)
		if name == "navigate" {
			out += k.profileNote(t, in.URL)
			noteHost(t, in.URL)
		}
		if name == "navigate" || name == "act" || name == "vault_fill" {
			noteHost(t, k.FrontURL(t))
		}
	}
	img := s.shot
	s.shot = nil
	return out, img, err
}

// noteHost adds the host of address to the hosts the task has navigated since its last report,
// once each, in first-visit order.
func noteHost(t *helpers.Task, address string) {
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return
	}
	host := strings.ToLower(u.Hostname())
	known := strings.Split(t.Notes()[hostsNote], ",")
	if slices.Contains(known, host) {
		return
	}
	t.Note(hostsNote, strings.Trim(strings.Join(append(known, host), ","), ","))
}

// TakeHosts is the host names the task navigated since the last call, in first-visit order, and
// forgets them.
func (k *Kit) TakeHosts(t *helpers.Task) []string {
	joined := t.Notes()[hostsNote]
	if joined == "" {
		return nil
	}
	t.Note(hostsNote, "")
	return strings.Split(joined, ",")
}

// Progress is the key of what a successful call of tool brought that is new: an extract its
// rows, and any other call its result, so an act that changed the page is news even when the
// address stays (a Workday wizard fills many fields on one URL). A key that came up earlier in
// the steer is no progress.
func (k *Kit) Progress(t *helpers.Task, tool, result string) string {
	switch tool {
	case "extract":
		k.mu.Lock()
		s := k.sessions[t.ID]
		k.mu.Unlock()
		if s == nil {
			return ""
		}
		s.mu.Lock()
		rows := s.rows
		s.mu.Unlock()
		if rows == 0 {
			return ""
		}
	}
	if strings.TrimSpace(result) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(result))
	return tool + ":" + hex.EncodeToString(sum[:])
}

// shorten cuts s to max characters with an ellipsis.
func shorten(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// callSite is the site a call worked on: its URL's, else the front tab's.
func callSite(ctx context.Context, s *session, in input) string {
	if site := siteOf(in.URL); site != "" {
		return site
	}
	tabs, err := s.b.Tabs(ctx)
	if err != nil {
		return ""
	}
	for _, tab := range tabs {
		if tab.Front {
			return siteOf(tab.URL)
		}
	}
	return ""
}

// noteFailure counts a failed call against its site and, from failuresAfter failures in a row,
// returns the fact: how many calls failed on the site and the latest errors.
func (k *Kit) noteFailure(ctx context.Context, s *session, in input, failure error) string {
	site := callSite(ctx, s, in)
	if site == "" {
		return ""
	}
	if s.failures == nil {
		s.failures = map[string][]string{}
	}
	s.failures[site] = append(s.failures[site], shorten(strings.Join(strings.Fields(failure.Error()), " "), failureChars))
	errs := s.failures[site]
	if len(errs) < failuresAfter {
		return ""
	}
	return fmt.Sprintf("\n[failures] %d calls in a row failed on %s: %s", len(errs), site, strings.Join(errs[len(errs)-failuresAfter:], "; "))
}

// profileNote is the profile of the host of address, once for each host in a task, and "" when
// it was shown or the host has none.
func (k *Kit) profileNote(t *helpers.Task, address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if t.Notes()[profiledNote+host] != "" {
		return ""
	}
	p, found, err := k.profiles.Get(host)
	if err != nil {
		return "\n[site profile " + host + " not read] " + err.Error()
	}
	if !found {
		return ""
	}
	t.Note(profiledNote+host, "1")
	if text := sites.Describe(host, p); text != "" {
		return "\n" + text
	}
	return ""
}

// noteSuccess clears a site's run of failures.
func (k *Kit) noteSuccess(ctx context.Context, s *session, in input) {
	if len(s.failures) == 0 {
		return
	}
	delete(s.failures, callSite(ctx, s, in))
}

// saveTabs keeps the URLs of t's open tabs, which a wake reopens, and notes the sites they
// show against the session's Chromium folder.
func (k *Kit) saveTabs(ctx context.Context, t *helpers.Task, s *session) error {
	tabs, err := s.b.Tabs(ctx)
	if err != nil {
		return err
	}
	var urls []string
	for _, tab := range tabs {
		if strings.HasPrefix(tab.URL, "http://") || strings.HasPrefix(tab.URL, "https://") {
			urls = append(urls, tab.URL)
		}
	}
	raw, err := json.Marshal(urls)
	if err != nil {
		return err
	}
	t.Note(tabsNote, string(raw))
	if sites := openSites(tabs); len(sites) > 0 {
		return recordSites(k.browsersDir, s.agent, s.folder, sites, time.Now())
	}
	return nil
}

// tab resolves the tab a call acts on and brings it to the front.
func (s *session) tab(ctx context.Context, id string) (*Tab, error) {
	if id != "" {
		return s.b.OtherTab(ctx, id)
	}
	return s.b.Tab(ctx, "")
}

// retriesStale names the tools dispatch runs once more when the page replaced its execution
// context under the first try. act, upload and download are left out: they change the page, and
// a batch never repeats. navigate retries inside itself.
var retriesStale = map[string]bool{"look": true, "find": true, "extract": true, "screenshot": true, "vault_fill": true}

// dispatch runs the named tool.
func (k *Kit) dispatch(ctx context.Context, t *helpers.Task, s *session, name string, in input) (string, error) {
	loaded := func() error {
		tab, err := s.tab(ctx, in.Tab)
		if err != nil {
			return err
		}
		return tab.waitLoad(ctx, "load")
	}
	return retryStale(name, loaded, func() (string, error) { return k.dispatchOnce(ctx, t, s, name, in) })
}

// retryStale runs try, and once more when tool name is in retriesStale and the first try failed
// on a replaced execution context: the retry waits for the new document with loaded first, so a
// redirect chain has finished. A failed wait is the error.
func retryStale(name string, loaded func() error, try func() (string, error)) (string, error) {
	out, err := try()
	if err != nil && retriesStale[name] && strings.Contains(err.Error(), staleContext) {
		if err := loaded(); err != nil {
			return "", err
		}
		return try()
	}
	return out, err
}

// dispatchOnce is one try of dispatch.
func (k *Kit) dispatchOnce(ctx context.Context, t *helpers.Task, s *session, name string, in input) (string, error) {
	switch name {
	case "tabs":
		return k.tabs(ctx, s, in)
	case "vault_find":
		return k.vaultFind(s, in)
	case "vault_trash":
		return s.chaavi.Trash(in.Item)
	}
	tab, err := s.tab(ctx, in.Tab)
	if err != nil {
		return "", err
	}
	switch name {
	case "look":
		if d := tab.dialogNow(); d != nil {
			return fmt.Sprintf("a %s dialog is open: %s\nanswer it with an act dialog action", d.Type, jsonString(d.Message)), nil
		}
		return tab.Look(ctx, in.Scope)
	case "act":
		return tab.Act(ctx, in.Actions)
	case "find":
		return tab.Find(ctx, in.Query)
	case "extract":
		return k.extract(ctx, s, tab, in)
	case "screenshot":
		out, img, err := k.screenshot(ctx, t, s, tab, in)
		s.shot = img
		return out, err
	case "navigate":
		return k.navigate(ctx, tab, in)
	case "vault_save":
		return k.vaultSave(ctx, s, tab, in)
	case "vault_fill":
		return k.vaultFill(ctx, s, tab, in)
	case "download":
		return k.download(ctx, s, tab, in)
	case "upload":
		files, err := tab.Upload(ctx, in.Ref, in.Paths)
		if err != nil {
			return "", err
		}
		return "uploaded " + files, nil
	}
	return "", fmt.Errorf("unknown tool %s", name)
}

// tabs lists, opens, switches and closes tabs.
func (k *Kit) tabs(ctx context.Context, s *session, in input) (string, error) {
	var note string
	switch {
	case in.Open != "":
		tab, err := s.b.NewTab(ctx, "about:blank")
		if err != nil {
			return "", err
		}
		d, err := tab.Navigate(ctx, in.Open, "load")
		if err != nil {
			return "", err
		}
		note = "opened " + tab.id
		if d != nil {
			note += "; the address started a download: " + describeDownload(*d)
		}
	case in.Switch != "":
		tab, err := s.b.OtherTab(ctx, in.Switch)
		if err != nil {
			return "", err
		}
		note = "in front: " + tab.id
	case in.Close != "":
		tabs, err := s.b.Tabs(ctx)
		if err != nil {
			return "", err
		}
		var id string
		for _, tab := range tabs {
			if tab.ID == in.Close || (len(in.Close) >= 4 && strings.HasPrefix(tab.ID, in.Close)) {
				id = tab.ID
			}
		}
		if id == "" {
			return "", fmt.Errorf("no tab %q", in.Close)
		}
		if err := s.b.CloseTab(ctx, id); err != nil {
			return "", err
		}
		note = "closed " + id
	}
	tabs, err := s.b.Tabs(ctx)
	if err != nil {
		return "", err
	}
	var lines []string
	if note != "" {
		lines = append(lines, note)
	}
	for _, tab := range tabs {
		mark := " "
		if tab.Front {
			mark = "*"
		}
		lines = append(lines, fmt.Sprintf("%s %s %s %s", mark, tab.ID, tab.URL, jsonString(tab.Title)))
	}
	if len(tabs) == 0 {
		lines = append(lines, "no tabs open")
	}
	return strings.Join(lines, "\n"), nil
}

// describeDownload says where a finished download went.
func describeDownload(d Download) string {
	if d.Path == "" {
		return fmt.Sprintf("%s (%s)", d.Name, d.State)
	}
	return fmt.Sprintf("%s saved to %s", d.Name, d.Path)
}

// navigate loads a URL and returns the outline, or the download the URL turned into. When the
// page replaced its execution context under the first try, it waits for the new document to load
// and tries once more.
func (k *Kit) navigate(ctx context.Context, tab *Tab, in input) (string, error) {
	out, err := k.navigateOnce(ctx, tab, in)
	if err != nil && strings.Contains(err.Error(), staleContext) {
		if err := tab.waitLoad(ctx, "load"); err != nil {
			return "", err
		}
		return k.navigateOnce(ctx, tab, in)
	}
	return out, err
}

// navigateOnce is one try of navigate.
func (k *Kit) navigateOnce(ctx context.Context, tab *Tab, in input) (string, error) {
	if _, err := url.ParseRequestURI(in.URL); err != nil {
		return "", fmt.Errorf("url must be a full address: %w", err)
	}
	d, err := tab.Navigate(ctx, in.URL, in.Wait)
	if err != nil {
		return "", err
	}
	if d != nil {
		if d.State == "inProgress" {
			finished, err := tab.b.waitDownload(ctx, tab.b.DownloadCount()-1, downloadWait)
			if err != nil {
				return "", err
			}
			d = &finished
		}
		return "download: " + describeDownload(*d), nil
	}
	return tab.LookRendered(ctx)
}

// download loads a URL or clicks a control and reports the file it saved; with neither it
// lists the downloads so far.
func (k *Kit) download(ctx context.Context, s *session, tab *Tab, in input) (string, error) {
	switch {
	case in.URL != "":
		return k.navigate(ctx, tab, in)
	case in.Ref != "":
		from := s.b.DownloadCount()
		if err := tab.Click(ctx, in.Ref, false); err != nil {
			return "", err
		}
		d, err := s.b.waitDownload(ctx, from, downloadWait)
		if err != nil {
			return "", fmt.Errorf("clicking %s: %w", in.Ref, err)
		}
		return "download: " + describeDownload(d), nil
	}
	list := s.b.Downloads()
	if len(list) == 0 {
		return "no downloads yet; downloads land in " + k.downloadsDir(), nil
	}
	var lines []string
	for _, d := range list {
		lines = append(lines, describeDownload(d))
	}
	return strings.Join(lines, "\n"), nil
}

// taskDir is the directory for files t's helper makes.
func (k *Kit) taskDir(t *helpers.Task) (string, error) {
	dir := filepath.Join(k.home, helpers.WorkDir, t.ID)
	return dir, k.host.AsDadi(func() error { return os.MkdirAll(dir, 0o755) })
}

// writeFile saves data at path, making its folder, as the dadi user so the terminal helper's
// shell can use what the browser helper made.
func (k *Kit) writeFile(path string, data []byte) error {
	return k.host.AsDadi(func() error {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, data, 0o644)
	})
}

// extract reads rows and returns them inline, cut at extractMaxChars.
func (k *Kit) extract(ctx context.Context, s *session, tab *Tab, in input) (string, error) {
	got, err := tab.Extract(ctx, ExtractOptions{What: in.What, Format: in.Format, Pages: in.Pages, Next: in.Next})
	if err != nil {
		return "", err
	}
	s.rows = got.Rows
	return clipText(got.Data, extractMaxChars, "narrow what to read the rest"), nil
}

// screenshot saves a PNG and returns it with its path, so the model sees the page itself.
func (k *Kit) screenshot(ctx context.Context, t *helpers.Task, s *session, tab *Tab, in input) (string, *helpers.Image, error) {
	params := map[string]any{"format": "png"}
	hidden := 0
	if len(s.secrets) > 0 {
		restore, n, refusal, err := tab.maskSecrets(ctx, s.secrets)
		if err != nil {
			return "", nil, err
		}
		if refusal != "" {
			return "no screenshot was taken: " + refusal + "; read the page with look, which hides vault values", nil, nil
		}
		defer restore()
		hidden = n
	}
	if in.Scope != "" {
		el, err := tab.resolve(ctx, in.Scope)
		if err != nil {
			return "", nil, err
		}
		if err := tab.b.c.send(ctx, el.f.sess, "DOM.scrollIntoViewIfNeeded", map[string]any{"objectId": el.oid}, nil); err != nil {
			return "", nil, err
		}
		x, y, w, h, err := el.box(ctx)
		if err != nil {
			return "", nil, err
		}
		params["clip"] = map[string]any{"x": x, "y": y, "width": w, "height": h, "scale": 1}
	}
	var shot struct {
		Data string `json:"data"`
	}
	if err := tab.b.c.send(ctx, tab.sid, "Page.captureScreenshot", params, &shot); err != nil {
		return "", nil, err
	}
	png, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		return "", nil, err
	}
	dir, err := k.taskDir(t)
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, fmt.Sprintf("screenshot-%d.png", time.Now().UnixNano()))
	if err := k.writeFile(path, png); err != nil {
		return "", nil, err
	}
	if len(png) > maxScreenshotBytes {
		return fmt.Sprintf("screenshot saved to %s but not shown: it is %d MiB, over what the model reads; take it again with a smaller scope", path, len(png)>>20), nil, nil
	}
	note := ""
	if hidden > 0 {
		note = "; vault values on the page are drawn as dots"
	}
	return "screenshot saved to " + path + note, &helpers.Image{MediaType: "image/png", Data: shot.Data}, nil
}

// maskSecrets hides every place the page shows a vault value, for a screenshot: the fields the
// kit filled, any other field or select holding one, and each occurrence in the page's text
// (a greeting, a confirmation line). It returns what puts the page back and how many things it
// hid. A page it cannot mask, or a frame it cannot read, comes back as refusal, the reason no
// picture should be taken, with the page as it was. A value under four characters is hidden
// only in the fields the kit filled; elsewhere in the page it is not recognised, and text
// drawn into a canvas or an image is not read.
func (t *Tab) maskSecrets(ctx context.Context, secrets []string) (restore func(), hidden int, refusal string, err error) {
	frames, err := t.framesInOrder(ctx)
	if err != nil {
		return nil, 0, "", err
	}
	restore = func() {
		for _, f := range frames {
			if err := t.eval(ctx, f, "("+unmaskSecretsScript+")()", nil); err != nil {
				slog.Warn("screenshot mask not removed", "task", "browser", "err", err)
			}
		}
	}
	forms, err := json.Marshal(vault.Forms(secrets))
	if err != nil {
		return nil, 0, "", err
	}
	for _, f := range frames {
		var got struct {
			Hidden int    `json:"hidden"`
			Refuse string `json:"refuse"`
		}
		if err := t.eval(ctx, f, fmt.Sprintf("(%s)(%s)", maskSecretsScript, forms), &got); err != nil {
			restore()
			return nil, 0, "a frame of the page could not be read, so it cannot be checked for a vault value", nil
		}
		hidden += got.Hidden
		if got.Refuse != "" {
			restore()
			return nil, 0, got.Refuse, nil
		}
	}
	return restore, hidden, "", nil
}

// openSites is the sites of the open tabs, sorted.
func openSites(tabs []TabInfo) []string {
	seen := map[string]bool{}
	var out []string
	for _, tab := range tabs {
		if site := siteOf(tab.URL); site != "" && !seen[site] {
			seen[site] = true
			out = append(out, site)
		}
	}
	sort.Strings(out)
	return out
}
