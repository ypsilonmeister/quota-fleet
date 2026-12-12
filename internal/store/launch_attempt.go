package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Values of LaunchAttempt.Outcome.
const (
	AttemptOutcomeExited          = "exited"
	AttemptOutcomeInterrupted     = "interrupted"
	AttemptOutcomeRevoked         = "revoked"
	AttemptOutcomeOperatorStopped = "operator_stopped"
)

// Values of LaunchAttempt.SessionPolicy.
const (
	SessionPolicyReviewerFreshOnly = "reviewer_fresh_only"
	// SessionPolicyEndpointMismatch: the stored session belongs to another execution target,
	// so the attempt starts fresh.
	SessionPolicyEndpointMismatch = "endpoint_mismatch"
	// SessionPolicyAccountUnverifiable: an account is recorded for the session but the
	// invocation has no fresh fallback to switch to on a mismatch.
	SessionPolicyAccountUnverifiable = "account_unverifiable"
	// SessionPolicyAccountMismatch: run.sh found another account than the session's and
	// started fresh instead of resuming.
	SessionPolicyAccountMismatch = "account_mismatch"
)

// LaunchAttemptInput is what the launcher plans for one attempt (Issue #177). BeginLaunch
// writes it in the transaction that records the launch intent. A zero Nonce records nothing.
type LaunchAttemptInput struct {
	Nonce           string
	AttemptDir      string
	Fenced          bool
	PlannedMode     string // fresh | resume
	PlannedModel    string
	Pinned          bool
	FallbackModel   string
	FallbackPinned  bool
	ResumeSessionID string
	SessionPolicy   string
	CaptureMethod   string
	CaptureTarget   string
	BindingJSON     string
	EndpointFP      string
	// ExpectedAccount is the account fingerprint run.sh compares before it resumes (empty:
	// no comparison).
	ExpectedAccount string
}

// LaunchAttempt is one row of launch_attempts.
type LaunchAttempt struct {
	LaunchAttemptInput
	JobID        int64
	CreatedAt    time.Time
	AccountFP    string
	ObservedMode string
	SessionID    string
	RejectedLog  bool
	Outcome      string
	RevokeError  string
}

// LaunchAttemptResult is what the Shepherd or reconciler learned about an attempt. Empty
// fields are left unchanged.
type LaunchAttemptResult struct {
	Nonce        string
	ObservedMode string
	SessionID    string
	RejectedLog  bool
	Outcome      string
	// AccountFP is the fingerprint run.sh recorded; SessionPolicy, when set, replaces the
	// planned policy (account_mismatch is only known after the run).
	AccountFP     string
	SessionPolicy string
}

func insertLaunchAttempt(ctx context.Context, conn *sql.Conn, jobID int64, in LaunchAttemptInput, now time.Time) error {
	if in.Nonce == "" {
		return nil
	}
	mode := in.PlannedMode
	if mode == "" {
		mode = "fresh"
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO launch_attempts(job_id, nonce, created_at, planned_mode, planned_model, pinned,
		fallback_model, fallback_pinned, resume_session_id, session_policy, capture_method, capture_target,
		binding_json, endpoint_fp, attempt_dir, fenced, expected_account) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(job_id, nonce) DO NOTHING`,
		jobID, in.Nonce, formatTime(now), mode, in.PlannedModel, in.Pinned, in.FallbackModel, in.FallbackPinned,
		in.ResumeSessionID, in.SessionPolicy, in.CaptureMethod, in.CaptureTarget, in.BindingJSON, in.EndpointFP,
		in.AttemptDir, in.Fenced, in.ExpectedAccount)
	return err
}

func updateLaunchAttempt(ctx context.Context, conn *sql.Conn, jobID int64, r LaunchAttemptResult) error {
	if r.Nonce == "" {
		return nil
	}
	_, err := conn.ExecContext(ctx, `UPDATE launch_attempts SET
		observed_mode = CASE WHEN ? <> '' THEN ? ELSE observed_mode END,
		session_id = CASE WHEN ? <> '' THEN ? ELSE session_id END,
		rejected_log = CASE WHEN ? THEN 1 ELSE rejected_log END,
		outcome = CASE WHEN ? <> '' THEN ? ELSE outcome END,
		account_fp = CASE WHEN ? <> '' THEN ? ELSE account_fp END,
		session_policy = CASE WHEN ? <> '' THEN ? ELSE session_policy END
		WHERE job_id = ? AND nonce = ?`,
		r.ObservedMode, r.ObservedMode, r.SessionID, r.SessionID, r.RejectedLog, r.Outcome, r.Outcome,
		r.AccountFP, r.AccountFP, r.SessionPolicy, r.SessionPolicy, jobID, r.Nonce)
	return err
}

const launchAttemptColumns = `job_id, nonce, created_at, planned_mode, planned_model, pinned, fallback_model, fallback_pinned,
	resume_session_id, session_policy, capture_method, capture_target, binding_json, endpoint_fp, account_fp, expected_account, attempt_dir,
	fenced, observed_mode, session_id, rejected_log, outcome, revoke_error`

func scanLaunchAttempt(row interface{ Scan(...any) error }) (*LaunchAttempt, error) {
	var a LaunchAttempt
	var created string
	if err := row.Scan(&a.JobID, &a.Nonce, &created, &a.PlannedMode, &a.PlannedModel, &a.Pinned, &a.FallbackModel,
		&a.FallbackPinned, &a.ResumeSessionID, &a.SessionPolicy, &a.CaptureMethod, &a.CaptureTarget, &a.BindingJSON,
		&a.EndpointFP, &a.AccountFP, &a.ExpectedAccount, &a.AttemptDir, &a.Fenced, &a.ObservedMode, &a.SessionID, &a.RejectedLog,
		&a.Outcome, &a.RevokeError); err != nil {
		return nil, err
	}
	a.CreatedAt, _ = parseTime(created)
	return &a, nil
}

// LaunchAttempt returns the attempt row of (jobID, nonce), or ErrNotFound.
func (s *Store) LaunchAttempt(ctx context.Context, jobID int64, nonce string) (*LaunchAttempt, error) {
	a, err := scanLaunchAttempt(s.readDB.QueryRowContext(ctx,
		`SELECT `+launchAttemptColumns+` FROM launch_attempts WHERE job_id = ? AND nonce = ?`, jobID, nonce))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

// LatestLaunchAttempt returns the newest attempt row of the job, or ErrNotFound.
func (s *Store) LatestLaunchAttempt(ctx context.Context, jobID int64) (*LaunchAttempt, error) {
	a, err := scanLaunchAttempt(s.readDB.QueryRowContext(ctx,
		`SELECT `+launchAttemptColumns+` FROM launch_attempts WHERE job_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

// LastLaunchNonce returns the nonce of the newest attempt of the job, or "".
func (s *Store) LastLaunchNonce(ctx context.Context, jobID int64) string {
	var nonce string
	_ = s.readDB.QueryRowContext(ctx, `SELECT nonce FROM launch_attempts WHERE job_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, jobID).Scan(&nonce)
	return nonce
}

// OperatorStoppedNonces lists the attempts of the job an operator declared stopped.
func (s *Store) OperatorStoppedNonces(ctx context.Context, jobID int64) ([]string, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT nonce FROM launch_attempts WHERE job_id = ? AND outcome = ? ORDER BY created_at`,
		jobID, AttemptOutcomeOperatorStopped)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// RecordLaunchRevokeError remembers why the last revoke of an attempt failed (shown by
// job explain as launch_unconfirmed). An empty reason clears it.
func (s *Store) RecordLaunchRevokeError(ctx context.Context, jobID int64, nonce, reason string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE launch_attempts SET revoke_error = ? WHERE job_id = ? AND nonce = ?`, reason, jobID, nonce)
		return err
	})
}

// ClaimNonce is the launch nonce of a claim: a digest of the claim token, unique per claim,
// that names the attempt without writing the token itself.
func ClaimNonce(claimedBy string) string {
	digest := sha256.Sum256([]byte(claimedBy))
	return fmt.Sprintf("%x", digest[:16])
}
