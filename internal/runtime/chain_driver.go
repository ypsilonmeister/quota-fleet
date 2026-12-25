package runtime

import (
	"context"
	"fmt"
	"log"
	"time"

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
		next, stop, err := d.planNextStep(ctx, snap, planned)
		if err != nil {
			return err
		}
		params.Next = next
		params.StopOverride = stop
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

func (d *ChainDriver) notifyLauncher() {
	if d.launcherNotify == nil {
		return
	}
	select {
	case d.launcherNotify <- struct{}{}:
	default:
	}
}
