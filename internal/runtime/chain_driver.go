package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	defaultChainStallAfter     = 24 * time.Hour
	maxChainRetryDelay         = 30 * time.Minute
	maxChainNotificationDelay  = time.Hour
	chainSweepPageSize         = store.MaxListLimit
	defaultChainNotifyBaseWait = 30 * time.Second
)

// ChainDriverOptions configures a ChainDriver.
type ChainDriverOptions struct {
	Store          *store.Store
	Config         *config.Config
	Admission      *admission.Admission
	Notifier       Notifier
	LauncherNotify chan<- struct{}
	// Interval is chains.sweep_interval (default: the Shepherd interval).
	Interval time.Duration
	// StallAfter is chains.stall_after (default 24h). Stalls are reported, not stopped.
	StallAfter time.Duration
	Now        func() time.Time
	Logger     *log.Logger
	// ApprovalPush, when set, is told about a new approval request. It must not block.
	ApprovalPush func(title, gate string)
	// SecretScanner scans pull requests before publish (docs/28). Nil builds one from Config.
	SecretScanner *secretscan.Scanner
}

// ChainDriver advances running chain runs from a periodic sweep (docs/22 §6). It is
// deterministic code: it reads DB rows only (never worker files), decides with
// chain.Decide, and writes each transition with Store.AdvanceChain in one transaction.
type ChainDriver struct {
	// The secret scan: its matcher, clock and merge limit (tests replace the last two).
	scanner        *secretscan.Scanner
	scanNow        func() time.Time
	scanMergeLimit int

	store          *store.Store
	config         *config.Config
	github         *githubPublishClient
	adm            *admission.Admission
	notifier       Notifier
	launcherNotify chan<- struct{}
	interval       time.Duration
	stallAfter     time.Duration
	fixHeadSettle  time.Duration
	fixHeadTimeout time.Duration
	now            func() time.Time
	logger         *log.Logger

	// Test hooks.
	beforeAdvance func(runID string)
	afterSend     func(n *store.ChainNotification) bool

	approvalPush func(title, gate string)
}

// NewChainDriver constructs a ChainDriver.
func NewChainDriver(opts ChainDriverOptions) *ChainDriver {
	interval := opts.Interval
	if interval <= 0 {
		interval = config.DefaultShepherdInterval
	}
	stall := opts.StallAfter
	if stall <= 0 {
		stall = defaultChainStallAfter
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	var chains config.ChainsConfig
	if opts.Config != nil {
		chains = opts.Config.Chains
	}
	return &ChainDriver{
		scanner:        opts.SecretScanner,
		scanNow:        time.Now,
		scanMergeLimit: scanMaxMergeFindings,
		fixHeadSettle:  chains.EffectiveFixHeadSettle(),
		fixHeadTimeout: chains.EffectiveFixHeadTimeout(),
		store:          opts.Store,
		config:         opts.Config,
		github:         newGitHubPublishClient(opts.Config),
		adm:            opts.Admission,
		notifier:       opts.Notifier,
		launcherNotify: opts.LauncherNotify,
		interval:       interval,
		stallAfter:     stall,
		now:            now,
		logger:         logger,
		approvalPush:   opts.ApprovalPush,
	}
}

// Interval returns the sweep interval.
func (d *ChainDriver) Interval() time.Duration { return d.interval }

// Run sweeps once immediately, then every Interval until ctx is cancelled.
func (d *ChainDriver) Run(ctx context.Context) error {
	done := make(chan struct{})
	workerCtx, cancel := context.WithCancel(ctx)
	go func() { defer close(done); d.runPublish(workerCtx) }()
	defer func() { cancel(); <-done }()

	if err := d.SweepOnce(ctx); err != nil && ctx.Err() == nil {
		d.logger.Printf("chain driver sweep error: %v", err)
	}
	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := d.SweepOnce(ctx); err != nil && ctx.Err() == nil {
				d.logger.Printf("chain driver sweep error: %v", err)
			}
		}
	}
}

// SweepOnce walks every running run (keyset pages of 200), then cancels holds of finished
// runs (T1), sends due notifications (T2) and records the sweep time. One run's error is
// logged and deferred with next_check_at; it never stops the other runs.
func (d *ChainDriver) SweepOnce(ctx context.Context) error {
	now := d.now()
	var (
		afterCreated time.Time
		afterID      string
	)
	for {
		runs, err := d.store.ListRunningChainRunsAfter(ctx, afterCreated, afterID, chainSweepPageSize)
		if err != nil {
			return fmt.Errorf("list running chain runs: %w", err)
		}
		for _, run := range runs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if run.NextCheckAt != nil && run.NextCheckAt.After(now) {
				continue
			}
			if err := d.ProcessRun(ctx, run.ID); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				d.logger.Printf("chain driver: run %s: %v (retrying later)", run.ID, err)
				if rerr := d.store.RecordChainCheckError(ctx, run.ID, d.interval, maxChainRetryDelay, now); rerr != nil {
					d.logger.Printf("chain driver: record retry for run %s: %v", run.ID, rerr)
				}
			}
		}
		if len(runs) < chainSweepPageSize {
			break
		}
		last := runs[len(runs)-1]
		afterCreated, afterID = last.CreatedAt, last.ID
	}

	// T1: holds left 'held' by a run that is no longer running.
	for {
		ids, err := d.store.CancelOrphanChainHolds(ctx)
		if err != nil {
			d.logger.Printf("chain driver: cancel orphan chain holds: %v", err)
			break
		}
		if len(ids) > 0 {
			d.logger.Printf("chain driver: cancelled holds of finished chain runs: %v", ids)
		}
		if len(ids) < store.MaxListLimit {
			break
		}
	}

	// Path overlaps follow finished runs, publish targets and the queue (docs/30).
	if err := d.store.RefreshPathOverlaps(ctx, d.now()); err != nil {
		d.logger.Printf("chain driver: refresh path overlaps: %v", err)
	}

	// T2: notifications.
	d.sendNotifications(ctx)

	return d.store.SetMeta(ctx, store.MetaKeyChainDriverLastSweep, d.now().UTC().Format(time.RFC3339Nano))
}

// ProcessRun reads one run, decides, plans admission when a step is to be created and
// commits the transition with AdvanceChain. A lost race (another sweep or an operator
// moved the run) commits nothing and is not an error.
func (d *ChainDriver) ProcessRun(ctx context.Context, runID string) error {
	snap, err := d.store.LoadChainSnapshot(ctx, runID)
	if err != nil {
		return err
	}
	if snap.Run.Status != store.ChainRunRunning {
		return nil
	}
	now := d.now()
	if settled, err := d.settleFixHead(ctx, snap, now); err != nil {
		return err
	} else if settled {
		if snap, err = d.store.LoadChainSnapshot(ctx, runID); err != nil {
			return err
		}
	}
	if settled, err := d.settleFixTree(ctx, snap, now); err != nil {
		return err
	} else if settled {
		if snap, err = d.store.LoadChainSnapshot(ctx, runID); err != nil {
			return err
		}
	}
	decide := func(s store.ChainSnapshot) store.ChainDecision { return chain.Decide(s, now, d.stallAfter) }
	planned := decide(*snap)

	params := store.AdvanceChainParams{
		RunID:       runID,
		Fingerprint: snap.Fingerprint(),
		Planned:     planned,
		Decide:      decide,
	}
	switch planned.Action {
	case store.ChainActionWait:
		if planned.Stalled {
			detail := fmt.Sprintf("step %d (%s) has not finished for more than %s", snap.Step.Seq, snap.Step.Step, d.stallAfter)
			if a := snap.Approval; a != nil && a.State == store.ChainApprovalPending {
				detail = fmt.Sprintf("seq %d is still waiting for %s after %s", a.Seq, a.Gate, d.stallAfter)
			}
			if ok, err := d.store.RecordChainStall(ctx, runID, snap.Run.Revision, detail); err != nil {
				return err
			} else if ok {
				d.logger.Printf("chain driver: run %s stalled at seq %d", runID, snap.Step.Seq)
			}
		}
		return nil
	case store.ChainActionAdvance:
		def, err := chain.DecodeStored(snap.Run.DefinitionJSON)
		if err != nil {
			stop := store.ChainDecision{Action: store.ChainActionStop, StopReason: store.ChainStopInternalInconsistency, StopDetail: err.Error()}
			params.StopOverride = &stop
			break
		}
		if def.Version == 2 && planned.NextStep == store.ChainStepPublish {
			params.Next = &store.ChainStepWrite{Publish: &store.ChainPublish{
				Repo: def.PublishRepo, RepoID: snap.Run.PublishRepoID, PR: snap.Target.PR,
				VerdictHash: snap.Artifact.RawSHA256, ExpectedSHA: snap.Artifact.ReviewedCommit,
			}}
			break
		}
		in := chain.StepInput{
			Run:        snap.Run,
			Step:       planned.NextStep,
			Seq:        snap.Run.CurrentSeq + 1,
			Round:      planned.NextRound,
			PrevJobID:  snap.Job.ID,
			PrevRound:  snap.Step.Round,
			PrevReview: snap.PrevReview,
		}
		if planned.NextStep == store.ChainStepReview || planned.NextStep == store.ChainStepDesignReview {
			in.ReviewOf = snap.Job
		}
		if in.ApprovalComment, err = d.approvalComment(ctx, snap, planned.NextStep); err != nil {
			return err
		}
		if g := def.ConvergenceGuard; g != nil && planned.NextStep == store.ChainStepReview {
			in.PrevFindings = chain.PreviousFindings(runID, snap.ReviewHistory, g.UnresolvedStreak)
		}
		if snap.StateTarget != nil {
			in.StatePR = snap.StateTarget.PR
		}
		if snap.StateHead != nil {
			in.LatestHead = snap.StateHead.HeadSHA
		}
		if snap.Target != nil {
			in.PublishPR = snap.Target.PR
		}
		if snap.Artifact != nil && (planned.NextStep == store.ChainStepFix || planned.NextStep == store.ChainStepPublish) {
			in.ReviewedCommit = snap.Artifact.ReviewedCommit
		}
		alloc, err := d.store.ChainWorktree(ctx, snap.Run)
		if err != nil {
			return err
		}
		if alloc != nil {
			ws := chain.ResolveWorkspace(def, alloc)
			in.Workspace = &ws
		}
		adm := d.adm
		if d.withholdDefinition(ctx, def) {
			adm = adm.Withholding()
		}
		w, reject, err := chain.PlanStep(ctx, adm, def, in)
		if err != nil {
			return err
		}
		if reject != nil {
			reason := store.ChainStopAdmissionRejected
			if errors.Is(reject, chain.ErrPreconditionReference) {
				reason = store.ChainStopInternalInconsistency
			}
			stop := store.ChainDecision{Action: store.ChainActionStop, StopReason: reason,
				StopDetail: fmt.Sprintf("%s step: %v", planned.NextStep, reject)}
			params.StopOverride = &stop
		} else {
			if err := d.inheritSession(ctx, runID, def, planned.NextStep, &w.Params); err != nil {
				return err
			}
			params.Next = &w
		}
	}

	if d.beforeAdvance != nil {
		d.beforeAdvance(runID)
	}
	res, err := d.store.AdvanceChain(ctx, params)
	if err != nil {
		return err
	}
	if !res.Applied {
		return nil
	}
	if planned.Action == store.ChainActionRequestApproval {
		d.logger.Printf("chain driver: run %s seq %d is waiting for %s", runID, res.Run.CurrentSeq, planned.NextStep)
		if d.approvalPush != nil {
			d.approvalPush(res.Run.Title, planned.NextStep)
		}
		return nil
	}
	switch {
	case res.JobID > 0:
		d.logger.Printf("chain driver: run %s seq %d → %s job #%d", runID, res.Run.CurrentSeq, planned.NextStep, res.JobID)
		d.notifyLauncher()
	case res.HeldID != "":
		d.logger.Printf("chain driver: run %s seq %d → %s held %s", runID, res.Run.CurrentSeq, planned.NextStep, res.HeldID)
	default:
		d.logger.Printf("chain driver: run %s is %s %s", runID, res.Run.Status, res.Run.StopReason)
	}
	return nil
}

// approvalComment is the human rejection the next step works from: the one on the review
// a fix answers, also for the re-review after that fix.
func (d *ChainDriver) approvalComment(ctx context.Context, snap *store.ChainSnapshot, next string) (string, error) {
	var review *store.ChainArtifact
	switch next {
	case store.ChainStepFix, store.ChainStepDesignFix:
		review = snap.Artifact
	case store.ChainStepReview:
		review = snap.PrevReview
	case store.ChainStepDesignReview:
		if snap.Step.Step == store.ChainStepDesignFix {
			return d.store.ChainDesignReworkComment(ctx, snap.Step)
		}
	}
	if review == nil || review.ApprovalState != store.ChainApprovalRejected {
		return "", nil
	}
	return d.store.ChainReworkComment(ctx, review.RunID, review.Seq)
}

// inheritSession lets a fix step continue the session of the job it fixes (Issue #176), and
// a reviewer step the session of its own earlier round (Issue #207). The two sides never
// share a lineage. Only a session started with the same agent, host and model is taken over;
// a reviewer that had an earlier round records why it was not.
func (d *ChainDriver) inheritSession(ctx context.Context, runID string, def *chain.Definition, step string, p *store.CreateJobParams) error {
	reviewer := store.IsReviewerStepName(step)
	var lineage []string
	switch step {
	case store.ChainStepFix:
		lineage = []string{store.ChainStepImplement, store.ChainStepFix, store.ChainStepResolve}
	case store.ChainStepDesignFix:
		lineage = []string{store.ChainStepDesign, store.ChainStepDesignFix}
	case store.ChainStepReview, store.ChainStepDesignReview:
		if t := def.Step(step); t != nil && t.FreshSession {
			return nil
		}
		lineage = []string{step}
	default:
		return nil
	}
	prev, err := d.store.LatestChainLineageJob(ctx, runID, lineage...)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if reason := d.sessionMismatch(prev, p, reviewer); reason != "" {
		if reviewer {
			p.SessionFallback = reason
		}
		return nil
	}
	p.SessionID, p.SessionSource = prev.SessionID, store.SessionSourceInherited
	p.SessionEndpoint, p.SessionAccount = prev.SessionEndpoint, prev.SessionAccount
	return nil
}

// sessionMismatch names why the job p cannot continue the session of prev, or returns "".
func (d *ChainDriver) sessionMismatch(prev *store.Job, p *store.CreateJobParams, reviewer bool) string {
	switch {
	case prev.Agent != p.Agent:
		return sessionFallbackAgentMismatch
	case prev.Model != p.Model:
		return sessionFallbackModelMismatch
	case prev.Host != p.Host:
		return sessionFallbackHostMismatch
	case prev.SessionID == "" ||
		(prev.SessionSource != store.SessionSourceCaptured && prev.SessionSource != store.SessionSourceInherited):
		return sessionFallbackNoSession
	case p.Model != "" && prev.LaunchedModel != p.Model:
		return sessionFallbackLaunchedModelMismatch
	}
	var host config.HostConfig
	if d.config != nil {
		host = d.config.Hosts[p.Host]
	}
	driver, err := adapter.ResolveDriver(d.config, host, p.Agent)
	// A reviewer also needs the fresh fallback for a resume the CLI rejects.
	if err != nil || driver.Resume == "" || (reviewer && strings.TrimSpace(driver.ResumeRejectPrefix) == "") {
		return sessionFallbackResumeUnsupported
	}
	return ""
}

func (d *ChainDriver) notifyLauncher() {
	if d.launcherNotify == nil {
		return
	}
	select {
	case d.launcherNotify <- struct{}{}:
	default:
	}
}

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
