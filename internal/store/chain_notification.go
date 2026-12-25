package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// ListChainNotifications returns the notification rows of a run (oldest first).
func (s *Store) ListChainNotifications(ctx context.Context, runID string) ([]*ChainNotification, error) {
	return s.queryChainNotifications(ctx, `WHERE run_id = ? ORDER BY revision ASC, kind ASC`, runID)
}

func (s *Store) queryChainNotifications(ctx context.Context, where string, args ...any) ([]*ChainNotification, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT run_id, revision, kind, payload_json, attempts, last_error, next_attempt_at, sent_at, created_at
		FROM chain_notifications `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ChainNotification
	for rows.Next() {
		var (
			n         ChainNotification
			next      sql.NullString
			sent      sql.NullString
			createdAt string
		)
		if err := rows.Scan(&n.RunID, &n.Revision, &n.Kind, &n.PayloadJSON, &n.Attempts, &n.LastError, &next, &sent, &createdAt); err != nil {
			return nil, err
		}
		if next.Valid {
			t, err := parseTime(next.String)
			if err != nil {
				return nil, err
			}
			n.NextAttemptAt = &t
		}
		if sent.Valid {
			t, err := parseTime(sent.String)
			if err != nil {
				return nil, err
			}
			n.SentAt = &t
		}
		if n.CreatedAt, err = parseTime(createdAt); err != nil {
			return nil, err
		}
		out = append(out, &n)
	}
	return out, rows.Err()
}

// ListDueChainNotifications returns unsent notifications whose next attempt is due.
func (s *Store) ListDueChainNotifications(ctx context.Context, now time.Time, limit int) ([]*ChainNotification, error) {
	if limit <= 0 || limit > MaxListLimit {
		limit = MaxListLimit
	}
	return s.queryChainNotifications(ctx,
		`WHERE sent_at IS NULL AND (next_attempt_at IS NULL OR next_attempt_at <= ?) ORDER BY created_at ASC, run_id ASC, revision ASC LIMIT ?`,
		formatTime(now), limit)
}

// MarkChainNotificationSent commits sent_at after a successful send.
func (s *Store) MarkChainNotificationSent(ctx context.Context, runID string, revision int, kind string, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			UPDATE chain_notifications SET sent_at = ?, attempts = attempts + 1, last_error = ''
			WHERE run_id = ? AND revision = ? AND kind = ? AND sent_at IS NULL
		`, formatTime(now), runID, revision, kind)
		return err
	})
}

// RecordChainNotificationFailure records a failed send and schedules the next attempt
// (exponential, capped by maxDelay).
func (s *Store) RecordChainNotificationFailure(ctx context.Context, runID string, revision int, kind, errMsg string, base, maxDelay time.Duration, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var attempts int
		err := conn.QueryRowContext(ctx, `
			SELECT attempts FROM chain_notifications WHERE run_id = ? AND revision = ? AND kind = ? AND sent_at IS NULL
		`, runID, revision, kind).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		attempts++
		delay := base
		for i := 1; i < attempts && delay < maxDelay; i++ {
			delay *= 2
		}
		if delay > maxDelay {
			delay = maxDelay
		}
		_, err = conn.ExecContext(ctx, `
			UPDATE chain_notifications SET attempts = ?, last_error = ?, next_attempt_at = ?
			WHERE run_id = ? AND revision = ? AND kind = ? AND sent_at IS NULL
		`, attempts, truncateBytes(errMsg, maxHeldErrorBytes), formatTime(now.Add(delay)), runID, revision, kind)
		return err
	})
}

// ChainNotificationPendingStats returns the number of unsent notifications and the oldest.
func (s *Store) ChainNotificationPendingStats(ctx context.Context) (*ChainNotificationStats, error) {
	var (
		n      int64
		oldest sql.NullString
	)
	if err := s.readDB.QueryRowContext(ctx,
		`SELECT COUNT(*), MIN(created_at) FROM chain_notifications WHERE sent_at IS NULL`).Scan(&n, &oldest); err != nil {
		return nil, err
	}
	out := &ChainNotificationStats{Pending: n}
	if oldest.Valid {
		t, err := parseTime(oldest.String)
		if err != nil {
			return nil, err
		}
		out.OldestPending = &t
	}
	return out, nil
}

// chainStopPayload is the JSON body of chain notifications.
type chainStopPayload struct {
	Outcome        string           `json:"outcome"`
	DecisionAtStop string           `json:"decision_at_stop,omitempty"`
	RoundLimit     *ChainRoundLimit `json:"round_limit,omitempty"`
	SecretScan     *ChainSecretScan `json:"secret_scan,omitempty"`
	RunningJobID   *int64           `json:"running_job_id,omitempty"`
	PublishMayRun  *bool            `json:"publish_may_run,omitempty"`
	RunID          string           `json:"run_id"`
	Title          string           `json:"title"`
	Scope          string           `json:"scope,omitempty"`
	Status         string           `json:"status"`
	StopReason     string           `json:"stop_reason,omitempty"`
	StopDetail     string           `json:"stop_detail,omitempty"`
	Seq            int              `json:"seq"`
	Step           string           `json:"step,omitempty"`
	Round          int              `json:"round"`
	JobID          int64            `json:"job_id,omitempty"`
	HeldID         string           `json:"held_id,omitempty"`
	Verdict        string           `json:"verdict,omitempty"`
	// Approval is set on chain_approval_requested.
	Approval *chainApprovalPayload `json:"approval,omitempty"`
}

func newChainPayload(snap *ChainSnapshot, status ChainRunStatus, reason, detail string) chainStopPayload {
	p := chainStopPayload{
		RunID:      snap.Run.ID,
		Title:      snap.Run.Title,
		Scope:      snap.Run.Scope,
		Status:     string(status),
		Outcome:    ChainOutcome(status, reason),
		StopReason: reason,
		StopDetail: detail,
		Seq:        snap.Run.CurrentSeq,
		Round:      snap.Run.Round,
	}
	if snap.Step != nil {
		p.Step = snap.Step.Step
		if snap.Step.JobID != nil {
			p.JobID = *snap.Step.JobID
		}
		p.HeldID = snap.Step.HeldID
	}
	if snap.Artifact != nil {
		p.Verdict = snap.Artifact.Verdict
	}
	return p
}

func (p chainStopPayload) json() string {
	b, _ := json.Marshal(p)
	return string(b)
}

func buildChainPayload(snap *ChainSnapshot, status ChainRunStatus, reason, detail string) string {
	return newChainPayload(snap, status, reason, detail).json()
}

func insertChainNotificationTx(ctx context.Context, conn *sql.Conn, runID string, revision int, kind, payload, nowStr string) error {
	_, err := conn.ExecContext(ctx, `
		INSERT INTO chain_notifications (run_id, revision, kind, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(run_id, revision, kind) DO NOTHING
	`, runID, revision, kind, payload, nowStr)
	return err
}
