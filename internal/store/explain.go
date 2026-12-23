package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

// ExplainOptions contains the server's effective configuration and one usage observation.
type ExplainOptions struct {
	Quota         quota.EvalOptions
	Snapshot      *quota.Snapshot
	SnapshotError error
	GateMode      string
	AutoRelease   string // enabled, disabled, or unknown
	MaxClaimed    int
}

type ExplainResult struct {
	SchemaVersion int       `json:"schema_version"`
	ObservedAt    time.Time `json:"observed_at"`
	ExplainSubject
	ReleasedJob *ExplainSubject `json:"released_job"`
}

type ExplainSubject struct {
	Target       ExplainTarget   `json:"target"`
	Chain        *ExplainChain   `json:"chain"`
	Blockers     []ExplainReason `json:"blockers"`
	Unknowns     []ExplainReason `json:"unknowns"`
	Observations []ExplainReason `json:"observations"`
	History      ExplainHistory  `json:"history"`
}

type ExplainTarget struct {
	Kind          string `json:"kind"`
	ID            any    `json:"id"`
	State         string `json:"state"`
	Stage         string `json:"stage"`
	ReleasedJobID *int64 `json:"released_job_id"`
}

type ExplainChain struct {
	RunID      string  `json:"run_id"`
	TargetSeq  int     `json:"target_seq"`
	CurrentSeq int     `json:"current_seq"`
	PastStep   bool    `json:"past_step"`
	Status     string  `json:"status"`
	Outcome    string  `json:"outcome"`
	Decision   *string `json:"decision"`
	StopReason *string `json:"stop_reason"`
}

type ExplainReason struct {
	Code       string            `json:"code"`
	Stage      string            `json:"stage"`
	NextAction string            `json:"next_action"`
	Evidence   []ExplainEvidence `json:"evidence"`
}

type ExplainEvidence struct {
	Source         string     `json:"source"`
	ObservedAt     *time.Time `json:"observed_at"`
	State          string     `json:"state,omitempty"`
	Classification string     `json:"classification,omitempty"`
	Label          *string    `json:"label"`
	CandidateIndex *int       `json:"candidate_index,omitempty"`
	JobID          *int64     `json:"job_id,omitempty"`
	NotBefore      *time.Time `json:"not_before,omitempty"`
	Used           *int       `json:"used,omitempty"`
	Limit          *int       `json:"limit,omitempty"`
	Attempts       *int       `json:"attempts,omitempty"`
	Repair         *bool      `json:"repair,omitempty"`
	ClaimedAt      *time.Time `json:"claimed_at,omitempty"`
	Phase          *string    `json:"phase"`
	Bypassed       *bool      `json:"bypassed,omitempty"`
	// Launch unconfirmed (Issue #177): the attempt's nonce, why the last revoke failed and the
	// operator's next step.
	Nonce string `json:"nonce,omitempty"`
	Error string `json:"error,omitempty"`
	Next  string `json:"next,omitempty"`
}

type ExplainHistory struct {
	GateDecisions []ExplainGateRecord `json:"gate_decisions"`
	Truncated     bool                `json:"truncated"`
	ReleaseErrors *ExplainEvidence    `json:"release_errors"`
}

type ExplainGateRecord struct {
	ID         int64             `json:"id"`
	Mode       string            `json:"mode"`
	Decision   string            `json:"decision"`
	BlockedBy  string            `json:"blocked_by,omitempty"`
	Bypassed   bool              `json:"bypassed"`
	Pools      []ExplainEvidence `json:"pools"`
	MeasuredAt *time.Time        `json:"measured_at"`
	DecidedAt  *time.Time        `json:"decided_at"`
}

type explainRead struct {
	*Store
	ctx          context.Context
	tx           *sql.Tx
	opts         ExplainOptions
	now          time.Time
	hostGateMode string
	prepareRetry bool
}

func (s *Store) Explain(ctx context.Context, jobID int64, heldID string, opts ExplainOptions) (*ExplainResult, error) {
	opts.Quota.Now = opts.Quota.Now.UTC()
	if opts.Quota.Now.IsZero() {
		opts.Quota.Now = time.Now().UTC()
	}
	opts.Quota.PreserveCooldown = true
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	read := explainRead{
		Store:        s,
		ctx:          ctx,
		tx:           tx,
		opts:         opts,
		now:          opts.Quota.Now,
		hostGateMode: s.HostGateMode(),
		prepareRetry: s.PrepareRetryEnabled(),
	}
	out := &ExplainResult{SchemaVersion: 1, ObservedAt: read.now}
	if heldID == "" {
		err = read.job(&out.ExplainSubject, jobID)
	} else {
		err = read.held(out, heldID)
	}
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func newExplainSubject(target ExplainTarget) ExplainSubject {
	return ExplainSubject{Target: target, Blockers: []ExplainReason{}, Unknowns: []ExplainReason{},
		Observations: []ExplainReason{}, History: ExplainHistory{GateDecisions: []ExplainGateRecord{}}}
}

func addExplain(dst *[]ExplainReason, stage, code, action string, evidence ExplainEvidence) {
	for i := range *dst {
		r := &(*dst)[i]
		if r.Stage == stage && r.Code == code {
			for _, existing := range r.Evidence {
				if sameExplainEvidence(existing, evidence) {
					return
				}
			}
			r.Evidence = append(r.Evidence, evidence)
			return
		}
	}
	*dst = append(*dst, ExplainReason{Code: code, Stage: stage, NextAction: action, Evidence: []ExplainEvidence{evidence}})
}

func sameExplainEvidence(a, b ExplainEvidence) bool {
	return a.Source == b.Source && a.State == b.State && a.Classification == b.Classification &&
		sameExplainKey(a.Label, b.Label) && sameExplainKey(a.CandidateIndex, b.CandidateIndex) &&
		sameExplainKey(a.JobID, b.JobID)
}

func sameExplainKey[T comparable](a, b *T) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

func (d *ExplainSubject) order() {
	// A reason that applies to the current stage takes precedence over a projection
	// of the same condition (for example, persisted cooldown while the Gate is absent).
	shadowed := func(r ExplainReason) bool {
		return slices.ContainsFunc(d.Blockers, func(b ExplainReason) bool { return b.Stage == r.Stage && b.Code == r.Code })
	}
	d.Unknowns = slices.DeleteFunc(d.Unknowns, shadowed)
	d.Observations = slices.DeleteFunc(d.Observations, shadowed)

	stages := map[string]int{"lifecycle": 0, "release": 1, "claim": 2, "execution": 3}
	for _, reasons := range [][]ExplainReason{d.Blockers, d.Unknowns, d.Observations} {
		sort.Slice(reasons, func(i, j int) bool {
			if reasons[i].Stage != reasons[j].Stage {
				return stages[reasons[i].Stage] < stages[reasons[j].Stage]
			}
			return reasons[i].Code < reasons[j].Code
		})
	}
}

func (r explainRead) job(d *ExplainSubject, id int64) error {
	job, err := queryJobByID(r.ctx, r.tx, id)
	if err != nil {
		return err
	}
	if err := r.jobNoHistory(d, job); err != nil {
		return err
	}
	return r.history(d, id, "")
}

func (r explainRead) jobNoHistory(d *ExplainSubject, job *Job) error {
	state := safeJobState(job.Status)
	stage := "lifecycle"
	switch job.Status {
	case StatusQueued:
		stage = "claim"
	case StatusClaimed:
		stage = "execution"
	case StatusDone, StatusFailed, StatusCancelled:
		stage = "terminal"
	}
	*d = newExplainSubject(ExplainTarget{Kind: "job", ID: job.ID, State: state, Stage: stage})
	if err := r.chain(d, job.ChainRunID, job.ChainSeq, nil); err != nil {
		return err
	}
	evidence := ExplainEvidence{Source: "jobs", State: state, ObservedAt: explainTime(job.UpdatedAt)}
	var err error
	switch job.Status {
	case StatusDraft:
		addExplain(&d.Blockers, "lifecycle", "job_not_queued", "operator_review", evidence)
	case StatusDone, StatusFailed, StatusCancelled:
		addExplain(&d.Observations, "lifecycle", "job_terminal", "terminal", evidence)
		err = r.stalePrecondition(d, job)
	case StatusWaiting:
		if err = r.parent(d, job.ParentID, false); err == nil {
			err = r.claim(d, job, true)
		}
	case StatusQueued:
		err = r.claim(d, job, false)
	case StatusClaimed:
		err = r.execution(d, job)
	default:
		addExplain(&d.Unknowns, "lifecycle", "job_state_unknown", "unknown", evidence)
	}
	if err != nil {
		return err
	}
	d.order()
	return nil
}

func (r explainRead) parent(d *ExplainSubject, id *int64, release bool) error {
	stage := "lifecycle"
	if release {
		stage = "release"
	}
	e := ExplainEvidence{Source: "jobs", JobID: id, State: "unknown"}
	var status Status
	var updated string
	if id != nil {
		err := r.tx.QueryRowContext(r.ctx, "SELECT status, updated_at FROM jobs WHERE id=?", *id).Scan(&status, &updated)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			at, err := parseTime(updated)
			if err != nil {
				return err
			}
			e.ObservedAt, e.State = explainTime(at), safeJobState(status)
		}
	}
	switch status {
	case StatusFailed, StatusCancelled:
		addExplain(&d.Blockers, stage, "parent_terminal", "operator_review", e)
	case StatusDone:
		if !release {
			addExplain(&d.Unknowns, stage, "parent_unknown", "operator_review", e)
		}
	case StatusDraft, StatusWaiting, StatusQueued, StatusClaimed:
		dst := &d.Blockers
		if release {
			dst, stage = &d.Observations, "claim"
		}
		addExplain(dst, stage, "parent_waiting", "wait_dependency", e)
	default:
		dst, action := &d.Unknowns, "unknown"
		if release {
			dst, action = &d.Blockers, "operator_review"
		}
		addExplain(dst, stage, "parent_unknown", action, e)
	}
	return nil
}

func (r explainRead) held(out *ExplainResult, id string) error {
	h, err := queryHeldJobByID(r.ctx, r.tx, id)
	if err != nil {
		return err
	}
	d := &out.ExplainSubject
	if err := r.heldNoHistory(d, h); err != nil {
		return err
	}
	if h.Status == HeldStatusReleased {
		if h.ReleasedJobID != nil {
			child := &ExplainSubject{}
			switch err = r.job(child, *h.ReleasedJobID); {
			case err == nil:
				out.ReleasedJob = child
			case !errors.Is(err, ErrNotFound):
				return err
			}
		}
		if out.ReleasedJob == nil {
			addExplain(&d.Unknowns, "lifecycle", "released_job_unknown", "unknown", ExplainEvidence{Source: "held_jobs",
				JobID: h.ReleasedJobID, ObservedAt: h.ReleasedAt})
		}
	}
	d.order()
	return r.history(d, 0, h.ID)
}

func (r explainRead) heldNoHistory(d *ExplainSubject, h *HeldJob) error {
	stage := "release"
	if h.Status == HeldStatusCancelled || h.Status == HeldStatusReleased {
		stage = "terminal"
	}
	state := "unknown"
	if h.Status.Valid() {
		state = string(h.Status)
	}
	*d = newExplainSubject(ExplainTarget{Kind: "held", ID: h.ID, State: state, Stage: stage, ReleasedJobID: h.ReleasedJobID})
	if err := r.chain(d, h.ChainRunID, h.ChainSeq, h); err != nil {
		return err
	}
	if h.ErrorCount > 0 {
		d.History.ReleaseErrors = &ExplainEvidence{Source: "held_jobs", ObservedAt: explainTime(h.UpdatedAt), Attempts: &h.ErrorCount}
	}
	switch h.Status {
	case HeldStatusCancelled:
		addExplain(&d.Observations, "lifecycle", "held_cancelled", "terminal", ExplainEvidence{Source: "held_jobs", ObservedAt: h.CancelledAt})
	case HeldStatusHeld:
		if err := r.release(d, h); err != nil {
			return err
		}
	}
	d.order()
	return nil
}

func (r explainRead) release(d *ExplainSubject, h *HeldJob) error {
	e := ExplainEvidence{Source: "gate_checker"}
	enabled := r.opts.GateMode == config.GateModeEnforce
	switch {
	case !enabled || r.opts.AutoRelease == "disabled":
		addExplain(&d.Blockers, "release", "held_auto_release_disabled", "operator_review", e)
	case r.opts.AutoRelease != "enabled":
		addExplain(&d.Unknowns, "release", "held_auto_release_unknown", "unknown", e)
	}

	eval, err := r.quotaGate(d, h.Pool, h.AltPools, true, enabled, h.Payload.Project)
	if err != nil {
		return err
	}
	if eval.CanRelease() {
		blocked, err := r.blockedCooldownPools(r.ctx, r.tx, r.now, true, h.Payload.Project)
		if err != nil {
			return err
		}
		if b, ok := blocked[eval.SelectedPool]; ok {
			r.cooldownReason(d, "release", b, enabled)
		}
	}
	existing, err := queryJobByRequestID(r.ctx, r.tx, h.RequestID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if existing == nil {
		if _, _, _, err = heldInsertInputs(h.Payload); err != nil {
			addExplain(&d.Blockers, "release", "held_release_invalid", "operator_review",
				ExplainEvidence{Source: "held_jobs", ObservedAt: explainTime(h.UpdatedAt)})
		}
		if h.Payload.ParentID != nil {
			if err = r.parent(d, h.Payload.ParentID, true); err != nil {
				return err
			}
		}
	}
	if enabled && r.opts.AutoRelease == "enabled" && eval.CanRelease() && len(d.Blockers) == 0 {
		addExplain(&d.Observations, "release", "held_release_pending", "wait_automatic", e)
	}
	if existing != nil {
		return nil
	}
	p := h.Payload
	return r.claim(d, &Job{Project: p.Project, Host: p.Host, Workdir: p.Workdir, WorktreeSpec: p.WorktreeSpec, TargetRef: p.TargetRef}, true)
}

func (r explainRead) chain(d *ExplainSubject, id string, seq int, held *HeldJob) error {
	if id == "" {
		return nil
	}
	activeHold := held != nil && held.Status == HeldStatusHeld
	stage, dest, action := "lifecycle", &d.Unknowns, "unknown"
	if activeHold {
		stage, dest, action = "release", &d.Blockers, "operator_review"
	}
	run, err := queryChainRun(r.ctx, r.tx, id)
	if errors.Is(err, ErrNotFound) {
		addExplain(dest, stage, "chain_link_unknown", action, ExplainEvidence{Source: "chain_runs"})
		return nil
	}
	if err != nil {
		return err
	}
	stop := allowed(run.StopReason, ChainStopDesignChangesNeeded, ChainStopVerdictUnavailable, ChainStopStepFailed,
		ChainStopStepCancelled, ChainStopMaxRoundsExceeded, ChainStopStepBudgetExceeded, ChainStopReleaseFailed,
		ChainStopAdmissionRejected, ChainStopInternalInconsistency, ChainStopFixNoChange,
		ChainStopStaleTarget, ChainStopWorkdirRepoMismatch, ChainStopNonConvergence,
		ChainStopSecretDetected, ChainStopSecretIncomplete)
	status := allowed(string(run.Status), "running", "completed", "stopped", "cancelled")
	c := &ExplainChain{RunID: run.ID, TargetSeq: seq, CurrentSeq: run.CurrentSeq, PastStep: seq < run.CurrentSeq,
		Status: status, Outcome: ChainOutcome(run.Status, stop)}
	if stop != "" {
		c.StopReason = &stop
	}
	decisions, err := loadChainDecisions(r.ctx, r.tx, []*ChainRun{run})
	if err != nil {
		return err
	}
	if decision := decisions[run.ID].Decision; decision != "" {
		c.Decision = &decision
	}
	d.Chain = c
	e := ExplainEvidence{Source: "chain_runs", State: status, ObservedAt: explainTime(run.UpdatedAt)}
	if run.Status != ChainRunRunning {
		if activeHold {
			addExplain(&d.Blockers, "release", "chain_not_running", "operator_review", e)
		} else {
			addExplain(&d.Observations, "lifecycle", "chain_not_running", "none", e)
		}
	}
	if activeHold {
		step, err := queryChainStep(r.ctx, r.tx, run.ID, run.CurrentSeq)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if !chainOwnsHeld(&ChainSnapshot{Run: run, Step: step}, held) {
			addExplain(dest, stage, "chain_link_unknown", action, e)
		}
	} else {
		step, err := queryChainStep(r.ctx, r.tx, run.ID, seq)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		linked := false
		if step != nil {
			if held != nil {
				linked = step.HeldID == held.ID || (held.ReleasedJobID != nil && step.JobID != nil && *step.JobID == *held.ReleasedJobID)
			} else {
				linked = step.JobID != nil && *step.JobID == d.Target.ID
			}
		}
		if !linked {
			addExplain(dest, stage, "chain_link_unknown", action, e)
		}
	}
	return nil
}

func (r explainRead) history(d *ExplainSubject, jobID int64, heldID string) error {
	where, arg := "job_id = ?", any(jobID)
	if heldID != "" {
		where, arg = "held_id = ?", heldID
	}
	rows, err := r.tx.QueryContext(r.ctx, `SELECT id,mode,decision,blocked_by,bypassed,requested_pool,alt_pools,selected_pool,
  measured_at,decided_at FROM gate_decisions WHERE `+where+` ORDER BY id DESC LIMIT 21`, arg)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if len(d.History.GateDecisions) == 20 {
			d.History.Truncated = true
			break
		}
		var record ExplainGateRecord
		var mode, decision, blocked, pool, alts, selected, decided string
		var measured *string
		if err = rows.Scan(&record.ID, &mode, &decision, &blocked, &record.Bypassed, &pool, &alts, &selected, &measured, &decided); err != nil {
			return err
		}
		record.Mode = allowed(mode, "off", "dry-run", "enforce")
		record.Decision = allowed(decision, "would_pass", "would_hold", "unknown")
		record.BlockedBy = explainQuotaWindow(blocked)
		decidedAt, err := parseTime(decided)
		if err != nil {
			return err
		}
		record.DecidedAt = explainTime(decidedAt)
		if measured != nil {
			t, err := parseTime(*measured)
			if err != nil {
				return err
			}
			record.MeasuredAt = explainTime(t)
		}
		alternates, err := decodeAltPools(alts)
		if err != nil {
			return err
		}
		record.Pools = []ExplainEvidence{}
		for i, p := range append(append([]string{pool}, alternates...), selected) {
			if p == "" {
				continue
			}
			e := r.poolEvidence(p, "gate_decisions", record.DecidedAt)
			e.CandidateIndex = &i
			e.State = "alternative"
			switch i {
			case 0:
				e.State = "requested"
			case len(alternates) + 1:
				e.State = "selected"
			}
			record.Pools = append(record.Pools, e)
		}
		d.History.GateDecisions = append(d.History.GateDecisions, record)
	}
	return rows.Err()
}

func allowed(value string, values ...string) string {
	for _, candidate := range values {
		if value == candidate {
			return candidate
		}
	}
	return ""
}

func safeJobState(status Status) string {
	if status.Valid() {
		return string(status)
	}
	return "unknown"
}

func explainTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}

func explainUnix(t int64) *time.Time {
	if t == 0 {
		return nil
	}
	return explainTime(time.Unix(t, 0))
}
