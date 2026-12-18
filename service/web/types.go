// Package web is Nas's browser tree: workspaces (each one a Chromium profile) and tabs, their persistence, expiry and HTTP and event contract. Its types are the
// frozen contract with clients; after the contract commit fields may only be added.
package web

import (
	"encoding/json"
	"time"
)

// TabState is where a tab is in its life. waking is set only by the server.
type TabState string

// Tab states. A tab is crashed when it is frozen because its process died or was killed;
// CrashReason says which.
const (
	TabLive    TabState = "live"
	TabFrozen  TabState = "frozen"
	TabWaking  TabState = "waking"
	TabCrashed TabState = "crashed"
)

// Values of Tab.Where. A box tab's page runs in a Chromium on the box. A local tab is a pointer:
// the box stores its address, title, icon, scroll and a short history, and the page runs on one of
// Ankur's devices; Nas has no idea which device, or whether any has it open.
const (
	WhereBox   = "box"
	WhereLocal = "local"
)

// Limits of a local tab's stored page.
const (
	MaxLocalHistory = 20
	maxTitleRunes   = 1024
)

// Scroll is a page's scroll offset in CSS pixels.
type Scroll struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// HistoryEntry is one page of a local tab's back-forward list.
type HistoryEntry struct {
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
}

// WorkspaceColors is the fixed palette of Workspace.Color. A client maps each token to its own
// shade; the server stores only the token.
var WorkspaceColors = []string{"red", "orange", "yellow", "green", "teal", "blue", "purple", "pink", "gray"}

// OwnerAgent is the Owner.Kind of a workspace that belongs to an agent.
const OwnerAgent = "agent"

// Owner says a workspace is system-owned: Nas made it for the agent the first time that agent
// browsed, and the user's API cannot create, rename, move or delete it.
type Owner struct {
	Kind    string `json:"kind"`
	AgentID string `json:"agent_id"`
}

// Workspace is a profile: its own Chromium folder, cookies, sign-ins and tabs. A user workspace
// is ordinary and flat; an agent workspace carries Owner.
type Workspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Icon is an emoji (up to 8 characters, no letters or digits) or a symbol name (lowercase
	// letters, digits and hyphens, up to 32 characters). Omitted when none is set: the client
	// derives a neutral look.
	Icon string `json:"icon,omitempty"`
	// Color is one of WorkspaceColors. Omitted when none is set.
	Color string `json:"color,omitempty"`
	// Owner is present only on an agent's workspace.
	Owner *Owner `json:"owner,omitempty"`
	// Live is present only on an agent's workspace and says whether to show it: the workspace
	// has a tab. An agent workspace that is not live still exists and keeps its sign-ins. Nas
	// maintains it and publishes a change as a web_changed event.
	Live *bool `json:"live,omitempty"`
	// Order is the zero-based position among the user workspaces, or among the agent workspaces
	// for those with an Owner.
	Order     int       `json:"order"`
	CreatedAt time.Time `json:"created_at"`
	// Permissions is the workspace's permission policy: permission name to granted or denied,
	// applied to every tab. A permission not named is denied. Omitted when empty.
	Permissions map[string]string `json:"permissions,omitempty"`
}

// Driving says a browser helper is working on an agent tab: the run (task/browser/<id>, the id
// POST /tasks/browser/<id>/interrupt takes), when it started and the instruction it was
// steered with, cut to 500 characters. It is present only while the run works and is not
// stored: a restart clears it.
type Driving struct {
	Task        string    `json:"task"`
	Since       time.Time `json:"since"`
	Instruction string    `json:"instruction"`
}

// Tab is a page in a workspace. Pinned tabs sort above unpinned ones and never expire. A
// favorite is a pinned tab that is also listed in Tree.Favorites.
type Tab struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	// Order is the zero-based position among the tabs of the same workspace and pinned flag.
	Order  int  `json:"order"`
	Pinned bool `json:"pinned"`
	// Favorite implies Pinned and never expires. A favorite keeps its Order among the pinned
	// tabs of its workspace, so unfavoriting returns it to that place; its place among all
	// favorites is its index in Tree.Favorites.
	Favorite bool `json:"favorite"`
	// Where is WhereBox or WhereLocal.
	Where string   `json:"where"`
	State TabState `json:"state"`
	// Loading is true while the page navigates, over any state.
	Loading bool   `json:"loading"`
	URL     string `json:"url"`
	// Domain is the host name of URL, omitted while the tab has no page (about:blank). For an
	// agent tab it is what a client shows.
	Domain string `json:"domain,omitempty"`
	Title  string `json:"title"`
	// FaviconURL is the relative path /web/tabs/{id}/favicon?v=<version>, present once the box
	// holds an icon for the page; the version changes when the icon does.
	FaviconURL string `json:"favicon_url,omitempty"`
	// SnapshotVersion is 0 until a snapshot exists and changes whenever it is replaced.
	SnapshotVersion int  `json:"snapshot_version"`
	CanBack         bool `json:"can_back"`
	CanForward      bool `json:"can_forward"`
	// CrashReason is oom or process_exit while State is crashed.
	CrashReason string `json:"crash_reason,omitempty"`
	// CreatedBy is user or agent:<id>.
	CreatedBy string `json:"created_by"`
	// OpenedBy is the id of the tab that opened this one as a popup.
	OpenedBy  string    `json:"opened_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// LastUsedAt is when the tab was last used: for an agent tab the start or end of a steer or
	// input from Ankur; for his own tab any activity.
	LastUsedAt time.Time `json:"last_used_at"`
	// ExpiresAt is LastUsedAt plus 1 hour for an agent tab and plus 36 hours for a user tab;
	// omitted for a pinned tab.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Driving is present while a browser helper works on the tab.
	Driving *Driving `json:"driving,omitempty"`
	// LastOpenedAt, Scroll, History and HistoryIndex belong to a local tab. LastOpenedAt is when
	// a device last opened (lit) the pointer and is the expiry clock: ExpiresAt is LastOpenedAt
	// plus 36 hours, omitted when pinned. History is at most MaxLocalHistory entries, oldest
	// first, and HistoryIndex the current one. A local tab is always frozen on the box: it has no
	// page here, no snapshot and no stream, and there is no lit_on field because Nas does not
	// know which device runs it.
	LastOpenedAt *time.Time     `json:"last_opened_at,omitempty"`
	Scroll       *Scroll        `json:"scroll,omitempty"`
	History      []HistoryEntry `json:"history,omitempty"`
	HistoryIndex *int           `json:"history_index,omitempty"`
}

// Tree is GET /web/tree. User workspaces come first by Order, then agent workspaces by Order;
// tabs are sorted by workspace, pinned first, then Order.
type Tree struct {
	// Rev increases by one on every committed structural change and never decreases, also
	// across restarts.
	Rev        int64       `json:"rev"`
	Workspaces []Workspace `json:"workspaces"`
	// Favorites lists the ids of the tabs with Favorite set, in display order across workspaces.
	Favorites []string `json:"favorites"`
	Tabs      []Tab    `json:"tabs"`
}

// TabDetail is GET /web/tabs/{id}: the tab and its open prompts.
type TabDetail struct {
	Tab
	Prompts []Prompt `json:"prompts"`
}

// NullableString tells an absent JSON field from an explicit null.
type NullableString struct {
	Set   bool
	Value *string
}

// UnmarshalJSON records that the field was present.
func (n *NullableString) UnmarshalJSON(b []byte) error {
	n.Set = true
	if string(b) == "null" {
		n.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	n.Value = &s
	return nil
}

// WorkspaceCreate is the body of POST /web/workspaces, which makes a user workspace. Name is
// required. URL, when present, opens the workspace's first tab. Icon and Color are validated as
// on Workspace.
type WorkspaceCreate struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
	// Where is the first tab's kind, WhereBox when absent; with WhereLocal the tab is a pointer.
	Where string `json:"where,omitempty"`
	Icon  string `json:"icon,omitempty"`
	Color string `json:"color,omitempty"`
}

// DeleteResult is the body of the 200 answer to DELETE /web/workspaces/{id}: how many favorites
// went with the workspace.
type DeleteResult struct {
	FavoritesRemoved int `json:"favorites_removed"`
}

// WorkspaceCreated is the response of POST /web/workspaces; Tab is present when a URL was given.
type WorkspaceCreated struct {
	Workspace Workspace `json:"workspace"`
	Tab       *Tab      `json:"tab,omitempty"`
}

// WorkspacePatch is the body of PATCH /web/workspaces/{id}; absent fields are unchanged. Order
// is the new zero-based position among the user workspaces.
type WorkspacePatch struct {
	Name  *string `json:"name,omitempty"`
	Order *int    `json:"order,omitempty"`
	// Icon and Color replace the workspace's; an empty string clears them.
	Icon  *string `json:"icon,omitempty"`
	Color *string `json:"color,omitempty"`
	// Permissions replaces the whole permission policy; an empty object denies everything.
	Permissions *map[string]string `json:"permissions,omitempty"`
}

// TabNavigate is the body of POST /web/tabs/{id}/navigate: exactly one of URL (http, https or
// about:blank) and Action (back, forward, reload or stop).
type TabNavigate struct {
	URL    string `json:"url,omitempty"`
	Action string `json:"action,omitempty"`
}

// Navigation actions.
const (
	NavBack    = "back"
	NavForward = "forward"
	NavReload  = "reload"
	NavStop    = "stop"
)

// PromptAnswer is the body of POST /web/tabs/{id}/prompts/{pid}. Which fields apply depends on
// the prompt's kind. dialog and beforeunload: Accept answers OK (or leaves the page) and Text
// is the reply to a prompt() dialog. auth: Username and Password, or Cancel. file_chooser: Paths
// (absolute box paths of files under the home folder; several only when the page accepts
// several), or Cancel. A field of another kind is invalid_request.
type PromptAnswer struct {
	Accept   bool     `json:"accept,omitempty"`
	Text     string   `json:"text,omitempty"`
	Username *string  `json:"username,omitempty"`
	Password *string  `json:"password,omitempty"`
	Paths    []string `json:"paths,omitempty"`
	Cancel   bool     `json:"cancel,omitempty"`
}

// TabCreate is the body of POST /web/workspaces/{id}/tabs. After is the id of the tab to
// follow within the pinned partition the tab lands in; "" puts it first and absent puts it last.
//
// Where is WhereBox when absent. A local tab is only a record: nothing opens on the box. Title,
// Scroll, History and HistoryIndex may seed it (an import does); they are invalid on a box tab.
type TabCreate struct {
	URL          string         `json:"url"`
	Pinned       bool           `json:"pinned,omitempty"`
	After        *string        `json:"after,omitempty"`
	Where        string         `json:"where,omitempty"`
	Title        string         `json:"title,omitempty"`
	Scroll       *Scroll        `json:"scroll,omitempty"`
	History      []HistoryEntry `json:"history,omitempty"`
	HistoryIndex *int           `json:"history_index,omitempty"`
}

// LocalPatch is the body of PATCH /web/tabs/{id}/local: what a device reports about the page it
// runs for a local tab, any subset. Device names the reporting device and is accepted but not
// stored. History replaces the whole list; HistoryIndex alone moves within it.
type LocalPatch struct {
	URL          *string        `json:"url,omitempty"`
	Title        *string        `json:"title,omitempty"`
	CanBack      *bool          `json:"can_back,omitempty"`
	CanForward   *bool          `json:"can_forward,omitempty"`
	Loading      *bool          `json:"loading,omitempty"`
	Scroll       *Scroll        `json:"scroll,omitempty"`
	History      []HistoryEntry `json:"history,omitempty"`
	HistoryIndex *int           `json:"history_index,omitempty"`
	Device       *string        `json:"device,omitempty"`
}

// SyncVersion is the body of the 200 answer to PUT /web/workspaces/{id}/sync, and what a
// conflict names in its message: the stored blob's version (an integer that only grows, also its
// ETag), the device that wrote it and when.
type SyncVersion struct {
	Version   int64     `json:"version"`
	Device    string    `json:"device,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TabPatch is the body of PATCH /web/tabs/{id}. Pinned and After change the tab in place. A
// WorkspaceID other than the tab's own moves it: the tab is reopened in the destination
// profile under a new id. Pinning places a tab last among the pinned; unpinning places it first
// among the unpinned, starts its 36 hours afresh and clears Favorite.
//
// Favorite true pins the tab and lists it in Tree.Favorites at FavoriteAfter: absent puts it
// last, null first, a tab id after that favorite. FavoriteAfter alone moves a favorite. Favorite
// false removes it from the list and leaves it pinned where it was. A move keeps Favorite and
// the tab's place in the list. Only a user can set Favorite.
type TabPatch struct {
	Pinned        *bool          `json:"pinned,omitempty"`
	After         *string        `json:"after,omitempty"`
	WorkspaceID   *string        `json:"workspace_id,omitempty"`
	Favorite      *bool          `json:"favorite,omitempty"`
	FavoriteAfter NullableString `json:"favorite_after"`
}

// TabPatched is the response of PATCH /web/tabs/{id}. Reopened is true when the tab moved to
// another workspace; Tab then carries a new id, PreviousID the old one, and the tab is signed
// out of the sites it was signed in to.
type TabPatched struct {
	Tab        Tab    `json:"tab"`
	Reopened   bool   `json:"reopened"`
	PreviousID string `json:"previous_id,omitempty"`
}

// ErrorBody is the {error: {type, message}} body of every failed request.
type ErrorBody struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// AgentWorkspaceRef is one entry of GET /web/agent-workspaces.
type AgentWorkspaceRef struct {
	AgentID     string `json:"agent_id"`
	WorkspaceID string `json:"workspace_id"`
	Live        bool   `json:"live"`
}

// AgentWorkspaceList is GET /web/agent-workspaces: every agent workspace, live or not.
type AgentWorkspaceList struct {
	AgentWorkspaces []AgentWorkspaceRef `json:"agent_workspaces"`
}

// AgentWorkspaceRemoval is the response of DELETE /web/agent-workspaces/{agent_id}: whether the
// agent had a workspace, which is now gone with its tabs, favorites and profile folder.
type AgentWorkspaceRemoval struct {
	Removed     bool   `json:"removed"`
	WorkspaceID string `json:"workspace_id,omitempty"`
}
