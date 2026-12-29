package store

import (
	"encoding/json"
	"fmt"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"strings"
	"time"
)

// Chain runs (docs/22, Issue #26): a chain run drives the fixed step sequence
// implement → review → (publish | fix → review). The Store persists runs, their step
// history, captured review verdicts and stop notifications; the branching itself is a pure
// function supplied by the caller (package chain) so that it is evaluated twice with the
// same code: once before admission and once inside the commit transaction.

// ChainRunStatus is the lifecycle state of a chain run.
type ChainRunStatus string

const (
	ChainRunRunning   ChainRunStatus = "running"
	ChainRunCompleted ChainRunStatus = "completed"
	ChainRunStopped   ChainRunStatus = "stopped"
	ChainRunCancelled ChainRunStatus = "cancelled"
)

// Valid reports whether s is a defined chain run status.
func (s ChainRunStatus) Valid() bool {
	switch s {
	case ChainRunRunning, ChainRunCompleted, ChainRunStopped, ChainRunCancelled:
		return true
	}
	return false
}

// Chain step names (C1 fixed shape).
const (
	ChainKindJob          = "job"
	ChainKindPublish      = "gh_pr_ready"
	ChainStepDesign       = "design"
	ChainStepDesignReview = "design_review"
	ChainStepDesignFix    = "design_fix"
	ChainStepImplement    = "implement"
	ChainStepReview       = "review"
	ChainStepFix          = "fix"
	ChainStepResolve      = "resolve"
	ChainStepPublish      = "publish"
)

// Branch names recorded in chain_steps.decided_branch.
const (
	ChainBranchApproved      = "approved"
	ChainBranchStart         = "start"
	ChainBranchDone          = "done"
	ChainBranchOKToMerge     = "ok_to_merge"
	ChainBranchChangesNeeded = "changes_needed"
)

// Stop reasons (docs/22 §8).
const (
	ChainStopDesignChangesNeeded   = "design_changes_needed"
	ChainStopVerdictUnavailable    = "verdict_unavailable"
	ChainStopStepFailed            = "step_failed"
	ChainStopStepCancelled         = "step_cancelled"
	ChainStopStaleTarget           = statecheck.CodeStaleTarget
	ChainStopWorkdirRepoMismatch   = statecheck.CodeWorkdirRepoMismatch
	ChainStopMaxRoundsExceeded     = "max_rounds_exceeded"
	ChainStopStepBudgetExceeded    = "step_budget_exceeded"
	ChainStopReleaseFailed         = "release_failed"
	ChainStopAdmissionRejected     = "admission_rejected"
	ChainStopInternalInconsistency = "internal_inconsistency"
	ChainStopFixNoChange           = "fix_no_change"
	// The secret scan before publish (docs/28). Both wait for a decision.
	ChainStopSecretDetected   = "secret_detected"
	ChainStopSecretIncomplete = "secret_scan_incomplete"
)

// Chain notification kinds.
const (
	ChainNotifyStopped   = "chain_stopped"
	ChainNotifyStalled   = "chain_stalled"
	ChainNotifyCompleted = "chain_completed"
	ChainNotifyCancelled = "chain_cancelled"
)

// Verdict artifact statuses (chain_artifacts.status).
const (
	ChainArtifactCaptured    = "captured"
	ChainArtifactMissing     = "missing"
	ChainArtifactInvalid     = "invalid"
	ChainArtifactUnavailable = "unavailable"
)

// ReservedRequestIDPrefix marks request_ids owned by chain runs. Jobs and holds registered
// through POST /jobs, the CLI or MCP may not use it (docs/22 §4.2).
const ReservedRequestIDPrefix = "chain:"

// IsReservedRequestID reports whether requestID uses the chain-reserved prefix.
func IsReservedRequestID(requestID string) bool {
	return strings.HasPrefix(strings.TrimSpace(requestID), ReservedRequestIDPrefix)
}

// IntegrationRequestIDPrefix marks the request_ids of integration runs; only
// CreateIntegrationRun may use it (docs/30).
const IntegrationRequestIDPrefix = "integration:"

// IsIntegrationRequestID reports whether requestID uses the integration-reserved prefix.
func IsIntegrationRequestID(requestID string) bool {
	return strings.HasPrefix(strings.TrimSpace(requestID), IntegrationRequestIDPrefix)
}

// ChainStepRequestID returns the request_id of step seq in run runID: chain:<run_id>:<seq>.
// It carries neither the branch nor the round, so one seq can never hold two steps.
func ChainStepRequestID(runID string, seq int) string {
	return fmt.Sprintf("%s%s:%d", ReservedRequestIDPrefix, runID, seq)
}

// ChainRun is a row of chain_runs.
type ChainRun struct {
	StateTargetKey string `json:"-"`
	PublishRepoID  string
	// ResumedFromRunID / ResumedFromSeq are set on a run created by POST /chains/{id}/resume
	// (Issue #104). ResumeRequestHash is the idempotency hash of that request and
	// WorkspaceKey the normalized host+workdir used for the exclusive workspace check.
	ResumedFromRunID  string
	ResumedFromSeq    int
	ResumeRequestHash string
	WorkspaceKey      string
	// WorktreeAllocationID is the managed worktree every step of the run uses (docs/28).
	WorktreeAllocationID string
	// IntegrationEntryID is set only on a run serve created to resolve a queued pull
	// request's conflict (docs/30).
	IntegrationEntryID int64
	ID                 string
	RequestID          string
	Owner              string
	Title              string
	Scope              string
	DefinitionJSON     string
	DefinitionHash     string
	DefinitionVersion  int
	// SelectionJSON is the model selection made at registration (docs/28), or "".
	SelectionJSON string
	Status        ChainRunStatus
	CurrentSeq    int
	Revision      int
	Round         int
	MaxRounds     int
	MaxSteps      int
	StopReason    string
	StopDetail    string
	NextCheckAt   *time.Time
	CheckFailures int
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ChainStep is a row of chain_steps.
type ChainStep struct {
	Kind           string
	RunID          string
	Seq            int
	Step           string
	Round          int
	RequestID      string
	JobID          *int64
	HeldID         string
	VerdictNonce   string
	DecidedFromSeq *int
	DecidedBranch  string
	CreatedAt      time.Time
}

// ChainArtifact is a row of chain_artifacts: the review verdict captured by Shepherd in
// the same transaction that completed the review job (docs/22 §7).
type ChainArtifact struct {
	UnresolvedFindings json.RawMessage
	// FindingIDs are the review's finding IDs (guarded runs); empty means unknown.
	FindingIDs     json.RawMessage `json:",omitempty"`
	Repo           string
	PR             int
	PublishTarget  bool
	HeadSHA        string `json:",omitempty"`
	JobID          int64
	RunID          string
	Seq            int
	Status         string
	Verdict        string
	ReviewedCommit string
	RawSHA256      string
	Reason         string
	CapturedAt     time.Time
	// ApprovalState is the state of the human approval of this review ("" = none).
	ApprovalState string `json:",omitempty"`
}

// ChainNotification is a row of chain_notifications (docs/22 §8).
type ChainNotification struct {
	RunID         string
	Revision      int
	Kind          string
	PayloadJSON   string
	Attempts      int
	LastError     string
	NextAttemptAt *time.Time
	SentAt        *time.Time
	CreatedAt     time.Time
}

// EventID is the stable delivery key chain:<run_id>:<revision>:<kind>. Receivers drop
// duplicates by it (delivery is at-least-once).
func (n ChainNotification) EventID() string {
	return fmt.Sprintf("%s%s:%d:%s", ReservedRequestIDPrefix, n.RunID, n.Revision, n.Kind)
}

// ChainSnapshot is everything the branch function may look at for one run: the run row,
// the step at current_seq and the entity that step points to.
type ChainSnapshot struct {
	Target *ChainPublishTarget
	// StateTarget is the saved qf.state-target/1 of a v1 run's implement step (docs/25).
	StateTarget *ChainStateTarget
	StateHead   *ChainStateHead
	Publish     *ChainPublish
	Run         *ChainRun
	Step        *ChainStep // nil when chain_steps(current_seq) does not exist
	Job         *Job       // the step's job (nil when job_id is NULL or the row is missing)
	// JobMissing is true when job_id is set but no jobs row exists.
	JobMissing bool
	// StaleCode and StaleReason are set when the step's job was cancelled because a
	// launch precondition no longer held (docs/28).
	StaleCode   string
	StaleReason string
	Held        *HeldJob // the step's hold (nil when held_id is NULL or the row is missing)
	// HeldMissing is true when held_id is set but no held_jobs row exists.
	HeldMissing bool
	// Artifact is the captured verdict of the step's job (review steps only).
	Artifact   *ChainArtifact
	PrevReview *ChainArtifact
	// Approval is the approval row of the current review step; on a publish step, of the
	// review it publishes.
	Approval *ChainApproval
	// ReviewHistory and FixTree are loaded for runs with a convergence_guard only. FixTree
	// is the settled tree observation of the current fix step.
	ReviewHistory []ChainReviewRecord
	FixTree       *ChainFixTree
	// FixHead is the settled head observation of the current fix step (nil while pending).
	FixHead *ChainFixHead
	// FixDeclared is what the current fix job's report declared ("" or "no_change").
	FixDeclared string
	// ReleasedJob is the job a released hold points to while chain_steps.job_id is still
	// NULL (R10). ReleasedJobMissing is true when released_job_id names no jobs row.
	ReleasedJob        *Job
	ReleasedJobMissing bool
}

// OwnershipProblem returns a non-empty description when the step's job or hold does not
// belong to this run's current step (docs/22 §6 R10/R12). The branch function stops the
// run with internal_inconsistency on it, and CancelChainRun never touches a job that
// fails it. Rules:
//   - a step job must carry chain_run_id = run and chain_seq = step seq;
//   - a step with both job_id and held_id must point at a released hold whose
//     released_job_id is that job;
//   - a released hold of a step without job_id must point at an existing job created
//     from that hold (same request_id) that is unowned or owned by this step;
//   - the step's hold itself must carry chain_run_id = run and chain_seq = step seq
//     (HeldOwnershipProblem).
func (s ChainSnapshot) OwnershipProblem() string {
	if s.Run == nil || s.Step == nil {
		return ""
	}
	if problem := s.HeldOwnershipProblem(); problem != "" {
		return problem
	}
	st := s.Step
	if st.Kind == ChainKindPublish {
		p, a := s.Publish, s.Artifact
		if s.Run.DefinitionVersion != 2 || st.Step != ChainStepPublish || st.JobID != nil || st.HeldID != "" ||
			p == nil || p.RunID != s.Run.ID || p.Seq != st.Seq || p.ReviewSeq != st.Seq-1 ||
			st.DecidedFromSeq == nil || *st.DecidedFromSeq != p.ReviewSeq || st.DecidedBranch != ChainBranchOKToMerge ||
			st.RequestID != ChainStepRequestID(s.Run.ID, st.Seq) || s.Target == nil || s.Target.Status != ChainArtifactCaptured || s.Target.PR != p.PR || p.RepoID != s.Run.PublishRepoID ||
			a == nil || a.RunID != p.RunID || a.Seq != p.ReviewSeq || a.Verdict != ChainBranchOKToMerge ||
			a.Status != ChainArtifactCaptured || a.Repo != p.Repo || a.PR != p.PR || a.RawSHA256 != p.VerdictHash ||
			a.ReviewedCommit != p.ExpectedSHA {
			return fmt.Sprintf("invalid publish ownership at seq %d", st.Seq)
		}
		if g := s.Approval; DeclaresApprovalGate(s.Run.DefinitionJSON, ChainGatePublish) &&
			(g == nil || g.State != ChainApprovalApproved || g.Gate != ChainGatePublish || g.Seq != p.ReviewSeq || g.VerdictHash != p.VerdictHash) {
			return fmt.Sprintf("publish at seq %d has no approval", st.Seq)
		}
		return ""
	}
	owned := func(j *Job, allowUnowned bool) bool {
		if s.Run.StateTargetKey != "" && j.CreatedBy != s.Run.Owner {
			return false
		}
		if j.ChainRunID == "" {
			return allowUnowned
		}
		return j.ChainRunID == s.Run.ID && j.ChainSeq == st.Seq
	}
	if st.JobID != nil {
		if s.Job != nil && !owned(s.Job, false) {
			return fmt.Sprintf("step %d job #%d belongs to chain run %q seq %d", st.Seq, s.Job.ID, s.Job.ChainRunID, s.Job.ChainSeq)
		}
		if st.HeldID != "" {
			switch {
			case s.HeldMissing || s.Held == nil:
				return fmt.Sprintf("step %d references missing held job %s", st.Seq, st.HeldID)
			case s.Held.Status != HeldStatusReleased:
				return fmt.Sprintf("step %d has job #%d but held %s is %s", st.Seq, *st.JobID, s.Held.ID, s.Held.Status)
			case s.Held.ReleasedJobID == nil || *s.Held.ReleasedJobID != *st.JobID:
				released := int64(0)
				if s.Held.ReleasedJobID != nil {
					released = *s.Held.ReleasedJobID
				}
				return fmt.Sprintf("step %d job #%d differs from held %s released job #%d", st.Seq, *st.JobID, s.Held.ID, released)
			}
		}
		return ""
	}
	if s.Held != nil && s.Held.Status == HeldStatusReleased && s.Held.ReleasedJobID != nil {
		id := *s.Held.ReleasedJobID
		switch {
		case s.ReleasedJobMissing || s.ReleasedJob == nil:
			return fmt.Sprintf("held %s was released to missing job #%d", s.Held.ID, id)
		case s.ReleasedJob.RequestID != s.Held.RequestID:
			return fmt.Sprintf("held %s was released to job #%d with another request_id", s.Held.ID, id)
		case !owned(s.ReleasedJob, true):
			return fmt.Sprintf("held %s was released to job #%d of chain run %q seq %d", s.Held.ID, id, s.ReleasedJob.ChainRunID, s.ReleasedJob.ChainSeq)
		}
	}
	return ""
}

// HeldOwnershipProblem returns a non-empty description when the step's hold row exists
// but belongs to another run or seq (held_jobs.chain_run_id / chain_seq). CancelChainRun
// never updates such a hold.
func (s ChainSnapshot) HeldOwnershipProblem() string {
	if s.Run == nil || s.Step == nil || s.Held == nil {
		return ""
	}
	if s.Held.ChainRunID != s.Run.ID || s.Held.ChainSeq != s.Step.Seq || (s.Run.StateTargetKey != "" && s.Held.Payload.CreatedBy != s.Run.Owner) {
		return fmt.Sprintf("step %d held %s belongs to chain run %q seq %d", s.Step.Seq, s.Held.ID, s.Held.ChainRunID, s.Held.ChainSeq)
	}
	return ""
}

// Fingerprint summarises inputs to the branch function and review admission. AdvanceChain compares the
// fingerprint read before admission with the one read inside the commit transaction.
func (s ChainSnapshot) Fingerprint() string {
	var b strings.Builder
	if s.Run != nil {
		fmt.Fprintf(&b, "run=%s status=%s rev=%d seq=%d round=%d;", s.Run.ID, s.Run.Status, s.Run.Revision, s.Run.CurrentSeq, s.Run.Round)
	}
	if s.Step != nil {
		jobID := int64(0)
		if s.Step.JobID != nil {
			jobID = *s.Step.JobID
		}
		fmt.Fprintf(&b, "step=%d:%s:%d job=%d held=%s kind=%s;", s.Step.Seq, s.Step.Step, s.Step.Round, jobID, s.Step.HeldID, s.Step.Kind)
	} else {
		b.WriteString("step=none;")
	}
	if s.Job != nil {
		fmt.Fprintf(&b, "jobstatus=%s;agent=%q;model=%q;", s.Job.Status, s.Job.Agent, s.Job.Model)
	}
	if s.JobMissing {
		b.WriteString("jobmissing;")
	}
	if s.StaleCode != "" {
		fmt.Fprintf(&b, "stale=%q:%q;", s.StaleCode, s.StaleReason)
	}
	if s.Held != nil {
		released := int64(0)
		if s.Held.ReleasedJobID != nil {
			released = *s.Held.ReleasedJobID
		}
		fmt.Fprintf(&b, "held=%s err=%t released=%d;", s.Held.Status, s.Held.LastError != "", released)
	}
	if s.HeldMissing {
		b.WriteString("heldmissing;")
	}
	if s.ReleasedJob != nil {
		fmt.Fprintf(&b, "releasedjob=%d:%s:%s:%d:%s;", s.ReleasedJob.ID, s.ReleasedJob.Status, s.ReleasedJob.ChainRunID, s.ReleasedJob.ChainSeq, s.ReleasedJob.RequestID)
	}
	if s.ReleasedJobMissing {
		b.WriteString("releasedjobmissing;")
	}
	if p := s.PrevReview; p != nil {
		fmt.Fprintf(&b, "prev_review=%q:%q:%q:%d:%q:%q;", p.RawSHA256, p.Verdict, p.Repo, p.PR, p.ReviewedCommit, p.ApprovalState)
	}
	if h := s.FixHead; h != nil {
		fmt.Fprintf(&b, "fix_head=%d:%q:%q:%q:%q;", h.Seq, h.Source, h.Result, h.ComparedCommit, h.HeadSHA)
	}
	for _, r := range s.ReviewHistory {
		fmt.Fprintf(&b, "review=%d:%d:%q:%q:%q:%q;", r.Seq, r.Round, r.Commit, r.VerdictSHA256, r.FindingIDs, r.ReportSHA256)
	}
	if t := s.FixTree; t != nil {
		fmt.Fprintf(&b, "fix_tree=%d:%q:%q:%q:%q:%q;", t.Seq, t.Result, t.Kind, t.HeadSHA, t.TreeSHA, t.MatchedCommit)
	}
	if s.FixDeclared != "" {
		fmt.Fprintf(&b, "fix_declared=%q;", s.FixDeclared)
	}
	if s.Artifact != nil {
		fmt.Fprintf(&b, "artifact=%s:%s:%s:%d;", s.Artifact.Status, s.Artifact.RawSHA256, s.Artifact.RunID, s.Artifact.Seq)
	}
	if a := s.Approval; a != nil {
		fmt.Fprintf(&b, "approval=%d:%q:%q:%q;", a.Seq, a.Gate, a.State, a.VerdictHash)
	}
	if s.Target != nil {
		fmt.Fprintf(&b, "target=%+v;", *s.Target)
	}
	if s.StateHead != nil {
		fmt.Fprintf(&b, "state_head=%+v;", *s.StateHead)
	}
	if s.StateTarget != nil {
		fmt.Fprintf(&b, "state_target=%+v;", *s.StateTarget)
	}
	if s.Publish != nil {
		fmt.Fprintf(&b, "publish=%s:%s;", s.Publish.State, s.Publish.AttemptID)
	}
	return b.String()
}

// ChainAction is what the branch function decided for a run.
type ChainAction string

const (
	ChainActionWait     ChainAction = "wait"
	ChainActionAdvance  ChainAction = "advance"
	ChainActionComplete ChainAction = "complete"
	ChainActionStop     ChainAction = "stop"
	// ChainActionLink records a released hold's job on chain_steps (R10).
	ChainActionLink ChainAction = "link"
)

// ChainDecision is the output of the branch function.
type ChainDecision struct {
	Action     ChainAction
	NextStep   string
	NextRound  int
	Branch     string
	StopReason string
	StopDetail string
	LinkJobID  int64
	// Stalled is set with ChainActionWait when the current step exceeded stall_after.
	Stalled bool
	// Checks are the convergence rule evaluations made with this decision.
	Checks []ChainConvergenceCheck
}

// Key identifies the decision for the in-transaction re-check (time-dependent fields such
// as Stalled are excluded).
func (d ChainDecision) Key() string {
	return fmt.Sprintf("%s|%s|%d|%s|%s|%d", d.Action, d.NextStep, d.NextRound, d.Branch, d.StopReason, d.LinkJobID)
}

// ChainStepWrite describes the jobs or held_jobs row to create for a new step.
type ChainStepWrite struct {
	Publish *ChainPublish
	// Params is the job payload after admission. RequestID, ParentID and Draft are set by
	// the Store.
	Params CreateJobParams
	// Hold stores the payload in held_jobs instead of creating a job.
	Hold                bool
	HoldPool            string
	HoldAltPools        []string
	HoldReason          string
	HoldSnapshotSummary string
	// Gate, when non-nil, is recorded in gate_decisions in the same transaction.
	Gate *GateDecision
	// VerdictNonce is stored on review steps (docs/22 §7).
	VerdictNonce string
}

// AdvanceChainParams drives one transition of a run (docs/22 §4.3).
type AdvanceChainParams struct {
	RunID string
	// Fingerprint is ChainSnapshot.Fingerprint() of the snapshot the decision was made on.
	Fingerprint string
	// Planned is the decision made outside the transaction.
	Planned ChainDecision
	// Decide is the same branch function; it is evaluated again inside the transaction.
	Decide func(ChainSnapshot) ChainDecision
	// Next is required when Planned.Action is advance.
	Next *ChainStepWrite
	// StopOverride turns an advance into a stop (admission rejected) after the re-check.
	StopOverride *ChainDecision
}

// AdvanceChainResult reports what AdvanceChain wrote.
type AdvanceChainResult struct {
	Applied bool
	// Skipped explains why nothing was written (stale snapshot, decision changed, ...).
	Skipped string
	Run     *ChainRun
	JobID   int64
	HeldID  string
}

// CreateChainRunParams registers a run and its first step in one transaction.
type CreateChainRunParams struct {
	PublishRepoID string
	// WorkspaceKey is WorkspaceKey(host, workdir); it is stored for the resume workspace check.
	WorkspaceKey      string
	RequestID         string
	Owner             string
	Title             string
	Scope             string
	DefinitionJSON    string
	DefinitionHash    string
	DefinitionVersion int
	SelectionJSON     string
	MaxRounds         int
	MaxSteps          int
	// RunID, when set, is used as the run ID (the first step's payload may embed it).
	RunID     string
	FirstStep string
	First     ChainStepWrite
	// Worktree, when set, is the managed worktree to allocate with the run (docs/28).
	Worktree *WorktreeAllocation
}

// ListChainRunsFilter filters GET /chains.
type ListChainRunsFilter struct {
	Status             ChainRunStatus // empty = all
	Scope              string
	Cursor             string
	Limit              int
	IncludeCurrentStep bool
	// AwaitingApproval keeps only runs waiting for a human approval.
	AwaitingApproval bool
}

// ListChainRunsPage is one page of chain runs ordered newest first.
type ListChainRunsPage struct {
	Decisions    map[string]ChainDecisionStatus
	Runs         []*ChainRun
	CurrentSteps map[string]*ChainStepView
	Approvals    map[string]*ChainPendingApproval
	NextCursor   string
	HasMore      bool
}

// CancelChainRunResult reports POST /chains/{id}/cancel.
type CancelChainRunResult struct {
	PublishMayRun    bool
	Run              *ChainRun
	AlreadyCancelled bool
	// RunningJobID is set when the current step's job was claimed and was left running.
	RunningJobID      *int64
	CancelledJobIDs   []int64
	CancelledHeldID   string
	CancelledByChange bool
	// LinkedJobID is set when the current step had a released hold whose job was not yet
	// linked (R10): the cancel recorded that job on the step and the job's ownership.
	LinkedJobID *int64
	// Inconsistency is set when the step's job or hold failed OwnershipProblem; neither
	// that job nor a hold of another run was touched.
	Inconsistency string
}

// ReleaseHeldParams releases a hold in one transaction (docs/22 §5.1).
type ReleaseHeldParams struct {
	ExpectedVersion int64
	HeldID          string
	SelectedPool    string
	Gate            *GateDecision
}

// ReleaseHeldOutcome reports ReleaseHeld.
type ReleaseHeldOutcome struct {
	Held    *HeldJob
	Job     *Job
	Created bool
	// Released is true when the hold now points at a job.
	Released bool
	// CancelledForChain is true when the hold was cancelled because its run is no longer
	// running.
	CancelledForChain bool
	// CancelledForRough is true when the hold was cancelled because its rough task is
	// paused, stopped, or deleted.
	CancelledForRough bool
	// SupersededReason is set when the hold was cancelled instead, because a newer
	// registration has its supersede_key (docs/20).
	SupersededReason string
	// PermanentErr is set when the job could not be created for a reason a retry will not
	// fix (parent missing/terminal, invalid payload). It was recorded on the hold.
	PermanentErr error
	// ProbePool is the pool past its cooldown whose probe this release took or waits
	// for (ProbeWait). AtProjectLimit reports that the hold's project had no free slot.
	ProbePool      string
	ProbeWait      bool
	AtProjectLimit bool
}

// ChainNotificationStats summarises unsent chain notifications for GET /status.
type ChainNotificationStats struct {
	Pending       int64
	OldestPending *time.Time
}
