package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

type ChainStateHead struct {
	Seq       int
	JobID     int64
	Source    string
	HeadSHA   string
	RawSHA256 string
}

func queryChainStateHead(ctx context.Context, q queryRower, runID string, maxSeq int) (*ChainStateHead, error) {
	var h ChainStateHead
	err := q.QueryRowContext(ctx, `SELECT seq, job_id, source, head_sha, raw_sha256
 FROM chain_state_heads WHERE run_id = ? AND seq <= ? ORDER BY seq DESC LIMIT 1`, runID, maxSeq).
		Scan(&h.Seq, &h.JobID, &h.Source, &h.HeadSHA, &h.RawSHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &h, err
}

// GetChainStateHead returns the latest verified head at or before the given step.
func (s *Store) GetChainStateHead(ctx context.Context, runID string, seq int) (*ChainStateHead, error) {
	return queryChainStateHead(ctx, s.readDB, runID, seq)
}

func insertChainStateHead(ctx context.Context, conn *sql.Conn, runID string, seq int, jobID int64, source, head, raw string, now time.Time) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO chain_state_heads (run_id, seq, job_id, source, head_sha, raw_sha256, recorded_at)
 VALUES (?, ?, ?, ?, ?, ?, ?)`, runID, seq, jobID, source, head, raw, formatTime(now))
	return err
}

func chainStateTargetKey(version int, raw string) (string, error) {
	if version != 2 {
		return "", nil
	}
	d, err := decodeStateDefinition(raw)
	if err != nil || d.StateTarget == nil {
		return "", err
	}
	if !statecheck.ValidRepo(d.StateTarget.Repo) || !statecheck.ValidBranch(d.StateTarget.Branch) {
		return "", fmt.Errorf("%w: invalid v2 state_target", ErrInvalidInput)
	}
	return d.StateTarget.Repo + "#" + d.StateTarget.Branch, nil
}

// ErrStateTargetInUse indicates another running v2 chain owns this repository and branch.
var ErrStateTargetInUse = fmt.Errorf("%w: state_target_in_use", ErrConflict)

func classifyChainStateTargetConflict(err error) error {
	if strings.Contains(err.Error(), "UNIQUE constraint failed: chain_runs.state_target_key") {
		return ErrStateTargetInUse
	}
	return err
}

// ValidV2Artifact checks the identity of the frozen artifact against the leased step.
func (a *StateAttempt) ValidV2Artifact() bool {
	art := a.Artifact
	if art == nil || art.Status != ChainArtifactCaptured || art.RunID != a.RunID || art.Seq != a.Seq || art.JobID != a.JobID || art.PR <= 0 {
		return false
	}
	switch a.Step {
	case ChainStepImplement:
		return art.PublishTarget && statecheck.ValidSHA(art.HeadSHA)
	case ChainStepFix:
		return art.PublishTarget && statecheck.ValidSHA(art.HeadSHA) && art.PR == a.PublishPR
	case ChainStepReview:
		return !art.PublishTarget && statecheck.ValidSHA(art.ReviewedCommit) && art.Repo == a.PublishRepo && art.PR == a.PublishPR
	}
	return false
}

// MatchesStateFixCheckpoint binds a resumed fix to its source review and verified PR head.
func MatchesStateFixCheckpoint(sourceRun string, seq int, jobID int64, art *ChainArtifact, repo string, pr int, head string) bool {
	return art != nil && art.JobID == jobID && art.RunID == sourceRun && art.Seq == seq &&
		art.Status == ChainArtifactCaptured && art.EffectiveVerdict() == ChainBranchChangesNeeded &&
		art.Repo == repo && art.PR == pr && pr > 0 && statecheck.ValidSHA(head) && art.ReviewedCommit == head
}

func initializeResumedStateHead(ctx context.Context, conn *sql.Conn, src *ChainRun, p CreateResumedChainRunParams, now time.Time) error {
	if p.FirstStep != ChainStepReview && p.FirstStep != ChainStepFix {
		return nil
	}
	t, pv := p.InheritTarget, p.Provenance
	unverified := func() error {
		return resumeConflict("checkpoint_unverified", "the state checkpoint does not match the verified PR head")
	}
	d, err := decodeStateDefinition(p.DefinitionJSON)
	if err != nil {
		return err
	}
	if d.StateTarget == nil || src.StateTargetKey != d.StateTarget.Repo+"#"+d.StateTarget.Branch || p.PublishRepoID != src.PublishRepoID {
		return unverified()
	}
	if t == nil || t.Status != ChainArtifactCaptured || pv.VerifiedRepo != d.StateTarget.Repo ||
		pv.VerifiedPR <= 0 || t.PR != pv.VerifiedPR || !statecheck.ValidSHA(pv.VerifiedHeadSHA) || t.VerifiedHeadSHA != pv.VerifiedHeadSHA {
		return unverified()
	}
	frozen, err := queryChainTarget(ctx, conn, src.ID)
	if err != nil {
		return err
	}
	if frozen == nil || frozen.Status != ChainArtifactCaptured || frozen.PR != t.PR || frozen.JobID != t.JobID ||
		t.InheritedFromRunID != src.ID || t.InheritedFromSeq != frozen.Seq {
		return unverified()
	}
	head := &ChainStateHead{HeadSHA: pv.VerifiedHeadSHA}
	snap := &ChainSnapshot{Run: &ChainRun{ID: p.RunID, Owner: p.Owner, DefinitionVersion: p.DefinitionVersion, DefinitionJSON: p.DefinitionJSON},
		Target: t, StateHead: head}
	if p.FirstStep == ChainStepFix {
		if pv.PriorReviewJobID == nil || pv.CheckpointJobID == nil || *pv.PriorReviewJobID != *pv.CheckpointJobID {
			return unverified()
		}
		step, err := queryChainStep(ctx, conn, src.ID, pv.CheckpointSeq)
		if errors.Is(err, ErrNotFound) {
			return unverified()
		}
		if err != nil {
			return err
		}
		if step.Step != ChainStepReview || step.JobID == nil || *step.JobID != *pv.CheckpointJobID {
			return unverified()
		}
		job, err := queryJobByID(ctx, conn, *step.JobID)
		if errors.Is(err, ErrNotFound) {
			return unverified()
		}
		if err != nil {
			return err
		}
		if job.ChainRunID != src.ID || job.ChainSeq != step.Seq || job.CreatedBy != src.Owner || job.Status != StatusDone {
			return unverified()
		}
		art, err := queryChainArtifact(ctx, conn, *step.JobID)
		if errors.Is(err, ErrNotFound) {
			return unverified()
		}
		if err != nil {
			return err
		}
		if !MatchesStateFixCheckpoint(src.ID, step.Seq, *step.JobID, art, pv.VerifiedRepo, t.PR, head.HeadSHA) {
			return unverified()
		}
		snap.Artifact = art
	}
	if err := verifyStepStateChecks(snap, p.FirstStep, p.First.Params); err != nil {
		return unverified()
	}
	if pv.CheckpointJobID == nil {
		return unverified()
	}
	return insertChainStateHead(ctx, conn, p.RunID, 0, *pv.CheckpointJobID, "resume_verified", head.HeadSHA, "", now)
}
