package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

// Persistence of GitHub state acceptance checks (docs/25, Issue #95).

const stateCheckSchemaSQL = `
CREATE TABLE IF NOT EXISTS chain_state_heads (
 run_id TEXT NOT NULL REFERENCES chain_runs(id),
 seq INTEGER NOT NULL,
 job_id INTEGER NOT NULL,
 source TEXT NOT NULL CHECK(source IN ('implement', 'fix', 'resume_verified')),
 head_sha TEXT NOT NULL,
 raw_sha256 TEXT NOT NULL DEFAULT '',
 recorded_at TEXT NOT NULL,
 PRIMARY KEY (run_id, seq)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chain_runs_active_state_target ON chain_runs(state_target_key)
 WHERE status = 'running' AND state_target_key <> '';

CREATE TABLE IF NOT EXISTS job_state_checks (
    job_id INTEGER PRIMARY KEY REFERENCES jobs(id),
    checks_json TEXT NOT NULL,
    registrant TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS state_check_runs (
    job_id INTEGER PRIMARY KEY REFERENCES jobs(id),
    claim_token TEXT NOT NULL,
    generation INTEGER NOT NULL,
    prepared_json TEXT NOT NULL,
    target_json TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    lease_owner TEXT NOT NULL DEFAULT '',
    lease_until INTEGER NOT NULL DEFAULT 0,
    passed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS state_check_evidence (
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    generation INTEGER NOT NULL,
    attempt INTEGER NOT NULL,
    evidence_json TEXT NOT NULL,
    PRIMARY KEY (job_id, generation, attempt)
);
CREATE TABLE IF NOT EXISTS chain_state_targets (
    run_id TEXT PRIMARY KEY REFERENCES chain_runs(id),
    seq INTEGER NOT NULL,
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    pr INTEGER NOT NULL,
    head_sha TEXT NOT NULL,
    raw_sha256 TEXT NOT NULL
);
`

// ErrStateCheckRequired rejects a completion without a passed evaluation of the claim.
var ErrStateCheckRequired = fmt.Errorf("%w: job has state_checks; only its state evaluation can complete it", ErrConflict)

// ErrStateAttemptStale rejects the result of an attempt that no longer owns the job.
var ErrStateAttemptStale = fmt.Errorf("%w: state check attempt expired or lost ownership", ErrConflict)

// stateLeaseGrace is added to the attempt timeout so a result produced just at the
// deadline can still be recorded.
const stateLeaseGrace = 5 * time.Second

// JobStateChecks is the declaration saved with a job.
type JobStateChecks struct {
	Checks     statecheck.List
	Registrant string
}

// ChainStateTarget is a row of chain_state_targets.
type ChainStateTarget struct {
	RunID     string
	Seq       int
	JobID     int64
	PR        int
	HeadSHA   string
	RawSHA256 string
}

// StatePrepared is everything the finished worker left behind, persisted before the
// external evaluation so that neither is repeated (docs/25 §4).
type StatePrepared struct {
	// Guard is the change guard pass written with the preparation; it is not part of
	// the saved payload.
	Guard      *ChangeGuardResult `json:"-"`
	ResultText string
	Artifact   *ChainArtifact
	Reports    []ChainReportDigest
}

// StateRun is the progress of the external evaluation of one claim.
type StateRun struct {
	ClaimToken    string
	Generation    int
	Attempts      int
	NextAttemptAt time.Time
	LeaseUntil    time.Time
}

// StateAttempt is one leased evaluation attempt.
type StateAttempt struct {
	JobID      int64
	ClaimToken string
	Owner      string
	Generation int
	Number     int
	Checks     statecheck.List
	Registrant string
	RunID      string
	Seq        int
	// NeedTarget marks a chain implement step with state_target; Target is set once its
	// artifact has been read.
	NeedTarget    bool
	V2            bool
	Step          string
	Artifact      *ChainArtifact
	LatestHead    string
	PublishRepoID string
	PublishRepo   string
	PublishPR     int
	Nonce         string
	Target        *statecheck.Target
}

// StateOutcome is the result of an attempt. FailReason "" with Retry false means pass.
type StateOutcome struct {
	Evidence   statecheck.Evidence
	Retry      bool
	RetryAfter time.Duration
	FailReason string
}

// StateTransition is a terminal change made by the evaluation; Job is nil when the claim
// stays open (waiting for a retry).
type StateTransition struct {
	Job       *Job
	Attempt   *StateAttempt
	Promoted  []int64
	Cancelled []int64
}

// MatchStateChecks is the idempotency rule for a resend: when either side declares
// checks, both the declaration and the registrant must be identical.
func MatchStateChecks(existing statecheck.List, registrant string, p CreateJobParams) error {
	if len(existing) == 0 && len(p.StateChecks) == 0 {
		return nil
	}
	if existing.Canonical() != p.StateChecks.Canonical() || registrant != p.StateCheckBy {
		return fmt.Errorf("%w: request_id %s is registered with different state_checks or registrant", ErrConflict, p.RequestID)
	}
	return nil
}

func queryJobStateChecks(ctx context.Context, q queryRower, jobID int64) (*JobStateChecks, error) {
	var raw, registrant string
	err := q.QueryRowContext(ctx, `SELECT checks_json, registrant FROM job_state_checks WHERE job_id = ?`, jobID).Scan(&raw, &registrant)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	checks, err := statecheck.Parse([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("stored state_checks of job %d: %w", jobID, err)
	}
	return &JobStateChecks{Checks: checks, Registrant: registrant}, nil
}

// GetJobStateChecks returns the job's declaration, or nil when it has none.
func (s *Store) GetJobStateChecks(ctx context.Context, jobID int64) (*JobStateChecks, error) {
	return queryJobStateChecks(ctx, s.readDB, jobID)
}

func matchJobStateChecks(ctx context.Context, q queryRower, jobID int64, p CreateJobParams) error {
	if err := matchJobScheduling(ctx, q, jobID, p); err != nil {
		return err
	}
	cur, err := queryJobStateChecks(ctx, q, jobID)
	if err != nil {
		return err
	}
	if cur == nil {
		cur = &JobStateChecks{}
	}
	if err := MatchStateChecks(cur.Checks, cur.Registrant, p); err != nil {
		return err
	}
	if err := matchJobPreconditions(ctx, q, jobID, p); err != nil {
		return err
	}
	return matchJobChangeGuard(ctx, q, jobID, p)
}

func insertJobStateChecks(ctx context.Context, conn *sql.Conn, jobID int64, p CreateJobParams) error {
	if len(p.StateChecks) == 0 {
		return nil
	}
	raw := p.StateChecks.Canonical()
	if _, err := statecheck.Parse([]byte(raw)); err != nil || p.StateCheckBy == "" {
		return fmt.Errorf("%w: state_checks require valid checks and a named registrant", ErrInvalidInput)
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO job_state_checks (job_id, checks_json, registrant) VALUES (?, ?, ?)`, jobID, raw, p.StateCheckBy)
	return err
}

func requireStateCheckPass(ctx context.Context, conn *sql.Conn, jobID int64, claimToken string) error {
	var missing bool
	err := conn.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM job_state_checks WHERE job_id = ?)
		AND NOT EXISTS(SELECT 1 FROM state_check_runs WHERE job_id = ? AND claim_token = ? AND passed = 1)
	`, jobID, jobID, claimToken).Scan(&missing)
	if err != nil {
		return err
	}
	if missing {
		return ErrStateCheckRequired
	}
	return nil
}

func queryChainStateTarget(ctx context.Context, q queryRower, runID string) (*ChainStateTarget, error) {
	t := &ChainStateTarget{RunID: runID}
	err := q.QueryRowContext(ctx, `SELECT seq, job_id, pr, head_sha, raw_sha256 FROM chain_state_targets WHERE run_id = ?`, runID).
		Scan(&t.Seq, &t.JobID, &t.PR, &t.HeadSHA, &t.RawSHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// storedStateDefinition is the part of definition_json the Store checks itself.
type storedStateDefinition struct {
	StateTarget *struct {
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
	} `json:"state_target"`
	Steps map[string]struct {
		StateChecks statecheck.List `json:"state_checks"`
	} `json:"steps"`
}

func decodeStateDefinition(raw string) (storedStateDefinition, error) {
	var d storedStateDefinition
	if !strings.Contains(raw, `"state_`) {
		return d, nil
	}
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return d, fmt.Errorf("decode state checks of chain definition: %w", err)
	}
	return d, nil
}

// verifyStepStateChecks re-derives the next step's checks from the saved artifacts inside
// the commit transaction and requires the planned payload to match.
func verifyStepStateChecks(snap *ChainSnapshot, step string, p CreateJobParams) error {
	d, err := decodeStateDefinition(snap.Run.DefinitionJSON)
	if err != nil {
		return err
	}
	declared := d.Steps[step].StateChecks
	if len(declared) == 0 && len(p.StateChecks) == 0 {
		return nil
	}
	var v statecheck.Values
	if snap.StateTarget != nil {
		v.PR = snap.StateTarget.PR
	}
	if snap.Artifact != nil && snap.Artifact.Verdict == ChainBranchOKToMerge {
		v.ReviewedCommit = snap.Artifact.ReviewedCommit
	}
	deferred := ""
	if snap.Run.DefinitionVersion == 2 {
		if snap.Target != nil {
			v.PR = snap.Target.PR
		}
		if snap.StateHead != nil {
			v.LatestHead = snap.StateHead.HeadSHA
		}
		switch step {
		case ChainStepImplement:
			if declared.Canonical() != p.StateChecks.Canonical() || p.StateCheckBy != snap.Run.Owner {
				return fmt.Errorf("%w: planned state_checks differ from the definition", ErrConflict)
			}
			return nil
		case ChainStepReview:
			deferred = statecheck.RefReviewedCommit
		case ChainStepFix:
			deferred = statecheck.RefFixHead
			if snap.Artifact != nil && snap.Artifact.EffectiveVerdict() == ChainBranchChangesNeeded {
				v.ReviewedCommit = snap.Artifact.ReviewedCommit
			}
		}
	}
	want := declared.Resolve(v)
	if want.HasRefsExcept(deferred) || want.Canonical() != p.StateChecks.Canonical() || p.StateCheckBy != snap.Run.Owner {
		return fmt.Errorf("%w: planned state_checks differ from the saved artifacts", ErrConflict)
	}
	return nil
}

// MatchHeldDeclarations applies both resend rules to a saved hold.
func MatchHeldDeclarations(held, p CreateJobParams) error {
	if err := MatchScheduling(held.Project, held.Priority, p); err != nil {
		return err
	}
	if err := MatchStateChecks(held.StateChecks, held.StateCheckBy, p); err != nil {
		return err
	}
	if err := MatchPreconditions(held.Preconditions, held.PreconditionBy, p); err != nil {
		return err
	}
	if err := MatchChangeGuard(held.ChangeGuard, p); err != nil {
		return err
	}
	return MatchSupersedeKey(held.SupersedeKey, p)
}

// GetStateRun returns the external evaluation progress of a job, or nil.
func (s *Store) GetStateRun(ctx context.Context, jobID int64) (*StateRun, error) {
	var r StateRun
	var next, lease int64
	err := s.readDB.QueryRowContext(ctx, `SELECT claim_token, generation, attempts, next_attempt_at, lease_until FROM state_check_runs WHERE job_id = ?`, jobID).
		Scan(&r.ClaimToken, &r.Generation, &r.Attempts, &next, &lease)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.NextAttemptAt, r.LeaseUntil = time.Unix(0, next), time.Unix(0, lease)
	return &r, nil
}

// PrepareStateEvaluation persists the worker's evaluated output for one claim. It is a
// no-op when the claim is already prepared, so the attempt budget never resets.
func (s *Store) PrepareStateEvaluation(ctx context.Context, jobID int64, claimToken string, p StatePrepared) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var owned int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE id = ? AND status = 'claimed' AND claimed_by = ?`, jobID, claimToken).Scan(&owned); err != nil {
			return err
		}
		if owned == 0 {
			return classifyClaimedConflict(ctx, conn, jobID, claimToken)
		}
		if err := upsertChangeGuardResultTx(ctx, conn, jobID, claimToken, p.Guard); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `
			INSERT INTO state_check_runs (job_id, claim_token, generation, prepared_json) VALUES (?, ?, 1, ?)
			ON CONFLICT(job_id) DO UPDATE SET claim_token = excluded.claim_token, generation = generation + 1,
				prepared_json = excluded.prepared_json, target_json = '', attempts = 0, next_attempt_at = 0,
				lease_owner = '', lease_until = 0, passed = 0
			WHERE state_check_runs.claim_token != excluded.claim_token
		`, jobID, claimToken, string(raw))
		return err
	})
}

type stateRow struct {
	attempt                    StateAttempt
	prepared                   StatePrepared
	nextAttemptAt, leaseUntil  int64
	leaseOwner, preparedTarget string
}

func loadStateRow(ctx context.Context, conn *sql.Conn, job *Job) (*stateRow, error) {
	r := &stateRow{}
	a := &r.attempt
	a.JobID, a.ClaimToken, a.RunID, a.Seq = job.ID, job.ClaimedBy, job.ChainRunID, job.ChainSeq
	var token, prepared string
	err := conn.QueryRowContext(ctx, `SELECT claim_token, generation, prepared_json, target_json, attempts, next_attempt_at, lease_owner, lease_until
		FROM state_check_runs WHERE job_id = ?`, job.ID).
		Scan(&token, &a.Generation, &prepared, &r.preparedTarget, &a.Number, &r.nextAttemptAt, &r.leaseOwner, &r.leaseUntil)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && token != job.ClaimedBy) {
		return nil, ErrStateAttemptStale
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(prepared), &r.prepared); err != nil {
		return nil, fmt.Errorf("decode prepared state evaluation: %w", err)
	}
	checks, err := queryJobStateChecks(ctx, conn, job.ID)
	if err != nil {
		return nil, err
	}
	if checks == nil {
		return nil, ErrStateAttemptStale
	}
	a.Checks, a.Registrant = checks.Checks, checks.Registrant
	if r.preparedTarget != "" {
		a.Target = &statecheck.Target{}
		if err := json.Unmarshal([]byte(r.preparedTarget), a.Target); err != nil {
			return nil, fmt.Errorf("decode saved state target: %w", err)
		}
	}
	if job.ChainRunID != "" {
		step, err := queryChainStep(ctx, conn, job.ChainRunID, job.ChainSeq)
		if errors.Is(err, ErrNotFound) {
			return r, nil
		}
		if err != nil {
			return nil, err
		}
		run, err := queryChainRun(ctx, conn, job.ChainRunID)
		if err != nil {
			return nil, err
		}
		d, err := decodeStateDefinition(run.DefinitionJSON)
		if err != nil {
			return nil, err
		}
		a.V2 = run.DefinitionVersion == 2 && d.StateTarget != nil
		a.NeedTarget = !a.V2 && d.StateTarget != nil && step.Step == ChainStepImplement
		if a.V2 {
			if step.JobID == nil || *step.JobID != job.ID || run.Owner != a.Registrant || job.CreatedBy != run.Owner {
				return nil, ErrStateAttemptStale
			}
			a.Step, a.Artifact, a.PublishRepoID, a.PublishRepo = step.Step, r.prepared.Artifact, run.PublishRepoID, d.StateTarget.Repo
			if step.Step != ChainStepImplement {
				target, err := queryChainTarget(ctx, conn, run.ID)
				if err != nil {
					return nil, err
				}
				if target != nil && target.Status == ChainArtifactCaptured {
					a.PublishPR = target.PR
				}
			}
			if step.Step == ChainStepReview {
				head, err := queryChainStateHead(ctx, conn, run.ID, job.ChainSeq-1)
				if err != nil {
					return nil, err
				}
				if head != nil {
					a.LatestHead = head.HeadSHA
				}
			}
		}
		a.Nonce = step.VerdictNonce
	}
	return r, nil
}

func claimedJob(ctx context.Context, conn *sql.Conn, jobID int64, claimToken string) (*Job, error) {
	job, err := queryJobByID(ctx, conn, jobID)
	if err != nil {
		return nil, err
	}
	if job.Status != StatusClaimed || job.ClaimedBy != claimToken {
		return nil, classifyClaimedConflict(ctx, conn, jobID, claimToken)
	}
	return job, nil
}

func writeStateEvidence(ctx context.Context, conn *sql.Conn, e statecheck.Evidence) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(raw) > statecheck.MaxEvidenceBytes {
		for i := range e.Checks {
			e.Checks[i].Observed = nil
		}
		if raw, err = json.Marshal(e); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO state_check_evidence (job_id, generation, attempt, evidence_json) VALUES (?, ?, ?, ?)
		ON CONFLICT(job_id, generation, attempt) DO UPDATE SET evidence_json = excluded.evidence_json`,
		e.JobID, e.ClaimGeneration, e.Attempt, string(raw))
	return err
}

func (s *Store) failStateTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange, r *stateRow, failReason string, results []statecheck.CheckResult, cause statecheck.Reason, now time.Time, out *StateTransition) error {
	a := r.attempt
	summary := statecheck.Summary(a.JobID, results)
	lastError := fmt.Sprintf("%s: job=%d reason=%s", failReason, a.JobID, cause)
	for _, c := range results {
		if c.Result != statecheck.ResultPass {
			lastError += fmt.Sprintf(" check=%d result=%s", c.Index, c.Result)
			break
		}
	}
	text := fmt.Sprintf("overall: FAIL\nfailure: %s\nreason: %s\n%sagent_criteria:\n%s", failReason, cause, summary, r.prepared.ResultText)
	res, err := s.failClaimedTx(ctx, conn, changes, a.JobID, a.ClaimToken, lastError, text, "", now.UTC(), nil)
	if err != nil {
		return err
	}
	out.Job, out.Cancelled = res.Job, res.CancelledChildIDs
	return nil
}

// cancelIfRunEnded converges a checked claim of a finished chain run to cancelled.
func (s *Store) cancelIfRunEnded(ctx context.Context, conn *sql.Conn, changes *[]statusChange, job *Job, now time.Time, out *StateTransition) (bool, error) {
	terminal, status, err := jobChainRunTerminal(ctx, conn, job.ID)
	if err != nil || !terminal {
		return false, err
	}
	if job.WorkspaceHoldID != "" {
		// Prepared output belongs to the finished worker for this claim.
		if _, err := loadStateRow(ctx, conn, job); err != nil {
			return false, err
		}
	}
	out.Job, err = s.cancelClaimedChainJobTx(ctx, conn, changes, job.ID, job.ClaimedBy, status, formatTime(now.UTC()))
	return true, err
}

// BeginStateAttempt leases the next attempt of a prepared claim. It returns an empty
// transition while a lease is live or the retry time has not come, and a terminal job when
// the run ended or the attempt budget is spent.
func (s *Store) BeginStateAttempt(ctx context.Context, jobID int64, claimToken string, now time.Time) (*StateTransition, error) {
	owner, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	out := &StateTransition{}
	err = s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		*out = StateTransition{}
		job, err := claimedJob(ctx, conn, jobID, claimToken)
		if err != nil {
			return err
		}
		if ended, err := s.cancelIfRunEnded(ctx, conn, changes, job, now, out); err != nil || ended {
			return err
		}
		r, err := loadStateRow(ctx, conn, job)
		if err != nil {
			return err
		}
		if r.leaseUntil > now.UnixNano() || r.nextAttemptAt > now.UnixNano() {
			return nil
		}
		a := r.attempt
		if a.Number >= statecheck.MaxAttempts {
			return s.failStateTx(ctx, conn, changes, r, statecheck.FailUnavailable, statecheck.Pending(a.Checks), statecheck.ReasonExhausted, now, out)
		}
		a.Number++
		a.Owner = owner
		lease := now.Add(statecheck.AttemptTimeout + stateLeaseGrace).UnixNano()
		if _, err := conn.ExecContext(ctx, `UPDATE state_check_runs SET attempts = ?, lease_owner = ?, lease_until = ?, next_attempt_at = ? WHERE job_id = ?`,
			a.Number, owner, lease, now.Add(statecheck.RetryDelay(a.Number)).UnixNano(), jobID); err != nil {
			return err
		}
		// Recorded now so that a timed out or crashed attempt leaves a trace.
		if err := writeStateEvidence(ctx, conn, statecheck.Evidence{
			Schema: statecheck.EvidenceSchema, JobID: jobID, RunID: a.RunID, Seq: a.Seq, ClaimGeneration: a.Generation,
			Attempt: a.Number, ObservedAt: now.UTC(), Location: "serve", Reason: statecheck.ReasonIncomplete,
			Checks: statecheck.Pending(a.Checks),
		}); err != nil {
			return err
		}
		out.Attempt = &a
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func ownedStateRow(ctx context.Context, conn *sql.Conn, job *Job, a *StateAttempt, now time.Time) (*stateRow, error) {
	r, err := loadStateRow(ctx, conn, job)
	if err != nil {
		return nil, err
	}
	if r.leaseOwner != a.Owner || r.leaseUntil < now.UnixNano() || r.attempt.Number != a.Number ||
		r.attempt.Generation != a.Generation || r.attempt.RunID != a.RunID || r.attempt.Seq != a.Seq || r.attempt.Registrant != a.Registrant ||
		r.attempt.Checks.Canonical() != a.Checks.Canonical() || r.attempt.LatestHead != a.LatestHead || r.attempt.PublishPR != a.PublishPR {
		return nil, ErrStateAttemptStale
	}
	return r, nil
}

// SaveStateTarget freezes the artifact bytes read by an attempt: later changes of the
// file are never read.
func (s *Store) SaveStateTarget(ctx context.Context, a *StateAttempt, t statecheck.Target, now time.Time) error {
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		job, err := claimedJob(ctx, conn, a.JobID, a.ClaimToken)
		if err != nil {
			return err
		}
		if _, err := ownedStateRow(ctx, conn, job, a, now); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `UPDATE state_check_runs SET target_json = ? WHERE job_id = ? AND target_json = ''`, string(raw), a.JobID)
		return err
	})
}

// FinishStateAttempt records an attempt and, in the same transaction, completes or fails
// the job with its artifacts and successor changes.
func (s *Store) FinishStateAttempt(ctx context.Context, a *StateAttempt, o StateOutcome, now time.Time) (*StateTransition, error) {
	out := &StateTransition{}
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		*out = StateTransition{}
		job, err := claimedJob(ctx, conn, a.JobID, a.ClaimToken)
		if err != nil {
			return err
		}
		if ended, err := s.cancelIfRunEnded(ctx, conn, changes, job, now, out); err != nil || ended {
			return err
		}
		r, err := ownedStateRow(ctx, conn, job, a, now)
		if err != nil {
			return err
		}
		e := o.Evidence
		e.Schema, e.JobID, e.RunID, e.Seq = statecheck.EvidenceSchema, a.JobID, a.RunID, a.Seq
		e.ClaimGeneration, e.Attempt, e.Location, e.ObservedAt = a.Generation, a.Number, "serve", now.UTC()
		if err := writeStateEvidence(ctx, conn, e); err != nil {
			return err
		}
		if o.Retry {
			if a.Number >= statecheck.MaxAttempts {
				return s.failStateTx(ctx, conn, changes, r, statecheck.FailUnavailable, e.Checks, e.Reason, now, out)
			}
			delay := max(statecheck.RetryDelay(a.Number), o.RetryAfter)
			_, err := conn.ExecContext(ctx, `UPDATE state_check_runs SET lease_owner = '', lease_until = 0, next_attempt_at = ? WHERE job_id = ?`,
				now.Add(delay).UnixNano(), a.JobID)
			return err
		}
		if o.FailReason != "" {
			return s.failStateTx(ctx, conn, changes, r, o.FailReason, e.Checks, e.Reason, now, out)
		}
		// A pass needs one passing result per declared check, never fewer.
		if len(e.Checks) != len(a.Checks) || statecheck.Judge(e.Checks).Reason != statecheck.ReasonOK ||
			(r.attempt.NeedTarget && r.attempt.Target == nil) || (r.attempt.V2 && !r.attempt.ValidV2Artifact()) {
			return fmt.Errorf("%w: state evaluation is not a pass", ErrInvalidInput)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE state_check_runs SET passed = 1, lease_owner = '', lease_until = 0 WHERE job_id = ?`, a.JobID); err != nil {
			return err
		}
		text := r.prepared.ResultText + "\n" + statecheck.Summary(a.JobID, e.Checks)
		var done CompleteResult
		err = s.completeTx(ctx, conn, changes, a.JobID, a.ClaimToken, text, func(conn *sql.Conn) error {
			if r.attempt.NeedTarget {
				t := r.attempt.Target
				if _, err := conn.ExecContext(ctx, `INSERT INTO chain_state_targets (run_id, seq, job_id, pr, head_sha, raw_sha256) VALUES (?, ?, ?, ?, ?, ?)`,
					a.RunID, a.Seq, a.JobID, t.PR, t.HeadSHA, t.RawSHA256); err != nil {
					return err
				}
			}
			art := r.prepared.Artifact
			if r.attempt.V2 && r.attempt.Step != ChainStepReview {
				if err := insertChainStateHead(ctx, conn, a.RunID, a.Seq, a.JobID, r.attempt.Step, art.HeadSHA, art.RawSHA256, now); err != nil {
					return err
				}
				if r.attempt.Step == ChainStepFix {
					art = nil
				}
			}
			return insertEvidenceTx(ctx, conn, a.JobID, art, r.prepared.Reports, nil)
		}, &done)
		if err != nil {
			return err
		}
		out.Job, out.Promoted = done.Job, done.PromotedChildIDs
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListStateEvidence returns every recorded attempt of a job, oldest first.
func (s *Store) ListStateEvidence(ctx context.Context, jobID int64) ([]json.RawMessage, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT evidence_json FROM state_check_evidence WHERE job_id = ? ORDER BY generation, attempt`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(raw))
	}
	return out, rows.Err()
}

func init() {
	registerInspectColumns("chain_state_heads", map[string]string{
		"default": "run_id seq job_id source head_sha raw_sha256 recorded_at",
	})
	registerInspectColumns("job_state_checks", map[string]string{
		"default": "job_id",
		"parsed":  "checks_json",
		"never":   "registrant",
	})
	registerInspectColumns("state_check_runs", map[string]string{
		"default": "job_id generation attempts next_attempt_at passed",
		"match":   "claim_token lease_owner",
		"never":   "prepared_json target_json lease_until",
	})
	registerInspectColumns("state_check_evidence", map[string]string{
		"default": "job_id generation attempt",
		"parsed":  "evidence_json",
	})
	registerInspectColumns("chain_state_targets", map[string]string{
		"default": "run_id seq job_id pr head_sha raw_sha256",
	})
}
