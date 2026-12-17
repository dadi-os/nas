package web

// Domain error codes, reported as {error: {type, message}}. The shared codes invalid_request,
// not_found, conflict, busy and internal_error are used as in the rest of Nas.
const (
	// CodeFrozen is 409: input or a stream for a frozen tab; the client wakes it first.
	CodeFrozen = "frozen"
	// CodePromptClosed is 409: the prompt was already answered or closed.
	CodePromptClosed = "prompt_closed"
	// CodeProfileUnavailable is 502: the workspace's Chromium failed to start; the message
	// carries its stderr.
	CodeProfileUnavailable = "profile_unavailable"
	// CodeEncoderUnavailable is 503: no video encoder opened.
	CodeEncoderUnavailable = "encoder_unavailable"
	// CodeStreamLimit is 429: the tab is not being streamed and MaxStreamedTabs tabs already are.
	CodeStreamLimit = "stream_limit"
	// CodeWebUnavailable is 503: the browser subsystem did not start, or the part a request needs
	// is not available; the message names the cause.
	CodeWebUnavailable = "web_unavailable"
	// CodeFaviconNotFound is 404: the tab has no favicon on the box.
	CodeFaviconNotFound = "favicon_not_found"
	// CodeSystemOwned is 403: the user API may not create, change or delete an agent's workspace,
	// or favorite, pin, reorder or move a tab in one.
	CodeSystemOwned = "workspace_system_owned"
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

	LogEncoderSelected = "web_encoder_selected"
	LogEncoderFailed   = "web_encoder_failed"
	LogStreamStarted   = "web_stream_started"
	LogStreamFailed    = "web_stream_failed"
	LogStreamSlow      = "web_stream_slow"
	LogInputStages     = "web_input_stages"
	LogRTCSession      = "web_rtc_session"
	LogRTCFailed       = "rtc_failed"
)
