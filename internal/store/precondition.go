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

// Persistence of launch preconditions (docs/28, Issue #117).

const preconditionSchemaSQL = `
CREATE TABLE IF NOT EXISTS job_preconditions (
    job_id INTEGER PRIMARY KEY REFERENCES jobs(id),
    checks_json TEXT NOT NULL,
    registrant TEXT NOT NULL,
    uses_github INTEGER NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending',
    claim_token TEXT NOT NULL DEFAULT '',
    code TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 0,
    failures INTEGER NOT NULL DEFAULT 0,
    observed_at INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    waiting_since INTEGER NOT NULL DEFAULT 0,
    waiting_generation INTEGER NOT NULL DEFAULT 0,
    checking_since INTEGER NOT NULL DEFAULT 0,
    reported_key TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS job_precondition_evidence (
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    generation INTEGER NOT NULL,
    evidence_json TEXT NOT NULL,
    PRIMARY KEY (job_id, generation)
);
`

// Saved states of job_preconditions.
const (
	PreconditionPending = "pending"
	PreconditionWaiting = "waiting"
	PreconditionPassed  = "passed"
	PreconditionStale   = "stale"
)

// phaseChecking is the host_gate_attempts phase of a claim whose preconditions are being
// evaluated: its preparation commands have ended and its CLI has not been started.
const phaseChecking = "checking"

const (
	maxPreconditionEvidence      = 20
	maxPreconditionEvidenceBytes = 16 << 10
)

// ErrPreconditionRequired rejects a launch without a fresh pass of the claim.
var ErrPreconditionRequired = fmt.Errorf("%w: job has preconditions without a current pass", ErrConflict)

// ErrPreconditionRequiresLauncher rejects the claim of an external worker.
var ErrPreconditionRequiresLauncher = fmt.Errorf("%w: job has preconditions and only the launcher can start it", ErrConflict)

// JobPreconditions is the declaration of a job and its latest evaluation. The times are
// Unix seconds, zero when unset.
type JobPreconditions struct {
	JobID             int64
	Checks            statecheck.Preconditions
	Registrant        string
	UsesGitHub        bool
	State             string
	ClaimToken        string
	Code              string
	Reason            statecheck.Reason
	Generation        int
	Failures          int
	ObservedAt        int64
	NextAttemptAt     int64
	WaitingSince      int64
	WaitingGeneration int
	CheckingSince     int64
}

// PreconditionOutcome is the result of one evaluation. Result is statecheck.ResultPass,
// ResultMismatch or ResultUnavailable.
type PreconditionOutcome struct {
	Result string
	// Code and Check (1-based) describe a mismatch.
	Code       string
	Check      int
	Reason     statecheck.Reason
	RetryAfter time.Duration
	// AppWide delays the other queued jobs that need GitHub.
	AppWide bool
	Checks  []statecheck.PreconditionResult
}

// PreconditionReport is a notification not sent yet.
type PreconditionReport struct {
	Key    string
	Kind   string
	JobID  int64
	Title  string
	Code   string
	Reason statecheck.Reason
}

func (s *Store) preconditionNow() time.Time {
	if s.clock != nil {
		return s.clock().UTC()
	}
	return time.Now().UTC()
}

// SetPreconditionClockForTest replaces the clock of precondition times.
func (s *Store) SetPreconditionClockForTest(now func() time.Time) { s.clock = now }

func queryJobPreconditions(ctx context.Context, q queryRower, jobID int64) (*JobPreconditions, error) {
	p := &JobPreconditions{JobID: jobID}
	var raw, reason string
	err := q.QueryRowContext(ctx, `SELECT checks_json, registrant, uses_github, state, claim_token, code, reason,
		generation, failures, observed_at, next_attempt_at, waiting_since, waiting_generation, checking_since
		FROM job_preconditions WHERE job_id = ?`, jobID).
		Scan(&raw, &p.Registrant, &p.UsesGitHub, &p.State, &p.ClaimToken, &p.Code, &reason,
			&p.Generation, &p.Failures, &p.ObservedAt, &p.NextAttemptAt, &p.WaitingSince, &p.WaitingGeneration, &p.CheckingSince)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.Reason = statecheck.Reason(reason)
	if p.Checks, err = statecheck.ParsePreconditions([]byte(raw)); err != nil {
		return nil, fmt.Errorf("stored preconditions of job %d: %w", jobID, err)
	}
	return p, nil
}

// GetJobPreconditions returns the job's preconditions, or nil when it has none.
func (s *Store) GetJobPreconditions(ctx context.Context, jobID int64) (*JobPreconditions, error) {
	return queryJobPreconditions(ctx, s.readDB, jobID)
}

func hasJobPreconditions(ctx context.Context, q queryRower, jobID int64) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_preconditions WHERE job_id = ?)`, jobID).Scan(&ok)
	return ok, err
}

// MatchPreconditions is the idempotency rule for a resend, as MatchStateChecks.
func MatchPreconditions(existing statecheck.Preconditions, registrant string, p CreateJobParams) error {
	if len(existing) == 0 && len(p.Preconditions) == 0 {
		return nil
	}
	if existing.Canonical() != p.Preconditions.Canonical() || registrant != p.PreconditionBy {
		return fmt.Errorf("%w: request_id %s is registered with different preconditions or registrant", ErrConflict, p.RequestID)
	}
	return nil
}

func matchJobPreconditions(ctx context.Context, q queryRower, jobID int64, p CreateJobParams) error {
	cur, err := queryJobPreconditions(ctx, q, jobID)
	if err != nil {
		return err
	}
	if cur == nil {
		cur = &JobPreconditions{}
	}
	return MatchPreconditions(cur.Checks, cur.Registrant, p)
}

func insertJobPreconditions(ctx context.Context, conn *sql.Conn, jobID int64, p CreateJobParams) error {
	if len(p.Preconditions) == 0 {
		return nil
	}
	raw := p.Preconditions.Canonical()
	saved, err := statecheck.ParsePreconditions([]byte(raw))
	if err != nil || saved.HasRefs() || p.PreconditionBy == "" {
		return fmt.Errorf("%w: preconditions require literal conditions and a named registrant", ErrInvalidInput)
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO job_preconditions (job_id, checks_json, registrant, uses_github) VALUES (?, ?, ?, ?)`,
		jobID, raw, p.PreconditionBy, saved.UsesGitHub())
	return err
}

// LaunchMayHaveStarted reports whether an earlier attempt of the job may have run its CLI.
func (s *Store) LaunchMayHaveStarted(ctx context.Context, jobID int64) (bool, error) {
	var ok bool
	err := s.readDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM launch_attempts WHERE job_id = ? AND outcome <> ?)`,
		jobID, AttemptOutcomeRevoked).Scan(&ok)
	return ok, err
}

func requirePhase(ctx context.Context, conn *sql.Conn, job *Job, phase string) error {
	if err := verifyHostClaim(ctx, conn, job); err != nil {
		return err
	}
	cur, err := readHostAttempt(ctx, conn, job)
	if err != nil {
		return err
	}
	if cur.phase != phase {
		return ErrConflict
	}
	return nil
}

// CheckingSince reports when the job's current claim began evaluating, if it still is.
func (s *Store) CheckingSince(ctx context.Context, job *Job) (time.Time, bool, error) {
	var since int64
	err := s.readDB.QueryRowContext(ctx, `SELECT p.checking_since FROM job_preconditions p
		JOIN host_gate_attempts a ON a.job_id = p.job_id
		WHERE p.job_id = ? AND a.token = ? AND a.phase = ?`, job.ID, job.ClaimedBy, phaseChecking).Scan(&since)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return time.Unix(since, 0), err == nil, err
}

// BeginPreconditions moves the claim from preparing to checking.
func (s *Store) BeginPreconditions(ctx context.Context, job *Job) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := requirePhase(ctx, conn, job, "preparing"); err != nil {
			return err
		}
		if err := setHostAttempt(ctx, conn, job.ID, job.ClaimedBy, phaseChecking, false); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE job_preconditions SET checking_since = ? WHERE job_id = ?`,
			s.preconditionNow().Unix(), job.ID)
		return err
	})
}

// FinishPreconditions records one evaluation of a checking claim in one transaction. A
// pass keeps the claim; a mismatch or a finished run cancels the job; an unavailable
// observation puts it back to queued. ErrConflict means the claim moved on and nothing
// was written.
func (s *Store) FinishPreconditions(ctx context.Context, job *Job, o PreconditionOutcome) (*Job, error) {
	var out *Job
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		if err := requirePhase(ctx, conn, job, phaseChecking); err != nil {
			return err
		}
		return s.finishPreconditionsTx(ctx, conn, changes, job, o, &out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// AbandonPreconditions takes back a claim whose evaluation never finished.
func (s *Store) AbandonPreconditions(ctx context.Context, job *Job) (*Job, error) {
	return s.FinishPreconditions(ctx, job, PreconditionOutcome{
		Result: statecheck.ResultUnavailable, Reason: statecheck.ReasonCheckInterrupted})
}

// cancelUnlaunchedTx cancels a checking claim of a finished run: no CLI ran, so the
// workspace is released and no usage interval is kept.
func (s *Store) cancelUnlaunchedTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange, job *Job, runStatus ChainRunStatus, nowStr string) (*Job, error) {
	out, err := s.cancelClaimedChainJobTx(ctx, conn, changes, job.ID, job.ClaimedBy, runStatus, nowStr)
	if err != nil {
		return nil, err
	}
	return out, clearUnlaunchedUsage(ctx, conn, job.ID, ClaimNonce(job.ClaimedBy))
}

// clearUnlaunchedUsage drops what was recorded for a claim whose CLI never started. Only that
// claim's interval goes: earlier attempts of the job did consume the pool.
func clearUnlaunchedUsage(ctx context.Context, conn *sql.Conn, jobID int64, claimNonce string) error {
	if _, err := conn.ExecContext(ctx, `UPDATE jobs SET usage_start = '', usage_end = '' WHERE id = ?`, jobID); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `DELETE FROM usage_intervals WHERE job_id = ? AND claim_nonce = ?`, jobID, claimNonce)
	return err
}

func (s *Store) finishPreconditionsTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange, job *Job, o PreconditionOutcome, out **Job) error {
	now := s.preconditionNow()
	nowStr := formatTime(now)
	if terminal, runStatus, err := jobChainRunTerminal(ctx, conn, job.ID); err != nil {
		return err
	} else if terminal {
		*out, err = s.cancelUnlaunchedTx(ctx, conn, changes, job, runStatus, nowStr)
		return err
	}
	p, err := queryJobPreconditions(ctx, conn, job.ID)
	if err != nil {
		return err
	}
	if p == nil {
		return ErrConflict
	}
	generation := p.Generation + 1

	switch o.Result {
	case statecheck.ResultPass:
		_, err = conn.ExecContext(ctx, `UPDATE job_preconditions SET state = ?, claim_token = ?, code = '', reason = '',
			generation = ?, failures = 0, observed_at = ?, next_attempt_at = 0, waiting_since = 0,
			waiting_generation = 0 WHERE job_id = ?`,
			PreconditionPassed, job.ClaimedBy, generation, now.Unix(), job.ID)
	case statecheck.ResultMismatch:
		if _, err = conn.ExecContext(ctx, `UPDATE job_preconditions SET state = ?, claim_token = ?, code = ?, reason = ?,
			generation = ?, failures = 0, observed_at = ?, next_attempt_at = 0, waiting_since = 0,
			waiting_generation = 0 WHERE job_id = ?`,
			PreconditionStale, job.ClaimedBy, o.Code, string(o.Reason), generation, now.Unix(), job.ID); err != nil {
			return err
		}
		lastError := fmt.Sprintf("%s: job=%d check=%d reason=%s", o.Code, job.ID, o.Check, o.Reason)
		if _, err = s.cancelClaimedTx(ctx, conn, changes, job.ID, job.ClaimedBy, lastError); err != nil {
			return err
		}
		err = clearUnlaunchedUsage(ctx, conn, job.ID, ClaimNonce(job.ClaimedBy))
	case statecheck.ResultUnavailable:
		err = s.waitPreconditionsTx(ctx, conn, changes, job, p, o, generation, now)
	default:
		return ErrInvalidInput
	}
	if err != nil {
		return err
	}
	if err := insertPreconditionEvidence(ctx, conn, statecheck.PreconditionEvidence{
		Schema: statecheck.PreconditionEvidenceSchema, JobID: job.ID, Generation: generation,
		ObservedAt: now, Reason: outcomeReason(o), Checks: o.Checks,
	}); err != nil {
		return err
	}
	*out, err = queryJobByID(ctx, conn, job.ID)
	return err
}

func outcomeReason(o PreconditionOutcome) statecheck.Reason {
	if o.Result == statecheck.ResultPass {
		return statecheck.ReasonOK
	}
	return o.Reason
}

func (s *Store) waitPreconditionsTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange, job *Job,
	p *JobPreconditions, o PreconditionOutcome, generation int, now time.Time) error {
	failures := p.Failures + 1
	next := now.Add(statecheck.PreconditionDelay(o.Reason, failures, o.RetryAfter)).Unix()
	since, sinceGeneration := p.WaitingSince, p.WaitingGeneration
	if since == 0 {
		since, sinceGeneration = now.Unix(), generation
	}
	if _, err := conn.ExecContext(ctx, `UPDATE job_preconditions SET state = ?, claim_token = ?, code = '', reason = ?,
		generation = ?, failures = ?, observed_at = ?, next_attempt_at = ?, waiting_since = ?,
		waiting_generation = ? WHERE job_id = ?`,
		PreconditionWaiting, job.ClaimedBy, string(o.Reason), generation, failures, now.Unix(), next,
		since, sinceGeneration, job.ID); err != nil {
		return err
	}
	if o.AppWide {
		delay := statecheck.PreconditionAppBackoff
		if o.Reason == statecheck.ReasonRateLimited && o.RetryAfter > 0 {
			delay = o.RetryAfter
		}
		until := now.Add(delay).Unix()
		if _, err := conn.ExecContext(ctx, `UPDATE job_preconditions SET next_attempt_at = ?
			WHERE job_id <> ? AND uses_github = 1 AND next_attempt_at < ?
			AND job_id IN (SELECT id FROM jobs WHERE status = 'queued')`, until, job.ID, until); err != nil {
			return err
		}
	}
	nowStr := formatTime(now)
	res, err := conn.ExecContext(ctx, `UPDATE jobs SET status = 'queued', claimed_by = '', claimed_at = NULL,
		completed_at = NULL, launched_model = '',
		attempts = max(attempts - 1, 0), updated_at = ?
		WHERE id = ? AND status = 'claimed' AND claimed_by = ?`, nowStr, job.ID, job.ClaimedBy)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrConflict)
	}
	if err := clearUnlaunchedUsage(ctx, conn, job.ID, ClaimNonce(job.ClaimedBy)); err != nil {
		return err
	}
	if err := s.releaseWorkspaceTx(ctx, conn, job.ID, job.ClaimedBy, nowStr); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM leases WHERE job_id = ?`, job.ID); err != nil {
		return err
	}
	if err := s.insertOutboxTx(ctx, conn, job.ID, "reset", "queued", nowStr); err != nil {
		return err
	}
	*changes = append(*changes, statusChange{jobID: job.ID, prev: StatusClaimed, next: StatusQueued})
	return nil
}

func insertPreconditionEvidence(ctx context.Context, conn *sql.Conn, e statecheck.PreconditionEvidence) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(raw) > maxPreconditionEvidenceBytes {
		for i := range e.Checks {
			e.Checks[i].Observed = nil
		}
		if raw, err = json.Marshal(e); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO job_precondition_evidence (job_id, generation, evidence_json) VALUES (?, ?, ?)`,
		e.JobID, e.Generation, string(raw)); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `DELETE FROM job_precondition_evidence WHERE job_id = ? AND generation <= ?`,
		e.JobID, e.Generation-maxPreconditionEvidence)
	return err
}

// ListPreconditionEvidence returns the saved evaluations of a job, oldest first.
func (s *Store) ListPreconditionEvidence(ctx context.Context, jobID int64) ([]json.RawMessage, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT evidence_json FROM job_precondition_evidence WHERE job_id = ? ORDER BY generation`, jobID)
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

// NextPreconditionAttempt returns the earliest next evaluation of a queued job later
// than after, or zero.
func (s *Store) NextPreconditionAttempt(ctx context.Context, after time.Time) (time.Time, error) {
	var next sql.NullInt64
	err := s.readDB.QueryRowContext(ctx, `SELECT min(p.next_attempt_at) FROM job_preconditions p
		JOIN jobs j ON j.id = p.job_id WHERE j.status = 'queued' AND p.next_attempt_at > ?`, after.Unix()).Scan(&next)
	if err != nil || !next.Valid {
		return time.Time{}, err
	}
	return time.Unix(next.Int64, 0).UTC(), nil
}

// PendingPreconditionReports lists the notifications due at now: a stale job outside a
// chain (a run reports its own stop), and a job that keeps waiting: at once for a
// permanent reason, after an hour for a transient one.
func (s *Store) PendingPreconditionReports(ctx context.Context, now time.Time) ([]PreconditionReport, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT p.job_id, j.title, p.state, p.code, p.reason, p.generation,
		p.waiting_generation, p.waiting_since, p.reported_key
		FROM job_preconditions p JOIN jobs j ON j.id = p.job_id
		WHERE (p.state = 'stale' AND j.status = 'cancelled' AND coalesce(j.chain_run_id, '') = '')
		   OR (p.state = 'waiting' AND j.status IN ('queued', 'claimed'))
		ORDER BY p.job_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PreconditionReport
	for rows.Next() {
		var r PreconditionReport
		var state, reason, reported string
		var generation, waitingGeneration int
		var since int64
		if err := rows.Scan(&r.JobID, &r.Title, &state, &r.Code, &reason, &generation, &waitingGeneration, &since, &reported); err != nil {
			return nil, err
		}
		r.Reason = statecheck.Reason(reason)
		if state == PreconditionStale {
			r.Kind, r.Key = "precondition_stale", fmt.Sprintf("precondition-stale:%d:%d", r.JobID, generation)
		} else {
			if r.Reason.Retryable() && now.Sub(time.Unix(since, 0)) < time.Hour {
				continue
			}
			r.Kind, r.Key = "precondition_blocked", fmt.Sprintf("precondition-blocked:%d:%d", r.JobID, waitingGeneration)
		}
		if r.Key != reported {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

// MarkPreconditionReported records a sent notification.
func (s *Store) MarkPreconditionReported(ctx context.Context, jobID int64, key string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE job_preconditions SET reported_key = ? WHERE job_id = ?`, key, jobID)
		return err
	})
}

// resetPreconditionsTx makes a requeued job evaluate again. generation keeps growing so
// evidence and notification keys stay unique.
func resetPreconditionsTx(ctx context.Context, conn *sql.Conn, jobID int64) error {
	_, err := conn.ExecContext(ctx, `UPDATE job_preconditions SET state = 'pending', claim_token = '', code = '',
		reason = '', failures = 0, observed_at = 0, next_attempt_at = 0, waiting_since = 0,
		waiting_generation = 0, checking_since = 0, reported_key = '' WHERE job_id = ?`, jobID)
	return err
}

// storedPreconditionDefinition is the part of definition_json the Store checks itself.
type storedPreconditionDefinition struct {
	Steps map[string]struct {
		Preconditions statecheck.Preconditions `json:"preconditions"`
	} `json:"steps"`
}

func decodePreconditionDefinition(raw string) (storedPreconditionDefinition, error) {
	var d storedPreconditionDefinition
	if !strings.Contains(raw, `"preconditions"`) {
		return d, nil
	}
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return d, fmt.Errorf("decode preconditions of chain definition: %w", err)
	}
	return d, nil
}

// verifyStepPreconditions re-derives the next step's conditions from the saved artifacts
// inside the commit transaction and requires the planned payload to match.
func verifyStepPreconditions(snap *ChainSnapshot, step string, p CreateJobParams) error {
	d, err := decodePreconditionDefinition(snap.Run.DefinitionJSON)
	if err != nil {
		return err
	}
	declared := d.Steps[step].Preconditions
	if len(declared) == 0 && len(p.Preconditions) == 0 {
		return nil
	}
	var v statecheck.Values
	if snap.Run.DefinitionVersion == 2 {
		if snap.Target != nil {
			v.PR = snap.Target.PR
		}
		if snap.StateHead != nil && step == ChainStepReview {
			v.LatestHead = snap.StateHead.HeadSHA
		}
	} else if snap.StateTarget != nil {
		v.PR = snap.StateTarget.PR
	}
	if a := snap.Artifact; a != nil && a.Status == ChainArtifactCaptured &&
		((step == ChainStepFix && a.EffectiveVerdict() == ChainBranchChangesNeeded) ||
			(step == ChainStepPublish && a.Verdict == ChainBranchOKToMerge)) {
		v.ReviewedCommit = a.ReviewedCommit
	}
	want := declared.Resolve(v)
	if want.HasRefs() || want.Canonical() != p.Preconditions.Canonical() || p.PreconditionBy != snap.Run.Owner {
		return fmt.Errorf("%w: planned preconditions differ from the saved artifacts", ErrConflict)
	}
	return nil
}

func init() {
	registerInspectColumns("job_preconditions", map[string]string{
		"never": "job_id checks_json registrant uses_github state claim_token code reason generation failures observed_at next_attempt_at waiting_since waiting_generation checking_since reported_key",
	})
	registerInspectColumns("job_precondition_evidence", map[string]string{
		"never": "job_id generation evidence_json",
	})
}
