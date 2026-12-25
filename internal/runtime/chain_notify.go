package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// sendNotifications delivers due chain notifications and commits sent_at only after a
// successful send (at-least-once; receivers drop duplicates by event_id).
func (d *ChainDriver) sendNotifications(ctx context.Context) {
	if d.notifier == nil {
		return
	}
	due, err := d.store.ListDueChainNotifications(ctx, d.now(), store.MaxListLimit)
	if err != nil {
		d.logger.Printf("chain driver: list chain notifications: %v", err)
		return
	}
	for _, n := range due {
		if ctx.Err() != nil {
			return
		}
		rep := Report{
			DedupKey:   n.EventID(),
			EventID:    n.EventID(),
			Kind:       n.Kind,
			ChainRunID: n.RunID,
			Message:    chainNotificationMessage(n),
			Payload:    json.RawMessage(n.PayloadJSON),
			Timestamp:  n.CreatedAt,
		}
		if err := reportChecked(ctx, d.notifier, rep); err != nil {
			d.logger.Printf("chain driver: send %s: %v", n.EventID(), err)
			base := d.interval
			if base < defaultChainNotifyBaseWait {
				base = defaultChainNotifyBaseWait
			}
			if rerr := d.store.RecordChainNotificationFailure(ctx, n.RunID, n.Revision, n.Kind, err.Error(), base, maxChainNotificationDelay, d.now()); rerr != nil {
				d.logger.Printf("chain driver: record send failure %s: %v", n.EventID(), rerr)
			}
			continue
		}
		if d.afterSend != nil && !d.afterSend(n) {
			continue // simulated stop between the send and the sent_at commit
		}
		if err := d.store.MarkChainNotificationSent(ctx, n.RunID, n.Revision, n.Kind, d.now()); err != nil {
			d.logger.Printf("chain driver: mark %s sent: %v", n.EventID(), err)
		}
	}
}

func chainNotificationMessage(n *store.ChainNotification) string {
	var p struct {
		Outcome       string                 `json:"outcome"`
		RoundLimit    *store.ChainRoundLimit `json:"round_limit"`
		SecretScan    *store.ChainSecretScan `json:"secret_scan"`
		RunningJobID  *int64                 `json:"running_job_id"`
		PublishMayRun bool                   `json:"publish_may_run"`
		Title         string                 `json:"title"`
		StopReason    string                 `json:"stop_reason"`
		StopDetail    string                 `json:"stop_detail"`
		Seq           int                    `json:"seq"`
		Step          string                 `json:"step"`
		Approval      struct {
			Gate           string `json:"gate"`
			Seq            int    `json:"seq"`
			Repo           string `json:"repo"`
			PR             int    `json:"pr"`
			ReviewedCommit string `json:"reviewed_commit"`
			DesignPath     string `json:"design_path"`
		} `json:"approval"`
	}
	_ = json.Unmarshal([]byte(n.PayloadJSON), &p)
	switch n.Kind {
	case store.ChainNotifyStopped:
		if p.Outcome == "" {
			p.Outcome = store.ChainOutcome(store.ChainRunStopped, p.StopReason)
		}
		if p.Outcome == "decision_required" {
			if p.SecretScan != nil {
				return secretStopMessage(n.RunID, p.Title, p.SecretScan)
			}
			if p.RoundLimit == nil {
				return fmt.Sprintf("chain run %s (%q) 停止時点で判断待ち（詳細は不明）。現在の状態は quota-fleet chain show %s で確認してください。", n.RunID, p.Title, n.RunID)
			}
			return roundLimitMessage(p.RoundLimit, p.Title)
		}
		if p.StopReason == store.ChainStopStaleTarget || p.StopReason == store.ChainStopWorkdirRepoMismatch {
			return fmt.Sprintf("chain run %s (%q) 前提条件の失効により停止 at seq %d (%s): %s — %s", n.RunID, p.Title, p.Seq, p.Step, p.StopReason, p.StopDetail)
		}
		return fmt.Sprintf("chain run %s (%q) 失敗 at seq %d (%s): %s — %s", n.RunID, p.Title, p.Seq, p.Step, p.StopReason, p.StopDetail)
	case store.ChainNotifyCancelled:
		message := fmt.Sprintf("chain run %s (%q) 操作による取消 at seq %d (%s)", n.RunID, p.Title, p.Seq, p.Step)
		if p.StopDetail != "" {
			message += " — " + p.StopDetail
		}
		if p.RunningJobID != nil {
			message += fmt.Sprintf("。claimed のジョブ #%d は稼働を続ける可能性があります。", *p.RunningJobID)
		}
		if p.PublishMayRun {
			message += "。publish は取消後も進む可能性があります。外部反映は別イベントで通知します。"
		}
		return message
	case store.ChainNotifyApprovalRequested:
		a := p.Approval
		target := a.DesignPath
		if a.PR > 0 {
			target = fmt.Sprintf("%s#%d @ %s", a.Repo, a.PR, a.ReviewedCommit)
		}
		return fmt.Sprintf("chain run %s (%q) 承認待ち: %s (seq %d)\n確認先: %s\n承認: quota-fleet chain approve %s --seq %d\n差し戻し: quota-fleet chain reject %s --seq %d --comment <理由>",
			n.RunID, p.Title, a.Gate, a.Seq, target, n.RunID, a.Seq, n.RunID, a.Seq)
	case store.ChainNotifyStalled:
		return fmt.Sprintf("chain run %s (%q) is stalled at seq %d (%s): %s", n.RunID, p.Title, p.Seq, p.Step, p.StopDetail)
	case store.ChainNotifyPublishCancelOutcome:
		return fmt.Sprintf("chain run %s was cancelled during publish: %s — %s", n.RunID, p.StopReason, p.StopDetail)
	case store.ChainNotifyCompleted:
		if p.StopDetail != "" {
			return fmt.Sprintf("chain run %s (%q) completed: %s", n.RunID, p.Title, p.StopDetail)
		}
		return fmt.Sprintf("chain run %s (%q) completed", n.RunID, p.Title)
	}
	return fmt.Sprintf("chain run %s: %s", n.RunID, n.Kind)
}

// secretStopMessage locates what stopped a publish without any matched text.
func secretStopMessage(runID, title string, scan *store.ChainSecretScan) string {
	const shown = 10
	var m strings.Builder
	fmt.Fprintf(&m, "chain run %s (%q) 停止時点で判断待ち。publish 前の機密文字列スキャン（%s#%d、base %s、head %s）。",
		runID, title, scan.Repo, scan.PR, scan.BaseSHA, scan.HeadSHA)
	if scan.BlockedTotal > 0 {
		fmt.Fprintf(&m, "\n未許可の検出 %d 件", scan.BlockedTotal)
		for _, f := range scan.Findings[:min(len(scan.Findings), shown)] {
			fmt.Fprintf(&m, "\n- %s: %s %s:%d:%d %s（fingerprint %s）", f.Rule, f.Source, f.Name, f.Line, f.Column, f.Commit, f.Fingerprint)
		}
		if scan.BlockedTotal > shown {
			m.WriteString("\n（残りは chain show で確認してください）")
		}
	}
	for _, g := range scan.Incomplete {
		if !g.Allowed {
			fmt.Fprintf(&m, "\n検査できなかった範囲 %s（rule scan-incomplete、fingerprint %s）", g.Kind, g.Fingerprint)
		}
	}
	fmt.Fprintf(&m, "\n現在の判断状態を確認: %s\n再開: %s\n%s", scan.ShowCommand, scan.ResumeCommand, scan.ResumeGuidance)
	return m.String()
}

func writeNonConvergence(message *strings.Builder, limit *store.ChainRoundLimit, title string) {
	fmt.Fprintf(message, "chain run %s (%q) 停止時点で判断待ち。%s seq %d、ジョブ #%d で非収束を検出し、次の工程は作りませんでした。",
		limit.RunID, title, limit.Step, limit.Seq, limit.JobID)
	c := limit.Convergence
	if c == nil {
		return
	}
	switch c.Rule {
	case store.ChainRuleUnresolvedStreak:
		fmt.Fprintf(message, "\n規則 %s: 指摘 %s が %d 回連続で未解消（閾値 %d）。", c.Rule, strings.Join(c.FindingIDs, ", "), c.Observed, c.Threshold)
		for _, f := range c.Findings {
			fmt.Fprintf(message, "\n- %s: %s", f.ID, f.Text)
		}
		for _, r := range c.Reviews {
			fmt.Fprintf(message, "\n根拠: seq %d、ジョブ #%d、commit %s", r.Seq, r.JobID, r.Commit)
		}
	case store.ChainRuleTreeRepeat:
		fmt.Fprintf(message, "\n規則 %s（%s）: fix 後の head %s の tree %s がレビュー済み commit と一致。", c.Rule, c.Kind, c.HeadSHA, c.TreeSHA)
		if m := c.Match; m != nil {
			fmt.Fprintf(message, "\n一致したレビュー: run %s、seq %d、commit %s", m.RunID, m.Seq, m.Commit)
		}
	}
}

func roundLimitMessage(limit *store.ChainRoundLimit, title string) string {
	var message strings.Builder
	if limit.Cause == store.ChainStopNonConvergence {
		writeNonConvergence(&message, limit, title)
	} else if limit.Cause == store.ChainStopFixNoChange {
		head := "head 未検証、fix の申告による"
		if limit.FixHeadSource != "" && limit.FixHeadSource != store.ChainFixHeadUnavailable {
			head = fmt.Sprintf("head %s はレビュー済み commit と同一、%s", limit.FixHeadSHA, limit.FixHeadSource)
		}
		fmt.Fprintf(&message, "chain run %s (%q) 停止時点で判断待ち。fix round %d（seq %d、ジョブ #%d）は変更なし（%s）。再レビューは省略しました。",
			limit.RunID, title, limit.FixRound, limit.Seq, limit.JobID, head)
	} else {
		fmt.Fprintf(&message, "chain run %s (%q) 停止時点で判断待ち。%s seq %d、ジョブ #%d、レビュー %d/%d 回。", limit.RunID, title, limit.Step, limit.Seq, limit.JobID, limit.RoundsCompleted, limit.MaxRounds)
	}
	if limit.FinalVerdict == "unknown" {
		message.WriteString("\n最終 verdict は不明。")
	} else {
		fmt.Fprintf(&message, "\n最終 verdict は %s（artifact SHA-256 %s）。", limit.FinalVerdict, limit.ArtifactSHA256)
	}
	if limit.ReviewedCommit != "" {
		fmt.Fprintf(&message, "\nレビュー対象 commit %s", limit.ReviewedCommit)
		if limit.PR > 0 {
			fmt.Fprintf(&message, "（%s#%d）", limit.Repo, limit.PR)
		}
	}
	var findings []string
	if json.Unmarshal(limit.UnresolvedFindings, &findings) == nil && len(findings) > 0 {
		message.WriteString("\n最終レビューが報告した残論点")
		for _, finding := range findings {
			fmt.Fprintf(&message, "\n- %s", finding)
		}
	} else {
		message.WriteString("\n残論点は不明（最終レビューの残論点を構造化して取得できなかった）。")
	}
	if limit.ReportPath != "" {
		fmt.Fprintf(&message, "\nレビュー報告の照合先 %s（SHA-256 %s）。", limit.ReportPath, limit.ReportSHA256)
	}
	fmt.Fprintf(&message, "\n現在の判断状態を確認: %s", limit.ShowCommand)
	if limit.ResumeCommand != "" {
		fmt.Fprintf(&message, "\n再開: %s", limit.ResumeCommand)
	}
	fmt.Fprintf(&message, "\n%s", limit.ResumeGuidance)
	return message.String()
}
