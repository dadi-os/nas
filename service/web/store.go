package web

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Tab lifetimes: an unpinned tab of Ankur's lives UserTabLifetime after its last use, an agent's
// tab AgentTabLifetime.
const (
	UserTabLifetime  = 36 * time.Hour
	AgentTabLifetime = time.Hour
)

const (
	maxNameRunes = 80
	maxIconRunes = 8
	maxURLBytes  = 2048
	flushDelay   = 500 * time.Millisecond
)

// Error is a failure with the HTTP status and stable code it is reported as.
type Error struct {
	Status  int
	Code    string
	Message string
}

// Error returns the message.
func (e Error) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return Error{400, CodeInvalidRequest, fmt.Sprintf(format, args...)}
}

func missing(kind, id string) error {
	return Error{404, CodeNotFound, fmt.Sprintf("%s %s not found", kind, id)}
}

func internal(format string, args ...any) error {
	return Error{500, CodeInternal, fmt.Sprintf(format, args...)}
}

// Sink receives what the store publishes. Implementations must not block.
type Sink interface {
	// TreeChanged reports a structural commit; the sink may coalesce.
	TreeChanged(rev int64, at time.Time)
	// Publish sends one event (a TabStateEvent and the like) to subscribers.
	Publish(event any)
}

// Options configures Open. Every field but the two intervals is required.
type Options struct {
	// Dir is $DADI_STATE_DIR/web: tree.json and profiles/ live in it.
	Dir      string
	Profiles Profiles
	Sink     Sink
	Now      func() time.Time
	// TabStateInterval and FlushDelay default to 250 ms and 500 ms.
	TabStateInterval time.Duration
	FlushDelay       time.Duration
}

// Store is the tree of workspaces and tabs. One mutex guards every rule; each
// structural change is applied to a copy, written to disk, and only then becomes visible, so a
// failed write leaves the tree as it was.
type Store struct {
	mu       sync.Mutex
	path     string
	profiles Profiles
	sink     Sink
	now      func() time.Time
	tree     Tree
	throttle *tabThrottle
	// contents counts what tabs were turned into (Become), under mu: the source of Tab.content.
	contents uint64
	flushIn  time.Duration
	dirty    *time.Timer
	stopper  func(workspaceID string, tabs []string) error
	// deleting is the ids of the workspaces a delete is working on, under mu.
	deleting map[string]bool
	sync     *syncStore
	// lastSweep is when the sweeper last ran, kept in stampPath so a restart sees the downtime.
	// sweepGap is the longest silence that counts as the box having run; clockBehind says the
	// clock reads earlier than lastSweep. All under mu.
	lastSweep   time.Time
	stampPath   string
	sweepGap    time.Duration
	clockBehind bool
	// agentMu serializes EnsureAgentWorkspace so one agent never gets two workspaces.
	agentMu sync.Mutex
	// legacyGrouped is the workspaces a schema 1 tree had in groups, until adoption has reported
	// which of them no agent claimed. BRIDGE.
	legacyGrouped []string
}

// SetWorkspaceStopper installs the function that stops a workspace's Chromium and discards what
// is kept for its tabs. Deleting a workspace calls it with the ids of the tabs that go with it,
// before the tree changes, and a failure stops the delete. It runs
// without the store's lock. Set it before the store serves requests.
func (s *Store) SetWorkspaceStopper(stop func(workspaceID string, tabs []string) error) {
	s.stopper = stop
}

// Open loads the tree under o.Dir, creating it when absent. A tree file that is damaged or
// breaks a rule is an error (logged web_tree_invalid): the store never starts on a guess.
func Open(o Options) (*Store, error) {
	if o.Dir == "" || o.Profiles == nil || o.Sink == nil || o.Now == nil {
		return nil, errors.New("web store needs a directory, profiles, a sink and a clock")
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", o.Dir, err)
	}
	path := filepath.Join(o.Dir, "tree.json")
	tree, migrated, hadFavorites, err := readTree(path)
	if err != nil {
		slog.Error("web tree invalid", "code", LogTreeInvalid, "err", err)
		return nil, err
	}
	if hadFavorites {
		backup, err := backupTreeAs(path, favoritesBackupName)
		if err != nil {
			return nil, fmt.Errorf("back up %s before dropping its favorites: %w", path, err)
		}
		slog.Info("web tree kept for a rollback before its favorites are dropped", "code", LogTreeMigrated, "backup", backup)
	}
	if migrated != nil {
		backup, err := backupLegacyTree(path, migrated.From)
		if err != nil {
			return nil, fmt.Errorf("back up %s before migrating it: %w", path, err)
		}
		slog.Info("web tree kept for a rollback", "code", LogTreeMigrated, "backup", backup)
	}
	if migrated != nil || hadFavorites {
		if err := writeTree(path, tree); err != nil {
			return nil, fmt.Errorf("write migrated %s: %w", path, err)
		}
		groups := 0
		if migrated != nil {
			groups = migrated.Groups
		}
		slog.Info("web tree migrated", "code", LogTreeMigrated, "groups_dropped", groups, "favorites_dropped", hadFavorites, "workspaces", len(tree.Workspaces))
	}
	var agentTabs int
	kept := tree.Tabs[:0]
	for _, tab := range tree.Tabs {
		if isAgentTab(tab) {
			agentTabs++
			continue
		}
		kept = append(kept, tab)
	}
	tree.Tabs = kept
	if agentTabs > 0 {
		slog.Info("agent tabs dropped at start: their pages do not survive a restart", "code", LogTabExpired, "tabs", agentTabs)
	}
	for i := range tree.Tabs {
		tab := &tree.Tabs[i]
		if tab.Kind == "" {
			tab.Kind = KindWeb
		}
		if tab.State == TabLive || tab.State == TabWaking {
			tab.State, tab.Loading = TabFrozen, false
		}
		switch tab.Where {
		case "":
			tab.Where = WhereBox
		case WhereLocal:
			tab.State, tab.Loading = TabFrozen, false
		}
	}
	for i := range tree.Tabs {
		// A tab pinned before pinned_url existed has its address as its bookmark; the next write
		// stores it. No schema change: the file is not rewritten for this.
		if tab := &tree.Tabs[i]; tab.Pinned && tab.PinnedURL == "" {
			tab.PinnedURL = tab.URL
		}
		// A file tab pinned before pinned_view existed goes back to its text, as it did; the next
		// write stores it. No schema change either.
		if tab := &tree.Tabs[i]; tab.Pinned && tab.Kind == KindFile && tab.PinnedView == "" {
			tab.PinnedView = ModeEdit
		}
	}
	normalize(&tree)
	applyLive(&tree)
	var grouped []string
	if migrated != nil {
		grouped = migrated.Grouped
	}
	interval := o.TabStateInterval
	if interval == 0 {
		interval = tabStateInterval
	}
	s := &Store{sync: &syncStore{dir: filepath.Join(o.Dir, "sync"), now: o.Now}, sink: o.Sink, legacyGrouped: grouped, deleting: map[string]bool{}, path: path, profiles: o.Profiles, now: o.Now, tree: tree, flushIn: o.FlushDelay}
	if s.flushIn == 0 {
		s.flushIn = flushDelay
	}
	s.sweepGap, s.stampPath = sweepGap, filepath.Join(o.Dir, "sweep.stamp")
	s.sync.check = s.syncWorkspace
	s.lastSweep = readSweepStamp(s.stampPath, path)
	s.throttle = newTabThrottle(interval, func(ev TabStateEvent) { o.Sink.Publish(ev) })
	slog.Info("web tree loaded", "code", LogTreeLoaded, "rev", tree.Rev,
		"workspaces", len(tree.Workspaces), "tabs", len(tree.Tabs))
	return s, nil
}

// Close writes any state change not yet on disk.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dirty == nil {
		return nil
	}
	s.dirty.Stop()
	s.dirty = nil
	return writeTree(s.path, s.tree)
}

func newID(prefix string, taken func(string) bool) string {
	for {
		b := make([]byte, 4)
		if _, err := rand.Read(b); err != nil {
			panic(err)
		}
		id := prefix + "-" + hex.EncodeToString(b)
		if !taken(id) {
			return id
		}
	}
}

// NewTabID returns an id no tab has.
func (s *Store) NewTabID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return newID("t", s.tree.hasID)
}

func (t *Tree) hasID(id string) bool {
	for _, w := range t.Workspaces {
		if w.ID == id {
			return true
		}
	}
	for _, f := range t.Folders {
		if f.ID == id {
			return true
		}
	}
	for _, tab := range t.Tabs {
		if tab.ID == id {
			return true
		}
	}
	return false
}

func (t *Tree) folder(id string) *Folder {
	for i := range t.Folders {
		if t.Folders[i].ID == id {
			return &t.Folders[i]
		}
	}
	return nil
}

func (t *Tree) workspace(id string) *Workspace {
	for i := range t.Workspaces {
		if t.Workspaces[i].ID == id {
			return &t.Workspaces[i]
		}
	}
	return nil
}

func (t *Tree) tab(id string) *Tab {
	for i := range t.Tabs {
		if t.Tabs[i].ID == id {
			return &t.Tabs[i]
		}
	}
	return nil
}

func (t Tree) clone() Tree {
	c := Tree{Rev: t.Rev,
		Workspaces: append([]Workspace{}, t.Workspaces...),
		Folders:    append([]Folder{}, t.Folders...),
		Tabs:       append([]Tab{}, t.Tabs...)}
	return c
}

// siblingWorkspaces and siblingTabs return the ordered set one item sits in, leaving out the
// item named skip.
// siblingWorkspaces is the user workspaces, or the agent workspaces when agents is true.
func (t *Tree) siblingWorkspaces(agents bool, skip string) []*Workspace {
	var out []*Workspace
	for i := range t.Workspaces {
		if w := &t.Workspaces[i]; w.ID != skip && (w.Owner != nil) == agents {
			out = append(out, w)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Order < out[j].Order })
	return out
}

// item is a tab or a folder in one ordered set, so both can be numbered and placed together.
type item struct {
	tab    *Tab
	folder *Folder
}

func (i *item) id() string {
	if i.tab != nil {
		return i.tab.ID
	}
	return i.folder.ID
}

func (i *item) order() int {
	if i.tab != nil {
		return i.tab.Order
	}
	return i.folder.Order
}

func setItemOrder(i *item, n int) {
	if i.tab != nil {
		i.tab.Order = n
		return
	}
	i.folder.Order = n
}

// siblings is the ordered set a tab or folder of workspace sits in, leaving out skip. At the root
// ("" folder) it is the tabs of one pinned tier and, in the pinned tier, the folders, which share
// one order space; in a folder it is that folder's tabs.
func (t *Tree) siblings(workspace, folder string, pinned bool, skip string) []*item {
	var out []*item
	for i := range t.Tabs {
		if tab := &t.Tabs[i]; tab.ID != skip && tab.WorkspaceID == workspace && tab.FolderID == folder && (folder != "" || tab.Pinned == pinned) {
			out = append(out, &item{tab: tab})
		}
	}
	if folder == "" && pinned {
		for i := range t.Folders {
			if f := &t.Folders[i]; f.ID != skip && f.WorkspaceID == workspace {
				out = append(out, &item{folder: f})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].order() < out[j].order() })
	return out
}

// placeAfter is the index in sibs at which an item goes to follow the sibling after names: the end
// when after is nil, the start when it is "".
func placeAfter(sibs []*item, after *string) (int, error) {
	if after == nil {
		return len(sibs), nil
	}
	if *after == "" {
		return 0, nil
	}
	for i, s := range sibs {
		if s.id() == *after {
			return i + 1, nil
		}
	}
	return 0, invalid("after %s is not a sibling in the same workspace, folder and pinned tier", *after)
}

// insertAt numbers item and its siblings so item sits at index (clamped to the end).
func insertAt[T any](siblings []*T, item *T, index int, setOrder func(*T, int)) {
	if index > len(siblings) {
		index = len(siblings)
	}
	n := 0
	for i, s := range siblings {
		if i == index {
			setOrder(item, n)
			n++
		}
		setOrder(s, n)
		n++
	}
	if index >= len(siblings) {
		setOrder(item, n)
	}
}

func setWorkspaceOrder(w *Workspace, n int) { w.Order = n }

// normalize renumbers every sibling set 0..n-1 in its current order.
func normalize(t *Tree) {
	for _, agents := range []bool{false, true} {
		for i, w := range t.siblingWorkspaces(agents, "") {
			w.Order = i
		}
	}
	for _, w := range t.Workspaces {
		folders := []string{""}
		for _, f := range t.Folders {
			if f.WorkspaceID == w.ID {
				folders = append(folders, f.ID)
			}
		}
		for _, folder := range folders {
			for _, pinned := range []bool{true, false} {
				for i, s := range t.siblings(w.ID, folder, pinned, "") {
					setItemOrder(s, i)
				}
			}
		}
	}
}

// view returns the tree in contract order with expires_at filled in.
func (s *Store) view(t Tree) Tree {
	out := t.clone()
	sort.SliceStable(out.Workspaces, func(i, j int) bool {
		a, b := out.Workspaces[i], out.Workspaces[j]
		if (a.Owner != nil) != (b.Owner != nil) {
			return a.Owner == nil
		}
		return a.Order < b.Order
	})
	wsPos := map[string]int{}
	for i, w := range out.Workspaces {
		wsPos[w.ID] = i
	}
	sort.SliceStable(out.Folders, func(i, j int) bool {
		a, b := out.Folders[i], out.Folders[j]
		if a.WorkspaceID != b.WorkspaceID {
			return wsPos[a.WorkspaceID] < wsPos[b.WorkspaceID]
		}
		return a.Order < b.Order
	})
	folderPos := map[string]int{}
	for i, f := range out.Folders {
		folderPos[f.ID] = i + 1
	}
	sort.SliceStable(out.Tabs, func(i, j int) bool {
		a, b := out.Tabs[i], out.Tabs[j]
		if a.WorkspaceID != b.WorkspaceID {
			return wsPos[a.WorkspaceID] < wsPos[b.WorkspaceID]
		}
		if a.FolderID != b.FolderID {
			return folderPos[a.FolderID] < folderPos[b.FolderID]
		}
		if a.FolderID == "" && a.Pinned != b.Pinned {
			return a.Pinned
		}
		return a.Order < b.Order
	})
	for i := range out.Tabs {
		out.Tabs[i] = exposeTab(out.Tabs[i])
	}
	return out
}

// isWebTab reports whether t is a web tab; a stored tab always has a kind, a decoded fixture may not.
func isWebTab(t Tab) bool { return t.Kind == "" || t.Kind == KindWeb }

// isAgentTab reports whether an agent made the tab: it lives AgentTabLifetime and is never
// frozen or pinned.
func isAgentTab(t Tab) bool { return strings.HasPrefix(t.CreatedBy, "agent:") }

// bookmark is the field that holds a pinned tab's home for its kind.
func (t *Tab) bookmark() *string {
	switch t.Kind {
	case KindFile:
		return &t.PinnedPath
	case KindTerminal:
		return &t.PinnedCwd
	}
	return &t.PinnedURL
}

// pinView is the view a pin keeps for a file tab left in view state v: rendered when it says so,
// else its text.
func pinView(v *FileViewState) string {
	if v != nil && v.Mode == ModeView {
		return ModeView
	}
	return ModeEdit
}

// expires reports whether t has a lifetime: an unpinned tab, other than an agent's file or
// terminal tab, which lives as long as its helper's shell.
func expires(t Tab) bool { return !t.Pinned && (isWebTab(t) || !isAgentTab(t)) }

// pointer reports whether t is a pointer whose clock a device or client restarts: a local tab, or a
// file or terminal tab. The box's own tabs count from their last use.
func pointer(t Tab) bool { return t.Where == WhereLocal || !isWebTab(t) }

// expiryBase is the instant a tab's lifetime counts from: a pointer from when it was last
// opened, any other tab from its last use.
func expiryBase(t Tab) time.Time {
	if pointer(t) && t.LastOpenedAt != nil {
		return *t.LastOpenedAt
	}
	return t.LastUsedAt
}

func lifetimeOf(t Tab) time.Duration {
	if isAgentTab(t) {
		return AgentTabLifetime
	}
	return UserTabLifetime
}

// exposeTab fills the fields a client reads that are computed: expires_at and domain.
func exposeTab(t Tab) Tab {
	t.ExpiresAt = nil
	if expires(t) {
		at := expiryBase(t).Add(lifetimeOf(t))
		t.ExpiresAt = &at
	}
	t.Domain = ""
	if u, err := url.Parse(t.URL); err == nil {
		t.Domain = u.Hostname()
	}
	return t
}

// Tree returns the whole tree.
func (s *Store) Tree() Tree {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.view(s.tree)
}

// commit applies fn to a copy of the tree, bumps rev, writes the file and publishes. When fn or
// the write fails nothing changes.
func (s *Store) commit(fn func(t *Tree) error) error {
	next := s.tree.clone()
	if err := fn(&next); err != nil {
		return err
	}
	normalize(&next)
	applyLive(&next)
	next.Rev++
	if hasLocal(next) && !hasLocal(s.tree) {
		if err := s.backupBeforeLocal(); err != nil {
			return internal("back up the tree before the first local tab: %v", err)
		}
	}
	if err := writeTree(s.path, next); err != nil {
		slog.Error("write web tree failed", "code", LogTreeWriteFailed, "err", err)
		return internal("write tree: %v", err)
	}
	events := patchEvents(s.tree, next)
	s.tree = next
	if s.dirty != nil {
		s.dirty.Stop()
		s.dirty = nil
	}
	for _, e := range events {
		s.sink.Publish(e)
	}
	s.sink.TreeChanged(next.Rev, s.now())
	return nil
}

func hasLocal(t Tree) bool {
	for _, tab := range t.Tabs {
		if tab.Where == WhereLocal {
			return true
		}
	}
	return false
}

// backupBeforeLocal keeps the tree file as it is before the first local tab is written, which an
// older Nas can still read, as tree.pre-local-tabs.json, never overwritten. A tree that has not
// been written yet has nothing to keep.
func (s *Store) backupBeforeLocal() error {
	if _, err := os.Stat(s.path); os.IsNotExist(err) {
		return nil
	}
	backup, err := backupTreeAs(s.path, localBackupName)
	if err != nil {
		return err
	}
	slog.Info("web tree kept for a rollback before the first local tab", "code", LogTreeMigrated, "backup", backup)
	return nil
}

// FitName cuts a label that names something longer than the store accepts (an agent id, say) to
// the longest name it takes, without surrounding space.
func FitName(name string) string {
	if r := []rune(strings.TrimSpace(name)); len(r) > maxNameRunes {
		return strings.TrimSpace(string(r[:maxNameRunes]))
	}
	return strings.TrimSpace(name)
}

func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if n := len([]rune(name)); n < 1 || n > maxNameRunes {
		return "", invalid("name must be 1 to %d characters", maxNameRunes)
	}
	return name, nil
}

var symbolName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// cleanIcon accepts an emoji (1 to 8 characters, none a letter, digit, space or control
// character) or a symbol name; "" means none.
func cleanIcon(icon string) (string, error) {
	if icon == "" || symbolName.MatchString(icon) {
		return icon, nil
	}
	n := 0
	for _, r := range icon {
		n++
		if r < 0x80 || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", invalid("icon must be an emoji or a symbol name")
		}
	}
	if n > maxIconRunes {
		return "", invalid("icon is longer than %d characters", maxIconRunes)
	}
	return icon, nil
}

// cleanColor accepts a token of WorkspaceColors; "" means none.
func cleanColor(color string) (string, error) {
	if color == "" || slices.Contains(WorkspaceColors, color) {
		return color, nil
	}
	return "", invalid("color must be one of %s", strings.Join(WorkspaceColors, ", "))
}

func cleanURL(raw string) (string, error) {
	if len(raw) > maxURLBytes {
		return "", invalid("url is longer than %d bytes", maxURLBytes)
	}
	if raw == "about:blank" {
		return raw, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", invalid("url must be an http or https address")
	}
	return raw, nil
}

// deletion is a delete in progress: the workspace going and the ids of its tabs.
type deletion struct {
	workspace string
	tabs      []string
}

// DeleteWorkspace deletes the workspace, its tabs, cookies, sign-ins and profile folder. See
// deleteWorkspace for the order.
func (s *Store) DeleteWorkspace(id string) error {
	err := s.deleteWorkspace(id)
	if err == nil {
		slog.Info("web workspace deleted", "code", LogWorkspaceDeleted, "workspace", id)
	}
	return err
}

// deleteWorkspace removes a workspace in this order, never holding the store's lock while a
// process is killed or a folder removed: the workspace is marked as going (new tabs and moves into
// it are refused), its Chromium is stopped, the tree change is committed in one write, and only
// then is the profile folder removed. A failure before the commit leaves everything as it was; a
// folder that cannot be removed after it is reported, logged web_profile_orphaned, and removed by
// RemoveOrphanProfiles at the next start.
func (s *Store) deleteWorkspace(workspace string) error {
	d, err := s.beginDelete(workspace)
	if err != nil {
		return err
	}
	defer s.endDelete(d)
	if s.stopper != nil {
		if err := s.stopper(workspace, d.tabs); err != nil {
			return internal("stop browser of workspace %s: %v", workspace, err)
		}
	}
	s.mu.Lock()
	err = s.commit(func(t *Tree) error {
		if t.workspace(workspace) == nil {
			return missing("workspace", workspace)
		}
		s.dropWorkspace(t, workspace)
		return nil
	})
	rev := s.tree.Rev
	s.mu.Unlock()
	if err != nil {
		return err
	}
	var removeErr, blobErr error
	if err := s.profiles.Remove(workspace); err != nil {
		slog.Error("web profile folder left behind", "code", LogProfileOrphaned, "workspace", workspace, "err", err)
		removeErr = err
	}
	if _, err := s.sync.remove(workspace); err != nil {
		slog.Error("web sync blob left behind", "code", LogSyncOrphaned, "workspace", workspace, "err", err)
		blobErr = err
	}
	s.sink.Publish(WebDeletedEvent{Type: EventWebDeleted, Kind: "workspace", ID: workspace, Rev: rev, At: s.now().UTC()})
	if removeErr != nil {
		return internal("deleted, but a profile folder could not be removed (%v); it is removed at the next start", removeErr)
	}
	if blobErr != nil {
		return internal("deleted, but its sync blob could not be removed (%v); it is removed at the next start", blobErr)
	}
	return nil
}

func (s *Store) beginDelete(workspace string) (deletion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := deletion{workspace: workspace}
	if s.tree.workspace(workspace) == nil {
		return d, missing("workspace", workspace)
	}
	if s.deleting[workspace] {
		return d, Error{409, CodeBusy, workspace + " is already being deleted"}
	}
	for _, tab := range s.tree.Tabs {
		if tab.WorkspaceID == workspace {
			d.tabs = append(d.tabs, tab.ID)
		}
	}
	s.deleting[workspace] = true
	return d, nil
}

func (s *Store) endDelete(d deletion) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.deleting, d.workspace)
}

// Deleting reports whether the workspace is being deleted: it takes no new tabs, and nothing may
// start its Chromium.
func (s *Store) Deleting(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleting[id]
}

func (s *Store) refuseDeleting(ids ...string) error {
	for _, id := range ids {
		if id != "" && s.deleting[id] {
			return Error{409, CodeBusy, id + " is being deleted"}
		}
	}
	return nil
}

// RemoveOrphanProfiles removes the profile folders under the profiles root that no workspace
// owns, left by a delete that could not remove them or a crash between creating a folder and
// saving the workspace. Each is logged web_profile_orphaned first. Only folders named like a
// workspace id are touched. Call it before any Chromium starts.
func (s *Store) RemoveOrphanProfiles() ([]string, error) {
	names, err := s.profiles.List()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	var orphans []string
	for _, id := range names {
		if s.tree.workspace(id) == nil && !s.deleting[id] {
			orphans = append(orphans, id)
		}
	}
	s.mu.Unlock()
	var first error
	s.mu.Lock()
	var blobs []string
	for _, id := range s.sync.list() {
		if s.tree.workspace(id) == nil && !s.deleting[id] {
			blobs = append(blobs, id)
		}
	}
	s.mu.Unlock()
	s.sync.removeTemporaries()
	for _, id := range blobs {
		slog.Warn("web sync blob has no workspace; removing it", "code", LogSyncOrphaned, "workspace", id)
		if _, err := s.sync.remove(id); err != nil && first == nil {
			first = err
		}
	}
	for _, id := range orphans {
		slog.Warn("web profile folder has no workspace; removing it", "code", LogProfileOrphaned, "workspace", id)
		if err := s.profiles.Remove(id); err != nil {
			slog.Error("remove orphan web profile failed", "code", LogProfileOrphaned, "workspace", id, "err", err)
			if first == nil {
				first = err
			}
		}
	}
	return orphans, first
}

// dropWorkspace removes the workspace and its tabs from t.
func (s *Store) dropWorkspace(t *Tree, id string) {
	workspaces := t.Workspaces[:0]
	for _, w := range t.Workspaces {
		if w.ID != id {
			workspaces = append(workspaces, w)
		}
	}
	t.Workspaces = workspaces
	folders := t.Folders[:0]
	for _, f := range t.Folders {
		if f.WorkspaceID != id {
			folders = append(folders, f)
		}
	}
	t.Folders = folders
	tabs := t.Tabs[:0]
	for _, tab := range t.Tabs {
		if tab.WorkspaceID == id {
			s.throttle.forget(tab.ID)
		} else {
			tabs = append(tabs, tab)
		}
	}
	t.Tabs = tabs
}

// CreateWorkspace allocates a profile folder and adds a user workspace last, with a first tab when
// a URL is given.
func (s *Store) CreateWorkspace(req WorkspaceCreate) (WorkspaceCreated, error) {
	return s.createWorkspace(req, nil)
}

// createWorkspace is CreateWorkspace for a workspace that belongs to owner, when one is given.
func (s *Store) createWorkspace(req WorkspaceCreate, owner *Owner) (WorkspaceCreated, error) {
	name, err := cleanName(req.Name)
	if err != nil {
		return WorkspaceCreated{}, err
	}
	if req.URL != "" {
		if _, err := cleanURL(req.URL); err != nil {
			return WorkspaceCreated{}, err
		}
	}
	if req.Where != "" && req.Where != WhereBox && req.Where != WhereLocal {
		return WorkspaceCreated{}, invalid("where must be box or local")
	}
	if req.Where == WhereLocal && owner != nil {
		return WorkspaceCreated{}, localInAgentWorkspace("a new workspace")
	}
	icon, err := cleanIcon(req.Icon)
	if err != nil {
		return WorkspaceCreated{}, err
	}
	color, err := cleanColor(req.Color)
	if err != nil {
		return WorkspaceCreated{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out WorkspaceCreated
	var allocated string
	err = s.commit(func(t *Tree) error {
		now := s.now().UTC()
		w := Workspace{ID: newID("w", t.hasID), Name: name, Icon: icon, Color: color, CreatedAt: now, Owner: owner,
			Order: len(t.siblingWorkspaces(owner != nil, ""))}
		if err := s.profiles.Allocate(w.ID); err != nil {
			return internal("allocate profile for workspace %s: %v", w.ID, err)
		}
		allocated = w.ID
		t.Workspaces = append(t.Workspaces, w)
		out.Workspace = w
		if req.URL != "" {
			tab := s.newTab(t, w.ID, req.URL, false, now)
			if req.Where == WhereLocal {
				makeLocal(&tab, now)
			}
			t.Tabs = append(t.Tabs, tab)
			out.Tab = &tab
		}
		return nil
	})
	if err != nil {
		if allocated != "" {
			if rmErr := s.profiles.Remove(allocated); rmErr != nil {
				slog.Error("remove profile of workspace that was not saved failed", "code", CodeInternal, "workspace", allocated, "err", rmErr)
			}
		}
		return WorkspaceCreated{}, err
	}
	if out.Tab != nil {
		tab := exposeTab(*out.Tab)
		out.Tab = &tab
	}
	return out, nil
}

// makeLocal turns a new box tab into a local pointer opened now.
func makeLocal(tab *Tab, now time.Time) {
	tab.Where = WhereLocal
	tab.LastOpenedAt = &now
}

// localInAgentWorkspace is the refusal of a local tab in an agent's workspace: agent tabs run on
// the box.
func localInAgentWorkspace(what string) error {
	return Error{403, CodeSystemOwned, what + " belongs to an agent; agent workspaces never hold local tabs"}
}

// newTab builds a tab, last in its pinned partition of workspace.
func (s *Store) newTab(t *Tree, workspace, rawURL string, pinned bool, now time.Time) Tab {
	return Tab{ID: newID("t", t.hasID), WorkspaceID: workspace, Kind: KindWeb, Order: len(t.siblings(workspace, "", pinned, "")),
		Pinned: pinned, PinnedURL: pinnedURLOf(pinned, rawURL), Where: WhereBox, State: TabFrozen, URL: rawURL, CreatedBy: "user", CreatedAt: now, LastUsedAt: now}
}

// pinnedURLOf is the bookmark a tab gets: its address while pinned, none otherwise.
func pinnedURLOf(pinned bool, url string) string {
	if pinned {
		return url
	}
	return ""
}

// cleanPinnedURL accepts the bookmark address of a pinned tab: an http or https address within the
// URL length cap (about:blank is no bookmark).
func cleanPinnedURL(raw string) (string, error) {
	clean, err := cleanURL(raw)
	if err != nil || clean == "about:blank" {
		return "", Error{400, CodeInvalidURL, "pinned_url must be an http or https address of at most " + fmt.Sprint(maxURLBytes) + " bytes"}
	}
	return clean, nil
}

// UpdateWorkspace renames or reorders a workspace, or changes its look or permission policy.
func (s *Store) UpdateWorkspace(id string, req WorkspacePatch) (Workspace, error) {
	if req.Name == nil && req.Order == nil && req.Permissions == nil && req.Icon == nil && req.Color == nil {
		return Workspace{}, invalid("nothing to change")
	}
	var icon, color string
	var err error
	if req.Icon != nil {
		if icon, err = cleanIcon(*req.Icon); err != nil {
			return Workspace{}, err
		}
	}
	if req.Color != nil {
		if color, err = cleanColor(*req.Color); err != nil {
			return Workspace{}, err
		}
	}
	if req.Permissions != nil {
		if err := validatePermissions(*req.Permissions); err != nil {
			return Workspace{}, invalid("%v", err)
		}
	}
	var name string
	if req.Name != nil {
		if name, err = cleanName(*req.Name); err != nil {
			return Workspace{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.commit(func(t *Tree) error {
		w := t.workspace(id)
		if w == nil {
			return missing("workspace", id)
		}
		if err := s.refuseDeleting(id); err != nil {
			return err
		}
		if req.Name != nil {
			w.Name = name
		}
		if req.Icon != nil {
			w.Icon = icon
		}
		if req.Color != nil {
			w.Color = color
		}
		if req.Permissions != nil {
			w.Permissions = nil
			if len(*req.Permissions) > 0 {
				w.Permissions = map[string]string{}
				for k, v := range *req.Permissions {
					w.Permissions[k] = v
				}
			}
		}
		if req.Order != nil {
			sibs := t.siblingWorkspaces(w.Owner != nil, id)
			if *req.Order < 0 || *req.Order > len(sibs) {
				return invalid("order must be between 0 and %d", len(sibs))
			}
			insertAt(sibs, w, *req.Order, setWorkspaceOrder)
		}
		return nil
	})
	if err != nil {
		return Workspace{}, err
	}
	return *s.tree.workspace(id), nil
}

// Workspace returns one workspace.
func (s *Store) Workspace(id string) (Workspace, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.tree.workspace(id)
	if w == nil {
		return Workspace{}, false
	}
	return *w, true
}

// placeTab puts tab in its partition (see Tree.siblings): last when after is nil, first when it is
// "", else after the named sibling, a tab or, at the root, a folder.
func placeTab(t *Tree, tab *Tab, after *string) error {
	sibs := t.siblings(tab.WorkspaceID, tab.FolderID, tab.Pinned, tab.ID)
	index, err := placeAfter(sibs, after)
	if err != nil {
		return err
	}
	insertAt(sibs, &item{tab: tab}, index, setItemOrder)
	return nil
}

// CreateTab adds a tab, frozen until a browser exists to open it, to a workspace.
func (s *Store) CreateTab(workspace string, req TabCreate) (Tab, error) {
	return s.CreateTabBy(workspace, req, "user")
}

// CreateTabBy is CreateTab for a tab made by createdBy: user or agent:<id>. A local tab is a
// record only and belongs to Ankur in one of his own workspaces.
func (s *Store) CreateTabBy(workspace string, req TabCreate, createdBy string) (Tab, error) {
	tab, _, err := s.CreateTabOnce(workspace, req, createdBy)
	return tab, err
}

// clientTabID is the shape of a tab id a caller may make: "t-" and 8 lowercase hex digits, as the box's own.
var clientTabID = regexp.MustCompile(`^t-[0-9a-f]{8}$`)

// CreateTabOnce is CreateTabBy that also says whether the tab was made now. A request that carries the id of a tab already in the same workspace makes nothing and
// returns that tab (false), so a create sent twice is one tab; the id of a tab in another workspace is 409 tab_id_conflict.
func (s *Store) CreateTabOnce(workspace string, req TabCreate, createdBy string) (Tab, bool, error) {
	if req.ID != "" && !clientTabID.MatchString(req.ID) {
		return Tab{}, false, invalid("id must be t- and 8 lowercase hex digits")
	}
	content, err := cleanContent(req)
	if err != nil {
		return Tab{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing := s.tree.tab(req.ID); req.ID != "" && existing != nil {
		if existing.WorkspaceID != workspace {
			return Tab{}, false, Error{409, CodeTabIDConflict, "tab " + req.ID + " exists in another workspace"}
		}
		return exposeTab(*existing), false, nil
	}
	var id string
	err = s.commit(func(t *Tree) error {
		w := t.workspace(workspace)
		if w == nil {
			return missing("workspace", workspace)
		}
		if err := s.refuseDeleting(workspace); err != nil {
			return err
		}
		now := s.now().UTC()
		tab := s.newTab(t, workspace, req.URL, req.Pinned || req.FolderID != "", now)
		if req.ID != "" {
			tab.ID = req.ID
		}
		tab.CreatedBy = createdBy
		if err := content.fill(&tab, w, now); err != nil {
			return err
		}
		if req.FolderID != "" {
			if f := t.folder(req.FolderID); f == nil || f.WorkspaceID != workspace {
				return invalid("folder %s is not a folder of workspace %s", req.FolderID, workspace)
			}
			tab.FolderID = req.FolderID
		}
		t.Tabs = append(t.Tabs, tab)
		id = tab.ID
		return placeTab(t, &t.Tabs[len(t.Tabs)-1], req.After)
	})
	if err != nil {
		return Tab{}, false, err
	}
	return exposeTab(*s.tree.tab(id)), true, nil
}

// tabContent is what a create says its tab shows, checked.
type tabContent struct {
	req   TabCreate
	kind  string
	title string
	page  localPage
}

func cleanContent(req TabCreate) (tabContent, error) {
	c := tabContent{req: req, kind: req.Kind}
	if c.kind == "" {
		c.kind = KindWeb
	}
	var err error
	if c.kind != KindWeb {
		if req.Where != "" && req.Where != WhereBox {
			return c, invalid("a %s tab is box-owned; where must be box or absent", c.kind)
		}
		if req.URL != "" || req.Scroll != nil || req.History != nil || req.HistoryIndex != nil {
			return c, invalid("url, scroll and history are for web tabs")
		}
		if c.title, err = cleanTitle(req.Title); err != nil {
			return c, err
		}
		candidate := Tab{ID: "(new)", Kind: c.kind, FolderID: req.FolderID, Path: req.Path, ViewState: req.ViewState,
			TerminalID: req.TerminalID}
		if c.kind == KindNew {
			candidate.Pinned, candidate.Title = req.Pinned, req.Title
		}
		if err := validateKind(candidate, false); err != nil {
			return c, invalid("%v", err)
		}
	} else {
		if req.Path != "" || req.ViewState != nil || req.TerminalID != "" {
			return c, invalid("path, view_state and terminal_id are for file and terminal tabs")
		}
		if _, err := cleanURL(req.URL); err != nil {
			return c, err
		}
	}
	switch req.Where {
	case "", WhereBox:
		if c.kind == KindWeb && (req.Title != "" || req.Scroll != nil || req.History != nil || req.HistoryIndex != nil) {
			return c, invalid("title, scroll and history are for local tabs")
		}
	case WhereLocal:
		if c.page, err = cleanLocalPage(req.Title, req.Scroll, req.History, req.HistoryIndex); err != nil {
			return c, err
		}
	default:
		return c, invalid("where must be box or local")
	}
	return c, nil
}

// fill makes tab, a blank one of workspace w, show c from now on.
func (c tabContent) fill(tab *Tab, w *Workspace, now time.Time) error {
	req := c.req
	if c.kind != KindWeb {
		if agentTerminal := c.kind == KindTerminal && w.Owner != nil && strings.HasPrefix(tab.CreatedBy, "agent:"); !agentTerminal && (w.Owner != nil || tab.CreatedBy != "user") {
			return Error{403, CodeSystemOwned, "workspace " + w.ID + " belongs to an agent; it holds only web tabs and its helper's terminal"}
		}
		tab.Kind, tab.Title = c.kind, c.title
		if c.kind == KindTerminal {
			tab.State = TabLive
		}
		tab.Path, tab.ViewState, tab.TerminalID = req.Path, req.ViewState, req.TerminalID
		tab.LastOpenedAt = &now
		if tab.Pinned {
			home := req.Path
			if c.kind == KindTerminal {
				home = fileDir(req.Cwd)
			}
			if home == "" {
				return invalid("a pinned terminal tab needs its shell's directory")
			}
			*tab.bookmark() = home
			if c.kind == KindFile {
				tab.PinnedView = pinView(req.ViewState)
			}
		}
	}
	if req.Where == WhereLocal {
		if w.Owner != nil || tab.CreatedBy != "user" {
			return localInAgentWorkspace("workspace " + w.ID)
		}
		makeLocal(tab, now)
		c.page.apply(tab)
	}
	return nil
}

// becomeContent is what req makes a tab show, checked as a create of the same thing is. terminal is
// the session a terminal tab shows.
func becomeContent(req TabBecome, terminal string) (tabContent, error) {
	if req.Kind != KindWeb && req.Kind != KindFile && req.Kind != KindTerminal {
		return tabContent{}, invalid("kind must be web, file or terminal")
	}
	if req.Cwd != "" && req.Kind != KindTerminal {
		return tabContent{}, invalid("cwd is for a terminal tab")
	}
	return cleanContent(TabCreate{Kind: req.Kind, URL: req.URL, Where: req.Where, Title: req.Title, Path: req.Path, Cwd: req.Cwd, TerminalID: terminal})
}

// Become makes one of the user's new, web, file or terminal tabs show what req says, in place and in
// one commit. Its id, workspace, folder, position, pin, maker and age stay; everything its old kind
// held is cleared, so it is the tab a create of req in that place would have made, and a pinned
// tab's home is the new content (req.Cwd for a terminal). A tab already of the asked kind is
// returned as it is and an agent's tab is workspace_system_owned. terminal is the session a
// terminal tab shows. Ending what the tab showed before is
// the caller's.
func (s *Store) Become(id string, req TabBecome, terminal string) (Tab, error) {
	content, err := becomeContent(req, terminal)
	if err != nil {
		return Tab{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.commit(func(t *Tree) error {
		tab := t.tab(id)
		if tab == nil {
			return missing("tab", id)
		}
		w := t.workspace(tab.WorkspaceID)
		switch {
		case w.Owner != nil || isAgentTab(*tab):
			return systemOwned("tab " + id)
		case tab.Kind == KindNew:
		case tab.Kind == req.Kind:
			return errNoChange
		}
		now := s.now().UTC()
		next := Tab{ID: tab.ID, WorkspaceID: tab.WorkspaceID, Kind: KindWeb, FolderID: tab.FolderID, Order: tab.Order, Pinned: tab.Pinned,
			PinnedURL: pinnedURLOf(tab.Pinned, req.URL), Where: WhereBox, State: TabFrozen, URL: req.URL, CreatedBy: tab.CreatedBy,
			CreatedAt: tab.CreatedAt, LastUsedAt: now}
		if err := content.fill(&next, w, now); err != nil {
			return err
		}
		s.contents++
		next.content = s.contents
		*tab = next
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		return Tab{}, err
	}
	if err == nil {
		s.throttle.forget(id)
	}
	return exposeTab(*s.tree.tab(id)), nil
}

// Tab returns one tab and its open prompts.
func (s *Store) Tab(id string) (TabDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tab := s.tree.tab(id)
	if tab == nil {
		return TabDetail{}, missing("tab", id)
	}
	out := exposeTab(*tab)
	return TabDetail{Tab: out, Prompts: []Prompt{}}, nil
}

// PatchTab pins, unpins, reorders or moves a tab. Moving to another workspace reopens the tab
// there: a new id, signed out, frozen until opened.
func (s *Store) PatchTab(id string, req TabPatch) (TabPatched, error) {
	if req.ViewState != nil || req.Path != nil {
		return s.patchLive(id, req)
	}
	if req.Pinned == nil && req.After == nil && req.WorkspaceID == nil && req.PinnedURL == nil && req.PinnedPath == nil && req.PinnedCwd == nil && req.PinnedView == nil && req.FolderID == nil {
		return TabPatched{}, invalid("nothing to change")
	}
	if req.PinnedView != nil && *req.PinnedView != ModeView && *req.PinnedView != ModeEdit {
		return TabPatched{}, invalid("pinned_view must be view or edit")
	}
	var given *string
	for _, g := range []*string{req.PinnedURL, req.PinnedPath, req.PinnedCwd} {
		if g != nil && given != nil {
			return TabPatched{}, invalid("only one of pinned_url, pinned_path and pinned_cwd may be given")
		}
		if g != nil {
			given = g
		}
	}
	if req.PinnedURL != nil {
		clean, err := cleanPinnedURL(*req.PinnedURL)
		if err != nil {
			return TabPatched{}, err
		}
		given = &clean
	} else if given != nil {
		if err := validateFilePath(*given); err != nil || *given == "" {
			return TabPatched{}, invalid("the bookmark must be a file:// URL or an absolute path")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out TabPatched
	var moved bool
	err := s.commit(func(t *Tree) error {
		tab := t.tab(id)
		if tab == nil {
			return missing("tab", id)
		}
		now := s.now().UTC()
		destination := tab.WorkspaceID
		if req.WorkspaceID != nil {
			destination = *req.WorkspaceID
		}
		folder := tab.FolderID
		if destination != tab.WorkspaceID {
			folder = ""
		}
		if req.FolderID != nil {
			folder = *req.FolderID
		}
		if folder != "" {
			if f := t.folder(folder); f == nil || f.WorkspaceID != destination {
				return invalid("folder %s is not a folder of workspace %s", folder, destination)
			}
		}
		pinned := tab.Pinned
		if req.Pinned != nil {
			pinned = *req.Pinned
		}
		if tab.Kind == KindNew && (pinned || folder != "") {
			return invalid("a new tab shows nothing to pin or file yet")
		}
		if folder != "" {
			if req.Pinned != nil && !*req.Pinned {
				return Error{409, CodeTabInFolder, "tab " + id + " is in a folder and stays pinned; move it out of the folder to unpin it"}
			}
			pinned = true
		}
		if (req.PinnedURL != nil && tab.Kind != KindWeb && tab.Kind != "") || (req.PinnedPath != nil && tab.Kind != KindFile) || (req.PinnedCwd != nil && tab.Kind != KindTerminal) {
			return invalid("the bookmark field does not belong to a %s tab", tab.Kind)
		}
		if req.PinnedView != nil && tab.Kind != KindFile {
			return invalid("pinned_view does not belong to a %s tab", tab.Kind)
		}
		if (given != nil || req.PinnedView != nil) && !pinned {
			return Error{409, CodeTabNotPinned, "tab " + id + " is not pinned; pin it first"}
		}
		bookmark := *tab.bookmark()
		switch {
		case !pinned:
			bookmark = ""
		case !tab.Pinned:
			switch tab.Kind {
			case KindFile:
				bookmark = tab.Path
			case KindTerminal:
				if tab.Terminal != nil {
					bookmark = tab.Terminal.Cwd
				}
			default:
				bookmark = tab.URL
			}
		}
		if given != nil {
			bookmark = *given
		}
		if pinned && bookmark == "" && !isWebTab(*tab) {
			return invalid("pinning a terminal tab whose directory is not known needs pinned_cwd")
		}
		movedLocal := false
		if destination != tab.WorkspaceID && !isWebTab(*tab) {
			return invalid("a %s tab does not change workspace", tab.Kind)
		}
		if req.WorkspaceID != nil && *req.WorkspaceID != tab.WorkspaceID {
			dest := t.workspace(*req.WorkspaceID)
			if dest == nil {
				return missing("workspace", *req.WorkspaceID)
			}
			if err := s.refuseDeleting(*req.WorkspaceID, tab.WorkspaceID); err != nil {
				return err
			}
			if tab.Where == WhereLocal {
				if dest.Owner != nil {
					return localInAgentWorkspace("workspace " + dest.ID)
				}
				tab.WorkspaceID, movedLocal = dest.ID, true
			}
		}
		if req.WorkspaceID != nil && *req.WorkspaceID != tab.WorkspaceID {
			reopenedID := newID("t", t.hasID)
			reopened := Tab{ID: reopenedID, WorkspaceID: *req.WorkspaceID, Kind: KindWeb, FolderID: folder, Pinned: pinned, PinnedURL: bookmark, Where: WhereBox,
				State: TabFrozen, URL: tab.URL, Title: tab.Title, FaviconURL: movedFavicon(tab.FaviconURL, reopenedID), CreatedBy: tab.CreatedBy,
				CreatedAt: now, LastUsedAt: now}
			kept := t.Tabs[:0]
			for _, other := range t.Tabs {
				if other.ID != id {
					kept = append(kept, other)
				}
			}
			t.Tabs = append(kept, reopened)
			added := &t.Tabs[len(t.Tabs)-1]
			if err := placeTab(t, added, req.After); err != nil {
				return err
			}
			out = TabPatched{Tab: *added, Reopened: true, PreviousID: id}
			moved = true
			return nil
		}
		// The view a file tab's pin keeps: the one named, else the one the tab is in when it is
		// pinned or its bookmark is moved, else the one it had.
		view := tab.PinnedView
		switch {
		case !pinned || tab.Kind != KindFile:
			view = ""
		case req.PinnedView != nil:
			view = *req.PinnedView
		case !tab.Pinned || req.PinnedPath != nil:
			view = pinView(tab.ViewState)
		}
		if pinned == tab.Pinned && bookmark == *tab.bookmark() && view == tab.PinnedView && req.After == nil && !movedLocal && folder == tab.FolderID {
			out = TabPatched{Tab: *tab}
			return errNoChange
		}
		*tab.bookmark() = bookmark
		tab.PinnedView = view
		if pinned != tab.Pinned || req.After != nil || movedLocal || folder != tab.FolderID {
			oldFolder := tab.FolderID
			tab.FolderID = folder
			after := req.After
			if pinned != tab.Pinned {
				tab.Pinned = pinned
				if !pinned {
					tab.LastUsedAt = now
					if tab.Where == WhereLocal {
						tab.LastOpenedAt = &now
					}
					if after == nil {
						empty := ""
						after = &empty
					}
				}
			}
			if folder == "" || req.After != nil || movedLocal || folder != oldFolder {
				if err := placeTab(t, tab, after); err != nil {
					return err
				}
			}
		}
		out = TabPatched{Tab: *tab}
		return nil
	})
	if errors.Is(err, errNoChange) {
		out.Tab = exposeTab(out.Tab)
		return out, nil
	}
	if err != nil {
		return TabPatched{}, err
	}
	if moved {
		s.throttle.forget(id)
	}
	out.Tab = exposeTab(*s.tree.tab(out.Tab.ID))
	return out, nil
}

var errNoChange = errors.New("no change")

// patchLive stores where a file tab is now, its path and view state, the moment a client reports
// it: no new rev, a tab_state event carrying by (the reporting client), the file written after the
// flush delay. A later write replaces an earlier one whole; the box keeps no sequence, a client
// sends its writes in order. The path is checked for shape only: Nas stores no file content and a
// path that no longer exists is the viewer's to show.
func (s *Store) patchLive(id string, req TabPatch) (TabPatched, error) {
	if req.Pinned != nil || req.After != nil || req.WorkspaceID != nil || req.PinnedURL != nil || req.PinnedPath != nil || req.PinnedCwd != nil || req.PinnedView != nil || req.FolderID != nil {
		return TabPatched{}, invalid("path and view_state are patched alone")
	}
	if err := validateViewState(req.ViewState); err != nil {
		return TabPatched{}, err
	}
	if req.Path != nil {
		if err := validateFilePath(*req.Path); err != nil || *req.Path == "" {
			return TabPatched{}, invalid("path must be a file:// URL or an absolute path")
		}
	}
	by := ""
	if req.Device != nil {
		if len(*req.Device) > 64 {
			return TabPatched{}, invalid("device is longer than 64 bytes")
		}
		by = *req.Device
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tab := s.tree.tab(id)
	if tab == nil {
		return TabPatched{}, missing("tab", id)
	}
	if tab.Kind != KindFile {
		return TabPatched{}, invalid("path and view_state are for file tabs")
	}
	s.applyUpdate(tab, TabUpdate{Path: req.Path, ViewState: req.ViewState, By: by})
	return TabPatched{Tab: exposeTab(*tab)}, nil
}

// ResetToHome sends a pinned file tab back to its pinned_path in its pinned view, with the rest of
// its view state cleared (all of it when the pinned view is the file's text, which is how a file
// opens), and publishes a tab_state event naming device, like any change of where the tab is.
func (s *Store) ResetToHome(id string, device *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tab := s.tree.tab(id)
	if tab == nil {
		return missing("tab", id)
	}
	if tab.Kind != KindFile {
		return invalid("only a file tab goes back to its pinned_path")
	}
	by := ""
	if device != nil {
		by = *device
	}
	home := tab.PinnedPath
	if tab.PinnedView == ModeView {
		s.applyUpdate(tab, TabUpdate{Path: &home, ViewState: &FileViewState{Mode: ModeView}, By: by})
		return nil
	}
	s.applyUpdate(tab, TabUpdate{Path: &home, ClearViewState: true, By: by})
	return nil
}

// SetTerminal gives a terminal tab a new tmux session and makes it live: the tab's terminal_id
// changes, a structural commit.
func (s *Store) SetTerminal(id, terminal string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commit(func(t *Tree) error {
		tab := t.tab(id)
		if tab == nil || tab.Kind != KindTerminal {
			return missing("terminal tab", id)
		}
		tab.TerminalID, tab.State = terminal, TabLive
		return nil
	})
}

// DeleteTab closes a tab. Its workspace stays, empty or not.
func (s *Store) DeleteTab(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.commit(func(t *Tree) error {
		if t.tab(id) == nil {
			return missing("tab", id)
		}
		kept := t.Tabs[:0]
		for _, tab := range t.Tabs {
			if tab.ID != id {
				kept = append(kept, tab)
			}
		}
		t.Tabs = kept
		return nil
	})
	if err == nil {
		s.throttle.forget(id)
	}
	return err
}

// TabSeed describes a tab created by the browser itself, as a popup is.
type TabSeed struct {
	URL       string
	CreatedBy string
	OpenedBy  string
	State     TabState
}

// AdoptTab adds a tab that already exists in Chromium, such as a popup, right after the tab
// named after in its workspace's unpinned tabs (last when after is empty or not found).
func (s *Store) AdoptTab(workspace string, seed TabSeed, after string) (Tab, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out Tab
	err := s.commit(func(t *Tree) error {
		if t.workspace(workspace) == nil {
			return missing("workspace", workspace)
		}
		if err := s.refuseDeleting(workspace); err != nil {
			return err
		}
		now := s.now().UTC()
		tab := s.newTab(t, workspace, seed.URL, false, now)
		tab.State, tab.CreatedBy, tab.OpenedBy = seed.State, seed.CreatedBy, seed.OpenedBy
		t.Tabs = append(t.Tabs, tab)
		added := &t.Tabs[len(t.Tabs)-1]
		var anchor *string
		for _, sib := range t.siblings(workspace, "", false, tab.ID) {
			if sib.id() == after {
				anchor = &after
			}
		}
		if err := placeTab(t, added, anchor); err != nil {
			return err
		}
		out = *added
		return nil
	})
	if err != nil {
		return Tab{}, err
	}
	return exposeTab(*s.tree.tab(out.ID)), nil
}

// TabUpdate changes the volatile fields of a tab; nil fields are left alone. Activity moves the
// tab's last-activity clock, which is its expiry clock.
type TabUpdate struct {
	State           *TabState
	Loading         *bool
	URL             *string
	Title           *string
	FaviconURL      *string
	SnapshotVersion *int
	CanBack         *bool
	CanForward      *bool
	CrashReason     *string
	Activity        bool
	// Scroll, History and HistoryIndex change a local tab's stored page; Opened sets its
	// LastOpenedAt, and its LastUsedAt, to now.
	Scroll       *Scroll
	History      *[]HistoryEntry
	HistoryIndex *int
	Opened       bool
	// Terminal replaces the live state of a terminal tab.
	Terminal *TerminalLive
	// ViewState replaces a file tab's view state and Path its current path; By names the device
	// that wrote them.
	ViewState *FileViewState
	Path      *string
	By        string
	// ClearViewState drops a file tab's view state.
	ClearViewState bool
}

// UpdateTab applies u, publishes a tab_state event and schedules the file write. It does not
// change rev: only structure does.
func (s *Store) UpdateTab(id string, u TabUpdate) error {
	if u.State != nil {
		switch *u.State {
		case TabLive, TabFrozen, TabWaking, TabCrashed, TabGone:
		default:
			return invalid("unknown tab state %q", *u.State)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tab := s.tree.tab(id)
	if tab == nil {
		return missing("tab", id)
	}
	if u.State != nil && *u.State == TabGone && isWebTab(*tab) {
		return invalid("only a terminal tab can be gone")
	}
	s.applyUpdate(tab, u)
	return nil
}

// UpdatePage is UpdateTab for what a box page says of itself: its address, title, icon, loading,
// history and state. A page's reports outlive it (a navigation or a close still in flight when the
// tab became a file or a terminal), so a tab that is no longer a page takes none of them, only the
// use of the tab that came with one.
func (s *Store) UpdatePage(id string, u TabUpdate) error {
	return s.updatePage(id, nil, u)
}

// ReportPage is UpdatePage for a report that arrives on the page's own time, with no hold on the tab:
// content is the tab's content number when the page opened (Tab.content). A tab that became
// something else since takes none of it though it is a page again, which the kind alone cannot tell.
func (s *Store) ReportPage(id string, content uint64, u TabUpdate) error {
	return s.updatePage(id, &content, u)
}

func (s *Store) updatePage(id string, content *uint64, u TabUpdate) error {
	if u.State != nil {
		switch *u.State {
		case TabLive, TabFrozen, TabWaking, TabCrashed:
		default:
			return invalid("a page cannot be %q", *u.State)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tab := s.tree.tab(id)
	if tab == nil {
		return missing("tab", id)
	}
	if !isWebTab(*tab) || (content != nil && *content != tab.content) {
		if !u.Activity {
			return nil
		}
		u = TabUpdate{Activity: true}
	}
	s.applyUpdate(tab, u)
	return nil
}

// applyUpdate writes u to tab, publishes tab_state and schedules the file write. The caller holds
// mu.
func (s *Store) applyUpdate(tab *Tab, u TabUpdate) {
	if u.State != nil {
		tab.State = *u.State
		if tab.State != TabCrashed {
			tab.CrashReason = ""
		}
	}
	if u.CrashReason != nil {
		tab.CrashReason = *u.CrashReason
	}
	if u.Loading != nil {
		tab.Loading = *u.Loading
	}
	if u.URL != nil {
		tab.URL = *u.URL
	}
	if u.Title != nil {
		tab.Title = *u.Title
	}
	if u.FaviconURL != nil {
		tab.FaviconURL = *u.FaviconURL
	}
	if u.SnapshotVersion != nil {
		tab.SnapshotVersion = *u.SnapshotVersion
	}
	if u.CanBack != nil {
		tab.CanBack = *u.CanBack
	}
	if u.CanForward != nil {
		tab.CanForward = *u.CanForward
	}
	if u.Activity {
		tab.LastUsedAt = s.now().UTC()
	}
	if u.Scroll != nil {
		tab.Scroll = u.Scroll
	}
	if u.History != nil {
		tab.History = *u.History
	}
	if u.HistoryIndex != nil {
		tab.HistoryIndex = u.HistoryIndex
	}
	if u.Opened {
		now := s.now().UTC()
		tab.LastOpenedAt, tab.LastUsedAt = &now, now
	}
	if u.Terminal != nil {
		tab.Terminal = u.Terminal
	}
	if u.ViewState != nil {
		tab.ViewState = u.ViewState
	}
	if u.Path != nil {
		tab.Path = *u.Path
	}
	if u.ClearViewState {
		tab.ViewState = nil
	}
	s.sendStateBy(*tab, u.By)
	if s.dirty == nil {
		s.dirty = time.AfterFunc(s.flushIn, s.flush)
	}
}

// sendState publishes the volatile fields of tab. Callers hold mu.
func (s *Store) sendState(tab Tab) { s.sendStateBy(tab, "") }

// sendStateBy is sendState for a change written by device by.
func (s *Store) sendStateBy(tab Tab, by string) {
	t := exposeTab(tab)
	kind := t.Kind
	if isWebTab(t) {
		kind = ""
	}
	s.throttle.send(TabStateEvent{Type: EventTabState, Tab: t.ID, Kind: kind, Rev: s.tree.Rev, State: t.State, URL: t.URL, Domain: t.Domain,
		Title: t.Title, PinnedURL: t.PinnedURL, PinnedPath: t.PinnedPath, PinnedCwd: t.PinnedCwd, PinnedView: t.PinnedView, Loading: t.Loading, CanBack: t.CanBack, CanForward: t.CanForward, FaviconURL: t.FaviconURL,
		SnapshotVersion: t.SnapshotVersion, CrashReason: t.CrashReason, LastUsedAt: t.LastUsedAt, ExpiresAt: t.ExpiresAt, Driving: t.Driving,
		LastOpenedAt: t.LastOpenedAt, Scroll: t.Scroll, HistoryLen: len(t.History), HistoryIndex: t.HistoryIndex,
		Terminal: t.Terminal, ViewState: t.ViewState, Path: t.Path, By: by})
}

// SetDriving says a browser helper is working on the tab (d), or that none is (nil). It is
// volatile like the rest of tab_state: not stored, no new rev, announced as a tab_state event.
func (s *Store) SetDriving(id string, d *Driving) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tab := s.tree.tab(id)
	if tab == nil {
		return missing("tab", id)
	}
	tab.Driving = d
	s.sendState(*tab)
	return nil
}

func (s *Store) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dirty == nil {
		return
	}
	s.dirty = nil
	if err := writeTree(s.path, s.tree); err != nil {
		slog.Error("write web tree failed", "code", LogTreeWriteFailed, "err", err)
	}
}

// Sweep deletes the unpinned tabs unused for their lifetime, in one commit, and returns their ids.
// A pinned tab, a tab a helper is working on, and every workspace stay.
func (s *Store) Sweep() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.guardLocalClock(now) {
		return s.sweepExpired(now, false)
	}
	return s.sweepExpired(now, true)
}

// sweepExpired removes the expired tabs; local pointers only when locals is true.
func (s *Store) sweepExpired(now time.Time, locals bool) ([]string, error) {
	var gone []string
	for _, tab := range s.tree.Tabs {
		if pointer(tab) && !locals || !expires(tab) {
			continue
		}
		if !jobDriven(s.tree.Tabs, tab) && now.Sub(expiryBase(tab)) > lifetimeOf(tab) {
			gone = append(gone, tab.ID)
		}
	}
	if len(gone) == 0 {
		return nil, nil
	}
	drop := map[string]bool{}
	for _, id := range gone {
		drop[id] = true
	}
	err := s.commit(func(t *Tree) error {
		kept := t.Tabs[:0]
		for _, tab := range t.Tabs {
			if !drop[tab.ID] {
				kept = append(kept, tab)
			}
		}
		t.Tabs = kept
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, id := range gone {
		s.throttle.forget(id)
		slog.Info("web tab expired", "code", LogTabExpired, "tab", id)
	}
	return gone, nil
}

// jobDriven reports whether a helper works on tab or on the tab it is a popup of, at any depth.
func jobDriven(tabs []Tab, tab Tab) bool {
	for depth := 0; depth < 8; depth++ {
		if tab.Driving != nil {
			return true
		}
		if tab.OpenedBy == "" {
			return false
		}
		found := false
		for _, t := range tabs {
			if t.ID == tab.OpenedBy {
				tab, found = t, true
				break
			}
		}
		if !found {
			return false
		}
	}
	return false
}

// RunSweeper calls Sweep every interval until stop closes.
func (s *Store) RunSweeper(stop <-chan struct{}, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if _, err := s.Sweep(); err != nil {
				slog.Error("web tab sweep failed", "code", CodeInternal, "err", err)
			}
		}
	}
}

// AgentWorkspace is the id of the workspace Nas made for agent.
func (s *Store) AgentWorkspace(agent string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tree.agentWorkspace(agent)
}

func (t *Tree) agentWorkspace(agent string) (string, bool) {
	for _, w := range t.Workspaces {
		if w.Owner != nil && w.Owner.AgentID == agent {
			return w.ID, true
		}
	}
	return "", false
}

// EnsureAgentWorkspace returns the workspace of agent, making it, named name, the first time.
func (s *Store) EnsureAgentWorkspace(agent, name string) (string, error) {
	if agent == "" {
		return "", invalid("an agent workspace needs an agent id")
	}
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	if id, ok := s.AgentWorkspace(agent); ok {
		return id, nil
	}
	created, err := s.createWorkspace(WorkspaceCreate{Name: name}, &Owner{Kind: OwnerAgent, AgentID: agent})
	if err != nil {
		return "", err
	}
	return created.Workspace.ID, nil
}

// AgentWorkspaces lists every agent workspace.
func (s *Store) AgentWorkspaces() []AgentWorkspaceRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []AgentWorkspaceRef{}
	for _, w := range s.tree.Workspaces {
		if w.Owner != nil {
			out = append(out, AgentWorkspaceRef{AgentID: w.Owner.AgentID, WorkspaceID: w.ID, Live: w.Live != nil && *w.Live})
		}
	}
	return out
}

// RemoveAgentWorkspace deletes the workspace of agent with its tabs, cookies, sign-ins
// and profile folder, the way DeleteWorkspace does without the user API's guard. A missing
// workspace is not an error.
func (s *Store) RemoveAgentWorkspace(agent string) (AgentWorkspaceRemoval, error) {
	id, ok := s.AgentWorkspace(agent)
	if !ok {
		return AgentWorkspaceRemoval{}, nil
	}
	if err := s.deleteWorkspace(id); err != nil {
		var e Error
		if errors.As(err, &e) && e.Status == 404 {
			return AgentWorkspaceRemoval{}, nil
		}
		return AgentWorkspaceRemoval{}, err
	}
	slog.Info("web agent workspace removed", "code", LogAgentWorkspaceRemoved, "agent", agent, "workspace", id)
	return AgentWorkspaceRemoval{Removed: true, WorkspaceID: id}, nil
}

// applyLive sets Live on every agent workspace of t from its tabs, and on no other, and reports
// whether any value changed.
func applyLive(t *Tree) bool {
	hasTab := map[string]bool{}
	for _, tab := range t.Tabs {
		hasTab[tab.WorkspaceID] = true
	}
	changed := false
	for i := range t.Workspaces {
		w := &t.Workspaces[i]
		var want *bool
		if w.Owner != nil {
			live := hasTab[w.ID]
			want = &live
		}
		if (want == nil) != (w.Live == nil) || want != nil && *want != *w.Live {
			changed = true
		}
		w.Live = want
	}
	return changed
}

func systemOwned(what string) error {
	return Error{403, CodeSystemOwned, what + " belongs to an agent; you may watch, use and close its tabs but not change them"}
}

// userWorkspace is nil unless id names a workspace the user's API may not change, which are the
// agents'. A missing workspace is left for the call itself to report.
func (s *Store) userWorkspace(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.tree.workspace(id); w != nil && w.Owner != nil {
		return systemOwned("workspace " + id)
	}
	return nil
}

// userTab is nil unless changing the tab, or moving it to destination, would touch an agent's
// workspace.
func (s *Store) userTab(id string, destination *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tab := s.tree.tab(id); tab != nil {
		if w := s.tree.workspace(tab.WorkspaceID); w != nil && w.Owner != nil {
			return systemOwned("tab " + id)
		}
	}
	if destination != nil {
		if w := s.tree.workspace(*destination); w != nil && w.Owner != nil {
			return systemOwned("workspace " + *destination)
		}
	}
	return nil
}

// AdoptAgentOwners gives each workspace in agentToWorkspace (agent id to workspace id) the agent
// as its owner, in one commit, and returns how many it changed, how many already had that owner
// and how many named a workspace that does not exist or that another owner holds.
//
// BRIDGE: used only by the one-time conversion of workspaces made before owners existed.
func (s *Store) AdoptAgentOwners(agentToWorkspace map[string]string) (adopted, already, missing int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.commit(func(t *Tree) error {
		for agent, ws := range agentToWorkspace {
			w := t.workspace(ws)
			switch {
			case w == nil || agent == "":
				missing++
				slog.Warn("legacy agent entry names a workspace that is gone", "code", LogAgentOwnerUnmatched, "agent", agent, "workspace", ws)
			case w.Owner != nil && w.Owner.AgentID == agent:
				already++
			case w.Owner != nil:
				missing++
				slog.Warn("legacy agent entry names a workspace another agent owns", "code", LogAgentOwnerUnmatched, "agent", agent, "workspace", ws)
			default:
				if _, taken := t.agentWorkspace(agent); taken {
					missing++
					slog.Warn("legacy agent entry skipped: the agent already has another workspace", "code", LogAgentOwnerUnmatched, "agent", agent, "workspace", ws)
					continue
				}
				w.Owner = &Owner{Kind: OwnerAgent, AgentID: agent}
				t.unpinWorkspace(ws)
				adopted++
			}
		}
		if adopted == 0 {
			return errNoChange
		}
		return nil
	})
	if errors.Is(err, errNoChange) {
		err = nil
	}
	if err == nil {
		s.reportUnclaimed()
	}
	return adopted, already, missing, err
}

// unpinWorkspace clears Pinned on the tabs of a workspace that became an agent's: agent tabs are
// never pinned, so they can expire.
func (t *Tree) unpinWorkspace(id string) {
	for i := range t.Tabs {
		if tab := &t.Tabs[i]; tab.WorkspaceID == id && tab.Pinned {
			tab.Pinned, tab.PinnedURL = false, ""
		}
	}
}

// reportUnclaimed logs once the workspaces that were in a group before the migration and that no
// agent claimed, so they can be seen and removed by hand. Nothing is deleted. The caller holds mu.
func (s *Store) reportUnclaimed() {
	var ids []string
	for _, id := range s.legacyGrouped {
		if w := s.tree.workspace(id); w != nil && w.Owner == nil {
			ids = append(ids, id)
		}
	}
	s.legacyGrouped = nil
	if len(ids) > 0 {
		slog.Warn("workspaces that were in a group have no agent owner", "code", LogAgentOwnerUnmatched, "count", len(ids), "workspaces", ids)
	}
}

// clientFolderID is the shape of a folder id a caller may make.
var clientFolderID = regexp.MustCompile(`^f-[0-9a-f]{8}$`)

// maxPathBytes bounds a folder's or file tab's path.
const maxPathBytes = 4096

// validateFilePath accepts "" (none), a file:// URL or an absolute path, spelled canonically: no
// empty, "." or ".." segments. One trailing slash marks a folder and is kept as given. Nas does
// not resolve the path here; the file API decides what it may reach.
func validateFilePath(p string) error {
	if p == "" {
		return nil
	}
	if len(p) > maxPathBytes || strings.ContainsRune(p, 0) {
		return invalid("path is longer than %d bytes or holds a NUL", maxPathBytes)
	}
	rest := strings.TrimPrefix(p, "file://")
	if !strings.HasPrefix(rest, "/") {
		return invalid("path must be a file:// URL or an absolute path")
	}
	if rest == "/" {
		return nil
	}
	for _, seg := range strings.Split(strings.TrimSuffix(rest[1:], "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return invalid("path %q is not canonical", p)
		}
	}
	return nil
}

// validateViewState checks a file tab's saved view.
func validateViewState(v *FileViewState) error {
	if v == nil {
		return nil
	}
	switch v.Mode {
	case "", ModeView, ModeEdit, ModeDiff:
	default:
		return invalid("view_state mode must be view, edit or diff")
	}
	if v.Cursor != nil && (v.Cursor.Line < 1 || v.Cursor.Col < 1) {
		return invalid("view_state cursor is 1-based")
	}
	if len(v.OpenFiles) > MaxOpenFiles || len(v.Expanded) > MaxExpanded {
		return invalid("view_state holds at most %d open files and %d expanded folders", MaxOpenFiles, MaxExpanded)
	}
	for _, p := range append(slices.Clone(v.OpenFiles), v.Expanded...) {
		if err := validateFilePath(p); err != nil || p == "" {
			return invalid("view_state paths must be file:// URLs or absolute paths")
		}
	}
	if v.Active != "" && !slices.Contains(v.OpenFiles, v.Active) {
		return invalid("view_state active must be one of open_files")
	}
	return cleanScroll(v.Scroll)
}

// CreateFolder adds a folder, last in its workspace unless after says otherwise. A request that
// carries the id of a folder already in the same workspace makes nothing and returns that folder
// (false); the id of a folder in another workspace is 409 folder_id_conflict.
func (s *Store) CreateFolder(workspace string, req FolderCreate) (Folder, bool, error) {
	if req.ID != "" && !clientFolderID.MatchString(req.ID) {
		return Folder{}, false, invalid("id must be f- and 8 lowercase hex digits")
	}
	name, err := cleanName(req.Name)
	if err != nil {
		return Folder{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing := s.tree.folder(req.ID); req.ID != "" && existing != nil {
		if existing.WorkspaceID != workspace {
			return Folder{}, false, Error{409, CodeFolderIDConflict, "folder " + req.ID + " exists in another workspace"}
		}
		return *existing, false, nil
	}
	var id string
	err = s.commit(func(t *Tree) error {
		w := t.workspace(workspace)
		if w == nil {
			return missing("workspace", workspace)
		}
		if w.Owner != nil {
			return systemOwned("workspace " + workspace)
		}
		if err := s.refuseDeleting(workspace); err != nil {
			return err
		}
		f := Folder{ID: req.ID, WorkspaceID: workspace, Name: name}
		if f.ID == "" {
			f.ID = newID("f", t.hasID)
		}
		index, err := placeAfter(t.siblings(workspace, "", true, ""), req.After)
		if err != nil {
			return err
		}
		t.Folders = append(t.Folders, f)
		insertAt(t.siblings(workspace, "", true, f.ID), &item{folder: t.folder(f.ID)}, index, setItemOrder)
		id = f.ID
		return nil
	})
	if err != nil {
		return Folder{}, false, err
	}
	return *s.tree.folder(id), true, nil
}

// UpdateFolder renames or reorders a folder. A request that changes nothing commits
// nothing and does not bump rev.
func (s *Store) UpdateFolder(id string, req FolderPatch) (Folder, error) {
	if req.Name == nil && req.Order == nil && req.After == nil {
		return Folder{}, invalid("nothing to change")
	}
	if req.Order != nil && req.After != nil {
		return Folder{}, invalid("order and after are alternatives")
	}
	var name string
	var err error
	if req.Name != nil {
		if name, err = cleanName(*req.Name); err != nil {
			return Folder{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.commit(func(t *Tree) error {
		f := t.folder(id)
		if f == nil {
			return missing("folder", id)
		}
		if err := s.refuseDeleting(f.WorkspaceID); err != nil {
			return err
		}
		before := slices.Clone(t.Folders)
		if req.Name != nil {
			f.Name = name
		}
		if req.Order != nil || req.After != nil {
			sibs := t.siblings(f.WorkspaceID, "", true, id)
			index := len(sibs)
			if req.Order != nil {
				index = *req.Order
				if index < 0 || index > len(sibs) {
					return invalid("order must be between 0 and %d", len(sibs))
				}
			} else if index, err = placeAfter(sibs, req.After); err != nil {
				return err
			}
			insertAt(sibs, &item{folder: f}, index, setItemOrder)
		}
		if slices.Equal(before, t.Folders) {
			return errNoChange
		}
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		return Folder{}, err
	}
	return *s.tree.folder(id), nil
}

// DeleteFolder removes an empty folder. A folder that still holds tabs is 409 folder_not_empty:
// move or close its tabs first.
func (s *Store) DeleteFolder(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commit(func(t *Tree) error {
		f := t.folder(id)
		if f == nil {
			return missing("folder", id)
		}
		if err := s.refuseDeleting(f.WorkspaceID); err != nil {
			return err
		}
		for _, tab := range t.Tabs {
			if tab.FolderID == id {
				return Error{409, CodeFolderNotEmpty, "folder " + id + " still holds tabs; move or close them first"}
			}
		}
		kept := t.Folders[:0]
		for _, other := range t.Folders {
			if other.ID != id {
				kept = append(kept, other)
			}
		}
		t.Folders = kept
		return nil
	})
}

// ShellTabs returns the terminal tabs, which the shell reconciles against the box.
func (s *Store) ShellTabs() []Tab {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Tab
	for _, tab := range s.tree.Tabs {
		if tab.Kind == KindTerminal {
			out = append(out, tab)
		}
	}
	return out
}

// Folder returns one folder.
func (s *Store) Folder(id string) (Folder, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.tree.folder(id); f != nil {
		return *f, true
	}
	return Folder{}, false
}
