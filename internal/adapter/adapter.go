package adapter

import (
	"context"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Adapter abstracts host/agent execution operations (workdir setup, process launch,
// liveness inspection, and evidence collection). Implementations must not perform
// job store transitions directly.
type Adapter interface {
	PrepareWorkdir(ctx context.Context, job *store.Job) error
	// PlanLaunch decides what Launch will stage for job's claim. The launcher records the
	// plan (BeginLaunch) before it calls Launch with the same plan.
	PlanLaunch(ctx context.Context, job *store.Job) (LaunchPlan, error)
	// SupportsLaunchFencing reports whether job's launcher implements the launch fencing
	// of docs/22 (attempt directories and owner markers).
	SupportsLaunchFencing(job *store.Job) bool
	// Launch stages and detaches plan. A nil plan plans the launch first.
	Launch(ctx context.Context, job *store.Job, plan *LaunchPlan) (LaunchInfo, error)
	Status(ctx context.Context, job *store.Job) (RunState, error)
	CollectEvidence(ctx context.Context, job *store.Job) (Evidence, error)
}

// LaunchInfo carries generic process/session metadata returned by Launch.
type LaunchInfo struct {
	PID       int               `json:"pid"`
	SessionID string            `json:"session_id,omitempty"`
	Meta      map[string]string `json:"meta,omitempty"`
}

// StateKind classifies the liveness of a launched job run.
type StateKind string

const (
	StateRunning StateKind = "running"
	StateExited  StateKind = "exited"
	StateMissing StateKind = "missing"
)

// RunState represents the observed runtime state of a job on its worker host.
type RunState struct {
	State           StateKind `json:"state"`
	ExitCode        int       `json:"exit_code"`
	ExitCodeUnknown bool      `json:"exit_code_unknown,omitempty"`
	Detail          string    `json:"detail,omitempty"`
}

// Evidence holds generic artifacts collected after a job exits for Evaluator inspection.
type Evidence struct {
	HasDiff         bool              `json:"has_diff"`
	DiffSummary     string            `json:"diff_summary,omitempty"`
	Artifacts       map[string]bool   `json:"artifacts,omitempty"`
	CommandOutputs  map[string]string `json:"command_outputs,omitempty"`
	FinalReport     string            `json:"final_report,omitempty"`
	ErrLogTail      string            `json:"err_log_tail,omitempty"`
	ExitCode        int               `json:"exit_code"`
	ExitCodeUnknown bool              `json:"exit_code_unknown,omitempty"`
	Notes           []string          `json:"notes,omitempty"`

	// LaunchRecord says whether run.sh's record of what it actually ran could be read
	// (Issue #176). Empty when the adapter does not report it.
	LaunchRecord string `json:"launch_record,omitempty"`
	// LaunchMode and LaunchPinned are set only when LaunchRecord is LaunchRecordOK.
	LaunchMode   string `json:"launch_mode,omitempty"`
	LaunchPinned string `json:"launch_pinned,omitempty"`
	// SessionID is the session ID recovered from this attempt, if any.
	SessionID string `json:"session_id,omitempty"`
	// SessionFromCandidate is true when SessionID came from agent.session.cand: the attempt
	// was interrupted before run.sh recorded the session, and the sampler had seen it.
	SessionFromCandidate bool `json:"session_from_candidate,omitempty"`
	// AccountFP is the account fingerprint run.sh recorded in agent.launch (Issue #177).
	AccountFP string `json:"account_fp,omitempty"`
	// RejectedLog is true when the attempt kept agent.resume-rejected.log (the CLI rejected
	// the resumed session and run.sh fell back to a fresh one).
	RejectedLog bool `json:"rejected_log,omitempty"`
}

// Values of Evidence.LaunchRecord, LaunchMode and LaunchPinned.
const (
	LaunchRecordOK          = "ok"
	LaunchRecordMissing     = "missing"
	LaunchRecordInvalid     = "invalid"
	LaunchRecordUnsupported = "unsupported"

	LaunchModeFresh    = "fresh"
	LaunchModeResume   = "resume"
	LaunchModeFallback = "fallback"

	LaunchPinnedYes = "pinned"
	LaunchPinnedNo  = "unpinned"
)
