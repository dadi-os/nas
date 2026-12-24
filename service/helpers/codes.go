package helpers

// Error codes of the /tasks routes, besides invalid_request, not_found, conflict, busy and
// internal_error, which mean what they mean in the rest of Nas.
const (
	// CodeNotYourTask is 403: a steer from an agent other than the task's owner, the agent that
	// started it.
	CodeNotYourTask = "not_your_task"
	// CodeNotYourTab is 403: a browser start naming an open tab that is not one of the agent's own:
	// a tab of another agent or of Ankur, or a popup, which belongs to the tab that opened it.
	CodeNotYourTab = "not_your_tab"
	// CodeTabGone is 404: a browser start naming a tab that is gone and that no task held.
	CodeTabGone = "tab_gone"
	// CodeWebUnavailable is 503: the browser did not start, so no browser task can wake.
	CodeWebUnavailable = "web_unavailable"
)

// Log codes (the slog "code" attribute) of the helpers.
const (
	// LogHelperFailed is a report of state failed.
	LogHelperFailed = "helper_failed"
	// LogHelperInterrupted is an interrupt, a stop or a retirement taking effect.
	LogHelperInterrupted = "helper_interrupted"
	// LogInterruptFailed is a resource's Interrupt or Close that failed.
	LogInterruptFailed = "interrupt_failed"
	// LogHelperRestarted is a task that was working when Nas stopped, reported did_not_finish.
	LogHelperRestarted = "helper_restarted"
	// LogTaskUnreadable is a stored task or browser run record that could not be read: the file is
	// renamed to <name>.unreadable and kept, and the agent named in it, when one can be read, gets a
	// did_not_finish report from a task that stands in for it.
	LogTaskUnreadable = "helper_task_unreadable"
	// LogTasksUpgraded counts the stored tasks and browser run records an earlier Nas wrote that
	// were converted at start.
	LogTasksUpgraded = "helper_tasks_upgraded"
	// LogHistoryRepaired is a stored history cut back to its last sound message.
	LogHistoryRepaired = "history_repaired"
	// LogInternal is an internal failure the work carries on past (a save, a log write, a sleep).
	LogInternal = "internal_error"
)
