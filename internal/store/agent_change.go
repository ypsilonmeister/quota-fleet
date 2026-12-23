package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

type AgentTarget struct {
	Agent, Model, Pool, Effort string
	AltPools                   []string
}

func (t AgentTarget) Equal(other AgentTarget) bool {
	return t.Agent == other.Agent && t.Model == other.Model && t.Pool == other.Pool &&
		t.Effort == other.Effort && slices.Equal(t.AltPools, other.AltPools)
}

func (j *Job) AgentTarget() AgentTarget {
	return AgentTarget{Agent: j.Agent, Model: j.Model, Pool: j.Pool, AltPools: j.AltPools, Effort: j.Effort}
}

func (h *HeldJob) AgentTarget() AgentTarget {
	return AgentTarget{Agent: h.Payload.Agent, Model: h.Payload.Model, Pool: h.Pool, AltPools: h.AltPools, Effort: h.Payload.Effort}
}

// CanReassignAgent identifies queued jobs with no execution state on the row. A job requeued
// automatically after a rate limit qualifies, since the requeue gives its attempt back (Issue #144).
func (j *Job) CanReassignAgent() bool {
	return j.Status == StatusQueued && j.Attempts == 0 && j.ClaimedAt == nil && j.LaunchedModel == ""
}

type AgentChange struct {
	Target                      AgentTarget
	Actor, Reason               string
	Gate                        *GateDecision
	HoldReason, SnapshotSummary string
}

// DiscardsSession reports whether moving a job from one target to another drops its
// fleet-recorded session, which belongs to the old agent and model (Issue #176).
func DiscardsSession(sessionSource string, from, to AgentTarget) bool {
	return sessionSource != "" && (from.Agent != to.Agent || from.Model != to.Model)
}

const sessionDiscardedNote = " [session discarded]"

// sessionFallbackReassigned is jobs.session_fallback of a reviewer whose session a change of
// the execution target discarded (Issue #207).
const sessionFallbackReassigned = "reassigned"

type HeldAgentChange struct {
	SessionDiscarded bool
	ReleaseHeldOutcome
	ChangeID      int64
	ExistingJobID int64
	ReleaseReason string
}

func agentChangeReason(reason string) string {
	return strings.ToValidUTF8(truncateBytes(strings.TrimSpace(reason), maxHeldErrorBytes), "")
}

func (c AgentChange) executionPool() string {
	if c.Gate != nil && c.Gate.Mode == config.GateModeEnforce && c.Gate.Decision == string(quota.DecisionWouldPass) {
		return c.Gate.SelectedPool
	}
	return ""
}

func (s *Store) ReassignHeldJob(ctx context.Context, expected *HeldJob, change AgentChange) (*HeldAgentChange, error) {
	out := &HeldAgentChange{}
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		*out = HeldAgentChange{}
		held, err := queryHeldJobByID(ctx, conn, expected.ID)
		if err != nil {
			return err
		}
		if held.Status != HeldStatusHeld || held.Version != expected.Version {
			return fmt.Errorf("%w: held job %s is %s or changed during evaluation", ErrConflict, held.ID, held.Status)
		}
		// The next release cancels it; this request changes nothing (docs/20).
		if _, newer, err := heldSupersederTx(ctx, conn, held.ID); err != nil {
			return err
		} else if newer != nil {
			return fmt.Errorf("%w: held job %s is %s", ErrConflict, held.ID, supersededReason(newer))
		}
		if job, err := queryJobByRequestID(ctx, conn, held.RequestID); err == nil {
			out.ExistingJobID = job.ID
			return fmt.Errorf("%w: job %d already exists for held request", ErrConflict, job.ID)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		snap, err := agentChangeChain(ctx, conn, held.ChainRunID, held.ChainSeq, held.ID, 0)
		if err != nil {
			return err
		}
		from := held.AgentTarget()
		changed := !from.Equal(change.Target)
		reason := agentChangeReason(change.Reason)
		if changed && reason == "" {
			return fmt.Errorf("%w: reason is required to change the execution target", ErrInvalidInput)
		}

		now := time.Now().UTC()
		nowStr := formatTime(now)
		gate := change.Gate
		pool := change.executionPool()
		out.ReleaseReason = change.HoldReason
		if pool != "" {
			blocked, err := s.blockedCooldownPools(ctx, conn, now, true, held.Payload.Project)
			if err != nil {
				return err
			}
			if block, ok := blocked[pool]; ok {
				out.ReleaseReason = block.message(now)
				d := *gate
				d.Decision, d.BlockedBy, d.SelectedPool, d.Reason, d.Bypassed = string(quota.DecisionWouldHold), "cooldown", "", out.ReleaseReason, false
				gate = &d
				pool = ""
			}
		}
		if changed {
			target := change.Target
			altJSON, err := encodeAltPools(target.AltPools)
			if err != nil {
				return err
			}
			holdReason, summary := held.Reason, held.SnapshotSummary
			if gate != nil {
				holdReason, summary = out.ReleaseReason, change.SnapshotSummary
			}
			payload := `json_set(payload_json, '$.agent', ?, '$.model', ?, '$.pool', ?,
						'$.alt_pools', json(?), '$.effort', ?)`
			if DiscardsSession(held.Payload.SessionSource, from, target) {
				payload = `json_remove(` + payload + `, '$.session_id', '$.session_source',
					'$.session_endpoint', '$.session_account')`
				if snap != nil && snap.Step != nil && IsReviewerStepName(snap.Step.Step) {
					payload = `json_set(` + payload + `, '$.session_fallback', '` + sessionFallbackReassigned + `')`
				}
				out.SessionDiscarded = true
				reason += sessionDiscardedNote
			}
			res, err := conn.ExecContext(ctx, `
				UPDATE held_jobs SET pool = ?, alt_pools = ?,
					payload_json = `+payload+`,
					reason = ?, snapshot_summary = ?, last_error = '', error_count = 0,
					version = version + 1, updated_at = ?
				WHERE id = ? AND status = 'held' AND version = ?
			`, target.Pool, altJSON, target.Agent, target.Model, target.Pool, altJSON,
				target.Effort, holdReason, summary, nowStr, held.ID, held.Version)
			if err := requireAgentChangeRow(res, err); err != nil {
				return err
			}
			held, err = queryHeldJobByID(ctx, conn, held.ID)
			if err != nil {
				return err
			}
		}
		out.Held = held
		var jobID *int64
		if pool != "" {
			d := *gate
			d.Reason = strings.TrimSpace(GateManualReleasePrefix + " reassigned " + d.Reason)
			p := ReleaseHeldParams{SelectedPool: pool, Gate: &d}
			if err := s.releaseHeldTx(ctx, conn, changes, held, snap, p, &out.ReleaseHeldOutcome, nowStr, true); err != nil {
				return err
			}
			jobID = &out.Job.ID
			out.ReleaseReason = ""
		} else if changed {
			if err := bumpRunningChainRevision(ctx, conn, snap, nowStr); err != nil {
				return err
			}
			if gate != nil {
				d := *gate
				d.Held, d.HeldID = true, held.ID
				d.Reason = strings.TrimSpace(gateAgentReassignPrefix + " " + d.Reason)
				if err := insertGateDecisionTx(ctx, conn, d); err != nil {
					return err
				}
			}
		}
		if changed {
			out.ChangeID, err = insertAgentChange(ctx, conn, nowStr, "held", held.ID, jobID,
				held.RequestID, snap, from, change, reason)
		}
		return err
	})
	return out, err
}

type QueuedAgentChange struct {
	SessionDiscarded bool

	Job      *Job
	ChangeID int64
	Gate     *GateDecision
}

func (s *Store) ReassignQueuedJob(ctx context.Context, expected *Job, change AgentChange) (*QueuedAgentChange, error) {
	out := &QueuedAgentChange{}
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		*out = QueuedAgentChange{}
		change := change
		current, err := queryJobByID(ctx, conn, expected.ID)
		if err != nil {
			return err
		}
		if !current.CanReassignAgent() || !reflect.DeepEqual(current, expected) {
			return fmt.Errorf("%w: job %d is %s or changed during evaluation", ErrConflict, current.ID, current.Status)
		}
		// Manual requeue clears the counters. Its durable outbox row still identifies prior execution.
		var requeued bool
		if err := conn.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM signal_outbox WHERE job_id = ?
				AND src IN ('requeue', 'reset'))
		`, current.ID).Scan(&requeued); err != nil {
			return err
		}
		if requeued {
			return fmt.Errorf("%w: job %d has already been claimed or requeued", ErrConflict, current.ID)
		}
		snap, err := agentChangeChain(ctx, conn, current.ChainRunID, current.ChainSeq, "", current.ID)
		if err != nil {
			return err
		}
		from := current.AgentTarget()
		if from.Equal(change.Target) {
			out.Job = current
			return nil
		}
		reason := agentChangeReason(change.Reason)
		if reason == "" {
			return fmt.Errorf("%w: reason is required to change the execution target", ErrInvalidInput)
		}
		now := time.Now().UTC()
		if change.Gate != nil && change.Gate.Mode == config.GateModeEnforce && change.executionPool() == "" {
			return fmt.Errorf("%w: %s", ErrConflict, change.HoldReason)
		}
		if pool := change.executionPool(); pool != "" {
			blocked, err := s.blockedCooldownPools(ctx, conn, now, true, current.Project)
			if err != nil {
				return err
			}
			if block, ok := blocked[pool]; ok {
				return fmt.Errorf("%w: %s", ErrConflict, block.message(now))
			}
			change.Target.Pool = pool
			if from.Equal(change.Target) {
				out.Job = current
				return nil
			}
		}
		if !now.After(current.UpdatedAt) {
			now = current.UpdatedAt.Add(time.Nanosecond)
		}
		nowStr := formatTime(now)
		target := change.Target
		altJSON, err := encodeAltPools(target.AltPools)
		if err != nil {
			return err
		}
		// retry_after and the rate limit last_error describe the wait on the old target.
		// rate_limit_retries stays: it is the per-job total and keeps the claim-time Gate on.
		clearSession := ""
		if DiscardsSession(current.SessionSource, from, target) {
			clearSession = "session_id = '', session_source = '', session_endpoint = '', session_account = '', "
			if snap != nil && snap.Step != nil && IsReviewerStepName(snap.Step.Step) {
				clearSession += "session_fallback = '" + sessionFallbackReassigned + "', "
			}
			out.SessionDiscarded = true
			reason += sessionDiscardedNote
		}
		res, err := conn.ExecContext(ctx, `
			UPDATE jobs SET `+clearSession+`agent = ?, model = ?, pool = ?, alt_pools = ?, effort = ?,
				retry_after = NULL, last_error = CASE WHEN rate_limit_retries > 0 THEN '' ELSE last_error END,
				updated_at = ?
			WHERE id = ? AND status = 'queued'
		`, target.Agent, target.Model, target.Pool, altJSON, target.Effort, nowStr, current.ID)
		if err := requireAgentChangeRow(res, err); err != nil {
			return err
		}
		if err := bumpRunningChainRevision(ctx, conn, snap, nowStr); err != nil {
			return err
		}
		if change.Gate != nil {
			d := *change.Gate
			d.JobID = current.ID
			d.Reason = strings.TrimSpace(gateAgentReassignPrefix + " " + d.Reason)
			d.ID, err = insertGateDecisionRow(ctx, conn, d)
			if err != nil {
				return err
			}
			out.Gate = &d
		}
		out.ChangeID, err = insertAgentChange(ctx, conn, nowStr, "job", "", &current.ID,
			current.RequestID, snap, from, change, reason)
		if err != nil {
			return err
		}
		out.Job, err = queryJobByID(ctx, conn, current.ID)
		return err
	})
	return out, err
}

func agentChangeChain(ctx context.Context, conn *sql.Conn, runID string, seq int, heldID string, jobID int64) (*ChainSnapshot, error) {
	if runID == "" {
		return nil, nil
	}
	snap, err := loadChainSnapshot(ctx, conn, runID)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w: chain run %s is missing", ErrConflict, runID)
	}
	if err != nil {
		return nil, err
	}
	if snap.Run.Status != ChainRunRunning || snap.Run.CurrentSeq != seq || snap.Step == nil ||
		(heldID != "" && snap.Step.HeldID != heldID) ||
		(jobID != 0 && (snap.Step.JobID == nil || *snap.Step.JobID != jobID)) {
		return nil, fmt.Errorf("%w: target is not the current step of running chain %s", ErrConflict, runID)
	}
	return snap, nil
}

func bumpRunningChainRevision(ctx context.Context, conn *sql.Conn, snap *ChainSnapshot, now string) error {
	if snap == nil {
		return nil
	}
	res, err := conn.ExecContext(ctx, `
		UPDATE chain_runs SET revision = revision + 1, updated_at = ?
		WHERE id = ? AND status = 'running' AND revision = ?
	`, now, snap.Run.ID, snap.Run.Revision)
	return requireAgentChangeRow(res, err)
}

func requireAgentChangeRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: target changed during evaluation", ErrConflict)
	}
	return nil
}

func insertAgentChange(ctx context.Context, conn *sql.Conn, now, kind, heldID string, jobID *int64,
	requestID string, snap *ChainSnapshot, from AgentTarget, change AgentChange, reason string,
) (int64, error) {
	var runID *string
	var seq *int
	if snap != nil {
		runID, seq = &snap.Run.ID, &snap.Step.Seq
	}
	to := change.Target
	fromAlt, err := encodeAltPools(from.AltPools)
	if err != nil {
		return 0, err
	}
	toAlt, err := encodeAltPools(to.AltPools)
	if err != nil {
		return 0, err
	}
	res, err := conn.ExecContext(ctx, `
		INSERT INTO job_agent_changes (
			created_at, actor, target_type, held_id, job_id, request_id, chain_run_id, chain_seq,
			from_agent, from_model, from_pool, from_alt_pools, from_effort,
			to_agent, to_model, to_pool, to_alt_pools, to_effort, reason
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, now, change.Actor, kind, heldID, jobID, requestID, runID, seq,
		from.Agent, from.Model, from.Pool, fromAlt, from.Effort,
		to.Agent, to.Model, to.Pool, toAlt, to.Effort, reason)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}
