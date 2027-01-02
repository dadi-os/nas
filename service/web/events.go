package web

import (
	"encoding/json"
	"time"
)

// Event types published on GET /events.
const (
	EventWebChanged      = "web_changed"
	EventWebDeleted      = "web_deleted"
	EventTabState        = "tab_state"
	EventTabPrompt       = "tab_prompt"
	EventTabPromptClosed = "tab_prompt_closed"
	EventTabDownload     = "tab_download"
	EventTabMeta         = "tab_meta"

	EventWorkspaceSyncChanged = "workspace_sync_changed"
)

// WebChangedEvent says the tree changed structurally. A client holding a lower Rev refetches
// GET /web/tree. Published coalesced: a slow subscriber gets one event for several commits.
type WebChangedEvent struct {
	Type string    `json:"type"`
	Rev  int64     `json:"rev"`
	At   time.Time `json:"at"`
}

// WebDeletedEvent says a workspace was deleted, so every client can tell its user. It accompanies the web_changed event of the same commit. Kind is
// always workspace.
type WebDeletedEvent struct {
	Type string    `json:"type"`
	Kind string    `json:"kind"`
	ID   string    `json:"id"`
	Rev  int64     `json:"rev"`
	At   time.Time `json:"at"`
}

// TabStateEvent carries every volatile field of a tab; a client replaces them on the tab it
// holds. It does not change Rev: Rev is the tree revision when it was published, so a client
// holding a lower one has missed a structural change and refetches the tree. Published at most
// every 250 ms per tab, the latest state winning.
type TabStateEvent struct {
	Type string `json:"type"`
	Tab  string `json:"tab"`
	// Kind is the tab's kind when it is not a web tab, absent for a web tab.
	Kind            string     `json:"kind,omitempty"`
	Rev             int64      `json:"rev"`
	State           TabState   `json:"state"`
	URL             string     `json:"url"`
	PinnedURL       string     `json:"pinned_url,omitempty"`
	PinnedPath      string     `json:"pinned_path,omitempty"`
	PinnedCwd       string     `json:"pinned_cwd,omitempty"`
	PinnedView      string     `json:"pinned_view,omitempty"`
	Domain          string     `json:"domain,omitempty"`
	Title           string     `json:"title"`
	Loading         bool       `json:"loading"`
	CanBack         bool       `json:"can_back"`
	CanForward      bool       `json:"can_forward"`
	FaviconURL      string     `json:"favicon_url,omitempty"`
	SnapshotVersion int        `json:"snapshot_version"`
	CrashReason     string     `json:"crash_reason,omitempty"`
	LastUsedAt      time.Time  `json:"last_used_at"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	// Driving is present while a helper works on the tab; absent means none does.
	Driving *Driving `json:"driving,omitempty"`
	// The rest is a local tab's stored page and expiry clock; see Tab.
	// The list itself is not sent (it can be 100 KB): HistoryLen says how long it is, and a
	// client whose copy differs reads GET /web/tabs/{id}.
	LastOpenedAt *time.Time `json:"last_opened_at,omitempty"`
	Scroll       *Scroll    `json:"scroll,omitempty"`
	HistoryLen   int        `json:"history_len,omitempty"`
	HistoryIndex *int       `json:"history_index,omitempty"`
	// Terminal is the live state of a terminal tab.
	Terminal *TerminalLive `json:"terminal,omitempty"`
	// ViewState is a file tab's view state.
	ViewState *FileViewState `json:"view_state,omitempty"`
	// Path is a file tab's current path; By is the device that wrote the change, absent for a change the box made.
	Path string `json:"path,omitempty"`
	By   string `json:"by,omitempty"`
}

// V4Only reports whether a published event is for the subscribers that opted in to schema 4
// (GET /events?v=4) alone: the tab_state of a tab that is not a web tab, which a client that
// predates schema 4 cannot place, and the patch events.
//
// BRIDGE: delete with TreeSchema3; every subscriber then gets every event.
func V4Only(event any) bool {
	switch e := event.(type) {
	case TabStateEvent:
		return e.Kind != ""
	case patchEvent:
		return true
	}
	return false
}

// WorkspaceSyncChangedEvent says a workspace's sync blob was written (Version is the new one) or
// deleted (Version 0): a device pulls GET /web/workspaces/{id}/sync when its own version is
// behind. It carries nothing else and is not replayed; a device also pulls when it opens a
// workspace.
type WorkspaceSyncChangedEvent struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

// Prompt kinds.
const (
	PromptDialog       = "dialog"
	PromptBeforeUnload = "beforeunload"
	PromptAuth         = "auth"
	PromptFileChooser  = "file_chooser"
	PromptPasskey      = "passkey"
)

// Prompt is a browser-level question a tab is waiting on. Payload's shape depends on Kind:
// DialogPayload, BeforeUnloadPayload, AuthPayload, FileChooserPayload or PasskeyPayload.
type Prompt struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	CreatedAt time.Time       `json:"created_at"`
	Payload   json.RawMessage `json:"payload"`
}

// DialogPayload is a JavaScript alert, confirm or prompt. Type is alert, confirm or prompt.
// Answer: {accept, text?}.
type DialogPayload struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Default string `json:"default,omitempty"`
}

// BeforeUnloadPayload is a page asking whether to leave. Answer: {accept} (accept leaves).
type BeforeUnloadPayload struct {
	Message string `json:"message"`
}

// AuthPayload is an HTTP authentication challenge. Answer: {username, password} or {cancel:true}.
type AuthPayload struct {
	Origin string `json:"origin"`
	Scheme string `json:"scheme"`
	Realm  string `json:"realm"`
	Proxy  bool   `json:"proxy"`
}

// FileChooserPayload is a page asking for files. Answer: {paths: [box paths]} or {cancel:true}.
type FileChooserPayload struct {
	Multiple bool     `json:"multiple"`
	Accept   []string `json:"accept"`
}

// PasskeyCandidate is a stored passkey that could answer a passkey request.
type PasskeyCandidate struct {
	Item     string    `json:"item"`
	Username string    `json:"username"`
	Created  time.Time `json:"created"`
}

// PasskeyPayload is a page asking for a passkey. Op is get or create. Answer:
// {action: use|password|cancel, item?}; Chaavi cannot store a created passkey yet, so create is
// answered cancel.
type PasskeyPayload struct {
	Op         string             `json:"op"`
	RPID       string             `json:"rp_id"`
	Origin     string             `json:"origin"`
	Candidates []PasskeyCandidate `json:"candidates"`
}

// TabPromptEvent says a tab raised a prompt. The prompt is also in GET /web/tabs/{id}, which a
// client reads to reconcile.
type TabPromptEvent struct {
	Type   string `json:"type"`
	Tab    string `json:"tab"`
	Prompt Prompt `json:"prompt"`
}

// Reasons a prompt closed.
const (
	ClosedByUser       = "user"
	ClosedByTask       = "task"
	ClosedByPage       = "page"
	ClosedByFrozen     = "frozen"
	ClosedByNavigation = "navigation"
)

// TabPromptClosedEvent says a prompt is gone and why. By is one of the ClosedBy values.
type TabPromptClosedEvent struct {
	Type string `json:"type"`
	Tab  string `json:"tab"`
	ID   string `json:"id"`
	By   string `json:"by"`
}

// Download states.
const (
	DownloadStarted  = "started"
	DownloadProgress = "progress"
	DownloadDone     = "done"
	DownloadFailed   = "failed"
)

// TabDownloadEvent reports a download a tab started. Progress is 0 to 1 and absent while the
// size is unknown; Path is the box path of the finished file.
type TabDownloadEvent struct {
	Type     string   `json:"type"`
	Tab      string   `json:"tab"`
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	State    string   `json:"state"`
	Progress *float64 `json:"progress,omitempty"`
	Path     string   `json:"path,omitempty"`
}

// TabMetaEvent is what a viewer of a tab learns beside the picture when it has no data channel:
// the cursor shape under the pointer, the page's scroll and scale, the emulated viewport, the
// last input Seq applied (AckSeq) and the screencast frame it describes. It is published while a
// tab has a stream viewer, once when the viewer joins and then at most every 100 ms with the
// latest values, and only when something changed. Like the RTC meta channel it is a hint: the
// picture is the truth.
type TabMetaEvent struct {
	Type     string   `json:"type"`
	Tab      string   `json:"tab"`
	Cursor   string   `json:"cursor"`
	ScrollX  float64  `json:"scroll_x"`
	ScrollY  float64  `json:"scroll_y"`
	Scale    float64  `json:"scale"`
	Viewport Viewport `json:"viewport"`
	AckSeq   int64    `json:"ack_seq"`
	FrameSeq int64    `json:"frame_seq"`
	ServerTs float64  `json:"server_ts"`
}
