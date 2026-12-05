package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ChainOutcome describes the run's result independently of whether it was resumed.
func ChainOutcome(status ChainRunStatus, reason string) string {
	if status == ChainRunStopped {
		if reason == ChainStopMaxRoundsExceeded {
			return "decision_required"
		}
		return "failed"
	}
	return string(status)
}

type ChainDecisionStatus struct {
	Decision     string `json:"decision,omitempty"`
	ResumedRunID string `json:"decision_resumed_run_id,omitempty"`
}

// ChainRoundLimit records the evidence of the review that exhausted the round budget.
type ChainRoundLimit struct {
	RunID              string          `json:"run_id"`
	Seq                int             `json:"seq"`
	Step               string          `json:"step,omitempty"`
	JobID              int64           `json:"job_id,omitempty"`
	RoundsCompleted    int             `json:"rounds_completed,omitempty"`
	MaxRounds          int             `json:"max_rounds"`
	FinalVerdict       string          `json:"final_verdict"`
	ArtifactSHA256     string          `json:"artifact_sha256,omitempty"`
	ReviewedCommit     string          `json:"reviewed_commit,omitempty"`
	Repo               string          `json:"repo,omitempty"`
	PR                 int             `json:"pr,omitempty"`
	FindingsStatus     string          `json:"findings_status"`
	UnresolvedFindings json.RawMessage `json:"unresolved_findings,omitempty"`
	ReportPath         string          `json:"report_path,omitempty"`
	ReportSHA256       string          `json:"report_sha256,omitempty"`
	ShowCommand        string          `json:"show_command"`
	ResumeCommand      string          `json:"resume_command,omitempty"`
	ResumeGuidance     string          `json:"resume_guidance"`
}

func chainRoundLimit(ctx context.Context, q queryRower, snap *ChainSnapshot) (*ChainRoundLimit, error) {
	r, step := snap.Run, snap.Step
	out := &ChainRoundLimit{
		RunID: r.ID, Seq: r.CurrentSeq, MaxRounds: r.MaxRounds, FinalVerdict: "unknown", FindingsStatus: "unknown",
		ShowCommand:    "quota-fleet chain show " + r.ID,
		ResumeGuidance: "v1 は resume の対象外です。chain show で詳細を確認してください。",
	}
	if r.DefinitionVersion == 2 {
		out.ResumeCommand = "quota-fleet chain resume " + r.ID + " --request-id <新しい一意キー>"
		out.ResumeGuidance = "設定済み API URL と適切なトークンを使用してください。チェックポイント不一致時はエラーを確認し、再レビューが許される場合は --on-stale reverify を指定できます。"
	}
	if step == nil {
		return out, nil
	}
	out.Step = step.Step
	var reportName, entry string
	switch step.Step {
	case ChainStepDesignReview:
		out.RoundsCompleted = step.Round + 1
		reportName, entry = "design-review.md", ChainStepDesignFix
	case ChainStepReview:
		out.RoundsCompleted = step.Round
		reportName, entry = fmt.Sprintf("%d-review.md", step.Round), ChainStepFix
	default:
		return out, nil
	}
	if r.DefinitionVersion == 2 {
		out.ResumeGuidance = "既定の開始工程は " + entry + " です。" + out.ResumeGuidance
	}
	if step.JobID == nil {
		return out, nil
	}
	out.JobID = *step.JobID
	if snap.Job == nil || snap.Job.ChainRunID != r.ID || snap.Job.ChainSeq != step.Seq {
		return out, nil
	}
	if r.DefinitionVersion == 2 {
		err := q.QueryRowContext(ctx, `SELECT sha256 FROM chain_report_digests WHERE job_id = ? AND name = ?`, out.JobID, reportName).Scan(&out.ReportSHA256)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if out.ReportSHA256 != "" {
			out.ReportPath = ".qf-chain/" + r.ID + "/" + reportName
		}
	}
	a := snap.Artifact
	if a == nil || a.Status != ChainArtifactCaptured || a.RunID != r.ID || a.Seq != step.Seq ||
		a.JobID != out.JobID || a.RawSHA256 == "" || a.Verdict != ChainBranchChangesNeeded {
		return out, nil
	}
	if step.Step == ChainStepReview && r.DefinitionVersion == 2 {
		var def struct {
			PublishRepo string `json:"publish_repo"`
		}
		if json.Unmarshal([]byte(r.DefinitionJSON), &def) != nil || def.PublishRepo == "" || a.Repo != def.PublishRepo ||
			snap.Target == nil || snap.Target.Status != ChainArtifactCaptured || a.PR != snap.Target.PR {
			return out, nil
		}
	}
	out.FinalVerdict, out.ArtifactSHA256, out.ReviewedCommit = a.Verdict, a.RawSHA256, a.ReviewedCommit
	out.Repo, out.PR = a.Repo, a.PR
	var findings []string
	if json.Unmarshal(a.UnresolvedFindings, &findings) == nil && len(findings) > 0 {
		out.FindingsStatus = "reported"
		out.UnresolvedFindings = a.UnresolvedFindings
	}
	return out, nil
}

func loadChainDecisions(ctx context.Context, db hostGateReader, runs []*ChainRun) (map[string]ChainDecisionStatus, error) {
	decisions := make(map[string]ChainDecisionStatus)
	var ids []any
	for _, r := range runs {
		if ChainOutcome(r.Status, r.StopReason) == "decision_required" {
			ids = append(ids, r.ID)
			decisions[r.ID] = ChainDecisionStatus{Decision: "pending"}
		}
	}
	if len(ids) == 0 {
		return decisions, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT p.source_run_id, r.id FROM chain_resume_provenance p JOIN chain_runs r ON r.id = p.run_id
		WHERE p.source_run_id IN `+batchPlaceholders(len(ids))+`
		ORDER BY p.source_run_id, r.created_at DESC, r.id DESC`, ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var source, successor string
		if err := rows.Scan(&source, &successor); err != nil {
			return nil, err
		}
		if decisions[source].Decision == "pending" {
			decisions[source] = ChainDecisionStatus{Decision: "resumed", ResumedRunID: successor}
		}
	}
	return decisions, rows.Err()
}

type ChainOutcomeDetail struct {
	Run *ChainRun
	ChainDecisionStatus
	RoundLimit      *ChainRoundLimit
	ResumedByRunIDs []string
}

// GetChainOutcome reads the run and its direct successors from one snapshot.
func (s *Store) GetChainOutcome(ctx context.Context, runID string) (*ChainOutcomeDetail, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	run, err := queryChainRun(ctx, tx, runID)
	if err != nil {
		return nil, err
	}
	ids, err := listResumedByRunIDs(ctx, tx, run.ID)
	if err != nil {
		return nil, err
	}
	out := &ChainOutcomeDetail{Run: run, ResumedByRunIDs: ids}
	if ChainOutcome(run.Status, run.StopReason) == "decision_required" {
		out.Decision = "pending"
		if len(ids) > 0 {
			out.Decision = "resumed"
			out.ResumedRunID = ids[len(ids)-1]
		}
		snap, err := loadChainSnapshot(ctx, tx, run.ID)
		if err != nil {
			return nil, err
		}
		out.RoundLimit, err = chainRoundLimit(ctx, tx, snap)
		if err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}
