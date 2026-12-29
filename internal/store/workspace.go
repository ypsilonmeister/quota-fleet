package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// WorkspaceBlocker identifies the current holder of a workspace needed by a queued or held job.
type WorkspaceBlocker struct {
	Kind       string    `json:"kind"`
	Host       string    `json:"host"`
	Workdir    string    `json:"workdir"`
	Branch     string    `json:"branch"`
	JobID      int64     `json:"job_id"`
	HoldID     string    `json:"hold_id"`
	AcquiredAt time.Time `json:"acquired_at"`
}

type workspaceKey struct {
	host, workdir, branch string
}

func (s *Store) workspaceKey(job *Job) workspaceKey {
	host := strings.TrimSpace(job.Host)
	var hostConfig config.HostConfig
	if s.config != nil {
		hostConfig = s.config.Hosts[host]
	}
	workdir, err := config.ResolveWorkdir(hostConfig, job.Workdir, job.ID)
	if err != nil || host == "" {
		return workspaceKey{}
	}

	var branch string
	if job.RoughTaskID != "" {
		// Serialize every job belonging to the same rough task, even for non-git workdirs.
		branch = RoughRequestIDPrefix + job.RoughTaskID
	} else if job.WorktreeAllocationID != "" {
		// Every job of one managed worktree is serialised, however it named it.
		branch = job.AllocationBranch
	} else if job.WorktreeSpec != nil {
		if strings.TrimSpace(job.WorktreeSpec.Branch) != "" {
			branch = job.WorktreeSpec.Branch
		}
	} else if name, ok := strings.CutPrefix(job.TargetRef, "refs/heads/"); ok && strings.TrimSpace(name) != "" {
		// A bare target_ref is ambiguous: it can also name a tag or object.
		branch = job.TargetRef
	}
	return workspaceKey{host: host, workdir: workdir, branch: branch}
}

func findWorkspaceConflict(ctx context.Context, q queryRower, jobID int64, key workspaceKey) (*WorkspaceBlocker, error) {
	var out WorkspaceBlocker
	var acquiredAt string
	err := q.QueryRowContext(ctx, `
		SELECT host, workdir, branch, job_id, hold_id, acquired_at
		FROM workspace_holds
		WHERE job_id = ? OR (? <> '' AND host = ? AND workdir = ? AND branch = ?)
		ORDER BY (job_id = ?) DESC LIMIT 1
	`, jobID, key.branch, key.host, key.workdir, key.branch, jobID).
		Scan(&out.Host, &out.Workdir, &out.Branch, &out.JobID, &out.HoldID, &acquiredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.Kind = "workspace_conflict"
	out.AcquiredAt, err = parseTime(acquiredAt)
	if err != nil {
		return nil, fmt.Errorf("parse workspace hold acquired_at: %w", err)
	}
	return &out, nil
}

// WorkspaceConflict reports the current workspace blocker for a queued job.
func (s *Store) WorkspaceConflict(ctx context.Context, job *Job) (*WorkspaceBlocker, error) {
	if job.Status != StatusQueued {
		return nil, nil
	}
	return findWorkspaceConflict(ctx, s.readDB, job.ID, s.workspaceKey(job))
}

// HeldWorkspaceConflict reports the current workspace blocker for an unenqueued Gate payload.
func (s *Store) HeldWorkspaceConflict(ctx context.Context, held *HeldJob) (*WorkspaceBlocker, error) {
	if held.Status != HeldStatusHeld {
		return nil, nil
	}
	payload := held.Payload
	job := &Job{Host: payload.Host, Workdir: payload.Workdir, WorktreeSpec: payload.WorktreeSpec, TargetRef: payload.TargetRef, RoughTaskID: held.RoughTaskID}
	return findWorkspaceConflict(ctx, s.readDB, 0, s.workspaceKey(job))
}

func acquireWorkspace(ctx context.Context, conn *sql.Conn, key workspaceKey, jobID int64, token, now string) error {
	holdID, err := randomHex(16)
	if err != nil {
		return fmt.Errorf("generate workspace hold id: %w", err)
	}
	_, err = conn.ExecContext(ctx, `
		INSERT INTO workspace_holds (host, workdir, branch, job_id, claim_token, hold_id, acquired_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, key.host, key.workdir, key.branch, jobID, token, holdID, now)
	return err
}

func verifyLaunchWorkspace(ctx context.Context, conn *sql.Conn, job *Job) error {
	var holdID, workdir string
	err := conn.QueryRowContext(ctx, `
		SELECT hold_id, workdir FROM workspace_holds WHERE job_id = ? AND claim_token = ?
	`, job.ID, job.ClaimedBy).Scan(&holdID, &workdir)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if holdID != job.WorkspaceHoldID || (holdID != "" && workdir != job.LaunchWorkdir) {
		return ErrConflict
	}
	return nil
}

// releaseWorkspaceTx removes only the hold owned by the given attempt and records a
// wake-up signal in the same transaction as the release.
func (s *Store) releaseWorkspaceTx(ctx context.Context, conn *sql.Conn, jobID int64, token, now string) error {
	res, err := conn.ExecContext(ctx, `DELETE FROM workspace_holds WHERE job_id = ? AND claim_token = ?`, jobID, token)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	return s.insertOutboxTx(ctx, conn, jobID, "workspace_release", "workspace_released", now)
}

// ReleaseWorkspace clears a specific hold and cancels its claim if it still owns
// the job. The operator must verify that the attempt and launch operation have stopped.
func (s *Store) ReleaseWorkspace(ctx context.Context, jobID int64, holdID string) error {
	if jobID <= 0 || strings.TrimSpace(holdID) == "" {
		return ErrInvalidInput
	}
	return s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		var token string
		err := conn.QueryRowContext(ctx, `SELECT claim_token FROM workspace_holds WHERE job_id = ? AND hold_id = ?`, jobID, holdID).Scan(&token)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: workspace hold no longer matches job %d", ErrConflict, jobID)
		}
		if err != nil {
			return err
		}
		job, err := queryJobByID(ctx, conn, jobID)
		if err != nil {
			return err
		}
		if job.Status == StatusClaimed && job.ClaimedBy == token {
			_, err := s.cancelClaimedTx(ctx, conn, changes, jobID, token, "workspace hold released by operator")
			return err
		}
		return s.releaseWorkspaceTx(ctx, conn, jobID, token, formatTime(time.Now().UTC()))
	})
}
