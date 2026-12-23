package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
)

// ChainOutcome describes the run's result independently of whether it was resumed.
func ChainOutcome(status ChainRunStatus, reason string) string {
	if status == ChainRunStopped {
		if reason == ChainStopMaxRoundsExceeded || reason == ChainStopFixNoChange || reason == ChainStopNonConvergence || SecretStopReason(reason) {
			return "decision_required"
		}
		// A stale target is a cancellation, not a failure of the work (docs/28).
		if reason == ChainStopStaleTarget || reason == ChainStopWorkdirRepoMismatch {
			return string(ChainRunCancelled)
		}
		return "failed"
	}
	return string(status)
}

type ChainDecisionStatus struct {
	Decision     string `json:"decision,omitempty"`
	ResumedRunID string `json:"decision_resumed_run_id,omitempty"`
	// ResolvedByRunID is set when a resume of the checkpoint run answered this decision.
	ResolvedByRunID string `json:"decision_resolved_by_run_id,omitempty"`
}

// ChainRoundLimit records the evidence of a stop that waits for a decision: the review
// that exhausted the round budget, or the fix that left the head unchanged.
type ChainRoundLimit struct {
	RunID              string          `json:"run_id"`
	Cause              string          `json:"cause,omitempty"`
	FixRound           int             `json:"fix_round,omitempty"`
	FixHeadSHA         string          `json:"fix_head_sha,omitempty"`
	FixHeadSource      string          `json:"fix_head_source,omitempty"`
	ReviewRunID        string          `json:"review_run_id,omitempty"`
	ReviewSeq          int             `json:"review_seq,omitempty"`
	ReviewJobID        int64           `json:"review_job_id,omitempty"`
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
	// RejectedBy and ApprovalComment are set when a human rejection caused the stop.
	RejectedBy      string `json:"rejected_by,omitempty"`
	ApprovalComment string `json:"approval_comment,omitempty"`
	// Convergence is set on a non_convergence stop.
	Convergence *ChainConvergenceLimit `json:"convergence,omitempty"`
}

func chainRoundLimit(ctx context.Context, q queryRower, snap *ChainSnapshot, reason string) (*ChainRoundLimit, error) {
	if reason == ChainStopFixNoChange {
		return chainFixNoChange(ctx, q, snap)
	}
	if reason == ChainStopNonConvergence {
		return chainNonConvergence(ctx, q, snap)
	}
	r, step := snap.Run, snap.Step
	out := &ChainRoundLimit{
		RunID: r.ID, Cause: "max_rounds", Seq: r.CurrentSeq, MaxRounds: r.MaxRounds, FinalVerdict: "unknown", FindingsStatus: "unknown",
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
		a.JobID != out.JobID || a.RawSHA256 == "" || a.EffectiveVerdict() != ChainBranchChangesNeeded {
		return out, nil
	}
	if step.Step == ChainStepReview && r.DefinitionVersion == 2 && !matchesPublishTarget(snap, a) {
		return out, nil
	}
	out.setVerdict(a)
	if err := out.setRejection(ctx, q, a); err != nil {
		return nil, err
	}
	return out, nil
}

// setRejection records that a person, not the reviewer, asked for the changes.
func (out *ChainRoundLimit) setRejection(ctx context.Context, q queryRower, a *ChainArtifact) error {
	if a.ApprovalState != ChainApprovalRejected {
		return nil
	}
	p, err := queryChainApproval(ctx, q, a.RunID, a.Seq)
	if err != nil || p == nil {
		return err
	}
	out.RejectedBy, out.ApprovalComment = p.DecidedBy, p.Comment
	return nil
}

// matchesPublishTarget reports whether a review verdict names the run's frozen repo and PR.
func matchesPublishTarget(snap *ChainSnapshot, a *ChainArtifact) bool {
	var def struct {
		PublishRepo string `json:"publish_repo"`
	}
	return json.Unmarshal([]byte(snap.Run.DefinitionJSON), &def) == nil && def.PublishRepo != "" && a.Repo == def.PublishRepo &&
		snap.Target != nil && snap.Target.Status == ChainArtifactCaptured && a.PR == snap.Target.PR
}

func (out *ChainRoundLimit) setVerdict(a *ChainArtifact) {
	out.FinalVerdict, out.ArtifactSHA256, out.ReviewedCommit = a.EffectiveVerdict(), a.RawSHA256, a.ReviewedCommit
	out.Repo, out.PR = a.Repo, a.PR
	var findings []string
	if json.Unmarshal(a.UnresolvedFindings, &findings) == nil && len(findings) > 0 {
		out.FindingsStatus = "reported"
		out.UnresolvedFindings = a.UnresolvedFindings
	}
}

var reviewReportName = regexp.MustCompile(`^[0-9]+-review\.md$`)

// chainFixNoChange is the evidence of a fix_no_change stop. The review it rests on is the
// fix step's previous review, which in a resumed run may belong to another run.
func chainFixNoChange(ctx context.Context, q queryRower, snap *ChainSnapshot) (*ChainRoundLimit, error) {
	r, step := snap.Run, snap.Step
	out := &ChainRoundLimit{
		RunID: r.ID, Cause: ChainStopFixNoChange, Seq: r.CurrentSeq, MaxRounds: r.MaxRounds,
		FinalVerdict: "unknown", FindingsStatus: "unknown", ShowCommand: "quota-fleet chain show " + r.ID,
	}
	const advice = "設定済み API URL と適切なトークンを使用してください。チェックポイント不一致時はエラーを確認し、再レビューが許される場合は --on-stale reverify を指定できます。"
	resume := func(runID string) string {
		return "quota-fleet chain resume " + runID + " --request-id <新しい一意キー>"
	}
	out.ResumeCommand, out.ResumeGuidance = resume(r.ID), "既定の開始工程は fix です。"+advice
	if step == nil {
		return out, nil
	}
	out.Step, out.FixRound = step.Step, step.Round
	if step.JobID != nil {
		out.JobID = *step.JobID
	}
	if h := snap.FixHead; h != nil {
		out.FixHeadSource, out.FixHeadSHA = h.Source, h.HeadSHA
	}
	p := snap.PrevReview
	// The first step has no checkpoint in this run: point at the run that has the review.
	if r.CurrentSeq == 1 && r.ResumedFromRunID != "" {
		out.ResumeCommand, out.ResumeGuidance = "", "この run は再開できません。chain show で詳細を確認してください。"
		if p != nil && p.RunID != "" && p.RunID != r.ID {
			out.ResumeCommand = resume(p.RunID)
			out.ResumeGuidance = "この run は再開できないため元 run " + p.RunID + " から再開します。既定の開始工程は fix です。" + advice
		}
	}
	if p == nil {
		return out, nil
	}
	out.ReviewRunID, out.ReviewSeq, out.ReviewJobID = p.RunID, p.Seq, p.JobID
	if err := out.setReviewReport(ctx, q, r.ID, p); err != nil {
		return nil, err
	}
	if p.Status == ChainArtifactCaptured && p.RawSHA256 != "" && p.EffectiveVerdict() == ChainBranchChangesNeeded && matchesPublishTarget(snap, p) {
		out.setVerdict(p)
		if err := out.setRejection(ctx, q, p); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (out *ChainRoundLimit) setReviewReport(ctx context.Context, q queryRower, runID string, p *ChainArtifact) error {
	if p.RunID == runID {
		review, err := queryChainStep(ctx, q, runID, p.Seq)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		name := fmt.Sprintf("%d-review.md", review.Round)
		err = q.QueryRowContext(ctx, `SELECT sha256 FROM chain_report_digests WHERE job_id = ? AND name = ?`, p.JobID, name).Scan(&out.ReportSHA256)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out.ReportPath = ".qf-chain/" + runID + "/" + name
		return nil
	}
	// A resume copied the report into this run's directory under its original name.
	var raw string
	err := q.QueryRowContext(ctx, `SELECT reused_artifacts_json FROM chain_resume_provenance WHERE run_id = ?`, runID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var reused, reviews []ChainResumeArtifact
	if err := json.Unmarshal([]byte(raw), &reused); err != nil {
		return fmt.Errorf("decode reused artifacts: %w", err)
	}
	for _, a := range reused {
		if reviewReportName.MatchString(path.Base(a.SourcePath)) {
			reviews = append(reviews, a)
		}
	}
	if len(reviews) == 1 {
		out.ReportPath, out.ReportSHA256 = reviews[0].DestPath, reviews[0].SHA256
	}
	return nil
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return decisions, applyChainResolutions(ctx, db, ids, decisions)
}

type ChainOutcomeDetail struct {
	Run *ChainRun
	ChainDecisionStatus
	RoundLimit      *ChainRoundLimit
	ResumedByRunIDs []string
	// SecretScan is the latest scan before publish of the run, if any (docs/28).
	SecretScan *ChainSecretScan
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
	if SecretStopReason(run.StopReason) && run.Status == ChainRunStopped {
		out.SecretScan, err = chainSecretStop(ctx, tx, run)
	} else {
		out.SecretScan, err = latestChainSecretScan(ctx, tx, run.ID)
	}
	if err != nil {
		return nil, err
	}
	if ChainOutcome(run.Status, run.StopReason) == "decision_required" {
		decisions, err := loadChainDecisions(ctx, tx, []*ChainRun{run})
		if err != nil {
			return nil, err
		}
		out.ChainDecisionStatus = decisions[run.ID]
		if !SecretStopReason(run.StopReason) {
			snap, err := loadChainSnapshot(ctx, tx, run.ID)
			if err != nil {
				return nil, err
			}
			out.RoundLimit, err = chainRoundLimit(ctx, tx, snap, run.StopReason)
			if err != nil {
				return nil, err
			}
		}
	}
	return out, tx.Commit()
}
