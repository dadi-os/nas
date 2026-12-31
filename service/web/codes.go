package web

// Domain error codes, reported as {error: {type, message}}. The shared codes invalid_request,
// not_found, conflict, busy and internal_error are used as in the rest of Nas.
const (
	// CodeTabNotPinned is 409: pinned_url was set on a tab that is not pinned.
	CodeTabNotPinned = "tab_not_pinned"
	// CodeInvalidURL is 400: pinned_url is not an http or https address, or is too long.
	CodeInvalidURL = "invalid_url"
	// CodeFrozen is 409: input or a stream for a frozen tab; the client wakes it first.
	CodeFrozen = "frozen"
	// CodePromptClosed is 409: the prompt was already answered or closed.
	CodePromptClosed = "prompt_closed"
	// CodeProfileUnavailable is 502: the workspace's Chromium failed to start; the message
	// carries its stderr.
	CodeProfileUnavailable = "profile_unavailable"
	// CodeEncoderUnavailable is 503: no video encoder opened.
	CodeEncoderUnavailable = "encoder_unavailable"
	// CodeStreamLimit is 429: the tab already has its most WebRTC sessions.
	CodeStreamLimit = "stream_limit"
	// CodeWebUnavailable is 503: the browser subsystem did not start, or the part a request needs
	// is not available; the message names the cause.
	CodeWebUnavailable = "web_unavailable"
	// CodeFaviconNotFound is 404: the tab has no favicon on the box.
	CodeFaviconNotFound = "favicon_not_found"
	// CodeSystemOwned is 403: the user API may not create, change or delete an agent's workspace,
	// or pin, reorder or move a tab in one.
	CodeSystemOwned = "workspace_system_owned"
	// CodeTabNotOnBox is 409: the route needs a page on the box (stream, input, navigate, snapshot,
	// freeze, wake, close, prompts, rtc) and the tab is a local pointer.
	CodeTabNotOnBox = "tab_not_on_box"
	// CodeTabNotLocal is 409: the route is for local tabs only.
	CodeTabNotLocal = "tab_not_local"
	// CodeTabIDConflict is 409: a tab id the caller made is already the id of a tab in another workspace.
	CodeTabIDConflict = "tab_id_conflict"
	// CodeTabNotWeb is 409: the route needs a web tab (page, stream, input, navigate, snapshot,
	// freeze, wake, prompts, rtc) and the tab is another kind.
	CodeTabNotWeb = "tab_not_web"
	// CodeTabNotNew is 409: the tab was asked to become something and is of a kind that cannot.
	CodeTabNotNew = "tab_not_new"
	// CodeTerminalBusy is 409: the shell is running a command, so nothing was typed into it, or the
	// tab was not made something else without end_running because its shell has a command or job, or
	// could not be read.
	CodeTerminalBusy = "terminal_busy"
	// CodeFolderIDConflict is 409: a folder id the caller made is already the id of a folder in another workspace.
	CodeFolderIDConflict = "folder_id_conflict"
	// CodeTabInFolder is 409: pinned false was asked of a tab that is, or is moving, into a folder; a tab in a folder is always pinned.
	CodeTabInFolder = "tab_in_folder"
	// CodeFolderNotEmpty is 409: the folder still holds tabs; move or close them first.
	CodeFolderNotEmpty = "folder_not_empty"
	// CodeTabNotTerminal is 409: the route needs a terminal tab.
	CodeTabNotTerminal = "tab_not_terminal"
	// CodeTerminalGone is 409: the terminal tab's tmux session no longer exists.
	CodeTerminalGone = "terminal_gone"
	// CodeSyncNotFound is 404: the workspace has no sync blob.
	CodeSyncNotFound = "sync_not_found"
	// CodeSyncConflict is 412: the blob moved on (or exists, or does not); ETag holds the current
	// version.
	CodeSyncConflict = "sync_conflict"
	// CodeSyncPrecondition is 428: a PUT needs If-Match or If-None-Match: *.
	CodeSyncPrecondition = "sync_precondition_required"
	// CodeSyncTooLarge is 413: the blob is over MaxSyncBytes.
	CodeSyncTooLarge = "sync_too_large"
	// CodeSyncContentType is 415: the blob is not application/octet-stream.
	CodeSyncContentType = "sync_unsupported_media_type"
	// CodeFaviconTooLarge is 413: an uploaded icon is over 256 KiB.
	CodeFaviconTooLarge = "favicon_too_large"
	// CodeRTCFailed is 502: the WebRTC session could not be established.
	CodeRTCFailed = "rtc_failed"
)

// Shared codes this package reports.
const (
	CodeInvalidRequest = "invalid_request"
	CodeNotFound       = "not_found"
	CodeConflict       = "conflict"
	CodeBusy           = "busy"
	CodeInternal       = "internal_error"
)

// Log codes, stable for queries.
const (
	LogTreeLoaded            = "web_tree_loaded"
	LogTreeInvalid           = "web_tree_invalid"
	LogTreeWriteFailed       = "web_tree_write_failed"
	LogTabExpired            = "web_tab_expired"
	LogWorkspaceDeleted      = "web_workspace_deleted"
	LogProfileOrphaned       = "web_profile_orphaned"
	LogAgentWorkspaceRemoved = "web_agent_workspace_removed"
	LogAgentOwnersAdopted    = "web_agent_owners_adopted"
	LogAgentOwnerUnmatched   = "web_agent_owner_unmatched"
	LogTreeMigrated          = "web_tree_migrated"
	LogEventDropped          = "web_event_dropped"
	LogLocalClockSkipped     = "web_local_expiry_skipped"
	LogLocalClockExtended    = "web_local_expiry_extended"
	LogSyncWritten           = "web_sync_written"
	LogSyncDeleted           = "web_sync_deleted"
	LogSyncOrphaned          = "web_sync_orphaned"

	LogTerminalGone       = "web_terminal_gone"
	LogTerminalOrphan     = "web_terminal_orphan"
	LogTerminalListFailed = "web_terminal_list_failed"
	LogTerminalKillFailed = "web_terminal_kill_failed"
	LogTerminalClosed     = "web_terminal_closed"
	LogPtyStarted         = "web_pty_started"
	LogPtyEnded           = "web_pty_ended"
	LogPtySlow            = "web_pty_slow"

	LogEncoderSelected = "web_encoder_selected"
	LogEncoderFailed   = "web_encoder_failed"
	LogStreamStarted   = "web_stream_started"
	LogStreamFailed    = "web_stream_failed"
	LogStreamSlow      = "web_stream_slow"
	LogInputStages     = "web_input_stages"
	LogRTCSession      = "web_rtc_session"
	LogRTCFailed       = "rtc_failed"
)
