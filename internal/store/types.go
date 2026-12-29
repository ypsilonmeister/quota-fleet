package store

import (
	"errors"
	"fmt"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

// Status represents one of the 7 job lifecycle states.
type Status string

const (
	StatusDraft     Status = "draft"
	StatusQueued    Status = "queued"
	StatusClaimed   Status = "claimed"
	StatusWaiting   Status = "waiting"
	StatusDone      Status = "done"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
)

// AllStatuses lists all 7 valid job statuses in canonical order.
var AllStatuses = []Status{
	StatusDraft,
	StatusQueued,
	StatusClaimed,
	StatusWaiting,
	StatusDone,
	StatusFailed,
	StatusCancelled,
}

// Valid reports whether s is one of the 7 defined job statuses.
func (s Status) Valid() bool {
	switch s {
	case StatusDraft, StatusQueued, StatusClaimed, StatusWaiting, StatusDone, StatusFailed, StatusCancelled:
		return true
	default:
		return false
	}
}

const (
	DefaultListLimit = 50
	MaxListLimit     = 200
)

// Sentinel errors returned by Store methods.
var (
	ErrNotFound           = errors.New("not found")
	ErrInvalidInput       = errors.New("invalid input")
	ErrParentNotFound     = errors.New("parent job not found")
	ErrParentTerminal     = errors.New("parent job is in terminal failed/cancelled state")
	ErrConflict           = errors.New("status conflict")
	ErrTokenMismatch      = errors.New("claim token mismatch")
	ErrInstanceIDMismatch = errors.New("instance_id mismatch")
	ErrJobAlreadyExists   = errors.New("job already exists for request_id")
)

// WorktreeSpec defines optional git worktree creation parameters for a job.
type WorktreeSpec struct {
	RepoPath string `json:"repo_path"`
	BaseRef  string `json:"base_ref,omitempty"`
	Branch   string `json:"branch,omitempty"`
	// Managed lets the fleet allocate and own the worktree (docs/28).
	Managed bool `json:"managed,omitempty"`
}

// Job represents a single row in the jobs table.
type Job struct {
	// WorktreeAllocationID is set for a job of a managed worktree (docs/28). Branch, state
	// and archive path are read together with the job; Allocation is set at launch time.
	WorktreeAllocationID string              `json:"-"`
	AllocationBranch     string              `json:"-"`
	AllocationState      string              `json:"-"`
	AllocationArchive    string              `json:"-"`
	Allocation           *WorktreeAllocation `json:"-"`

	LaunchTracked      bool   `json:"-"`
	WorkspaceHoldID    string `json:"-"`
	LaunchWorkdir      string `json:"-"`
	SafePreparation    bool   `json:"-"`
	ID                 int64
	RequestID          string
	Title              string
	Status             Status
	Agent              string
	Host               string
	Workdir            string
	WorktreeSpec       *WorktreeSpec
	TargetRef          string
	Instructions       string
	AcceptanceCriteria string
	ParentID           *int64
	ClaimedBy          string
	ClaimedAt          *time.Time
	CompletedAt        *time.Time
	Attempts           int
	ResultText         string
	LastError          string
	DeliveredAt        *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
	Model              string
	LaunchedModel      string
	Pool               string
	AltPools           []string
	SessionID          string
	// SessionSource says where SessionID came from (see the SessionSource constants).
	SessionSource string
	// SessionEndpoint and SessionAccount are the endpoint and account fingerprints of the
	// attempt that recorded SessionID (Issue #177). Empty means unknown: not compared.
	SessionEndpoint string
	SessionAccount  string
	// SessionFallback says why a reviewer step that would have continued a session started
	// a fresh one (Issue #207). Empty when it did not fall back.
	SessionFallback string
	CreatedBy       string

	// Selector record (docs/19). Empty when the Selector did not run (mode off).
	SelectedAgent   string
	SelectedModel   string
	SelectedPool    string
	SelectionReason string
	SelectionMode   string // explicit | recorded | applied

	// Effort is the per-job reasoning effort (docs/21). Empty means the agent's default.
	Effort string

	// AdmissionRequest is nil for jobs registered without admission or before it was
	// recorded (docs/29).
	AdmissionRequest *AdmissionRequest `json:"-"`

	// ChainRunID / ChainSeq identify the chain run step this job belongs to (docs/22).
	// Empty / 0 for jobs outside a chain run.
	ChainRunID string
	ChainSeq   int

	// RoughTaskID / RoughRunSeq identify the rough task turn this job belongs to (Issue #240).
	// Empty / 0 for jobs outside a rough task.
	RoughTaskID string
	RoughRunSeq int

	// ResumeWithModel is set at launch time (never stored) for rough task jobs so
	// same-provider model switches pass --model on resume without affecting chains.
	ResumeWithModel bool `json:"-"`

	// FreshOnly is set at launch time (never stored) for jobs that must not resume a
	// session, such as chain reviewers (Issue #177). The launch templates then ignore SessionID.
	FreshOnly bool

	// RateLimitRetries counts automatic requeues after a provider rate limit (Issue #56).
	// It is separate from Attempts, which a rate-limit requeue does not consume.
	RateLimitRetries int
	// RetryAfter mirrors the pool cooldown's active_until set at the last rate-limit
	// requeue; nil when the job is not waiting on a cooldown.
	RetryAfter *time.Time
	// OnRateLimit is the per-job rate-limit policy: "" (config default), "requeue" or "fail".
	OnRateLimit string

	// Project is the optional self-declared label that quota consumption is attributed to
	// and that project limits count (docs/29). Empty: neither applies.
	Project string
	// Priority is "urgent", "background" or "" (normal).
	Priority string

	// Boundary pool usage plugin measurements (Issue #190).
	UsageStart *UsageMeasurement
	UsageEnd   *UsageMeasurement
}

// UsageMeasurement captures a pool-level usage plugin reading at job start or exit.
type UsageMeasurement struct {
	Pool               string    `json:"pool"`
	Status             string    `json:"status"` // "ok" | "error" | "timeout" | "skipped"
	MeasuredAt         time.Time `json:"measured_at"`
	WeeklyRemainingPct *float64  `json:"weekly_remaining_pct"`
	ShortRemainingPct  *float64  `json:"short_remaining_pct"`
	ResetAt            *string   `json:"reset_at"`
	ShortResetAt       *string   `json:"short_reset_at"`
	AccountFP          *string   `json:"account_fp"`
	Granularity        string    `json:"granularity,omitempty"` // "" | "integer_percent" | "fractional"
	Error              string    `json:"error,omitempty"`
	Stderr             string    `json:"stderr,omitempty"`
	ClaimNonce         string    `json:"claim_nonce,omitempty"`
}

// UsageDelta captures the computed pool consumption across a job's start/end boundaries.
type UsageDelta struct {
	AccountFP        string   `json:"account_fp,omitempty"`
	DurationSeconds  float64  `json:"duration_seconds"`
	WeeklyUsedPct    *float64 `json:"weekly_used_pct"`
	ShortUsedPct     *float64 `json:"short_used_pct"`
	Granularity      string   `json:"granularity,omitempty"` // "" | "integer_percent" | "fractional"
	Reason           string   `json:"reason,omitempty"`
	WeeklySkipReason string   `json:"weekly_skip_reason,omitempty"`
	ShortSkipReason  string   `json:"short_skip_reason,omitempty"`
	// WeeklyUnchanged / ShortUnchanged mark a comparable window whose remaining value did
	// not move: the consumption is unmeasurable, not zero (docs/29).
	WeeklyUnchanged bool `json:"weekly_unchanged,omitempty"`
	ShortUnchanged  bool `json:"short_unchanged,omitempty"`
	// Overlap is set only on job detail; nil means it was not determined (#108).
	Overlap *UsageOverlap `json:"overlap,omitempty"`
}

// UsageOverlap lists the fleet jobs that used the same pool during a job's interval.
type UsageOverlap struct {
	Overlapped bool    `json:"overlapped"`
	JobIDs     []int64 `json:"job_ids"` // ascending, at most maxOverlapJobIDs
	JobCount   int     `json:"job_count"`
}

// Values of jobs.session_source (Issue #176). Empty means unset, or an ID given through the API.
const (
	// SessionSourceCaptured: recovered from this job's own model-pinned fresh launch.
	SessionSourceCaptured = "captured"
	// SessionSourceCapturedUnpinned: recovered from this job's own fresh launch that did
	// not pass a model. It is only used to resume the same job.
	SessionSourceCapturedUnpinned = "captured_unpinned"
	// SessionSourceInherited: taken from the preceding job of the same chain lineage.
	SessionSourceInherited = "inherited"
)

// Per-job rate-limit policies (jobs.on_rate_limit, Issue #56).
const (
	OnRateLimitDefault = ""
	OnRateLimitRequeue = "requeue"
	OnRateLimitFail    = "fail"
)

// ValidateOnRateLimit checks a per-job on_rate_limit value.
func ValidateOnRateLimit(v string) error {
	switch v {
	case OnRateLimitDefault, OnRateLimitRequeue, OnRateLimitFail:
		return nil
	}
	return fmt.Errorf("%w: on_rate_limit must be \"requeue\" or \"fail\"", ErrInvalidInput)
}

// CreateJobParams holds input fields for CreateJob.
type CreateJobParams struct {
	RequestID          string        `json:"request_id"`
	Title              string        `json:"title"`
	Draft              bool          `json:"draft,omitempty"`
	Agent              string        `json:"agent,omitempty"`
	Host               string        `json:"host,omitempty"`
	Workdir            string        `json:"workdir,omitempty"`
	WorktreeSpec       *WorktreeSpec `json:"worktree_spec,omitempty"`
	TargetRef          string        `json:"target_ref,omitempty"`
	Instructions       string        `json:"instructions,omitempty"`
	AcceptanceCriteria string        `json:"acceptance_criteria,omitempty"`
	ParentID           *int64        `json:"parent_id,omitempty"`
	Model              string        `json:"model,omitempty"`
	Pool               string        `json:"pool,omitempty"`
	AltPools           []string      `json:"alt_pools,omitempty"`
	SessionID          string        `json:"session_id,omitempty"`
	SessionSource      string        `json:"session_source,omitempty"`
	SessionEndpoint    string        `json:"session_endpoint,omitempty"`
	SessionAccount     string        `json:"session_account,omitempty"`
	SessionFallback    string        `json:"session_fallback,omitempty"`
	CreatedBy          string        `json:"created_by,omitempty"`

	SelectedAgent   string `json:"selected_agent,omitempty"`
	SelectedModel   string `json:"selected_model,omitempty"`
	SelectedPool    string `json:"selected_pool,omitempty"`
	SelectionReason string `json:"selection_reason,omitempty"`
	SelectionMode   string `json:"selection_mode,omitempty"`

	// Effort is the per-job reasoning effort (docs/21): low|medium|high|xhigh|max for claude,
	// plus ultra|persistent for codex; empty = agent default.
	Effort string `json:"effort,omitempty"`

	// OnRateLimit is the per-job rate-limit policy (Issue #56): "" | "requeue" | "fail".
	OnRateLimit string `json:"on_rate_limit,omitempty"`

	// StateChecks are the GitHub state acceptance checks (docs/25), ANDed with
	// AcceptanceCriteria. StateCheckBy is the token name that registered them.
	StateChecks  statecheck.List `json:"state_checks,omitempty"`
	StateCheckBy string          `json:"state_check_by,omitempty"`

	// WorktreeAllocationID carries the allocation of a held or chain job. It is never
	// taken from an API request.
	WorktreeAllocationID string `json:"worktree_allocation_id,omitempty"`
	// Preconditions are judged right before the CLI is launched (docs/28).
	// PreconditionBy is the token name that registered them.
	Preconditions  statecheck.Preconditions `json:"preconditions,omitempty"`
	PreconditionBy string                   `json:"precondition_by,omitempty"`

	// ChangeGuard bounds what the job may change (docs/28-change-guard.md).
	ChangeGuard *changeguard.Guard `json:"change_guard,omitempty"`

	// Project is what the job's quota consumption is attributed to and what the project
	// limits count; Priority orders claims (docs/29). Priority "normal" is stored as "";
	// here it still counts as an explicit value on a resend.
	Project  string `json:"project,omitempty"`
	Priority string `json:"priority,omitempty"`
	// ProjectInherited marks a Project that admission took from the parent. It is not an
	// explicit value of the request, so a resend is not compared by it.
	ProjectInherited bool `json:"-"`
	// SupersedeKey cancels the older unstarted registrations of the same key (docs/20).
	SupersedeKey string `json:"supersede_key,omitempty"`
	// SupersedeOwnOnly limits that to registrations of CreatedBy. The API sets it for a
	// token without operate; it is kept only in the registration row.
	SupersedeOwnOnly bool `json:"-"`

	// AdmissionRequest is the request before the Selector and the Gate (docs/29). It is
	// set by admission only and is not part of any API response.
	AdmissionRequest *AdmissionRequest `json:"admission_request,omitempty"`
}

// AdmissionRequest holds what a registration asked for, before the Selector and the Gate
// filled or replaced any value. It carries no instructions, title or session ID.
type AdmissionRequest struct {
	Role          string   `json:"role,omitempty"`
	Weight        string   `json:"weight,omitempty"`
	Agent         string   `json:"agent,omitempty"`
	Model         string   `json:"model,omitempty"`
	Pool          string   `json:"pool,omitempty"`
	AltPools      []string `json:"alt_pools,omitempty"`
	Effort        string   `json:"effort,omitempty"`
	HasSession    bool     `json:"has_session,omitempty"`
	ReviewOfJobID int64    `json:"review_of_job_id,omitempty"`
	// InvalidHint marks a role or weight that was dropped because it is not supported.
	InvalidHint bool `json:"invalid_hint,omitempty"`
}

// CompleteResult holds the outcome of Complete.
type CompleteResult struct {
	Job              *Job
	PromotedChildIDs []int64
}

// FailResult holds the outcome of Fail or RejectInvalid.
type FailResult struct {
	// Requeued is true when RequeueOnRateLimit moved the job back to queued instead of a
	// terminal state; Job is then the queued job and must not be delivered.
	Requeued          bool
	Cooldown          *quota.CooldownState
	Job               *Job
	CancelledChildIDs []int64
}

// CancelResult holds the outcome of Cancel or CancelClaimed.
type CancelResult struct {
	Job               *Job
	CancelledChildIDs []int64
}

// ListJobsFilter specifies filtering and cursor pagination for ListJobs.
// Status is mandatory.
type ListJobsFilter struct {
	Status     Status
	Agent      string
	Host       string
	Query      string
	ParentID   *int64
	Cursor     int64
	Limit      int
	Descending bool
}

// DeliveryStatus selects which completed/failed jobs are returned by ListDeliveries.
type DeliveryStatus string

const (
	DeliveryStatusUndelivered DeliveryStatus = "undelivered"
	DeliveryStatusDelivered   DeliveryStatus = "delivered"
	DeliveryStatusAll         DeliveryStatus = "all"
)

// Valid reports whether s is a supported DeliveryStatus value.
func (s DeliveryStatus) Valid() bool {
	switch s {
	case DeliveryStatusUndelivered, DeliveryStatusDelivered, DeliveryStatusAll:
		return true
	default:
		return false
	}
}

// GateDecisionsFilter specifies optional filters and cursor pagination for ListGateDecisionsPage.
type GateDecisionsFilter struct {
	JobID  *int64
	HeldID string
	Cursor int64
	Limit  int
}

// ListGateDecisionsPage holds one page of gate_decisions results.
type ListGateDecisionsPage struct {
	Decisions  []*GateDecision
	NextCursor int64
	HasMore    bool
}

// ListDeliveriesFilter specifies filtering and cursor pagination for ListDeliveriesPage.
type ListDeliveriesFilter struct {
	Status DeliveryStatus
	Cursor string
	Limit  int
}

// ListDeliveriesPage holds one page of delivery results.
type ListDeliveriesPage struct {
	Jobs       []*Job
	NextCursor string
	HasMore    bool
}

// ListHeldJobsFilter specifies filtering and cursor pagination for ListHeldJobsPage.
type ListHeldJobsFilter struct {
	Status HeldStatus
	Cursor string
	Limit  int
}

// ListHeldJobsPage holds one page of held_jobs results.
type ListHeldJobsPage struct {
	Held       []*HeldJob
	NextCursor string
	HasMore    bool
}

// ListJobsPage holds one page of ListJobs results.
type ListJobsPage struct {
	Jobs       []*Job
	NextCursor int64
	HasMore    bool
}

// OutboxEvent represents a row in signal_outbox.
type OutboxEvent struct {
	ID           int64
	EventID      string
	JobID        int64
	Env          string
	Src          string
	Hop          int
	Event        string
	CreatedAt    time.Time
	DispatchedAt *time.Time
}

// GateDecision represents a row in gate_decisions recording a Quota Gate verdict.
type GateDecision struct {
	ID            int64
	JobID         int64
	HeldID        string
	Held          bool
	Mode          string
	RequestedPool string
	AltPools      []string
	Decision      string
	BlockedBy     string
	SelectedPool  string
	Bypassed      bool
	Reason        string
	MeasuredAt    *time.Time
	DecidedAt     time.Time
}

// HeldStatus represents the lifecycle state of a held_jobs entry.
type HeldStatus string

const (
	HeldStatusHeld      HeldStatus = "held"
	HeldStatusReleased  HeldStatus = "released"
	HeldStatusCancelled HeldStatus = "cancelled"
)

// Valid reports whether s is a valid HeldStatus.
func (s HeldStatus) Valid() bool {
	switch s {
	case HeldStatusHeld, HeldStatusReleased, HeldStatusCancelled:
		return true
	default:
		return false
	}
}

// HeldJob represents a row in held_jobs persisted by Quota Gate in enforce mode.
type HeldJob struct {
	Version         int64
	ID              string
	RequestID       string
	Status          HeldStatus
	Pool            string
	AltPools        []string
	Payload         CreateJobParams
	Reason          string
	SnapshotSummary string
	ReleasedJobID   *int64
	ReleasedPool    string
	ReleasedAt      *time.Time
	CancelledAt     *time.Time
	LastError       string
	ErrorCount      int
	CreatedAt       time.Time
	UpdatedAt       time.Time
	// CancelReason is the optional reason given when the entry was cancelled (the gate
	// API body, or "chain cancelled" for a chain run cancel, docs/22 §5).
	CancelReason string
	// ParentStatus is the status of the job named by Payload.ParentID at read time.
	// It is not stored on the held row; empty when there is no parent or no such job.
	ParentStatus Status
	// ChainRunID / ChainSeq identify the chain run step this hold belongs to (docs/22).
	ChainRunID string
	ChainSeq   int
	// RoughTaskID / RoughRunSeq identify the rough task turn this hold belongs to (Issue #240).
	RoughTaskID string
	RoughRunSeq int
}

// HoldJobParams holds input fields for HoldJob.
type HoldJobParams struct {
	RequestID       string
	Pool            string
	AltPools        []string
	Payload         CreateJobParams
	Reason          string
	SnapshotSummary string
	RoughTaskID     string
	RoughRunSeq     int
}
