// Package browser is the browser helper's kit: its charter (charter.md), its tools, and the
// tabs it drives over the DevTools protocol in a workspace of the browser tree. A helper owns
// no browser: it holds tabs, and the hub of the workspace's Chromium gives it the one session
// each page has.
package browser

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/helpers/sites"
	"github.com/dadi-os/nas/service/helpers/vault"
	"github.com/dadi-os/nas/service/web"
)

//go:embed charter.md
var charter string

const (
	// wakeTimeout bounds opening a tab for a task, which may start the workspace's Chromium.
	wakeTimeout = 60 * time.Second
	// closeTimeout bounds closing a task's tab.
	closeTimeout = 10 * time.Second
	// callTimeout bounds one tool call; downloadCallTimeout bounds the download tool, which waits for a file.
	callTimeout         = 90 * time.Second
	downloadCallTimeout = 10 * time.Minute
	// maxScreenshotBytes is the most a screenshot's PNG may weigh to reach the model; Dwar refuses a
	// picture over 10 MiB, which would fail every later request of the run.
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
	// toolNoteSite records a fact about a site in its profile.
	toolNoteSite = "note_site"
	// LogTabCloseHeld is a task's tab whose page held its close with a beforeunload prompt.
	LogTabCloseHeld = "tab_close_held"
)

// Kit is the browser helper: it opens agent tabs and works them with its tools.
type Kit struct {
	web      *web.Manager
	agents   *Agents
	asDadi   func(fn func() error) error
	chaavi   *vault.Client
	home     string
	cache    string
	profiles *sites.Store
	mu       sync.Mutex
	sessions map[string]*session
}

// session is one tab's running browser, kept while the tab lives.
type session struct {
	mu sync.Mutex
	b  *Browser
	// chaavi is the vault client acting as this tab's helper.
	chaavi *vault.Client
	// failures lists the errors of the calls in a row that failed on each site.
	failures map[string][]string
	// rows is how many rows the last extract returned.
	rows int
	// secrets are the vault values this session put into pages; they never leave in a result.
	secrets []string
	// shot is the picture the last screenshot call took; Call hands it on.
	shot *helpers.Image
	// profiled is the hosts whose site profile this tab has been shown; hosts the host names
	// navigated since the last report, in first-visit order.
	profiled map[string]bool
	hosts    []string
}

// New builds the browser kit. Agents' tabs open in their own workspaces (agents finds them).
// asDadi runs a function as the user the terminal helper's shell runs as, so that files the
// browser helper makes belong to that user; downloads land in <home>/Inbox/Downloads and the
// files it makes under cache. profiles holds what is known of each site.
func New(m *web.Manager, agents *Agents, asDadi func(fn func() error) error, chaaviURL, home, cache string, profiles *sites.Store) *Kit {
	return &Kit{web: m, agents: agents, asDadi: asDadi, chaavi: vault.New(chaaviURL), home: home, cache: cache, profiles: profiles, sessions: map[string]*session{}}
}

// Kind is helpers.BrowserKind.
func (k *Kit) Kind() string { return helpers.BrowserKind }

// Charter is charter.md.
func (k *Kit) Charter() string { return charter }

// downloadsDir is where downloads land.
func (k *Kit) downloadsDir() string { return filepath.Join(k.home, helpers.DownloadsDir) }

// failure turns an error of the browser tree into the runner's error with its status and code.
func failure(err error) error {
	var e web.Error
	if errors.As(err, &e) {
		return helpers.Error{Status: e.Status, Code: e.Code, Message: e.Message}
	}
	return err
}

// Open makes a blank tab in agent's workspace, made on the agent's first use, and returns its id.
func (k *Kit) Open(ctx context.Context, agent string) (string, error) {
	ws, err := k.agents.Workspace(agent)
	if err != nil {
		return "", failure(err)
	}
	tab, err := k.web.CreateTabBy(ctx, ws, web.TabCreate{URL: "about:blank"}, "agent:"+agent)
	if err != nil {
		return "", failure(err)
	}
	return tab.ID, nil
}

// Tabs lists agent's open tabs, not the popups they opened.
func (k *Kit) Tabs(agent string) []helpers.TabSummary {
	ws, ok := k.agents.existing(agent)
	if !ok {
		return nil
	}
	var out []helpers.TabSummary
	for _, tab := range k.web.Store().Tree().Tabs {
		if tab.WorkspaceID == ws && tab.OpenedBy == "" {
			out = append(out, helpers.TabSummary{Tab: tab.ID, Domain: tab.Domain, Title: tab.Title, URL: tab.URL, LastUsedAt: tab.LastUsedAt})
		}
	}
	return out
}

// Owns reports whether tab is an open tab of agent's workspace.
func (k *Kit) Owns(agent, tab string) bool {
	ws, ok := k.agents.existing(agent)
	if !ok {
		return false
	}
	d, err := k.web.Store().Tab(tab)
	return err == nil && d.WorkspaceID == ws && d.OpenedBy == "" && k.web.IsLive(tab)
}

// Alive reports whether tab is in the tree with a running page.
func (k *Kit) Alive(tab string) bool {
	_, err := k.web.Store().Tab(tab)
	return err == nil && k.web.IsLive(tab)
}

// Wake gives t its tab: the tab where names, which must be an open tab of t's owner (else
// not_your_tab, or tab_gone when it is not open), else the tab t last held while it is still open
// and its owner's, else a new blank tab in the owner's workspace, which fails busy when the
// browser is full.
func (k *Kit) Wake(t *helpers.Task, where helpers.Where) error {
	tab := where.Tab
	switch {
	case tab != "" && !k.Owns(t.Owner, tab) && k.Alive(tab):
		return helpers.Error{Status: 403, Code: helpers.CodeNotYourTab, Message: fmt.Sprintf("tab %s is not one of your tabs; steer one of yours, or start without tab to open a new one", tab)}
	case tab != "" && !k.Owns(t.Owner, tab):
		return helpers.Error{Status: 404, Code: helpers.CodeTabGone, Message: fmt.Sprintf("tab %s is gone (it expired, was evicted or was closed); start again without tab to open a new one", tab)}
	case tab == "" && t.Resource != "" && k.Owns(t.Owner, t.Resource):
		tab = t.Resource
	case tab == "":
		ctx, cancel := context.WithTimeout(context.Background(), wakeTimeout)
		defer cancel()
		opened, err := k.Open(ctx, t.Owner)
		if err != nil {
			return err
		}
		tab = opened
	}
	if t.Resource != "" && t.Resource != tab {
		k.Forget(t.Resource)
	}
	t.Resource, t.Tab = tab, tab
	return nil
}

// Sleep lets go of t's tab's browser session; the tab itself, gone or not, is the web tree's, and
// t keeps its id in Resource.
func (k *Kit) Sleep(t *helpers.Task) error {
	k.Forget(t.Resource)
	t.Tab = ""
	return nil
}

// Close closes t's tab the way a user does, with its popups, when it is still open, and lets go of
// its browser session. A page that holds its close with a beforeunload prompt stays open and is
// logged; the tab then expires an hour after its last use like any other.
func (k *Kit) Close(t *helpers.Task) error {
	k.Forget(t.Resource)
	t.Tab = ""
	if t.Resource == "" || !k.Alive(t.Resource) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	closed, err := k.web.Close(ctx, t.Resource)
	if err != nil {
		return failure(err)
	}
	if !closed {
		slog.Warn("a task's tab asked to stay open when it was closed", "code", LogTabCloseHeld, "task", "task/browser/"+t.ID, "tab", t.Resource)
	}
	return nil
}

// Interrupt does nothing: the action the helper is in completes, and the runner answers the calls
// after it as not run.
func (k *Kit) Interrupt(*helpers.Task) error { return nil }

// Expired reports whether t's tab is gone: an agent tab expires an hour after its last use, which
// the web tree decides, and Ankur may close it.
func (k *Kit) Expired(t *helpers.Task, _ time.Duration) bool { return !k.Alive(t.Resource) }

// State is t's tab as the web tree last saw it: its title and address, without reading the page.
func (k *Kit) State(t *helpers.Task) string {
	d, err := k.web.Store().Tab(t.Resource)
	if err != nil {
		return "Tab " + t.Resource + " is gone."
	}
	return fmt.Sprintf("Tab %s: %s (%s)", d.ID, d.Title, d.URL)
}

// Address is the address of the page t's tab shows, "" when the tab is gone.
func (k *Kit) Address(t *helpers.Task) string {
	d, err := k.web.Store().Tab(t.Resource)
	if err != nil {
		return ""
	}
	return d.URL
}

// Drive shows on t's tab that loop d works on it, or with nil that none does, and counts it as use
// of the tab, which restarts its hour.
func (k *Kit) Drive(t *helpers.Task, d *helpers.Driving) {
	var driving *web.Driving
	if d != nil {
		driving = &web.Driving{Task: d.Task, Since: d.Since, Instruction: d.Instruction}
	}
	if err := k.web.SetDriving(t.Resource, driving); err != nil && d != nil {
		slog.Error("browser task not shown on its tab", "code", "internal_error", "tab", t.Resource, "err", err)
	}
	k.web.Use(t.Resource)
}

// Forget closes tab's browser session, the tab being gone or let go.
func (k *Kit) Forget(tab string) {
	k.mu.Lock()
	s := k.sessions[tab]
	delete(k.sessions, tab)
	k.mu.Unlock()
	if s != nil {
		_ = s.b.Close()
	}
}

// session returns tab's browser, attaching it first when none runs.
func (k *Kit) session(tab string) (*session, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if s := k.sessions[tab]; s != nil && !s.b.Closed() {
		return s, nil
	}
	d, err := k.web.Store().Tab(tab)
	if err != nil {
		return nil, fmt.Errorf("the tab %s is gone", tab)
	}
	agent := strings.TrimPrefix(d.CreatedBy, "agent:")
	s := &session{b: Open(k.web, tab, k.downloadsDir()), chaavi: k.chaavi.As("browser-helper:" + agent), profiled: map[string]bool{}}
	k.sessions[tab] = s
	return s, nil
}

// Tools are look, act, extract, screenshot, navigate, vault_find, vault_fill, vault_save,
// vault_trash, download, note_site and upload. Each acts on the task's tab or a popup it opened,
// never on another tab, a window or the browser; the tab's end is its expiry or Ankur's close.
func (k *Kit) Tools() []helpers.ToolSpec {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	obj := func(required []string, props map[string]any) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": props}
	}
	action := map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"type"},
		"properties": map[string]any{
			"type":      map[string]any{"type": "string", "enum": []string{"click", "type", "select", "key", "scroll", "check", "upload", "wait", "dialog"}},
			"ref":       str("Element ref from look or navigate (click, type, select, check, upload; optional for key and scroll)"),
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
		{Name: "look", Description: "See a page: its URL, title and a compact outline of interactive elements and landmarks, each with a ref (e12) that stays with its element between looks. Frames and open shadow roots are included. scope (a ref, or text on the page) returns just that region. Never the whole DOM. page moves you between your tab and the popups it opened: \"tab\" for your tab, or a popup's id from a result; the page you look at is the one every tool acts on.", InputSchema: obj(nil, map[string]any{"scope": str("A ref or text naming the region to read"), "page": str("\"tab\", or the id of a popup your tab opened")})},
		{Name: "act", Description: "Do a batch of actions in order on the page (click, type, select, key, scroll, check, upload, wait, dialog), for example a whole form in one call. Each waits for its element to be visible, stable, enabled and uncovered, and scrolls it into view. Returns what changed: the new URL, popups the page opened, downloads, an open dialog and the new outline lines. It stops at the first action that fails and never repeats it; look before you try again.", InputSchema: obj([]string{"actions"}, map[string]any{"actions": map[string]any{"type": "array", "items": action, "description": "Actions to run in order"}})},
		{Name: "extract", Description: "Read a table, list or the page's text into rows, following next-page or load-more controls for up to pages pages. format table gives CSV, json an array of objects, text the page text. A result over 8,000 characters is cut with a note; narrow what to read the rest.", InputSchema: obj([]string{"what", "format"}, map[string]any{
			"what":   str("What to read, such as \"the transactions table\""),
			"format": map[string]any{"type": "string", "enum": []string{"table", "json", "text"}},
			"pages":  map[string]any{"type": "integer", "description": "Most pages or load-more clicks to follow (default 1)"},
			"next":   str("Text of the next-page or load-more control, when it is not Next or Load more"),
		})},
		{Name: "screenshot", Description: "Take a PNG of the tab, or of the element at scope (a ref): the picture comes back in the result for you to look at, and its path with it. Use it for what an outline cannot show: canvas, charts, layout, captchas. Only your newest few screenshots stay in view; older ones read as their path.", InputSchema: obj(nil, map[string]any{"scope": str("A ref to capture just that element")})},
		{Name: "navigate", Description: "Load a URL in the page you are on and wait for it (wait: load, domcontentloaded or networkidle). Returns the outline. A URL that turns into a file download returns the download.", InputSchema: obj([]string{"url"}, map[string]any{"url": str("Address to load"), "wait": map[string]any{"type": "string", "enum": []string{"load", "domcontentloaded", "networkidle"}}})},
		{Name: "vault_find", Description: "List the Chaavi folders and items: name, id, folder (or NO FOLDER), type, a login's username and sites, a card's, identity's, passport's, license's or bank account's non-secret values (name, address, expiry, brand), and the names of its secret fields, which are never shown. query matches names and text, site a login's address, kind an item type (login, card, identity, passport, driversLicense, bankAccount, sshKey, note).", InputSchema: obj(nil, map[string]any{
			"query": str("Text in the item's name or public values"), "site": str("A login's site, such as amazon.com"),
			"kind": map[string]any{"type": "string", "enum": []string{"login", "card", "identity", "passport", "driversLicense", "bankAccount", "sshKey", "note"}},
		})},
		{Name: "vault_fill", Description: "Fill the page from Chaavi; values go from the vault into the page and are never shown to you. With no item it signs in with the login for the tab's site (or site): passkey first (loaded into the tab, page reloaded), the single sign-on link, Okta's Next and Security Key row, then the username and password step by step, remember this device ticked, and an authenticator code when the login has a key; the result is the signed-in page or the page that blocks it, and needs_code when a code is texted or emailed (see the charter: a texted code finishes `needs`). With item (name or id) it uses that item: a login of any site, or a card, identity, address, passport, license or bank account, filling each control it recognizes by autocomplete token or label (selects pick the month or year option) and naming the controls left alone. fields maps given fields of the item to given refs (field, ref; field is password, totp, number, code, ssn, passportNumber, accountNumber, iban, custom:<name>, ...) for what a form fill misses. Look at the page again after, and call again for the next step.", InputSchema: obj(nil, map[string]any{
			"item": str("Item's name or id; default the login for the page's site"), "site": str("Domain to sign in to; default the tab's"),
			"use":   map[string]any{"type": "string", "enum": []string{"passkey", "login", "totp"}, "description": "Force the passkey, only the username and password (skip the passkey), or the authenticator code into the page's code field"},
			"scope": str("Ref of one form or region when the page has several (billing and shipping); turns a login into a plain form fill"),
			"only":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Fill only these fields (number, expMonth, address1, ...)"}, "skip": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Fields to leave alone"},
			"fields": map[string]any{"type": "array", "description": "Type these fields of item into these refs", "items": obj([]string{"field", "ref"}, map[string]any{"field": str("Which field of the item"), "ref": str("Ref of the control")})},
			"submit": map[string]any{"type": "boolean", "description": "With fields: press Enter after the last"},
		})},
		{Name: "vault_save", Description: "Create or update one Chaavi item of any type, filed in a folder, in one call: logins, cards, identities and addresses, passports, driver's licenses, bank accounts, SSH keys, secure notes, custom fields. Without item it creates (kind and name required) after refusing a duplicate (same name, or a login for that site and username: update that one instead). With item (name or id) it edits: changed fields, rename, move to folder, rotate a password, add a site, remove custom fields. A secret field (password, totp, number, code, ssn, passportNumber, licenseNumber, accountNumber, pin, iban, privateKey, notes, hidden custom) takes its value from a page ref (the control's value or the element's text), never as text; plain fields (username, names, address lines, brand, expMonth, ...) may be given as value. generate has Chaavi make the login's password. Every item needs a folder: pass the existing folder that fits what it is (vault_find lists them), or new_folder to create one named in the same style. Values are never shown; the result says stored.", InputSchema: obj(nil, map[string]any{
			"item": str("Existing item's name or id to update; omit to create"), "kind": map[string]any{"type": "string", "enum": []string{"login", "card", "identity", "passport", "driversLicense", "bankAccount", "sshKey", "note"}},
			"name":   str("Name of the new item (or the new name), by the vault's convention: the site or thing as it is called, such as \"Amazon\", \"Capital One Quicksilver\"; \"Name (account)\" when a site has several"),
			"folder": str("Folder to file in or move to, such as Finance or Development/fliks-gg"), "new_folder": map[string]any{"type": "boolean", "description": "Create folder when it does not exist"},
			"site": str("A login's address, such as https://amazon.com"), "generate": map[string]any{"type": "boolean", "description": "Have Chaavi make the login's password"}, "length": map[string]any{"type": "integer"},
			"fields": map[string]any{"type": "array", "description": "Fields to store", "items": obj([]string{"field"}, map[string]any{
				"field": str("username, password, totp, number, code, address1, passportNumber, ..., notes or custom:<name>"), "type": str("A custom field's text or hidden (hidden when read from a ref)"), "value": str("A plain value; never for a secret"), "ref": str("Ref of the control or element on the page that holds the value"),
			})},
			"remove": map[string]any{"type": "array", "items": str("custom:<name> to delete"), "description": "Custom fields to delete"},
		})},
		{Name: "vault_trash", Description: "Move a Chaavi item (name or id) to the trash, where a Chaavi client can restore it, such as a duplicate or a closed account.", InputSchema: obj([]string{"item"}, map[string]any{"item": str("The item's name or id")})},
		{Name: "download", Description: "Get a file: give url to load it, or ref to click the control that starts it. With neither, list the downloads so far. Files land in the owner's home's Inbox/Downloads under their own names and come back as paths.", InputSchema: obj(nil, map[string]any{"url": str("Address of the file"), "ref": str("Ref of the control that downloads it")})},
		{Name: toolNoteSite, Description: "Record a fact you learned for certain about a site in its profile, which every later helper is shown the first time it loads that host. field is sign_in (value {method: passkey, login or decs, item: the Chaavi item's title, none for decs}), time_zone_shown (value: the zone the site shows, as a string) or blocks (value: the symptom that stops work there, as a string). One field per call.", InputSchema: obj([]string{"host", "field", "value"}, map[string]any{
			"host":  str("The host name, such as d2l.msu.edu"),
			"field": map[string]any{"type": "string", "enum": []string{sites.FieldSignIn, sites.FieldTimeZone, sites.FieldBlocks}},
			"value": map[string]any{"description": "The value for the field: an object for sign_in, a string for the others"},
		})},
		{Name: "upload", Description: "Attach files to a file input by absolute path. ref may be the file input itself (also in a frame or shadow root) or the control that opens the upload; the files go to the file chooser it opens or the input it adds.", InputSchema: obj([]string{"ref", "paths"}, map[string]any{"ref": str("Ref of the input or of the control that opens the upload"), "paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}})},
	}
}

type input struct {
	Scope     string          `json:"scope"`
	Actions   []Action        `json:"actions"`
	Query     string          `json:"query"`
	What      string          `json:"what"`
	Format    string          `json:"format"`
	Pages     int             `json:"pages"`
	Next      string          `json:"next"`
	Page      string          `json:"page"`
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

// Call runs one tool on t's tab. A failure is returned as the tool's error and is never retried.
func (k *Kit) Call(ctx context.Context, t *helpers.Task, name string, raw json.RawMessage) (string, *helpers.Image, error) {
	tab, runID := t.Resource, t.ID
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
	s, err := k.session(tab)
	if err != nil {
		return "", nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	timeout := callTimeout
	if name == "download" {
		timeout = downloadCallTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := k.dispatch(ctx, runID, s, name, in)
	out = vault.Scrub(out, s.secrets)
	if err != nil && len(s.secrets) > 0 {
		err = errors.New(vault.Scrub(err.Error(), s.secrets))
	}
	if err != nil {
		err = fmt.Errorf("%w%s", err, k.noteFailure(ctx, s, in, err))
	} else {
		k.noteSuccess(ctx, s, in)
		if name == "navigate" {
			out += k.profileNote(s, in.URL)
			s.noteHost(in.URL)
		}
		if name == "navigate" || name == "act" || name == "vault_fill" {
			if t, err := s.b.Tab(ctx); err == nil {
				s.noteHost(t.URL())
			}
		}
	}
	img := s.shot
	s.shot = nil
	return out, img, err
}

// noteHost adds the host of address to the hosts navigated since the last report, once each, in
// first-visit order.
func (s *session) noteHost(address string) {
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return
	}
	if host := strings.ToLower(u.Hostname()); !slices.Contains(s.hosts, host) {
		s.hosts = append(s.hosts, host)
	}
}

// TakeHosts is the host names t's tab navigated since the last call, in first-visit order, and
// forgets them.
func (k *Kit) TakeHosts(t *helpers.Task) []string {
	k.mu.Lock()
	s := k.sessions[t.Resource]
	k.mu.Unlock()
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	hosts := s.hosts
	s.hosts = nil
	return hosts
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

// profileNote is the profile of the host of address, once for each host in a tab, and "" when it
// was shown or the host has none.
func (k *Kit) profileNote(s *session, address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if s.profiled[host] {
		return ""
	}
	p, found, err := k.profiles.Get(host)
	if err != nil {
		return "\n[site profile " + host + " not read] " + err.Error()
	}
	if !found {
		return ""
	}
	s.profiled[host] = true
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

// retriesStale names the tools dispatch runs once more when the page replaced its execution
// context under the first try. act, upload and download are left out: they change the page, and
// a batch never repeats. navigate retries inside itself.
var retriesStale = map[string]bool{"look": true, "extract": true, "screenshot": true, "vault_fill": true}

// dispatch runs the named tool.
func (k *Kit) dispatch(ctx context.Context, runID string, s *session, name string, in input) (string, error) {
	loaded := func() error {
		tab, err := s.b.Tab(ctx)
		if err != nil {
			return err
		}
		return tab.waitLoad(ctx, "load")
	}
	return retryStale(name, loaded, func() (string, error) { return k.dispatchOnce(ctx, runID, s, name, in) })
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
func (k *Kit) dispatchOnce(ctx context.Context, runID string, s *session, name string, in input) (string, error) {
	switch name {
	case "vault_find":
		return k.vaultFind(s, in)
	case "vault_trash":
		return s.chaavi.Trash(in.Item)
	}
	tab, err := s.b.Tab(ctx)
	if err != nil {
		return "", err
	}
	if name == "look" && in.Page != "" {
		if tab, err = s.b.Switch(ctx, in.Page); err != nil {
			return "", err
		}
	}
	switch name {
	case "look":
		if d := tab.dialogNow(); d != nil {
			return fmt.Sprintf("a %s dialog is open: %s\nanswer it with an act dialog action", d.Type, jsonString(d.Message)), nil
		}
		return tab.Look(ctx, in.Scope)
	case "act":
		return tab.Act(ctx, in.Actions)
	case "extract":
		return k.extract(ctx, s, tab, in)
	case "screenshot":
		out, img, err := k.screenshot(ctx, runID, s, tab, in)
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

// taskDir is the directory for files the run makes.
func (k *Kit) taskDir(runID string) (string, error) {
	dir := filepath.Join(k.cache, runID)
	return dir, k.asDadi(func() error { return os.MkdirAll(dir, 0o755) })
}

// writeFile saves data at path, making its folder, as the dadi user so the terminal helper's
// shell can use what the browser helper made.
func (k *Kit) writeFile(path string, data []byte) error {
	return k.asDadi(func() error {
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
func (k *Kit) screenshot(ctx context.Context, runID string, s *session, tab *Tab, in input) (string, *helpers.Image, error) {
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
		if err := tab.send(ctx, el.f.sess, "DOM.scrollIntoViewIfNeeded", map[string]any{"objectId": el.oid}, nil); err != nil {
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
	if err := tab.send(ctx, tab.sid, "Page.captureScreenshot", params, &shot); err != nil {
		return "", nil, err
	}
	png, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		return "", nil, err
	}
	dir, err := k.taskDir(runID)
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
