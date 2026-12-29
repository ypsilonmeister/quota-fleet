package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
	"github.com/ypsilonmeister/quota-fleet/internal/usagestats"
)

// Options configures the resident Runtime bundle (Dispatcher, Launcher, Shepherd, Reconciler, GateChecker, AgentChecker).
type Options struct {
	Store     *store.Store
	Adapter   adapter.Adapter
	Evaluator evaluator.Evaluator
	Notifier  Notifier
	Config    *config.Config
	// SecretScanner is used by the publish step (docs/28); nil builds one from Config.
	SecretScanner       *secretscan.Scanner
	InstanceID          string
	StateDir            string
	DeliveriesDir       string
	MaxClaimed          int
	AttemptsCap         int
	MaxEvalRetries      int
	DispatchInterval    time.Duration
	ShepherdInterval    time.Duration
	ReconcileInterval   time.Duration
	StaleClaimedAfter   time.Duration
	SignalMaxBytes      int64
	GateMode            string
	QuotaUsageFile      string
	QuotaUsageFormat    string
	Pace                config.PaceConfig
	QuotaStaleAfter     time.Duration
	GateCheckInterval   time.Duration
	AgentsCheckInterval time.Duration
	ModelsCheckInterval time.Duration
	Pools               map[string]config.PoolConfig
	SnapshotLoader      func() (*quota.Snapshot, error)
	// HistoryEnabled records the replay inputs (docs/29); HistoryRetention bounds them.
	HistoryEnabled   bool
	HistoryRetention time.Duration
	Now              func() time.Time
	Logger           *log.Logger

	// SelectorMode feeds the Chain Driver's admission (same as POST /jobs, docs/22 §4.4).
	SelectorMode string
	// ChainSweepInterval / ChainStallAfter configure the Chain Driver (docs/22 §6).
	ChainSweepInterval time.Duration
	ChainStallAfter    time.Duration
	// ChainApprovalPush is told about a new chain approval request (web push).
	ChainApprovalPush func(title, gate string)
	// RoughSweepInterval configures the RoughDriver sweep period (default shepherd_interval).
	RoughSweepInterval time.Duration
	// RoughResults optionally overrides the ResultsStore for rough task per-run outputs.
	RoughResults *rough.ResultsStore
}

// Runtime bundles and coordinates the lifecycle of all resident components.
type Runtime struct {
	Dispatcher   *Dispatcher
	Launcher     *Launcher
	Shepherd     *Shepherd
	Reconciler   *Reconciler
	GateChecker  *GateChecker
	AgentChecker *AgentVersionChecker
	ModelProber  *AgentModelProber
	ChainDriver  *ChainDriver
	RoughDriver  *RoughDriver
	RoughResults *rough.ResultsStore
	// ReviewOutcomes is nil unless chains.outcomes is enabled.
	ReviewOutcomes *ReviewOutcomeChecker
	// Integration is nil unless chains.integration lists a repository (docs/30).
	Integration *IntegrationQueue
	// Worktrees is nil when the adapter cannot reach workers (docs/28).
	Worktrees *WorktreeJanitor
	// Artifacts is nil when the adapter does not expose a Transport.
	Artifacts *ArtifactJanitor

	hostChecker *hostChecker
	recorder    *snapshotRecorder
	notifyCh    chan struct{}
	logger      *log.Logger

	mu         sync.Mutex
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	started    bool
	usageStats *usagestats.Loop
}

// New constructs a Runtime from opts, wiring Dispatcher, Launcher, Shepherd, and Reconciler together.
func New(opts Options) (*Runtime, error) {
	if opts.Store == nil {
		return nil, errors.New("runtime: Store must not be nil")
	}
	if opts.Adapter == nil {
		return nil, errors.New("runtime: Adapter must not be nil")
	}
	eval := opts.Evaluator
	if eval == nil {
		return nil, errors.New("runtime: Evaluator must not be nil")
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}

	deliveriesDir := opts.DeliveriesDir
	if deliveriesDir == "" {
		if opts.StateDir != "" {
			deliveriesDir = filepath.Join(opts.StateDir, "deliveries")
		} else {
			deliveriesDir = "deliveries"
		}
	}
	notifier := opts.Notifier
	if notifier == nil {
		notifier = NewFileNotifier(deliveriesDir, opts.Store)
	}

	signalPath := ""
	if opts.StateDir != "" {
		signalPath = filepath.Join(opts.StateDir, "signal.jsonl")
	}

	maxClaimed := opts.MaxClaimed
	if maxClaimed <= 0 {
		maxClaimed = 1
	}
	attemptsCap := opts.AttemptsCap
	if attemptsCap <= 0 {
		attemptsCap = 3
	}

	dispatchInterval := opts.DispatchInterval
	if dispatchInterval <= 0 {
		dispatchInterval = config.DefaultDispatchInterval
	}
	shepherdInterval := opts.ShepherdInterval
	if shepherdInterval <= 0 {
		shepherdInterval = config.DefaultShepherdInterval
	}
	reconcileInterval := opts.ReconcileInterval
	if reconcileInterval <= 0 {
		reconcileInterval = config.DefaultReconcileInterval
	}
	staleAfter := opts.StaleClaimedAfter
	if staleAfter <= 0 {
		staleAfter = config.DefaultStaleClaimedAfter
	}
	signalMaxBytes := opts.SignalMaxBytes
	if signalMaxBytes <= 0 {
		signalMaxBytes = config.DefaultSignalMaxBytes
	}

	notifyCh := make(chan struct{}, 1)
	roughWakeCh := make(chan struct{}, 1)
	roughResults := opts.RoughResults
	if roughResults == nil && opts.StateDir != "" {
		roughResults = rough.NewResultsStore(config.EffectiveRoughResultsDir(opts.StateDir))
	}
	var hostFAProvider adapter.HostFileAccessProvider
	if p, ok := opts.Adapter.(adapter.HostFileAccessProvider); ok {
		hostFAProvider = p
	}
	usageMu := &sync.Mutex{}

	dispatcher := NewDispatcher(DispatcherOptions{
		Store:          opts.Store,
		NotifyCh:       notifyCh,
		SignalPath:     signalPath,
		SignalMaxBytes: signalMaxBytes,
		InstanceID:     opts.InstanceID,
		Interval:       dispatchInterval,
		Logger:         logger,
	})
	launcher := NewLauncher(LauncherOptions{
		Config:       opts.Config,
		Store:        opts.Store,
		Adapter:      opts.Adapter,
		HostAccess:   hostFAProvider,
		RoughResults: roughResults,
		UsageMu:      usageMu,
		NotifyCh:     notifyCh,
		MaxClaimed:   maxClaimed,
		Now:          opts.Now,
		Logger:       logger,
	})
	shepherd := NewShepherd(ShepherdOptions{
		Config:         opts.Config,
		Store:          opts.Store,
		Adapter:        opts.Adapter,
		HostAccess:     hostFAProvider,
		RoughResults:   roughResults,
		RoughNotify:    roughWakeCh,
		UsageMu:        usageMu,
		Evaluator:      eval,
		Notifier:       notifier,
		LauncherNotify: notifyCh,
		Interval:       shepherdInterval,
		MaxEvalRetries: opts.MaxEvalRetries,
		Now:            opts.Now,
		Logger:         logger,
	})
	chainInterval := opts.ChainSweepInterval
	if chainInterval <= 0 {
		chainInterval = shepherdInterval
	}
	adm := admission.New(admission.Options{
		CheckModelLaunch: func(job *store.Job) error { return adapter.CheckModelLaunch(opts.Config, job) },

		Store:        opts.Store,
		GateMode:     opts.GateMode,
		SelectorMode: opts.SelectorMode,
		Pace:         opts.Pace,
		Pools:        opts.Pools,
		StaleAfter:   opts.QuotaStaleAfter,
		UsageFile:    opts.QuotaUsageFile,
		UsageFormat:  opts.QuotaUsageFormat,
		Now:          opts.Now,
		LoadSnapshot: opts.SnapshotLoader,
		GetJob:       opts.Store.GetJob,
		Logger:       logger,
	})
	// Issue #56: requeued jobs pass the Gate again before they are claimed. The Gate is
	// installed unconditionally: jobs requeued earlier stay in the queue even after requeue
	// is switched off, and they must not bypass the snapshot check (fail-closed in enforce).
	opts.Store.SetRequeueGate(NewRequeueGate(adm, logger))
	for _, w := range opts.Config.RequeueWarnings() {
		logger.Printf("WARNING: %s", w)
	}
	chainDriver := NewChainDriver(ChainDriverOptions{
		Config:         opts.Config,
		Store:          opts.Store,
		Admission:      adm,
		Notifier:       notifier,
		LauncherNotify: notifyCh,
		Interval:       chainInterval,
		StallAfter:     opts.ChainStallAfter,
		ApprovalPush:   opts.ChainApprovalPush,
		Now:            opts.Now,
		Logger:         logger,
		SecretScanner:  opts.SecretScanner,
	})
	// Entries of repositories removed from the configuration stop protecting worktrees.
	if err := opts.Store.SyncIntegrationRepos(context.Background(), opts.Config.IntegrationRepositories()); err != nil {
		return nil, fmt.Errorf("runtime: sync integration repositories: %w", err)
	}
	workdirs, _ := opts.Adapter.(adapter.WorkdirFileAccessProvider)
	var integrationQueue *IntegrationQueue
	if opts.Config != nil {
		integrationQueue = NewIntegrationQueue(chainDriver, workdirs)
	}
	reconciler := NewReconciler(ReconcilerOptions{
		Store:                 opts.Store,
		Adapter:               opts.Adapter,
		Shepherd:              shepherd,
		Evaluator:             eval,
		LauncherNotify:        notifyCh,
		MaxEvalRetries:        opts.MaxEvalRetries,
		Notifier:              notifier,
		Interval:              reconcileInterval,
		StaleClaimedAfter:     staleAfter,
		AttemptsCap:           attemptsCap,
		Now:                   opts.Now,
		Logger:                logger,
		ChainDriverStaleAfter: 3 * chainInterval,
	})
	gateChecker := NewGateChecker(GateCheckerOptions{
		LauncherNotify: notifyCh,
		Store:          opts.Store,
		GateMode:       opts.GateMode,
		UsageFile:      opts.QuotaUsageFile,
		UsageFormat:    opts.QuotaUsageFormat,
		Pace:           opts.Pace,
		StaleAfter:     opts.QuotaStaleAfter,
		Pools:          opts.Pools,
		Interval:       opts.GateCheckInterval,
		Now:            opts.Now,
		Logger:         logger,
		SnapshotLoader: opts.SnapshotLoader,
	})

	agentChecker := NewAgentVersionChecker(AgentVersionCheckerOptions{
		Store:    opts.Store,
		Config:   opts.Config,
		Provider: hostFAProvider,
		Notifier: notifier,
		Interval: opts.AgentsCheckInterval,
		Now:      opts.Now,
		Logger:   logger,
	})
	modelProber := NewAgentModelProber(AgentModelProberOptions{
		Store:    opts.Store,
		Config:   opts.Config,
		Provider: hostFAProvider,
		Interval: opts.ModelsCheckInterval,
		Now:      opts.Now,
		Logger:   logger,
	})

	var checker *hostChecker
	if opts.Config != nil && len(opts.Config.Hosts) > 0 && hostFAProvider != nil {
		checker = &hostChecker{cfg: opts.Config, store: opts.Store, provider: hostFAProvider,
			requests: make(chan string, len(opts.Config.Hosts)), logger: logger, notifier: notifier,
			wake: shepherd.notifyLauncher}
		launcher.probeHost = checker.request
		shepherd.probeHost = checker.request
		reconciler.probeHost = checker.request
		reconciler.hostHeartbeat = time.Now()
	}

	var recorder *snapshotRecorder
	if opts.HistoryEnabled {
		recorder = newSnapshotRecorder(opts, logger)
	}

	var janitor *WorktreeJanitor
	if cleaner, ok := opts.Adapter.(adapter.WorktreeCleaner); ok {
		janitor = NewWorktreeJanitor(opts.Store, cleaner, opts.Config, notifier, logger)
	}

	var artifactJanitor *ArtifactJanitor
	if tp, ok := opts.Adapter.(adapter.ArtifactTransportProvider); ok {
		artifactJanitor = NewArtifactJanitor(opts.Store, tp.Transport(), opts.Config, opts.StateDir, opts.Now, logger)
	}

	roughInterval := opts.RoughSweepInterval
	if roughInterval <= 0 {
		roughInterval = shepherdInterval
	}
	roughDriver := NewRoughDriver(RoughDriverOptions{
		Config:         opts.Config,
		Store:          opts.Store,
		Admission:      adm,
		Results:        roughResults,
		LauncherNotify: notifyCh,
		WakeCh:         roughWakeCh,
		Interval:       roughInterval,
		Now:            opts.Now,
		Logger:         logger,
		SnapshotLoader: opts.SnapshotLoader,
	})

	return &Runtime{
		recorder:     recorder,
		Integration:  integrationQueue,
		Worktrees:    janitor,
		Artifacts:    artifactJanitor,
		hostChecker:  checker,
		Dispatcher:   dispatcher,
		Launcher:     launcher,
		Shepherd:     shepherd,
		Reconciler:   reconciler,
		GateChecker:  gateChecker,
		AgentChecker: agentChecker,
		ModelProber:  modelProber,
		ChainDriver:  chainDriver,
		RoughDriver:  roughDriver,
		RoughResults: roughResults,
		usageStats:   newUsageStatsLoop(opts, logger),
		notifyCh:     notifyCh,
		logger:       logger,

		ReviewOutcomes: NewReviewOutcomeChecker(opts.Config, opts.Store, opts.Now, logger),
	}, nil
}

// Start launches Dispatcher, Launcher, Shepherd, Reconciler, and (when enforce) GateChecker in background goroutines.
// Call Stop to gracefully shut down and wait for all goroutines to exit.
func (r *Runtime) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return errors.New("runtime already started")
	}

	runCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.started = true

	components := []struct {
		name string
		fn   func(context.Context) error
	}{
		{"dispatcher", r.Dispatcher.Run},
		{"launcher", r.Launcher.Run},
		{"shepherd", r.Shepherd.Run},
		{"reconciler", r.Reconciler.Run},
	}
	if r.hostChecker != nil {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"host-checker", r.hostChecker.run})
	}
	if r.ChainDriver != nil {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"chain-driver", r.ChainDriver.Run})
	}
	if r.RoughDriver != nil {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"rough-driver", r.RoughDriver.Run})
	}
	if r.Integration != nil {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"integration-queue", r.Integration.Run})
	}
	if r.ReviewOutcomes != nil {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"review-outcomes", r.ReviewOutcomes.Run})
	}
	if r.Worktrees != nil {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"worktree-janitor", r.Worktrees.Run})
	}
	if r.Artifacts != nil && r.Artifacts.Enabled() {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"artifact-janitor", r.Artifacts.Run})
	}
	if r.GateChecker != nil && r.GateChecker.Enabled() {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"gate", r.GateChecker.Run})
	}
	if r.recorder != nil {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"history", r.recorder.Run})
	}
	if r.AgentChecker != nil && r.AgentChecker.Enabled() {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"agent-versions", r.AgentChecker.Run})
	}
	if r.ModelProber != nil && r.ModelProber.Enabled() {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"agent-models", r.ModelProber.Run})
	}

	if r.usageStats != nil {
		components = append(components, struct {
			name string
			fn   func(context.Context) error
		}{"usage-stats", r.usageStats.Run})
	}

	for _, comp := range components {
		c := comp
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			if err := c.fn(runCtx); err != nil && runCtx.Err() == nil {
				r.logger.Printf("runtime component %s exited with error: %v", c.name, err)
			}
		}()
	}

	return nil
}

// Stop cancels all resident goroutines and waits until every component has exited.
func (r *Runtime) Stop() {
	r.mu.Lock()
	cancel := r.cancel
	started := r.started
	r.mu.Unlock()

	if !started {
		return
	}
	if cancel != nil {
		cancel()
	}
	r.wg.Wait()

	r.mu.Lock()
	r.started = false
	r.cancel = nil
	r.mu.Unlock()
}

// Run starts all resident components, blocks until ctx is cancelled, and waits
// for a clean graceful shutdown before returning.
func (r *Runtime) Run(ctx context.Context) error {
	if err := r.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	r.Stop()
	return nil
}

// --- shared package helpers ---

func checkActiveWork(ctx context.Context, st *store.Store) (map[store.Status]int64, bool, error) {
	counts, err := st.CountByStatus(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("count jobs by status: %w", err)
	}
	undel, err := st.ListUndelivered(ctx, 1)
	if err != nil {
		return nil, false, fmt.Errorf("probe undelivered jobs: %w", err)
	}
	return counts, len(undel) > 0, nil
}

func hasAnyActive(counts map[store.Status]int64, hasUndel bool) bool {
	if hasUndel {
		return true
	}
	return counts[store.StatusClaimed] > 0 ||
		counts[store.StatusQueued] > 0 ||
		counts[store.StatusWaiting] > 0
}

func listAllByStatus(ctx context.Context, st *store.Store, status store.Status) ([]*store.Job, error) {
	var all []*store.Job
	var cursor int64
	for {
		page, err := st.ListJobs(ctx, store.ListJobsFilter{
			Status: status,
			Cursor: cursor,
			Limit:  store.MaxListLimit,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page.Jobs...)
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	return all, nil
}

func deliverAndMark(ctx context.Context, st *store.Store, notifier Notifier, job *store.Job) error {
	if job == nil {
		return nil
	}
	if notifier != nil {
		if err := notifier.Deliver(ctx, job); err != nil {
			return err
		}
	}
	// Idempotent fallback in case a custom Notifier does not call MarkDelivered itself.
	if _, err := st.MarkDelivered(ctx, job.ID); err != nil {
		return err
	}
	return nil
}

// newUsageStatsLoop aggregates consumption statistics in every mode (docs/28).
func newUsageStatsLoop(opts Options, logger *log.Logger) *usagestats.Loop {
	if opts.Store == nil || opts.Config == nil {
		return nil
	}
	sel := opts.Config.Chains.ModelSelection
	return &usagestats.Loop{
		Store: opts.Store, Pools: opts.Config.Pools, Window: sel.EffectiveWindow(),
		Interval: sel.EffectiveRefreshInterval(), Now: opts.Now, Logger: logger,
	}
}
