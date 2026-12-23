package api

import (
	"encoding/json"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/agentver"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// JobDTO is the JSON representation of a job returned by the HTTP API.
type JobDTO struct {
	WorkspaceConflict *store.WorkspaceBlocker `json:"workspace_conflict,omitempty"`

	HostGate           *store.HostGateJob  `json:"host_gate,omitempty"`
	ID                 int64               `json:"id"`
	RequestID          string              `json:"request_id"`
	Title              string              `json:"title"`
	Status             string              `json:"status"`
	Agent              string              `json:"agent"`
	Host               string              `json:"host"`
	Workdir            string              `json:"workdir"`
	WorktreeSpec       *store.WorktreeSpec `json:"worktree_spec,omitempty"`
	TargetRef          string              `json:"target_ref"`
	Instructions       string              `json:"instructions"`
	AcceptanceCriteria string              `json:"acceptance_criteria"`
	ParentID           *int64              `json:"parent_id,omitempty"`
	ClaimedBy          string              `json:"claimed_by,omitempty"`
	ClaimedAt          *time.Time          `json:"claimed_at,omitempty"`
	Attempts           int                 `json:"attempts"`
	ResultText         string              `json:"result_text,omitempty"`
	LastError          string              `json:"last_error,omitempty"`
	DeliveredAt        *time.Time          `json:"delivered_at,omitempty"`
	CreatedAt          time.Time           `json:"created_at"`
	UpdatedAt          time.Time           `json:"updated_at"`
	Model              string              `json:"model,omitempty"`
	Pool               string              `json:"pool,omitempty"`
	AltPools           []string            `json:"alt_pools,omitempty"`
	SessionID          string              `json:"session_id,omitempty"`
	SessionSource      string              `json:"session_source,omitempty"`
	SessionFallback    string              `json:"session_fallback,omitempty"`
	CreatedBy          string              `json:"created_by,omitempty"`

	SelectedAgent   string `json:"selected_agent,omitempty"`
	SelectedModel   string `json:"selected_model,omitempty"`
	SelectedPool    string `json:"selected_pool,omitempty"`
	SelectionReason string `json:"selection_reason,omitempty"`
	SelectionMode   string `json:"selection_mode,omitempty"`

	// Effort is the per-job reasoning effort (docs/21); omitted when unset (agent default).
	Effort string `json:"effort,omitempty"`

	// ChainRunID / ChainSeq identify the chain run step this job belongs to (docs/22).
	ChainRunID string `json:"chain_run_id,omitempty"`
	ChainSeq   int    `json:"chain_seq,omitempty"`

	// Rate-limit requeue state (Issue #56); omitted when unused.
	RateLimitRetries int        `json:"rate_limit_retries,omitempty"`
	RetryAfter       *time.Time `json:"retry_after,omitempty"`
	OnRateLimit      string     `json:"on_rate_limit,omitempty"`
	// Project is what the job's quota consumption is attributed to and what the
	// per-project limits count (docs/29).
	Project  string `json:"project,omitempty"`
	Priority string `json:"priority,omitempty"`

	// Boundary pool usage plugin measurements and delta (Issue #190).
	UsageStart *UsageMeasurementDTO `json:"usage_start,omitempty"`
	UsageEnd   *UsageMeasurementDTO `json:"usage_end,omitempty"`
	UsageDelta *store.UsageDelta    `json:"usage_delta,omitempty"`

	// Worktree is the managed worktree of the job (docs/28).
	Worktree *WorktreeRefDTO `json:"worktree,omitempty"`

	// StateCheckEvidence is set only on GET /jobs/{id} for an allowed token (docs/25).
	StateCheckEvidence []json.RawMessage `json:"state_check_evidence,omitempty"`
	ChangeGuard        *changeGuardDTO   `json:"change_guard,omitempty"`
	// SupersedeInfo is set on POST /jobs and GET /jobs/{id}, not on the list (docs/20).
	store.SupersedeInfo
	// Precondition summarises the launch preconditions on GET /jobs/{id} (docs/28); the
	// evidence is set only for an allowed token.
	Precondition         *preconditionDTO  `json:"precondition,omitempty"`
	PreconditionEvidence []json.RawMessage `json:"precondition_evidence,omitempty"`
}

// UsageMeasurementDTO is the API representation of store.UsageMeasurement (omitting internal claim_nonce).
type UsageMeasurementDTO struct {
	Pool               string    `json:"pool"`
	Status             string    `json:"status"`
	MeasuredAt         time.Time `json:"measured_at"`
	WeeklyRemainingPct *float64  `json:"weekly_remaining_pct"`
	ShortRemainingPct  *float64  `json:"short_remaining_pct"`
	ResetAt            *string   `json:"reset_at"`
	ShortResetAt       *string   `json:"short_reset_at"`
	AccountFP          *string   `json:"account_fp"`
	Granularity        string    `json:"granularity,omitempty"`
	Error              string    `json:"error,omitempty"`
	Stderr             string    `json:"stderr,omitempty"`
}

func toJobDTO(j *store.Job) *JobDTO {
	if j == nil {
		return nil
	}
	dto := &JobDTO{
		ID:                 j.ID,
		RequestID:          j.RequestID,
		Title:              j.Title,
		Status:             string(j.Status),
		Agent:              j.Agent,
		Host:               j.Host,
		Workdir:            j.Workdir,
		WorktreeSpec:       cloneWorktreeSpec(j.WorktreeSpec),
		TargetRef:          j.TargetRef,
		Instructions:       j.Instructions,
		AcceptanceCriteria: j.AcceptanceCriteria,
		ParentID:           j.ParentID,
		ClaimedBy:          j.ClaimedBy,
		ClaimedAt:          j.ClaimedAt,
		Attempts:           j.Attempts,
		ResultText:         j.ResultText,
		LastError:          j.LastError,
		DeliveredAt:        j.DeliveredAt,
		CreatedAt:          j.CreatedAt,
		UpdatedAt:          j.UpdatedAt,
		Model:              j.Model,
		Pool:               j.Pool,
		SessionID:          j.SessionID,
		SessionSource:      j.SessionSource,
		SessionFallback:    j.SessionFallback,
		CreatedBy:          j.CreatedBy,
	}
	if j.WorktreeAllocationID != "" {
		dto.Worktree = &WorktreeRefDTO{ID: j.WorktreeAllocationID, Path: j.Workdir, Branch: j.AllocationBranch, State: j.AllocationState}
	}
	if len(j.AltPools) > 0 {
		dto.AltPools = append([]string(nil), j.AltPools...)
	}
	dto.SelectedAgent = j.SelectedAgent
	dto.SelectedModel = j.SelectedModel
	dto.SelectedPool = j.SelectedPool
	dto.SelectionReason = j.SelectionReason
	dto.SelectionMode = j.SelectionMode
	dto.Effort = j.Effort
	dto.ChainRunID = j.ChainRunID
	dto.ChainSeq = j.ChainSeq
	dto.RateLimitRetries = j.RateLimitRetries
	dto.RetryAfter = j.RetryAfter
	dto.OnRateLimit = j.OnRateLimit
	dto.Project, dto.Priority = j.Project, j.Priority
	dto.UsageStart = toUsageMeasurementDTO(j.UsageStart)
	dto.UsageEnd = toUsageMeasurementDTO(j.UsageEnd)
	dto.UsageDelta = store.ComputeUsageDelta(j.UsageStart, j.UsageEnd)
	return dto
}

func toUsageMeasurementDTO(m *store.UsageMeasurement) *UsageMeasurementDTO {
	if m == nil {
		return nil
	}
	dto := &UsageMeasurementDTO{
		Pool:        m.Pool,
		Status:      m.Status,
		MeasuredAt:  m.MeasuredAt,
		Granularity: m.Granularity,
		Error:       m.Error,
		Stderr:      m.Stderr,
	}
	if m.WeeklyRemainingPct != nil {
		v := *m.WeeklyRemainingPct
		dto.WeeklyRemainingPct = &v
	}
	if m.ShortRemainingPct != nil {
		v := *m.ShortRemainingPct
		dto.ShortRemainingPct = &v
	}
	if m.ResetAt != nil {
		v := *m.ResetAt
		dto.ResetAt = &v
	}
	if m.ShortResetAt != nil {
		v := *m.ShortResetAt
		dto.ShortResetAt = &v
	}
	if m.AccountFP != nil {
		v := *m.AccountFP
		dto.AccountFP = &v
	}
	return dto
}

func toJobDTOs(jobs []*store.Job) []*JobDTO {
	out := make([]*JobDTO, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, toJobDTO(j))
	}
	return out
}

func cloneWorktreeSpec(spec *store.WorktreeSpec) *store.WorktreeSpec {
	if spec == nil {
		return nil
	}
	cp := *spec
	return &cp
}

// CreateJobRequest is the JSON request body for POST /jobs.
type CreateJobRequest struct {
	// StateChecks are optional GitHub state conditions (docs/25), parsed strictly.
	StateChecks json.RawMessage `json:"state_checks,omitempty"`
	// ChangeGuard bounds what the job may change (docs/28-change-guard.md).
	ChangeGuard json.RawMessage `json:"change_guard,omitempty"`
	// Preconditions are optional launch conditions (docs/28), parsed strictly.
	Preconditions json.RawMessage `json:"preconditions,omitempty"`

	RequestID          string              `json:"request_id"`
	Title              string              `json:"title"`
	Draft              bool                `json:"draft"`
	Agent              string              `json:"agent"`
	Host               string              `json:"host"`
	Workdir            string              `json:"workdir"`
	WorktreeSpec       *store.WorktreeSpec `json:"worktree_spec,omitempty"`
	TargetRef          string              `json:"target_ref"`
	Instructions       string              `json:"instructions"`
	AcceptanceCriteria string              `json:"acceptance_criteria"`
	ParentID           *int64              `json:"parent_id"`
	Model              string              `json:"model"`
	Pool               string              `json:"pool"`
	AltPools           []string            `json:"alt_pools"`
	SessionID          string              `json:"session_id"`
	// Selector hints (docs/19). Optional.
	Role   string `json:"role"`
	Weight string `json:"weight"`
	// Effort is the optional per-job reasoning effort (docs/21): low|medium|high|xhigh|max for claude,
	// plus ultra|persistent for codex.
	Effort string `json:"effort"`
	// OnRateLimit is the optional per-job rate-limit policy (Issue #56): requeue | fail.
	OnRateLimit string `json:"on_rate_limit"`
	// Project attributes consumption and drives the per-project limits (docs/29); omitted
	// it is inherited from the parent. Priority is the optional queue priority.
	Project  string `json:"project,omitempty"`
	Priority string `json:"priority,omitempty"`
	// SupersedeKey cancels the older unstarted registrations of the same key (docs/20).
	SupersedeKey string `json:"supersede_key,omitempty"`
}

// CreateJobResponse is returned by POST /jobs.
type CreateJobResponse struct {
	Job     *JobDTO `json:"job"`
	Created bool    `json:"created"`
	// Warnings are notes about an accepted request, e.g. a session_id a reviewer step ignores.
	Warnings []string `json:"warnings,omitempty"`
}

// ListJobsResponse is returned by GET /jobs.
type ListJobsResponse struct {
	Jobs       []*JobDTO `json:"jobs"`
	NextCursor int64     `json:"next_cursor,omitempty"`
	HasMore    bool      `json:"has_more"`
}

// ClaimResponse is returned by POST /jobs/{id}/claim.
type ClaimResponse struct {
	Reason  string  `json:"reason,omitempty"`
	Claimed bool    `json:"claimed"`
	Token   string  `json:"token,omitempty"`
	Job     *JobDTO `json:"job,omitempty"`
}

// CompleteRequest is the JSON body for POST /jobs/{id}/complete.
type CompleteRequest struct {
	Token      string `json:"token"`
	ClaimToken string `json:"claim_token"`
	ResultText string `json:"result_text"`
}

func (r CompleteRequest) effectiveToken() string {
	if r.Token != "" {
		return r.Token
	}
	return r.ClaimToken
}

// CompleteResponse is returned by POST /jobs/{id}/complete.
type CompleteResponse struct {
	Job              *JobDTO `json:"job"`
	PromotedChildIDs []int64 `json:"promoted_child_ids"`
}

// FailRequest is the JSON body for POST /jobs/{id}/fail and POST /jobs/{id}/cancel-claimed.
type FailRequest struct {
	Token      string `json:"token"`
	ClaimToken string `json:"claim_token"`
	LastError  string `json:"last_error"`
	Reason     string `json:"reason"`
}

func (r FailRequest) effectiveToken() string {
	if r.Token != "" {
		return r.Token
	}
	return r.ClaimToken
}

func (r FailRequest) effectiveReason() string {
	if r.LastError != "" {
		return r.LastError
	}
	return r.Reason
}

// ReasonRequest is the JSON body for POST /jobs/{id}/cancel, POST /jobs/{id}/reject-invalid,
// and DELETE /gate/held/{id}.
type ReasonRequest struct {
	LastError string `json:"last_error"`
	Reason    string `json:"reason"`
}

// ReleaseWorkspaceRequest identifies the hold to release for the job in the URL.
type ReleaseWorkspaceRequest struct {
	HoldID string `json:"hold_id"`
}

func (r ReasonRequest) effectiveReason() string {
	if r.LastError != "" {
		return r.LastError
	}
	return r.Reason
}

// CascadeResponse is returned by fail, cancel, cancel-claimed, and reject-invalid.
type CascadeResponse struct {
	Job               *JobDTO `json:"job"`
	CancelledChildIDs []int64 `json:"cancelled_child_ids"`
}

// JobActionResponse is returned by requeue, reset, and deliver.
type JobActionResponse struct {
	Job *JobDTO `json:"job"`
}

// CooldownSummaryDTO describes an active cooldown.
type CooldownSummaryDTO struct {
	Pool             string    `json:"pool,omitempty"`
	Until            time.Time `json:"until"`
	RemainingSeconds int64     `json:"remaining_seconds"`
	ConsecutiveHits  int       `json:"consecutive_hits"`
	LastJobID        *int64    `json:"last_job_id,omitempty"`
}

type CooldownDTO struct {
	CooldownSummaryDTO
	Active      bool      `json:"active"`
	TriggeredAt time.Time `json:"triggered_at"`
	LastAgent   string    `json:"last_agent"`
	LastPattern string    `json:"last_pattern"`
}

// StatusResponse is returned by GET /status.
type StatusResponse struct {
	Cooldowns  []CooldownSummaryDTO `json:"cooldowns,omitempty"`
	InstanceID string               `json:"instance_id"`
	Counts     map[string]int64     `json:"counts"`
	Total      int64                `json:"total"`
	// Chains summarizes chain runs and the Chain Driver (docs/22 §6, §8).
	Chains *ChainStatusDTO `json:"chains,omitempty"`
	// RateLimitRequeued counts queued jobs waiting after a rate-limit requeue (Issue #56).
	RateLimitRequeued int64 `json:"rate_limit_requeued_count,omitempty"`
	// Scheduling is omitted while project limits and priority are both off (docs/29).
	Scheduling *store.SchedulingStatus `json:"scheduling,omitempty"`
}

// DeliveriesResponse is returned by GET /deliveries.
type DeliveriesResponse struct {
	Jobs       []*JobDTO `json:"jobs"`
	NextCursor string    `json:"next_cursor,omitempty"`
	HasMore    bool      `json:"has_more"`
}

// ErrorResponse is the uniform JSON error envelope.
type ErrorResponse struct {
	Error string `json:"error"`
}

// ForbiddenResponse is returned on 403 Forbidden when an authenticated token lacks a required scope.
type ForbiddenResponse struct {
	Error         string `json:"error"`
	RequiredScope string `json:"required_scope"`
}

// ConflictResponse is returned on 409 Conflict with the job's current state.
type ConflictResponse struct {
	Error         string  `json:"error"`
	CurrentStatus string  `json:"current_status,omitempty"`
	Job           *JobDTO `json:"job,omitempty"`
}

// HeldJobDTO is the JSON representation of a held_jobs entry.
type HeldJobDTO struct {
	WorkspaceConflict *store.WorkspaceBlocker `json:"workspace_conflict,omitempty"`

	ID              string                `json:"id"`
	RequestID       string                `json:"request_id"`
	Status          string                `json:"status"`
	Pool            string                `json:"pool"`
	AltPools        []string              `json:"alt_pools,omitempty"`
	Payload         store.CreateJobParams `json:"payload"`
	Reason          string                `json:"reason,omitempty"`
	SnapshotSummary string                `json:"snapshot_summary,omitempty"`
	ReleasedJobID   *int64                `json:"released_job_id,omitempty"`
	ReleasedPool    string                `json:"released_pool,omitempty"`
	ReleasedAt      *time.Time            `json:"released_at,omitempty"`
	CancelledAt     *time.Time            `json:"cancelled_at,omitempty"`
	LastError       string                `json:"last_error,omitempty"`
	ErrorCount      int                   `json:"error_count,omitempty"`
	CreatedAt       time.Time             `json:"created_at"`
	UpdatedAt       time.Time             `json:"updated_at"`
	// HeldAt is when the job was held. HeldSeconds is the whole seconds it has spent
	// held: up to now while status is held, otherwise up to release or cancellation.
	HeldAt      time.Time `json:"held_at"`
	HeldSeconds int64     `json:"held_seconds"`
	// ParentID and ParentStatus are set only for entries with a parent job. ParentStatus
	// is the parent's current status, or parentStatusNotFound if no such job exists.
	ParentID     *int64 `json:"parent_id,omitempty"`
	ParentStatus string `json:"parent_status,omitempty"`
	CancelReason string `json:"cancel_reason,omitempty"`
	ChainRunID   string `json:"chain_run_id,omitempty"`
	ChainSeq     int    `json:"chain_seq,omitempty"`
	store.SupersedeInfo
}

const parentStatusNotFound = "not_found"

func heldSeconds(h *store.HeldJob, now time.Time) int64 {
	end := now
	switch {
	case h.ReleasedAt != nil:
		end = *h.ReleasedAt
	case h.CancelledAt != nil:
		end = *h.CancelledAt
	}
	return max(0, int64(end.Sub(h.CreatedAt)/time.Second))
}

func toHeldJobDTO(h *store.HeldJob, now time.Time) *HeldJobDTO {
	if h == nil {
		return nil
	}
	dto := &HeldJobDTO{
		ID:              h.ID,
		RequestID:       h.RequestID,
		Status:          string(h.Status),
		Pool:            h.Pool,
		Payload:         publicPayload(h.Payload),
		Reason:          h.Reason,
		SnapshotSummary: h.SnapshotSummary,
		ReleasedJobID:   h.ReleasedJobID,
		ReleasedPool:    h.ReleasedPool,
		ReleasedAt:      h.ReleasedAt,
		CancelledAt:     h.CancelledAt,
		LastError:       h.LastError,
		ErrorCount:      h.ErrorCount,
		CreatedAt:       h.CreatedAt,
		UpdatedAt:       h.UpdatedAt,
		HeldAt:          h.CreatedAt,
		HeldSeconds:     heldSeconds(h, now),
		CancelReason:    h.CancelReason,
	}
	if h.Payload.ParentID != nil {
		dto.ParentID = h.Payload.ParentID
		dto.ParentStatus = string(h.ParentStatus)
		if dto.ParentStatus == "" {
			dto.ParentStatus = parentStatusNotFound
		}
	}
	if len(h.AltPools) > 0 {
		dto.AltPools = append([]string(nil), h.AltPools...)
	}
	dto.ChainRunID = h.ChainRunID
	dto.ChainSeq = h.ChainSeq
	return dto
}

// publicPayload keeps declared state checks and their registrant out of hold listings.
func publicPayload(p store.CreateJobParams) store.CreateJobParams {
	p.StateChecks, p.StateCheckBy = nil, ""
	p.Preconditions, p.PreconditionBy = nil, ""
	p.AdmissionRequest = nil
	return p
}

func toHeldJobDTOs(items []*store.HeldJob, now time.Time) []*HeldJobDTO {
	out := make([]*HeldJobDTO, 0, len(items))
	for _, h := range items {
		out = append(out, toHeldJobDTO(h, now))
	}
	return out
}

// HoldJobResponse is returned with 202 Accepted by POST /jobs when Quota Gate holds a job.
type HoldJobResponse struct {
	HeldID  string      `json:"held_id"`
	Held    *HeldJobDTO `json:"held"`
	Created bool        `json:"created"`
	// Warnings are notes about an accepted request.
	Warnings []string `json:"warnings,omitempty"`
}

// ListHeldJobsResponse is returned by GET /gate/held.
type ListHeldJobsResponse struct {
	Held       []*HeldJobDTO `json:"held"`
	NextCursor string        `json:"next_cursor,omitempty"`
	HasMore    bool          `json:"has_more"`
}

// HeldJobActionResponse is returned by DELETE /gate/held/{id}.
type HeldJobActionResponse struct {
	Held *HeldJobDTO `json:"held"`
}

// HeldConflictResponse is returned on 409 Conflict for held_jobs transitions.
type HeldConflictResponse struct {
	ReleasedJobID *int64      `json:"released_job_id,omitempty"`
	ExistingJobID int64       `json:"existing_job_id,omitempty"`
	Error         string      `json:"error"`
	CurrentStatus string      `json:"current_status,omitempty"`
	Held          *HeldJobDTO `json:"held,omitempty"`
}

// ReleaseHeldResponse is returned by POST /gate/held/{id}/release.
type ReleaseHeldResponse struct {
	Released bool   `json:"released"`
	JobID    int64  `json:"job_id,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// GateDecisionDTO is the JSON representation of a gate_decisions entry.
type GateDecisionDTO struct {
	ID            int64      `json:"id"`
	JobID         int64      `json:"job_id,omitempty"`
	HeldID        string     `json:"held_id,omitempty"`
	Held          bool       `json:"held"`
	Mode          string     `json:"mode"`
	RequestedPool string     `json:"requested_pool,omitempty"`
	AltPools      []string   `json:"alt_pools,omitempty"`
	Decision      string     `json:"decision"`
	BlockedBy     string     `json:"blocked_by,omitempty"`
	SelectedPool  string     `json:"selected_pool,omitempty"`
	Bypassed      bool       `json:"bypassed"`
	Reason        string     `json:"reason,omitempty"`
	MeasuredAt    *time.Time `json:"measured_at,omitempty"`
	DecidedAt     time.Time  `json:"decided_at"`
}

func toGateDecisionDTO(d *store.GateDecision) *GateDecisionDTO {
	if d == nil {
		return nil
	}
	dto := &GateDecisionDTO{
		ID:            d.ID,
		JobID:         d.JobID,
		HeldID:        d.HeldID,
		Held:          d.Held,
		Mode:          d.Mode,
		RequestedPool: d.RequestedPool,
		Decision:      d.Decision,
		BlockedBy:     d.BlockedBy,
		SelectedPool:  d.SelectedPool,
		Bypassed:      d.Bypassed,
		Reason:        d.Reason,
		MeasuredAt:    d.MeasuredAt,
		DecidedAt:     d.DecidedAt,
	}
	if len(d.AltPools) > 0 {
		dto.AltPools = append([]string(nil), d.AltPools...)
	}
	return dto
}

func toGateDecisionDTOs(items []*store.GateDecision) []*GateDecisionDTO {
	out := make([]*GateDecisionDTO, 0, len(items))
	for _, d := range items {
		out = append(out, toGateDecisionDTO(d))
	}
	return out
}

// ListGateDecisionsResponse is returned by GET /gate/decisions.
type ListGateDecisionsResponse struct {
	Decisions  []*GateDecisionDTO `json:"decisions"`
	NextCursor int64              `json:"next_cursor,omitempty"`
	HasMore    bool               `json:"has_more"`
}

// PoolSummaryDTO describes the current quota summary for a configured pool.
type PoolSummaryDTO struct {
	Cooldown                *CooldownDTO `json:"cooldown,omitempty"`
	Pool                    string       `json:"pool"`
	Status                  string       `json:"status"`
	Unmeasured              bool         `json:"unmeasured,omitempty"`
	BlockedBy               string       `json:"blocked_by,omitempty"`
	Reason                  string       `json:"reason,omitempty"`
	WeeklyRemainingPercent  *int         `json:"weekly_remaining_percent,omitempty"`
	WeeklyResetAt           *time.Time   `json:"weekly_reset_at,omitempty"`
	WeeklyResetAtApprox     bool         `json:"weekly_reset_at_approx,omitempty"`
	ShortApplicable         *bool        `json:"short_applicable,omitempty"`
	ShortRemainingPercent   *int         `json:"short_remaining_percent,omitempty"`
	ShortResetAt            *time.Time   `json:"short_reset_at,omitempty"`
	ShortResetAtApprox      bool         `json:"short_reset_at_approx,omitempty"`
	ShortWindow             string       `json:"short_window,omitempty"`
	Provider                string       `json:"provider,omitempty"`
	ShortWindowDisabled     bool         `json:"short_window_disabled,omitempty"`
	ShortWeeklyRatioPercent *float64     `json:"short_weekly_ratio_percent,omitempty"`
	ShortWeeklyRatioSource  string       `json:"short_weekly_ratio_source,omitempty"`
	MeasuredAt              *time.Time   `json:"measured_at,omitempty"`
	ServiceStale            bool         `json:"service_stale,omitempty"`
}

// ModelDTO describes a selectable model exposed by GET /meta.
type ModelDTO struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	Family      string `json:"family,omitempty"`
}

// PoolAppliesToDTO describes a pool's applies_to matching rule for UI pool preview.
type PoolAppliesToDTO struct {
	Agent       string `json:"agent"`
	ModelFamily string `json:"model_family,omitempty"`
}

// MetaResponse is returned by GET /meta with non-sensitive form candidates and runtime modes.
type MetaResponse struct {
	CooldownEnabled bool                             `json:"cooldown_enabled"`
	Hosts           []string                         `json:"hosts"`
	Agents          []string                         `json:"agents"`
	HostAgents      map[string][]string              `json:"host_agents,omitempty"`
	Models          map[string]map[string][]ModelDTO `json:"models"`
	Pools           []string                         `json:"pools"`
	PoolRules       map[string][]PoolAppliesToDTO    `json:"pool_rules,omitempty"`
	GateMode        string                           `json:"gate_mode"`
	SelectorMode    string                           `json:"selector_mode"`
	EvaluatorMode   string                           `json:"evaluator_mode"`
	ReviewGate      ReviewGateDTO                    `json:"review_gate"`
	PoolSummaries   []PoolSummaryDTO                 `json:"pool_summaries"`
	Scopes          []string                         `json:"scopes"`
	Scheduling      *store.SchedulingStatus          `json:"scheduling,omitempty"`
}

// ReviewGateDTO is the review verdict gate state exposed by GET /meta (docs/18). It says
// only whether an API key is configured, never anything about its value.
type ReviewGateDTO struct {
	Enabled       bool   `json:"enabled"`
	Model         string `json:"model"`
	KeyConfigured bool   `json:"key_configured"`
}

// ReviewVerdictRequest is the body of POST /decision/review-verdict.
type ReviewVerdictRequest struct {
	Text        string `json:"text"`
	JobID       *int64 `json:"job_id,omitempty"`
	ReviewJobID *int64 `json:"review_job_id,omitempty"`
}

// ReviewVerdictResponse is returned by POST /decision/review-verdict.
type ReviewVerdictResponse struct {
	Verdict string  `json:"verdict"`
	Score   float64 `json:"score"`
	Reason  string  `json:"reason"`
}

// AgentVersionEventDTO is the JSON representation of an agent_version_events entry.
type AgentVersionEventDTO struct {
	ID           int64     `json:"id"`
	EventType    string    `json:"event_type"`
	Agent        string    `json:"agent"`
	Host         string    `json:"host,omitempty"`
	OldVersion   string    `json:"old_version,omitempty"`
	NewVersion   string    `json:"new_version,omitempty"`
	Detail       string    `json:"detail,omitempty"`
	ManualUpdate bool      `json:"manual_update,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

func toAgentVersionEventDTO(ev *store.AgentVersionEvent) *AgentVersionEventDTO {
	if ev == nil {
		return nil
	}
	return &AgentVersionEventDTO{
		ID:           ev.ID,
		EventType:    string(ev.EventType),
		Agent:        ev.Agent,
		Host:         ev.Host,
		OldVersion:   ev.OldVersion,
		NewVersion:   ev.NewVersion,
		Detail:       ev.Detail,
		ManualUpdate: ev.ManualUpdate,
		CreatedAt:    ev.CreatedAt,
	}
}

func toAgentVersionEventDTOs(items []*store.AgentVersionEvent) []*AgentVersionEventDTO {
	out := make([]*AgentVersionEventDTO, 0, len(items))
	for _, ev := range items {
		out = append(out, toAgentVersionEventDTO(ev))
	}
	return out
}

// JobStatusEventDTO is the data of a "job_status" server-sent event on GET /events.
type JobStatusEventDTO struct {
	JobID  int64  `json:"job_id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	// PrevStatus is empty for a newly created job.
	PrevStatus string    `json:"prev_status"`
	Agent      string    `json:"agent"`
	Host       string    `json:"host"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// VAPIDPublicKeyResponse is returned by GET /push/vapid-public-key.
type VAPIDPublicKeyResponse struct {
	PublicKey string `json:"public_key"`
}

// PushSubscriptionRequest is the body of POST /push/subscriptions, in the shape of the
// browser's PushSubscription.toJSON(). Other members are ignored.
type PushSubscriptionRequest struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// PushSubscriptionResponse is returned by POST /push/subscriptions.
type PushSubscriptionResponse struct {
	// Created is false when the endpoint was already registered.
	Created bool `json:"created"`
}

// DeletePushSubscriptionRequest is the body of DELETE /push/subscriptions.
type DeletePushSubscriptionRequest struct {
	Endpoint string `json:"endpoint"`
}

// DeletePushSubscriptionResponse is returned by DELETE /push/subscriptions.
type DeletePushSubscriptionResponse struct {
	// Deleted is false when the endpoint was not registered.
	Deleted bool `json:"deleted"`
}

// AgentsResponse is returned by GET /agents with the latest version matrix and drift summaries.
type AgentsResponse struct {
	agentver.Matrix
}

// AgentEventsResponse is returned by GET /agents/events.
type AgentEventsResponse struct {
	Events []*AgentVersionEventDTO `json:"events"`
}

// AgentCheckResponse is returned by POST /agents/check with the updated matrix and newly recorded events.
type AgentCheckResponse struct {
	agentver.Matrix
	Events []*AgentVersionEventDTO `json:"events"`
}

// JobLogResponse describes the bounded output available for a job stream.
type JobLogResponse struct {
	JobID     int64  `json:"job_id"`
	JobStatus string `json:"job_status"`
	Stream    string `json:"stream"`
	Available bool   `json:"available"`
	Source    string `json:"source"`
	Content   string `json:"content"`
	SizeBytes int64  `json:"size_bytes"`
	Truncated bool   `json:"truncated"`
	HasStderr bool   `json:"has_stderr"`
	UpdatedAt string `json:"updated_at,omitempty"`
}
