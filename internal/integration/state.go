package integration

// Entry states of the integration queue.
const (
	StateWaiting   = "waiting"
	StateChecking  = "checking"
	StateMergeable = "mergeable"
	StateResolving = "resolving"
	StateParked    = "parked"
	StateDone      = "done"
)

// Active reports whether the state holds the single integration target of a repository.
func Active(state string) bool {
	return state == StateChecking || state == StateMergeable || state == StateResolving
}

// Reasons of parked and done entries. A stopped integration run parks its entry with the
// run's stop reason.
const (
	ReasonOperator            = "operator"
	ReasonNotReady            = "not_ready"
	ReasonWorkdirMissing      = "workdir_missing"
	ReasonWorkdirDirty        = "workdir_dirty"
	ReasonHeadMismatch        = "head_mismatch"
	ReasonWorkspaceInUse      = "workspace_in_use"
	ReasonHostUnavailable     = "host_unavailable"
	ReasonHostUnsupported     = "host_unsupported"
	ReasonChangeGuard         = "change_guard_unsupported"
	ReasonPublishNotAllowed   = "publish_not_allowed"
	ReasonApproverUnavailable = "approver_unavailable"
	ReasonAdmissionRejected   = "admission_rejected"
	ReasonResolveLimit        = "resolve_limit"
	ReasonResolveNoChange     = "resolve_no_change"
	ReasonReviewRequired      = "review_required"
	ReasonRunCancelled        = "run_cancelled"

	DoneMerged      = "merged"
	DoneClosed      = "closed"
	DoneBaseChanged = "base_changed"
	DoneWithdrawn   = "withdrawn"
)

// MaxAutoAttempts bounds the automatic conflict resolutions of one entry.
const MaxAutoAttempts = 3

// Attempt phases. The first four are in progress.
const (
	PhaseVerifying   = "verifying"
	PhaseDraftIntent = "draft_intent"
	PhaseDrafted     = "drafted"
	PhaseRunCreated  = "run_created"
	PhaseSucceeded   = "succeeded"
	PhaseFailed      = "failed"
	PhaseAbandoned   = "abandoned"
)

// InProgress reports whether an attempt has not reached a terminal phase.
func InProgress(phase string) bool {
	switch phase {
	case PhaseVerifying, PhaseDraftIntent, PhaseDrafted, PhaseRunCreated:
		return true
	}
	return false
}
