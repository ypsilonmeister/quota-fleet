package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

type hostAttempt struct {
	phase   string
	tracked bool
}

type hostGateRowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readHostAttempt(ctx context.Context, db hostGateRowReader, job *Job) (hostAttempt, error) {
	var a hostAttempt
	err := db.QueryRowContext(ctx, `SELECT phase, tracked FROM host_gate_attempts WHERE job_id=? AND token=?`,
		job.ID, job.ClaimedBy).Scan(&a.phase, &a.tracked)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return a, err
}

func setHostAttempt(ctx context.Context, conn *sql.Conn, jobID int64, token, phase string, tracked bool) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO host_gate_attempts(job_id, token, phase, tracked) VALUES (?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET token=excluded.token, phase=excluded.phase, tracked=excluded.tracked,
		reconciled_epoch=0, unknown=0`, jobID, token, phase, tracked)
	return err
}

// BeginLaunch records the launch intent of job's claim and, in the same transaction, the
// planned attempt (Issue #177). A fenced attempt (the launcher implements the launch
// fencing of docs/22) is always tracked, so its intent is never reset on a guess.
func (s *Store) BeginLaunch(ctx context.Context, job *Job, attempt LaunchAttemptInput) error {
	tracked := attempt.Fenced || s.protectLaunch() || job.WorkspaceHoldID != ""
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		if err := verifyHostClaim(ctx, conn, job); err != nil {
			return err
		}
		if err := verifyLaunchWorkspace(ctx, conn, job); err != nil {
			return err
		}
		pre, err := queryJobPreconditions(ctx, conn, job.ID)
		if err != nil {
			return err
		}
		prev, err := readHostAttempt(ctx, conn, job)
		if err != nil {
			return err
		}
		if terminal, status, err := jobChainRunTerminal(ctx, conn, job.ID); err != nil {
			return err
		} else if terminal {
			if pre != nil && prev.phase == phaseChecking {
				_, err := s.cancelUnlaunchedTx(ctx, conn, changes, job, status, formatTime(time.Now()))
				return err
			}
			if job.WorkspaceHoldID != "" {
				return ErrConflict
			}
			_, err := s.cancelClaimedChainJobTx(ctx, conn, changes, job.ID, job.ClaimedBy, status, formatTime(time.Now()))
			return err
		}
		switch {
		case pre == nil:
			if prev.phase != "" && prev.phase != "preparing" {
				return ErrConflict
			}
		case prev.phase == "preparing":
			return ErrPreconditionRequired
		case prev.phase != phaseChecking:
			return ErrConflict
		case pre.State != PreconditionPassed || pre.ClaimToken != job.ClaimedBy ||
			s.preconditionNow().Unix()-pre.ObservedAt > int64(statecheck.PreconditionPassTTL/time.Second):
			return ErrPreconditionRequired
		}
		if _, err := conn.ExecContext(ctx, `UPDATE jobs SET launched_model = '' WHERE id = ? AND status = 'claimed' AND claimed_by = ?`,
			job.ID, job.ClaimedBy); err != nil {
			return err
		}
		if err := insertLaunchAttempt(ctx, conn, job.ID, attempt, time.Now().UTC()); err != nil {
			return err
		}
		return setHostAttempt(ctx, conn, job.ID, job.ClaimedBy, "intent", tracked)
	})
	if err != nil {
		return err
	}
	// A terminal run may have cancelled the claim in the transaction.
	current, err := s.GetJob(ctx, job.ID)
	if err != nil {
		return err
	}
	if current.Status != StatusClaimed || current.ClaimedBy != job.ClaimedBy {
		return ErrConflict
	}
	job.LaunchTracked = tracked
	job.LaunchedModel = ""
	return nil
}

// RecordLaunchedModel records the model explicitly pinned on the launch command line
// for a claimed job, so subsequent review lineage checks rely on launch-time evidence
// rather than re-reading the current configuration (Issue #61).
func (s *Store) RecordLaunchedModel(ctx context.Context, job *Job, model string) error {
	if job == nil {
		return ErrInvalidInput
	}
	model = strings.TrimSpace(model)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := verifyHostClaim(ctx, conn, job); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE jobs SET launched_model = ? WHERE id = ? AND status = 'claimed' AND claimed_by = ?`,
			model, job.ID, job.ClaimedBy)
		return err
	})
}

func verifyHostClaim(ctx context.Context, conn *sql.Conn, job *Job) error {
	var owned bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE id=? AND status='claimed' AND claimed_by=?)`,
		job.ID, job.ClaimedBy).Scan(&owned); err != nil {
		return err
	}
	if !owned {
		return classifyClaimedConflict(ctx, conn, job.ID, job.ClaimedBy)
	}
	return nil
}

func (s *Store) AcknowledgeLaunch(ctx context.Context, job *Job) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := verifyHostClaim(ctx, conn, job); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE host_gate_attempts SET phase='acknowledged', unknown=0
			WHERE job_id=? AND token=? AND phase='intent'`, job.ID, job.ClaimedBy)
		return err
	})
}

// HostStatusTarget supplies the attempt identity and recovered isolation epoch for a status observation.
// A result started before recovery cannot qualify as reconciliation after recovery.
func (s *Store) HostStatusTarget(ctx context.Context, job *Job, now time.Time) (epoch int64, phase string, err error) {
	err = s.readDB.QueryRowContext(ctx, `SELECT coalesce(a.phase,''), coalesce(a.tracked,0),
		CASE WHEN h.isolated AND h.paused_at=0 AND h.responded AND h.successes>=?
			AND h.observed_at>=? AND h.backoff_until<=? THEN h.isolation_epoch ELSE 0 END
		FROM jobs j LEFT JOIN host_gate_attempts a ON j.id=a.job_id AND j.claimed_by=a.token
		LEFT JOIN host_gate h ON h.host=j.host WHERE j.id=? AND j.status='claimed' AND j.claimed_by=?`,
		config.HostGateRecoveryThreshold, now.Add(-config.HostGateTTL).Unix(), now.Unix(), job.ID, job.ClaimedBy).Scan(&phase, &job.LaunchTracked, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrConflict
	}
	return epoch, phase, err
}

func (s *Store) RecordHostStatus(ctx context.Context, job *Job, epoch int64, running, unknown bool) error {
	if s.HostGateMode() == "" && !job.LaunchTracked {
		return nil
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := verifyHostClaim(ctx, conn, job); err != nil {
			return err
		}
		now := time.Now().UTC()
		phase := ""
		if running {
			phase = "acknowledged"
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO host_gate_attempts(job_id, token, phase, reconciled_epoch, unknown)
			VALUES (?,?,?,?,?) ON CONFLICT(job_id) DO UPDATE SET token=excluded.token,
			phase=CASE WHEN excluded.phase<>'' THEN excluded.phase WHEN token=excluded.token THEN phase ELSE '' END,
			tracked=CASE WHEN token=excluded.token THEN tracked ELSE 0 END,
			reconciled_epoch=CASE WHEN token=excluded.token AND NOT excluded.unknown
				THEN max(reconciled_epoch,excluded.reconciled_epoch) ELSE excluded.reconciled_epoch END,
			unknown=excluded.unknown`, job.ID, job.ClaimedBy, phase, epoch, unknown)
		if err != nil {
			return err
		}
		if unknown {
			_, err = conn.ExecContext(ctx, `UPDATE host_gate SET unknown=1,
				incident_at=CASE WHEN incident_at=0 THEN ? ELSE incident_at END WHERE host=?`, now.Unix(), job.Host)
			return err
		}
		return s.releaseHostIsolation(ctx, conn, job.Host, now)
	})
}

// The optional reason is one of the PrepareReason constants.
func (s *Store) RetryPreparation(ctx context.Context, job *Job, repair bool, reason ...string) (*Job, error) {
	phase := "preparing"
	opts := resetOptions{token: job.ClaimedBy, expectedPhase: &phase, prepareRetry: true, repair: repair}
	if len(reason) > 0 {
		opts.reason = reason[0]
	}
	return s.resetClaim(ctx, job.ID, opts)
}

// RetryLaunchStaging applies only when Launch confirms it did not attempt to detach.
func (s *Store) RetryLaunchStaging(ctx context.Context, job *Job) (*Job, error) {
	phase := "intent"
	return s.resetClaim(ctx, job.ID, resetOptions{token: job.ClaimedBy, expectedPhase: &phase, prepareRetry: true})
}

// ResetMissing requires the same owner and phase observed by Status. A recorded
// dead PID can resolve an intent even when its launch response was lost.
func (s *Store) ResetMissing(ctx context.Context, job *Job, phase string, pidStopped bool) (*Job, error) {
	return s.resetClaim(ctx, job.ID, resetOptions{token: job.ClaimedBy, expectedPhase: &phase, confirmedStopped: pidStopped})
}

// ResetMissingAttempt is ResetMissing that also records outcome on the attempt row of the
// claim in the same transaction (revoked: the CLI of the attempt never started).
func (s *Store) ResetMissingAttempt(ctx context.Context, job *Job, phase, outcome string) (*Job, error) {
	return s.resetClaim(ctx, job.ID, resetOptions{token: job.ClaimedBy, expectedPhase: &phase, confirmedStopped: true, attemptOutcome: outcome})
}

// RequeueInterrupted puts an interrupted attempt back to queued: the attempt was observed
// stopped (the caller has written its stopped marker). What the attempt left behind (session,
// launch-time model, attempt row) is recorded in the same transaction as the reset.
func (s *Store) RequeueInterrupted(ctx context.Context, job *Job, phase string, outcome JobSessionOutcome) (*Job, error) {
	if outcome.Attempt == nil {
		outcome.Attempt = &LaunchAttemptResult{}
	}
	outcome.Attempt.Nonce = ClaimNonce(job.ClaimedBy)
	outcome.Attempt.Outcome = AttemptOutcomeInterrupted
	return s.resetClaim(ctx, job.ID, resetOptions{token: job.ClaimedBy, expectedPhase: &phase, confirmedStopped: true, session: &outcome})
}

// ResolveStoppedClaim resets the claim on an operator's declaration that its attempt is
// stopped. The attempt row of the claim records outcome=operator_stopped (Issue #177).
func (s *Store) ResolveStoppedClaim(ctx context.Context, jobID int64, token string) (*Job, error) {
	if token == "" {
		return nil, ErrInvalidInput
	}
	return s.resetClaim(ctx, jobID, resetOptions{token: token, confirmedStopped: true, attemptOutcome: AttemptOutcomeOperatorStopped})
}

// recordPreparationFailure counts a failed preparation of job. A managed worktree job
// backs off on its own, and only a transport failure under prepare_retry also backs the
// whole host off, so one worktree cannot stop unrelated jobs (docs/28).
func recordPreparationFailure(ctx context.Context, conn *sql.Conn, job *Job, repair bool, reason string, prepareRetry bool, now time.Time) error {
	managed := job.WorktreeAllocationID != ""
	switch reason {
	case PrepareReasonMissing, PrepareReasonInvalid, PrepareReasonEndpointChanged:
		repair = repair || managed
	}
	var failures int
	err := conn.QueryRowContext(ctx, `INSERT INTO host_gate_preparations(job_id, failures, repair, reason) VALUES (?,1,?,?)
		ON CONFLICT(job_id) DO UPDATE SET failures=failures+1, repair=excluded.repair, reason=excluded.reason, retry_at=0
		RETURNING failures`, job.ID, repair, reason).Scan(&failures)
	if err != nil {
		return err
	}
	delay := time.Minute << min(failures-1, 4)
	until := now.Add(min(delay, 15*time.Minute)).Unix()
	if managed && (!prepareRetry || reason != "" || repair) {
		if repair {
			return nil
		}
		_, err = conn.ExecContext(ctx, `UPDATE host_gate_preparations SET retry_at=? WHERE job_id=?`, until, job.ID)
		return err
	}
	_, err = conn.ExecContext(ctx, `UPDATE host_gate SET backoff_at=?,
		backoff_until=max(backoff_until,?), successes=0 WHERE host=?`, now.Unix(), until, job.Host)
	return err
}

func (s *Store) ResumePreparation(ctx context.Context, jobID int64) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		job, err := queryJobByID(ctx, conn, jobID)
		if err != nil {
			return err
		}
		if job.Status != StatusQueued {
			return ErrConflict
		}
		_, err = conn.ExecContext(ctx, `DELETE FROM host_gate_preparations WHERE job_id=?`, jobID)
		return err
	})
}

func (s *Store) PreparationNeedsInspection(job *Job) bool {
	if s.config == nil {
		return false
	}
	host := s.config.Hosts[job.Host]
	return !host.HostGateProbes() && (job.WorktreeSpec != nil || host.OwnerFixup)
}

// JobLaunchAttempt returns the token and tracking flag for the last recorded launch attempt.
func (s *Store) JobLaunchAttempt(ctx context.Context, jobID int64) (token string, tracked bool, err error) {
	err = s.readDB.QueryRowContext(ctx, `SELECT token, tracked FROM host_gate_attempts WHERE job_id = ?`, jobID).Scan(&token, &tracked)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return token, tracked, err
}
