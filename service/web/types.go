// Package web is Nas's browser tree: workspaces (each one a Chromium profile) and tabs, their persistence, expiry and HTTP and event contract. Its types are the
// frozen contract with clients; after the contract commit fields may only be added.
package web

import (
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
	// TabGone is a terminal tab whose tmux session no longer exists. The
	// tab stays, so the user sees what vanished and closes it.
	TabGone TabState = "gone"
)

// Values of Tab.Kind. A web tab is a page (the browser model, with Where); the other kinds belong
// to the workspace shell. file is a pointer to a box file and terminal a pointer to a Nas terminal.
// They are box-owned by construction and never use WhereLocal. new is a tab that shows nothing yet: it
// is never pinned or in a folder. A new, web, file or terminal tab becomes another of web, file and
// terminal in place (TabBecome).
const (
	KindNew      = "new"
	KindWeb      = "web"
	KindFile     = "file"
	KindTerminal = "terminal"
)

// Values of FileViewState.Mode.
const (
	ModeView = "view"
	ModeEdit = "edit"
	ModeDiff = "diff"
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

// Driving says a helper is working on an agent tab: the run (task/browser/<id> or
// task/terminal/<id>, the id POST /tasks/<kind>/<id>/interrupt takes), when it started and the instruction it was
// steered with, cut to 500 characters. It is present only while the run works and is not
// stored: a restart clears it.
type Driving struct {
	Task        string    `json:"task"`
	Since       time.Time `json:"since"`
	Instruction string    `json:"instruction"`
}

// Cursor is a 1-based line and column in a file.
type Cursor struct {
	Line int `json:"line"`
	Col  int `json:"col"`
}

// FileViewState is where a file tab was left: what a client restores when it opens the tab again.
// Scroll is in the client's own units, Mode is one of ModeView, ModeEdit and ModeDiff.
type FileViewState struct {
	Scroll *Scroll `json:"scroll,omitempty"`
	Cursor *Cursor `json:"cursor,omitempty"`
	Mode   string  `json:"mode,omitempty"`
	// OpenFiles are the files open in the tab (at most MaxOpenFiles absolute paths or file://
	// URLs), Active the one shown (one of them) and Expanded the folders open in its tree (at most
	// MaxExpanded). Scroll, Cursor and Mode belong to Active.
	OpenFiles []string `json:"open_files,omitempty"`
	Active    string   `json:"active,omitempty"`
	Expanded  []string `json:"expanded,omitempty"`
}

// Limits of a file tab's view state lists.
const (
	MaxOpenFiles = 50
	MaxExpanded  = 200
)

// Folder groups the tabs of one workspace. Folders are flat: one level, no nesting. At the top of
// a workspace a folder is an item like a root tab, always in the pinned tier: folders and pinned
// root tabs share one ordered list. A tab inside a folder is always pinned.
type Folder struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	Name        string `json:"name"`
	// Order is the zero-based position among the pinned root tabs and folders of the workspace.
	Order int `json:"order"`
}

// Tab is a page in a workspace. Pinned tabs sort above unpinned ones and never expire.
type Tab struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	// Kind is one of the Kind values; stored tabs always carry it, an absent kind reads as web.
	Kind string `json:"kind,omitempty"`
	// FolderID is the folder the tab sits in; absent at the workspace root.
	FolderID string `json:"folder_id,omitempty"`
	// Order is the zero-based position among the root tabs and folders of the same workspace and
	// pinned flag (folders count in the pinned tier only), or, for a tab in a folder, among the tabs of that folder.
	Order  int  `json:"order"`
	Pinned bool `json:"pinned"`
	// PinnedURL is the bookmark address of a pinned tab, meaningful only while Pinned: where the
	// tab goes back to and what a device loads when it lights the pointer again. URL stays the
	// page the tab is on now; a device report changes URL, never PinnedURL. Set when the tab
	// becomes pinned (to its URL, or the one given), changed only by PATCH pinned_url, cleared on
	// unpin; omitted when empty.
	PinnedURL string `json:"pinned_url,omitempty"`
	// PinnedPath is a pinned file tab's home and PinnedCwd a pinned terminal tab's, the same
	// bookmark as PinnedURL for their kind: set when the tab becomes pinned (the tab's Path, or the
	// shell's directory, or the one given), changed only by PATCH pinned_path or pinned_cwd,
	// cleared on unpin; omitted when empty. Path and the shell's own directory move freely.
	PinnedPath string `json:"pinned_path,omitempty"`
	PinnedCwd  string `json:"pinned_cwd,omitempty"`
	// PinnedView is the view a pinned file tab goes back to with its PinnedPath, ModeView (the
	// file rendered) or ModeEdit (its text): the view the tab was in when it was pinned (a view
	// state with no mode, or ModeDiff, reads as ModeEdit), changed with the bookmark by PATCH
	// pinned_path or alone by PATCH pinned_view, cleared on unpin. A pinned file tab always has
	// one, so a client can tell a box that keeps it; a tab pinned before it existed reads as
	// ModeEdit. Other kinds have none.
	PinnedView string `json:"pinned_view,omitempty"`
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
	// Driving is present while a helper works on the tab: a browser run, or a terminal task's loop on
	// the tab of its shell.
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
	// Path and ViewState belong to a file tab, TerminalID to a terminal tab. Such a tab has an empty
	// URL and no page state.
	Path       string         `json:"path,omitempty"`
	ViewState  *FileViewState `json:"view_state,omitempty"`
	TerminalID string         `json:"terminal_id,omitempty"`
	// Terminal is the live state of a terminal tab. It is not stored: a restart clears it and the
	// next reconcile fills it in.
	Terminal *TerminalLive `json:"terminal,omitempty"`
	// content numbers what the tab shows among everything a tab was turned into since Nas started
	// (Store.Become); 0 is a tab as it was made. It is not stored. A box page's reports carry the
	// number its tab had when the page opened (Store.ReportPage).
	content uint64
}

// TerminalLive is what the box knows of a terminal tab's tmux session while it runs: Busy is true
// while a command, or an exec of an agent, occupies it, and Cwd is the shell's working directory.
// Helper is present on the terminal tab of a helper task's shell and is that task's status:
// working, idle or asking. While it is working the tab also carries Driving, whose task is the id
// POST /tasks/terminal/<id>/interrupt takes. Typing into the terminal changes neither.
type TerminalLive struct {
	Alive bool `json:"alive"`
	Busy  bool `json:"busy"`
	// Command is the command line in the foreground ("npm run dev"), absent at a prompt. A client
	// names the tab by it.
	Command string `json:"command,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Helper  string `json:"helper,omitempty"`
}

// Tree is GET /web/tree. User workspaces come first by Order, then agent workspaces by Order;
// folders are sorted by workspace then Order; tabs are sorted by workspace, folder (the root
// first, then folders by Order), pinned first, then Order.
type Tree struct {
	// Rev increases by one on every committed structural change and never decreases, also
	// across restarts.
	Rev        int64       `json:"rev"`
	Workspaces []Workspace `json:"workspaces"`
	Folders    []Folder    `json:"folders"`
	Tabs       []Tab       `json:"tabs"`
}

// TabDetail is GET /web/tabs/{id}: the tab and its open prompts.
type TabDetail struct {
	Tab
	Prompts []Prompt `json:"prompts"`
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

// TabCreate is the body of POST /web/workspaces/{id}/tabs. After is the id of the tab, or at the
// root the folder, to follow within the partition the tab lands in (see Tab.Order); "" puts it first and absent puts it last.
//
// Where is WhereBox when absent. A local tab is only a record: nothing opens on the box. Title,
// Scroll, History and HistoryIndex may seed it (an import does); they are invalid on a box tab.
//
// Kind is KindWeb when absent. A file or terminal tab is box-owned: Where must be absent or box,
// URL is empty, and its kind's fields are required (Path for a file; TerminalID for a terminal).
// FolderID puts the tab in a folder of the same workspace. A terminal tab starts its tmux session
// (see Cwd).
type TabCreate struct {
	// ID is an id the caller made for the tab: "t-" and 8 lowercase hex digits. The same id again for the same workspace returns the tab
	// that exists (200), so a retried create makes one tab; in another workspace it is 409 tab_id_conflict. Left out, the box mints one.
	ID           string         `json:"id,omitempty"`
	URL          string         `json:"url,omitempty"`
	Pinned       bool           `json:"pinned,omitempty"`
	After        *string        `json:"after,omitempty"`
	Where        string         `json:"where,omitempty"`
	Title        string         `json:"title,omitempty"`
	Scroll       *Scroll        `json:"scroll,omitempty"`
	History      []HistoryEntry `json:"history,omitempty"`
	HistoryIndex *int           `json:"history_index,omitempty"`
	Kind         string         `json:"kind,omitempty"`
	FolderID     string         `json:"folder_id,omitempty"`
	// Cwd is where a terminal tab's shell starts: an absolute path or a file:// URL of an
	// existing directory. Absent, the box home. A terminal tab's TerminalID is the box's to choose and is refused here.
	Cwd        string         `json:"cwd,omitempty"`
	Path       string         `json:"path,omitempty"`
	ViewState  *FileViewState `json:"view_state,omitempty"`
	TerminalID string         `json:"terminal_id,omitempty"`
}

// TabBecome is the body of POST /web/tabs/{id}/become: the kind one of the user's new, web, file or
// terminal tabs becomes in place, and what that kind shows. The tab keeps its id, workspace, folder,
// position, pin and age; what it showed before is ended once the new content exists.
type TabBecome struct {
	Kind string `json:"kind"`
	// URL, Where and Title belong to a web tab, Path to a file tab, and Cwd to a terminal tab, all as in
	// TabCreate: a page is on the box unless Where is local, and only a local one is given its title.
	URL   string `json:"url,omitempty"`
	Where string `json:"where,omitempty"`
	Title string `json:"title,omitempty"`
	Path  string `json:"path,omitempty"`
	Cwd   string `json:"cwd,omitempty"`
	// EndRunning lets a terminal tab whose shell is running a command become something else, which
	// ends the command with the shell. Without it such a tab answers 409 terminal_busy and stays.
	EndRunning bool `json:"end_running,omitempty"`
}

// FolderCreate is the body of POST /web/workspaces/{id}/folders. ID is an id the caller made ("f-"
// and 8 lowercase hex digits); the same id again for the same workspace returns the folder that
// exists (200), in another workspace it is 409 folder_id_conflict. After is the id of the pinned
// root tab or folder to follow: "" puts it first and absent puts it last; an id in the temporary
// tier is invalid_request.
type FolderCreate struct {
	ID    string  `json:"id,omitempty"`
	Name  string  `json:"name"`
	After *string `json:"after,omitempty"`
}

// FolderPatch is the body of PATCH /web/folders/{id}; absent fields are unchanged. Order is the new
// zero-based position among the pinned root tabs and folders, After the id of the pinned root tab
// or folder to follow ("" for first); the two are alternatives. A folder has no pinned field.
type FolderPatch struct {
	Name  *string `json:"name,omitempty"`
	Order *int    `json:"order,omitempty"`
	After *string `json:"after,omitempty"`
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
// among the unpinned and starts its 36 hours afresh. A tab in a folder is always pinned: moving a
// tab into one pins it (home as for pinning, no expiry), Pinned false for a tab that is, or is
// moving, into a folder is 409 tab_in_folder, and a tab moved out stays pinned. PinnedURL changes only the bookmark address
// of a pinned tab (tab_not_pinned otherwise, invalid_url when it is not an http(s) address);
// together with Pinned true it is the address the new pin keeps. A body naming any other field, `favorite`
// included, is refused as invalid_request.
type TabPatch struct {
	Pinned      *bool   `json:"pinned,omitempty"`
	After       *string `json:"after,omitempty"`
	WorkspaceID *string `json:"workspace_id,omitempty"`
	PinnedURL   *string `json:"pinned_url,omitempty"`
	// PinnedPath and PinnedCwd change the bookmark of a pinned file or terminal tab like PinnedURL
	// does a web tab's (tab_not_pinned when it is not pinned, invalid_request on another kind).
	// Pinning a terminal tab whose shell directory is not known needs PinnedCwd in the same request.
	PinnedPath *string `json:"pinned_path,omitempty"`
	PinnedCwd  *string `json:"pinned_cwd,omitempty"`
	// PinnedView names the view a pinned file tab's bookmark keeps (ModeView or ModeEdit), alone or
	// with Pinned true or PinnedPath (tab_not_pinned when it is not pinned, invalid_request on
	// another kind or value). Left out, a pin and a PATCH pinned_path take the view the tab is in.
	PinnedView *string `json:"pinned_view,omitempty"`
	// FolderID moves the tab into a folder of its workspace (of the destination workspace when
	// WorkspaceID is also given); "" moves it to the workspace root.
	// After then positions it among the destination's tabs. A file or terminal tab never
	// changes workspace.
	FolderID *string `json:"folder_id,omitempty"`
	// ViewState replaces a file tab's view state (the whole value, not a merge). It is patched
	// alone, changes no Rev and is published as a tab_state event, like a local tab's page state.
	ViewState *FileViewState `json:"view_state,omitempty"`
	// Path moves a file tab to the file or folder it shows now (a file:// URL or an absolute
	// path), alone or with ViewState, like ViewState with no new Rev and a tab_state event. Device
	// names the writing client (at most 64 bytes); tab_state echoes it as by so the writer ignores its own echo.
	Path   *string `json:"path,omitempty"`
	Device *string `json:"device,omitempty"`
	// Home true, alone, is the explicit return of a pinned file or terminal tab to its home: a file
	// tab's path becomes pinned_path and its view state only the pinned view; a terminal's shell is sent `cd` to
	// pinned_cwd when idle at a prompt, else 409 terminal_busy and nothing is sent.
	Home *bool `json:"home,omitempty"`
	// Cwd, alone, sends the live shell of Ankur's terminal tab to an existing directory (a file://
	// URL or an absolute path, checked as a new terminal's cwd is): `cd` is typed when the shell is
	// idle at a prompt, else 409 terminal_busy and nothing is sent. The answer carries the shell's
	// directory as it is by then.
	Cwd *string `json:"cwd,omitempty"`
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
// agent had a workspace, which is now gone with its tabs and profile folder.
type AgentWorkspaceRemoval struct {
	Removed     bool   `json:"removed"`
	WorkspaceID string `json:"workspace_id,omitempty"`
}
