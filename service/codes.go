package main

// Shared infra / cross-cutting error and event codes.
// App modules reuse these for overlapping failures; domain codes stay local.
// HTTP responses use {error: {type, message}} where type equals the code.
const (
	CodeConfigMissing        = "config_missing"
	CodeUpstreamUnreachable  = "upstream_unreachable"
	CodeUpstreamTimeout      = "upstream_timeout"
	CodeProviderUnconfigured = "provider_unconfigured"
	CodeModuleUnhealthy      = "module_unhealthy"
	CodeProvisionFailed      = "provision_failed"
	CodeLogQueryFailed       = "log_query_failed"
	CodeInvalidRequest       = "invalid_request"
	CodeNotFound             = "not_found"
	CodeForbidden            = "forbidden"
	CodeBusy                 = "busy"
	CodeBinaryFile           = "binary_file"
	CodeConflict             = "conflict"
	CodeFileConflict         = "file_conflict"
	CodePayloadTooLarge      = "payload_too_large"
	CodeInternal             = "internal_error"
	CodeCommandTimeout       = "command_timeout"
	CodeShellUnresponsive    = "shell_unresponsive"
	CodeCommandInterrupted   = "command_interrupted"
	CodeInterruptEscalated   = "interrupt_escalated"
	// CodeOwnerMissing is user-attributed work while the DADI_OWNER account does not exist (503).
	CodeOwnerMissing = "owner_missing"
)

// File name index code (POST /fs/find) and log events.
const (
	// CodeNotIndexed is a search inside a folder whose contents are left out of the index (409).
	CodeNotIndexed = "not_indexed"

	LogFindIndexBuilt    = "find_index_built"
	LogFindIndexFailed   = "find_index_failed"
	LogFindFolderUnread  = "find_folder_unread"
	LogFindWatchPartial  = "find_watch_partial"
	LogFindWatchOverflow = "find_watch_overflow"
)

// Git read API codes (GET /git/*) and log events.
const (
	CodeNotARepo     = "not_a_repo"
	CodeGitBusy      = "git_busy"
	CodeDiffTooLarge = "diff_too_large"
	// CodeGitRefused is git declining a switch (work would be overwritten); the message is git's.
	CodeGitRefused = "git_refused"
	// CodeGitStale is a staging patch made from a diff that is no longer the file's.
	CodeGitStale = "git_stale"
	// CodeGitUnsupported is a repository or change the sealed runner does not take.
	CodeGitUnsupported = "git_unsupported"

	// CodeLanguageUnavailable is a language server that did not start or went away.
	CodeLanguageUnavailable = "language_unavailable"
	// CodeLanguageTimeout is a language server that did not answer a hover in time.
	CodeLanguageTimeout = "language_timeout"

	LogGitWatchStarted = "git_watch_started"
	LogGitWatchStopped = "git_watch_stopped"
	LogGitWatchPartial = "git_watch_partial"
)
