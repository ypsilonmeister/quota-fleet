package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const maxLastErrorLogBytes = 512

// ShepherdOptions configures a Shepherd.
type ShepherdOptions struct {
	Config         *config.Config
	Store          *store.Store
	Adapter        adapter.Adapter
	HostAccess     adapter.HostFileAccessProvider
	RoughResults   *rough.ResultsStore
	RoughNotify    chan<- struct{}
	UsageMu        *sync.Mutex
	Evaluator      evaluator.Evaluator
	Notifier       Notifier
	LauncherNotify chan<- struct{}
	Interval       time.Duration
	MaxEvalRetries int
	Now            func() time.Time
	Logger         *log.Logger
}

type evalFailureState struct {
	claimedBy string
	count     int
}

type usageEndCacheEntry struct {
	claimedBy   string
	measurement *store.UsageMeasurement
}

// Shepherd periodically inspects claimed jobs, evaluates exited runs, transitions them
// to done or failed, delivers results via Notifier, and signals Launcher when slots open.
type Shepherd struct {
	probeHost      func(string)
	config         *config.Config
	store          *store.Store
	adapter        adapter.Adapter
	hostAccess     adapter.HostFileAccessProvider
	roughResults   *rough.ResultsStore
	roughNotify    chan<- struct{}
	usageMu        *sync.Mutex
	usageTimeout   time.Duration
	evaluator      evaluator.Evaluator
	notifier       Notifier
	launcherNotify chan<- struct{}
	interval       time.Duration
	maxEvalRetries int
	now            func() time.Time
	logger         *log.Logger

	evalMu            sync.Mutex
	evalFailures      map[int64]evalFailureState
	captureFailures   map[int64]evalFailureState
	guardFailures     map[int64]evalFailureState
	usageEndAttempted map[int64]usageEndCacheEntry

	finishMu  sync.Mutex
	finishing map[int64]bool

	// GitHub state acceptance checks (docs/25).
	stateGitHub *stateGitHub
	stateSlots  chan struct{}
	stateMu     sync.Mutex
	stateWG     sync.WaitGroup
}

// NewShepherd creates a new Shepherd.
func NewShepherd(opts ShepherdOptions) *Shepherd {
	interval := opts.Interval
	if interval <= 0 {
		interval = config.DefaultShepherdInterval
	}
	maxEvalRetries := opts.MaxEvalRetries
	if maxEvalRetries <= 0 {
		maxEvalRetries = config.DefaultEvaluatorMaxEvalRetries
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	return &Shepherd{
		config:            opts.Config,
		store:             opts.Store,
		adapter:           opts.Adapter,
		hostAccess:        opts.HostAccess,
		roughResults:      opts.RoughResults,
		roughNotify:       opts.RoughNotify,
		usageMu:           opts.UsageMu,
		usageTimeout:      DefaultUsagePluginTimeout,
		evaluator:         opts.Evaluator,
		notifier:          opts.Notifier,
		launcherNotify:    opts.LauncherNotify,
		interval:          interval,
		maxEvalRetries:    maxEvalRetries,
		now:               nowFn,
		logger:            logger,
		evalFailures:      make(map[int64]evalFailureState),
		usageEndAttempted: make(map[int64]usageEndCacheEntry),
		finishing:         make(map[int64]bool),
		stateGitHub:       newStateGitHub(opts.Config),
		stateSlots:        make(chan struct{}, stateCheckParallel),
	}
}

// Run periodically executes SweepOnce until ctx is cancelled.
func (s *Shepherd) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// No attempt starts once the context is done; wait for the running ones.
			s.stateMu.Lock()
			s.stateMu.Unlock() //nolint:staticcheck // barrier against a concurrent Add
			s.stateWG.Wait()
			return nil
		case <-ticker.C:
			if err := s.SweepOnce(ctx); err != nil && ctx.Err() == nil {
				s.logger.Printf("shepherd sweep error: %v", err)
			}
		}
	}
}

// SweepOnce inspects active claimed jobs. When active Store counts are all zero,
// detailed inspection is skipped immediately (design §1.1).
func (s *Shepherd) SweepOnce(ctx context.Context) error {
	counts, hasUndel, err := checkActiveWork(ctx, s.store)
	if err != nil {
		return err
	}
	if !hasAnyActive(counts, hasUndel) {
		return nil
	}
	if counts[store.StatusClaimed] == 0 {
		return nil
	}

	claimedJobs, err := listAllByStatus(ctx, s.store, store.StatusClaimed)
	if err != nil {
		return fmt.Errorf("list claimed jobs: %w", err)
	}

	for _, job := range claimedJobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.handleClaimedJob(ctx, job)
	}
	return nil
}

func (s *Shepherd) handleClaimedJob(ctx context.Context, job *store.Job) {
	state, epoch, phase, err := inspectHostJob(ctx, s.store, s.adapter, job, false)
	if phase == "preparing" || phase == "checking" || errors.Is(err, store.ErrConflict) {
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			noteHostStatusError(ctx, s.store, job, s.probeHost, s.logger)
			s.logger.Printf("shepherd status error for job #%d: %v", job.ID, err)
		}
		return
	}

	switch state.State {
	case adapter.StateRunning:
		recordHostStatus(ctx, s.store, job, epoch, true, false, s.logger)
		s.notifyLauncher()
		return
	case adapter.StateMissing:
		if job.LaunchTracked && phase == "intent" {
			recordHostStatus(ctx, s.store, job, 0, false, true, s.logger)
		}
		// Missing claimed jobs are handled by Reconciler.
		return
	case adapter.StateExited:
		s.finishExitedJob(ctx, job, state)
	default:
		s.logger.Printf("shepherd unexpected state %q for job #%d", state.State, job.ID)
	}
}

func (s *Shepherd) finishExitedJob(ctx context.Context, job *store.Job, state adapter.RunState) {
	s.finishExitedJobFrom(ctx, job, state, "shepherd")
}

func (s *Shepherd) acquireFinishing(jobID int64) bool {
	s.finishMu.Lock()
	defer s.finishMu.Unlock()
	if s.finishing == nil {
		s.finishing = make(map[int64]bool)
	}
	if s.finishing[jobID] {
		return false
	}
	s.finishing[jobID] = true
	return true
}

func (s *Shepherd) releaseFinishing(jobID int64) {
	s.finishMu.Lock()
	defer s.finishMu.Unlock()
	delete(s.finishing, jobID)
}

func appendRecoveryNote(resultText, source string) string {
	if source != "reconciler" {
		return resultText
	}
	if strings.TrimSpace(resultText) == "" {
		return "recovered_by: reconciler"
	}
	return resultText + "\nrecovered_by: reconciler"
}

// finishExitedJobFrom collects evidence, runs acceptance evaluation (for exit 0 or unknown exit),
// commits done/failed, wakes Launcher, and delivers the terminal job. It returns the committed
// terminal job or nil if another worker is already finishing it, evaluation is pending retry,
// or ownership was lost. A job requeued after a rate limit (Issue #56) is returned with
// status queued and is not delivered.
func (s *Shepherd) finishExitedJobFrom(ctx context.Context, job *store.Job, state adapter.RunState, source string) *store.Job {
	if source == "" {
		source = "shepherd"
	}
	if !s.acquireFinishing(job.ID) {
		return nil
	}
	defer s.releaseFinishing(job.ID)

	current, err := s.store.GetJob(ctx, job.ID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			s.logger.Printf("%s recheck job #%d error: %v", source, job.ID, err)
		}
		return nil
	}
	if current.Status != store.StatusClaimed || current.ClaimedBy != job.ClaimedBy {
		return nil
	}
	if !s.ensureUsageEndRecorded(ctx, current, source) {
		return nil
	}

	if pending, err := s.resumeStateEvaluation(ctx, current, source); err != nil || pending {
		if err != nil && ctx.Err() == nil {
			s.logger.Printf("%s state check progress of job #%d error: %v", source, job.ID, err)
		}
		return nil
	}

	ev, err := s.adapter.CollectEvidence(ctx, job)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("%s collect evidence error for job #%d: %v", source, job.ID, err)
		}
		return nil
	}
	if state.ExitCodeUnknown {
		ev.ExitCodeUnknown = true
	} else {
		ev.ExitCode = state.ExitCode
	}
	if !s.recordSession(ctx, current, ev, source) {
		return nil
	}
	job.SessionID, job.SessionSource, job.LaunchedModel = current.SessionID, current.SessionSource, current.LaunchedModel
	job.SessionEndpoint, job.SessionAccount = current.SessionEndpoint, current.SessionAccount

	var terminalJob *store.Job
	// docs/28-change-guard.md: check A stops a violation before any judge is called.
	var guard *changeGuardCheck
	if state.ExitCodeUnknown || state.ExitCode == 0 {
		if guard, err = s.loadChangeGuard(ctx, job); err != nil {
			s.logger.Printf("%s read change guard of job #%d error: %v", source, job.ID, err)
			return nil
		}
		if guard != nil {
			proceed, failed := s.checkChangeGuard(ctx, job, guard, nil, source)
			if failed != nil {
				return s.deliverTerminal(ctx, failed, source)
			}
			if !proceed {
				return nil
			}
		}
	}
	if !state.ExitCodeUnknown && state.ExitCode != 0 {
		s.clearEvalFailure(job.ID)
		s.clearGuardFailure(job.ID)
		reason, resultText := formatNonZeroExitFailure(state.ExitCode, ev.FinalReport)
		resultText = appendRecoveryNote(resultText, source)
		// Design-review Finding #3: classify rate limit BEFORE post-run capture so rate-limit
		// requeues skip capture (preserving pre-run baseline) while terminal failures capture
		// partial output/diff before FailWithCooldown.
		match := s.detectJobRateLimit(job, state, ev, false, reason)
		if match.Pattern == "" && job.RoughTaskID != "" {
			if !s.captureRoughPostRunWithRetry(ctx, job, source) {
				return nil
			}
		}
		res, err := s.failExitedWithMatch(ctx, job, match, reason, resultText)
		if err != nil {
			if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrTokenMismatch) {
				// Lost ownership; stop before delivery per docs/02-job-model.md.
				return nil
			}
			s.logger.Printf("%s fail job #%d (exit_code=%d) error: %v", source, job.ID, state.ExitCode, err)
			return nil
		}
		if res.Requeued {
			return s.requeued(source, res.Job)
		}
		terminalJob = res.Job
		s.logger.Printf("%s failed job #%d (exit_code=%d, cancelled_children=%v)", source, job.ID, state.ExitCode, res.CancelledChildIDs)
	} else {
		evalRes, err := s.evaluateJob(ctx, job, ev)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			count := s.recordEvalFailure(job.ID, job.ClaimedBy)
			s.logger.Printf("%s evaluate error for job #%d (%d/%d): %v", source, job.ID, count, s.maxEvalRetries, err)
			if count < s.maxEvalRetries {
				return nil
			}

			reason, resultText := formatEvalErrorFailure(count, s.maxEvalRetries, err)
			resultText = appendRecoveryNote(resultText, source)
			res, failErr := s.store.FailWithResult(ctx, job.ID, job.ClaimedBy, reason, resultText)
			if failErr != nil {
				if errors.Is(failErr, store.ErrConflict) || errors.Is(failErr, store.ErrTokenMismatch) {
					s.clearEvalFailure(job.ID)
					return nil
				}
				s.logger.Printf("%s fail job #%d after eval retries error: %v", source, job.ID, failErr)
				return nil
			}
			s.clearEvalFailure(job.ID)
			terminalJob = res.Job
			s.logger.Printf("%s failed job #%d after %d evaluation errors (cancelled_children=%v)", source, job.ID, count, res.CancelledChildIDs)
		} else {
			s.clearEvalFailure(job.ID)
			resultText := appendRecoveryNote(evalRes.FormatText(), source)

			if evalRes.Passed {
				// docs/22 §7.1: a chain review step's verdict is captured with the same
				// FileAccess and stored in the same transaction as the completion.
				artifact, capErr := s.captureVerdict(ctx, job)
				var reports []store.ChainReportDigest
				var reportErr error
				var predicted *store.ChainPredictedPaths
				if capErr == nil {
					// Retried like the verdict; after the last attempt the job completes without
					// digests, and a resume then refuses to reuse its reports.
					reports, reportErr = s.captureReports(ctx, job)
					if reportErr == nil {
						predicted, reportErr = s.capturePredicted(ctx, job)
					}
				}
				if reportErr != nil {
					if ctx.Err() != nil {
						return nil
					}
					count := s.recordCaptureFailure(job.ID, job.ClaimedBy)
					s.logger.Printf("%s report capture error for job #%d (%d/%d): %v", source, job.ID, count, s.maxEvalRetries, reportErr)
					if count < s.maxEvalRetries {
						return nil
					}
					// The job completes without them; a declaration is recorded as
					// unavailable so that it is not read as "no overlap".
					predicted = s.unavailablePredicted(ctx, job)
				}
				if capErr != nil {
					if ctx.Err() != nil {
						return nil
					}
					count := s.recordCaptureFailure(job.ID, job.ClaimedBy)
					s.logger.Printf("%s verdict capture error for job #%d (%d/%d): %v", source, job.ID, count, s.maxEvalRetries, capErr)
					if count < s.maxEvalRetries {
						return nil
					}
					if artifact == nil {
						artifact = s.verdictArtifact(job, store.ChainArtifactUnavailable, "chain artifact unavailable")
					}
					artifact.Reason = fmt.Sprintf("artifact could not be read after %d attempts: %v", count, capErr)
				}
				dropUnlistedFindingIDs(artifact, reports)
				s.clearCaptureFailure(job.ID)
				// Check B catches what the acceptance commands changed and the
				// commits the artifacts report.
				var guardResult *store.ChangeGuardResult
				if guard != nil {
					proceed, failed := s.checkChangeGuard(ctx, job, guard, reportedCommits(artifact), source)
					if failed != nil {
						return s.deliverTerminal(ctx, failed, source)
					}
					if !proceed {
						return nil
					}
					guardResult = guard.result
				}
				stateChecks, err := s.store.GetJobStateChecks(ctx, job.ID)
				if err != nil {
					s.logger.Printf("%s read state checks of job #%d error: %v", source, job.ID, err)
					return nil
				}
				if stateChecks != nil {
					// docs/25: done is decided by the GitHub state, off this sweep.
					if err := s.store.PrepareStateEvaluation(ctx, job.ID, job.ClaimedBy,
						store.StatePrepared{ResultText: resultText, Artifact: artifact, Reports: reports, Guard: guardResult}); err != nil {
						s.logger.Printf("%s prepare state check of job #%d error: %v", source, job.ID, err)
						return nil
					}
					s.clearGuardFailure(job.ID)
					s.startStateAttempt(ctx, job, source)
					return nil
				}
				if job.RoughTaskID != "" {
					if !s.captureRoughPostRunWithRetry(ctx, job, source) {
						return nil
					}
				}
				res, err := s.store.CompleteGuarded(ctx, job.ID, job.ClaimedBy, resultText, artifact, reports, predicted, guardResult)
				if err != nil {
					if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrTokenMismatch) {
						// Lost ownership; stop before delivery per docs/02-job-model.md.
						return nil
					}
					s.logger.Printf("%s complete job #%d error: %v", source, job.ID, err)
					return nil
				}
				s.clearGuardFailure(job.ID)
				terminalJob = res.Job
				s.logger.Printf("%s completed job #%d (promoted=%v)", source, job.ID, res.PromotedChildIDs)
			} else {
				reason := evalRes.FailSummary()
				res, err := s.failExited(ctx, job, state, ev, true, reason, resultText)
				if err != nil {
					if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrTokenMismatch) {
						return nil
					}
					s.logger.Printf("%s fail job #%d error: %v", source, job.ID, err)
					return nil
				}
				if res.Requeued {
					return s.requeued(source, res.Job)
				}
				terminalJob = res.Job
				s.logger.Printf("%s failed job #%d (cancelled_children=%v)", source, job.ID, res.CancelledChildIDs)
			}
		}
	}

	return s.deliverTerminal(ctx, terminalJob, source)
}

func (s *Shepherd) deliverTerminal(ctx context.Context, terminalJob *store.Job, source string) *store.Job {
	s.clearGuardFailureIfTerminal(terminalJob)
	// Free slot became available; wake Launcher for any already-queued jobs.
	s.notifyLauncher()
	if terminalJob != nil && terminalJob.RoughTaskID != "" {
		s.notifyRough()
	}

	// Deliver terminal job and mark delivered_at (Reconciler recovers if this fails).
	if err := deliverAndMark(ctx, s.store, s.notifier, terminalJob); err != nil && ctx.Err() == nil {
		s.logger.Printf("%s delivery error for job #%d: %v", source, terminalJob.ID, err)
	}
	return terminalJob
}

// requeued finishes a job that RequeueOnRateLimit moved back to queued: the claimed slot
// is free, so wake Launcher, but skip delivery (the job is not terminal).
func (s *Shepherd) requeued(source string, job *store.Job) *store.Job {
	s.logger.Printf("%s requeued job #%d after rate limit (rate_limit_retries=%d, retry_after=%v, attempts=%d)",
		source, job.ID, job.RateLimitRetries, job.RetryAfter, job.Attempts)
	s.notifyLauncher()
	if job != nil && job.RoughTaskID != "" {
		s.notifyRough()
	}
	return job
}

func (s *Shepherd) notifyRough() {
	if s.roughNotify == nil {
		return
	}
	select {
	case s.roughNotify <- struct{}{}:
	default:
	}
}

func (s *Shepherd) captureRoughPostRunWithRetry(ctx context.Context, job *store.Job, source string) bool {
	err := captureRoughPostRun(ctx, s.config, s.store, s.adapter, s.roughResults, job, s.logger)
	if err == nil {
		s.clearCaptureFailure(job.ID)
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	count := s.recordCaptureFailure(job.ID, job.ClaimedBy)
	s.logger.Printf("%s rough capture error for job #%d (%d/%d): %v", source, job.ID, count, s.maxEvalRetries, err)
	if count < s.maxEvalRetries {
		return false
	}
	// Exhausted capture retries: record capture_error on the run and settle the job.
	if run, rerr := s.store.GetRoughTaskRun(ctx, job.RoughTaskID, job.RoughRunSeq); rerr == nil {
		_ = s.store.RecordRoughRunCapture(ctx, store.RecordRoughRunCaptureParams{
			RunID:        run.ID,
			IsGit:        run.IsGit,
			CaptureError: fmt.Sprintf("capture failed after %d attempts: %v", count, err),
		})
	}
	s.clearCaptureFailure(job.ID)
	return true
}

func (s *Shepherd) evaluateJob(ctx context.Context, job *store.Job, ev adapter.Evidence) (evaluator.Result, error) {
	if faEval, ok := s.evaluator.(evaluator.FileAccessEvaluator); ok {
		var fa evaluator.FileAccess
		if provider, ok := s.adapter.(adapter.FileAccessProvider); ok {
			var err error
			fa, err = provider.FileAccessFor(job)
			if err != nil {
				return evaluator.Result{}, fmt.Errorf("resolve host file access: %w", err)
			}
		}
		return faEval.EvaluateWithFileAccess(ctx, job, ev, fa)
	}
	return s.evaluator.Evaluate(ctx, job, ev)
}

func formatNonZeroExitFailure(exitCode int, logTail string) (reason, resultText string) {
	trimmed := strings.TrimSpace(logTail)
	if trimmed == "" {
		return fmt.Sprintf("agent exited with code %d", exitCode),
			fmt.Sprintf("overall: FAIL\nexit_code: %d", exitCode)
	}
	snippet := truncateTailUTF8(trimmed, maxLastErrorLogBytes)
	reason = fmt.Sprintf("agent exited with code %d: %s", exitCode, snippet)
	resultText = fmt.Sprintf("overall: FAIL\nexit_code: %d\nagent_log_tail:\n%s", exitCode, trimmed)
	return reason, resultText
}

func truncateTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "..." + strings.TrimSpace(s[start:])
}

func formatEvalErrorFailure(count, maxRetries int, evalErr error) (reason, resultText string) {
	msg := strings.TrimSpace(evalErr.Error())
	if msg == "" {
		msg = "unknown evaluation error"
	}
	reason = fmt.Sprintf("evaluation failed after %d/%d attempts: %s", count, maxRetries, truncateTailUTF8(msg, maxLastErrorLogBytes))
	resultText = fmt.Sprintf("overall: FAIL\nevaluation_error: %s\neval_attempts: %d/%d", msg, count, maxRetries)
	return reason, resultText
}

func (s *Shepherd) recordEvalFailure(jobID int64, claimedBy string) int {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	if s.evalFailures == nil {
		s.evalFailures = make(map[int64]evalFailureState)
	}
	st := s.evalFailures[jobID]
	if st.claimedBy != claimedBy {
		st = evalFailureState{claimedBy: claimedBy, count: 0}
	}
	st.count++
	s.evalFailures[jobID] = st
	return st.count
}

func (s *Shepherd) clearEvalFailure(jobID int64) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	delete(s.evalFailures, jobID)
}

func (s *Shepherd) getUsageEndAttempt(jobID int64, claimedBy string) *store.UsageMeasurement {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	entry, ok := s.usageEndAttempted[jobID]
	if !ok || entry.claimedBy != claimedBy {
		return nil
	}
	return entry.measurement
}

func (s *Shepherd) setUsageEndAttempt(jobID int64, claimedBy string, m *store.UsageMeasurement) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	if s.usageEndAttempted == nil {
		s.usageEndAttempted = make(map[int64]usageEndCacheEntry)
	}
	s.usageEndAttempted[jobID] = usageEndCacheEntry{
		claimedBy:   claimedBy,
		measurement: m,
	}
}

func (s *Shepherd) clearUsageEndAttempt(jobID int64) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	delete(s.usageEndAttempted, jobID)
}

func (s *Shepherd) ensureUsageEndRecorded(ctx context.Context, current *store.Job, source string) bool {
	pool, pluginCmd, ok := resolveEndUsagePool(s.config, current)
	if !ok {
		return true
	}
	if current.UsageEnd != nil && current.UsageEnd.ClaimNonce == store.ClaimNonce(current.ClaimedBy) {
		s.clearUsageEndAttempt(current.ID)
		return true
	}

	m := s.getUsageEndAttempt(current.ID, current.ClaimedBy)
	if m == nil {
		if source == "reconciler" {
			m = &store.UsageMeasurement{
				Pool:       pool,
				Status:     "skipped",
				MeasuredAt: s.now().UTC(),
				Error:      "recovered_late",
			}
		} else {
			var err error
			m, err = runUsagePlugin(ctx, s.hostAccess, s.usageMu, s.now, s.usageTimeout, current, pool, pluginCmd, usageBoundaryEnd)
			if err != nil {
				return false
			}
		}
		s.setUsageEndAttempt(current.ID, current.ClaimedBy, m)
	}

	if err := s.store.RecordUsageEnd(ctx, current, m); err != nil {
		if ctx.Err() != nil {
			return false
		}
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrTokenMismatch) {
			s.clearUsageEndAttempt(current.ID)
			s.logger.Printf("%s record usage_end ownership lost for job #%d: %v", source, current.ID, err)
			return true
		}
		s.logger.Printf("%s record usage_end for job #%d error: %v", source, current.ID, err)
		return true
	}
	s.clearUsageEndAttempt(current.ID)
	return true
}

func (s *Shepherd) notifyLauncher() {
	if s.launcherNotify == nil {
		return
	}
	select {
	case s.launcherNotify <- struct{}{}:
	default:
	}
}
