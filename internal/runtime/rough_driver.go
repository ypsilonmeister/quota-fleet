package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// RoughDriverOptions configures the resident RoughDriver orchestrator.
type RoughDriverOptions struct {
	Config         *config.Config
	Store          *store.Store
	Admission      *admission.Admission
	Results        *rough.ResultsStore
	LauncherNotify chan<- struct{}
	WakeCh         chan struct{}
	Interval       time.Duration
	Now            func() time.Time
	Logger         *log.Logger
	SnapshotLoader func() (*quota.Snapshot, error)
}

// RoughDriver sequentially dispatches Todo and manual prompt turns for active Rough Tasks,
// binds 1:1 sessions across turns, and coordinates quota-wait holds and wakeups.
type RoughDriver struct {
	config         *config.Config
	store          *store.Store
	admission      *admission.Admission
	results        *rough.ResultsStore
	launcherNotify chan<- struct{}
	wakeCh         chan struct{}
	interval       time.Duration
	now            func() time.Time
	logger         *log.Logger
	snapshotLoader func() (*quota.Snapshot, error)
}

// NewRoughDriver constructs a RoughDriver.
func NewRoughDriver(opts RoughDriverOptions) *RoughDriver {
	interval := opts.Interval
	if interval <= 0 {
		interval = config.DefaultShepherdInterval
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	wakeCh := opts.WakeCh
	if wakeCh == nil {
		wakeCh = make(chan struct{}, 1)
	}
	return &RoughDriver{
		config:         opts.Config,
		store:          opts.Store,
		admission:      opts.Admission,
		results:        opts.Results,
		launcherNotify: opts.LauncherNotify,
		wakeCh:         wakeCh,
		interval:       interval,
		now:            nowFn,
		logger:         logger,
		snapshotLoader: opts.SnapshotLoader,
	}
}

// Wake requests an immediate RoughDriver sweep without blocking.
func (d *RoughDriver) Wake() {
	if d == nil || d.wakeCh == nil {
		return
	}
	select {
	case d.wakeCh <- struct{}{}:
	default:
	}
}

// Run periodically executes SweepOnce and wakes early on event notifications until ctx is done.
func (d *RoughDriver) Run(ctx context.Context) error {
	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-d.wakeCh:
			if err := d.SweepOnce(ctx); err != nil && ctx.Err() == nil {
				d.logger.Printf("rough driver sweep error: %v", err)
			}
		case <-ticker.C:
			if err := d.SweepOnce(ctx); err != nil && ctx.Err() == nil {
				d.logger.Printf("rough driver sweep error: %v", err)
			}
		}
	}
}

// SweepOnce reconciles active rough tasks, settles completed/failed/cancelled runs,
// and dispatches the next pending item when eligible.
func (d *RoughDriver) SweepOnce(ctx context.Context) error {
	if _, err := d.store.CancelOrphanRoughHolds(ctx); err != nil && ctx.Err() == nil {
		d.logger.Printf("rough driver cancel orphan holds: %v", err)
	}

	tasks, err := d.store.ListActiveRoughTasks(ctx)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := d.advanceTask(ctx, task); err != nil && ctx.Err() == nil {
			d.logger.Printf("rough driver task %s error: %v", task.ID, err)
		}
	}
	return nil
}

func (d *RoughDriver) advanceTask(ctx context.Context, task *store.RoughTask) error {
	// 1. Check whether the latest run is still unsettled and sync/settle it.
	if task.CurrentRunSeq > 0 {
		run, err := d.store.GetRoughTaskRun(ctx, task.ID, task.CurrentRunSeq)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if run != nil && (run.Status == store.RoughRunQueued || run.Status == store.RoughRunQuotaWaiting || run.Status == store.RoughRunRunning) {
			settleParams := store.SettleRoughRunParams{
				TaskID: task.ID,
				RunSeq: run.Seq,
			}
			if run.JobID != nil {
				job, jerr := d.store.GetJob(ctx, *run.JobID)
				if jerr == nil && job.Status == store.StatusDone {
					zero := 0
					settleParams.ExitCode = &zero
					outText := ""
					if d.results != nil && run.ArtifactsRelDir != "" {
						if txt, ok, rerr := d.results.ReadOutput(run.ArtifactsRelDir); rerr == nil && ok {
							outText = txt
						}
					}
					if outText == "" {
						outText = job.ResultText
					}
					if run.Kind == store.RoughItemTodo {
						sr := rough.ParseSelfReport(outText)
						settleParams.SelfReportStatus = sr.Status
						settleParams.SelfReportSummary = sr.Summary
						settleParams.SelfReportExplicit = sr.Explicit
					} else {
						sr := rough.ParseSelfReport(outText)
						settleParams.SelfReportStatus = rough.SelfReportDone
						settleParams.SelfReportSummary = sr.Summary
					}
				}
			}
			settled, err := d.store.SettleRoughRun(ctx, settleParams)
			if err != nil {
				return err
			}
			if !settled {
				return nil
			}
			// Reload task after settlement to observe updated status, session_id, and revision.
			task, err = d.store.GetRoughTask(ctx, task.ID)
			if err != nil {
				return err
			}
		}
	}

	// 2. Only running or pre-lock quota_waiting tasks dispatch the next item.
	if task.Status != store.RoughTaskRunning && task.Status != store.RoughTaskQuotaWaiting {
		return nil
	}

	nextItem, err := d.store.NextPendingRoughItem(ctx, task.ID, task.RunMode)
	if err != nil {
		return err
	}
	if nextItem == nil {
		_, err := d.store.MarkRoughTaskIdleIfDone(ctx, task.ID, task.Revision)
		return err
	}

	// 3. Resolve provider/model/pool (either already locked or initial auto-selection).
	agent := task.Agent
	model := task.Model
	pool := task.Pool
	effort := task.Effort
	selMode := task.SelectionMode
	selReason := task.SelectionReason
	lockProvider := !task.ProviderLocked

	var (
		snap     *quota.Snapshot
		snapErr  error
		snapRead bool
	)
	loadSnap := func() (*quota.Snapshot, error) {
		if snapRead {
			return snap, snapErr
		}
		snapRead = true
		if d.snapshotLoader != nil {
			snap, snapErr = d.snapshotLoader()
			return snap, snapErr
		}
		if d.config != nil && strings.TrimSpace(d.config.Quota.UsageFile) != "" {
			snap, snapErr = quota.LoadUsageFileWithFormat(d.config.Quota.UsageFile, d.config.Quota.EffectiveUsageFormat())
			return snap, snapErr
		}
		return nil, nil
	}

	evalOpts := d.buildEvalOptions(ctx, &snap, &snapErr, loadSnap)

	if !task.ProviderLocked {
		s, serr := loadSnap()
		sel, err := rough.SelectInitialProvider(rough.SelectInput{
			Host:     task.Host,
			Agent:    task.Agent,
			Model:    task.Model,
			Pool:     task.Pool,
			Weight:   task.Weight,
			Config:   d.config,
			Usage:    s,
			UsageErr: serr,
			Eval:     evalOpts,
			GateMode: d.gateMode(),
		})
		if err != nil {
			return err
		}
		if sel.WaitForQuota {
			return d.store.MarkRoughTaskQuotaWaiting(ctx, task.ID, task.Revision, sel.WaitReason)
		}
		agent, model, pool = sel.Agent, sel.Model, sel.Pool
		selMode, selReason = sel.SelectionMode, sel.SelectionReason
		lockProvider = true
	}

	// 4. Build turn prompt.
	var promptText string
	if nextItem.Kind == store.RoughItemPrompt {
		promptText = rough.BuildManualPrompt(nextItem.Body, task.PendingHandoffNote)
	} else {
		promptText = rough.BuildTodoPrompt(nextItem.Title, nextItem.Body, task.PendingHandoffNote)
	}

	nextSeq := task.CurrentRunSeq + 1
	relDir := rough.RunRelDir(task.ID, nextSeq)
	jobParams := store.CreateJobParams{
		Title:              fmt.Sprintf("[%s] %s", task.Title, nextItem.Title),
		Agent:              agent,
		Host:               task.Host,
		Workdir:            task.Workdir,
		Instructions:       promptText,
		AcceptanceCriteria: "",
		Model:              model,
		Pool:               pool,
		AltPools:           nil, // strict no-failover
		Effort:             effort,
		SelectedAgent:      agent,
		SelectedModel:      model,
		SelectedPool:       pool,
		SelectionMode:      selMode,
		SelectionReason:    selReason,
		CreatedBy:          task.CreatedBy,
	}

	// 5. Evaluate pre-launch Quota Gate (for enforce mode, fixed pool only, alt_pools=nil).
	var (
		hold         bool
		holdReason   string
		holdSnapshot string
		gateDec      *store.GateDecision
	)
	if d.gateMode() == config.GateModeEnforce && pool != "" {
		s, serr := loadSnap()
		gOpts := evalOpts.ForGate(false)
		ge := quota.EvaluateGate(pool, nil, s, gOpts)
		if serr != nil && !ge.LocallyBlocked() && !ge.Bypassed {
			ge.Decision = quota.DecisionUnknown
			ge.Reason = quota.ReasonSnapshotError
			ge.Detail = serr.Error()
		}
		gateDec = &store.GateDecision{
			Mode:          config.GateModeEnforce,
			RequestedPool: ge.RequestedPool,
			AltPools:      nil,
			Decision:      string(ge.Decision),
			BlockedBy:     ge.BlockedBy,
			SelectedPool:  ge.SelectedPool,
			Bypassed:      ge.Bypassed,
			Reason:        quota.FormatDecisionReason(ge),
			MeasuredAt:    ge.MeasuredAt,
			DecidedAt:     ge.DecidedAt,
		}
		if !ge.CanRelease() {
			hold = true
			holdReason = formatNotReleasableReason(ge, d.staleAfter())
			holdSnapshot = quota.SummarizeEvaluation(ge)
		}
	}

	res, err := d.store.DispatchRoughTurn(ctx, store.DispatchRoughTurnParams{
		TaskID:           task.ID,
		ExpectedRevision: task.Revision,
		ItemID:           nextItem.ID,
		ItemKind:         nextItem.Kind,
		PromptText:       promptText,
		Agent:            agent,
		Model:            model,
		Pool:             pool,
		Effort:           effort,
		SelectionMode:    selMode,
		SelectionReason:  selReason,
		LockProvider:     lockProvider,
		ArtifactsRelDir:  relDir,
		JobParams:        jobParams,
		Hold:             hold,
		HoldPool:         pool,
		HoldReason:       holdReason,
		HoldSnapshot:     holdSnapshot,
		Gate:             gateDec,
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil
		}
		return err
	}
	if res.Job != nil {
		d.notifyLauncher()
	}
	return nil
}

func (d *RoughDriver) buildEvalOptions(ctx context.Context, snap **quota.Snapshot, snapErr *error, loadSnap func() (*quota.Snapshot, error)) quota.EvalOptions {
	opts := quota.EvalOptions{
		Now:        d.now().UTC(),
		StaleAfter: d.staleAfter(),
		Format:     d.usageFormat(),
	}
	if d.config != nil {
		opts.Pools = d.config.Pools
	}
	if d.store.CooldownsEnabled() {
		s, err := loadSnap()
		if err != nil {
			s = nil
		}
		_ = d.store.LoadCooldowns(ctx, s, &opts)
	}
	return opts
}

func (d *RoughDriver) gateMode() string {
	if d.config == nil {
		return config.GateModeOff
	}
	return d.config.Quota.EffectiveGateMode()
}

func (d *RoughDriver) usageFormat() string {
	if d.config == nil {
		return config.UsageFormatLegacy
	}
	return d.config.Quota.EffectiveUsageFormat()
}

func (d *RoughDriver) staleAfter() time.Duration {
	if d.config == nil {
		return config.DefaultQuotaStaleAfter
	}
	return d.config.Quota.EffectiveStaleAfter()
}

func (d *RoughDriver) notifyLauncher() {
	if d.launcherNotify == nil {
		return
	}
	select {
	case d.launcherNotify <- struct{}{}:
	default:
	}
}
