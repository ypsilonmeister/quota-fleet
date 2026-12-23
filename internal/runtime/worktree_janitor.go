package runtime

// Cleanup of managed worktrees (docs/28). Cleanup is off by default; a removal needs the
// database conditions of the store and the worker checks of the adapter.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// WorktreeJanitor sweeps managed worktrees and runs the operator's cleanup requests.
type WorktreeJanitor struct {
	store    *store.Store
	cleaner  adapter.WorktreeCleaner
	config   *config.Config
	notifier Notifier
	logger   *log.Logger
	mu       sync.Mutex // one cleanup at a time in this process
}

// NewWorktreeJanitor returns a janitor. notifier may be nil.
func NewWorktreeJanitor(st *store.Store, cleaner adapter.WorktreeCleaner, cfg *config.Config, notifier Notifier, logger *log.Logger) *WorktreeJanitor {
	if logger == nil {
		logger = log.Default()
	}
	return &WorktreeJanitor{store: st, cleaner: cleaner, config: cfg, notifier: notifier, logger: logger}
}

func (j *WorktreeJanitor) settings() config.WorktreesConfig {
	if j.config == nil {
		return config.WorktreesConfig{}
	}
	return j.config.Worktrees
}

// Run sweeps at start and then every worktrees.sweep_interval.
func (j *WorktreeJanitor) Run(ctx context.Context) error {
	ticker := time.NewTicker(j.settings().SweepEvery())
	defer ticker.Stop()
	for {
		j.Sweep(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Sweep settles interrupted removals, then judges or removes finished worktrees
// according to worktrees.cleanup.
func (j *WorktreeJanitor) Sweep(ctx context.Context) {
	mode := j.settings().EffectiveCleanup()
	all, err := j.store.ListWorktrees(ctx, "")
	if err != nil {
		if ctx.Err() == nil {
			j.logger.Printf("worktree sweep: %v", err)
		}
		return
	}
	for _, a := range all {
		if ctx.Err() != nil {
			return
		}
		switch {
		case a.State == store.WorktreeRemoved:
			continue
		case a.Attention != "":
		case a.State == store.WorktreeRemoving:
			if _, err := j.recover(ctx, a.ID, mode == config.WorktreeCleanupEnforce); err != nil && ctx.Err() == nil {
				j.logger.Printf("worktree %s recovery: %v", a.ID, err)
			}
		case mode == config.WorktreeCleanupReportOnly:
			if _, err := j.check(ctx, a.ID, false); err != nil && ctx.Err() == nil {
				j.logger.Printf("worktree %s check: %v", a.ID, err)
			}
		case mode == config.WorktreeCleanupEnforce:
			if _, err := j.apply(ctx, a.ID, 0, false); err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrConflict) {
				j.logger.Printf("worktree %s cleanup: %v", a.ID, err)
			}
		}
		j.reportAttention(ctx, a.ID)
	}
}

func (j *WorktreeJanitor) reportAttention(ctx context.Context, id string) {
	a, err := j.store.GetWorktree(ctx, id)
	if err != nil || a.Attention == "" || j.notifier == nil {
		return
	}
	key := "worktree:" + a.ID + ":" + a.Attention
	isNew, err := j.store.RecordReconcilerDedup(ctx, key)
	if err != nil || !isNew {
		return
	}
	if err := j.notifier.Report(ctx, Report{DedupKey: key, EventID: key, Kind: "worktree_attention", Timestamp: time.Now().UTC(),
		Message: fmt.Sprintf("managed worktree %s on host %s needs an operator: %s (%s)", a.ID, a.Host, a.Attention, a.Path)}); err != nil {
		j.logger.Printf("worktree report %q: %v", key, err)
	}
}

func (j *WorktreeJanitor) worker(ctx context.Context, plan *store.WorktreeCleanupPlan, mode string) store.WorktreeCheck {
	check, err := j.cleaner.CleanupWorktree(ctx, adapter.WorktreeCleanupRequest{
		Allocation: plan.Allocation, Mode: mode, Nonces: plan.Nonces, OperatorStopped: plan.OperatorStopped,
		VerifiedHeads: plan.VerifiedHeads, Disposable: j.settings().DisposablePaths,
	})
	if err != nil {
		return store.WorktreeCheck{Result: store.WorktreeCleanupUnknown, Reason: err.Error(), CheckedAt: time.Now().UTC()}
	}
	return check
}

func judgement(result, reason string) store.WorktreeCheck {
	return store.WorktreeCheck{Result: result, Reason: reason, CheckedAt: time.Now().UTC()}
}

// check judges one worktree without removing anything and records the result.
func (j *WorktreeJanitor) check(ctx context.Context, id string, ignoreRetention bool) (store.WorktreeCheck, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	plan, err := j.store.PlanWorktreeCleanup(ctx, id, ignoreRetention)
	if err != nil {
		return store.WorktreeCheck{}, err
	}
	var result store.WorktreeCheck
	a := plan.Allocation
	switch {
	case plan.Blocked != "":
		result = judgement(store.WorktreeCleanupRefused, plan.Blocked)
	case a.State == store.WorktreeReserved && a.PrepareStartedAt == nil:
		result = judgement(store.WorktreeCleanupRemovable, "never_prepared")
	default:
		result = j.worker(ctx, plan, adapter.WorktreeModeCheck)
	}
	return result, j.store.RecordWorktreeCheck(ctx, id, result)
}

// apply claims the allocation and removes it. ignoreRetention skips only the retention.
func (j *WorktreeJanitor) apply(ctx context.Context, id string, generation int64, ignoreRetention bool) (store.WorktreeCheck, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	plan, err := j.store.ClaimWorktreeCleanup(ctx, id, generation, ignoreRetention)
	if err != nil {
		return store.WorktreeCheck{}, err
	}
	if plan.Blocked != "" {
		result := judgement(store.WorktreeCleanupRefused, plan.Blocked)
		return result, j.store.RecordWorktreeCheck(ctx, id, result)
	}
	if plan.Closed {
		result := judgement(store.WorktreeCleanupRemoved, "never_prepared")
		return result, j.store.RecordWorktreeCheck(ctx, id, result)
	}
	result := j.worker(ctx, plan, adapter.WorktreeModeApply)
	// The result is recorded even when the request was cancelled meanwhile.
	_, err = j.store.FinishWorktreeCleanup(context.WithoutCancel(ctx), id, plan.Allocation.Generation, result)
	return result, err
}

// recover settles an allocation left in removing.
func (j *WorktreeJanitor) recover(ctx context.Context, id string, remove bool) (store.WorktreeCheck, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	plan, err := j.store.RemovingWorktree(ctx, id)
	if errors.Is(err, store.ErrConflict) {
		return store.WorktreeCheck{}, nil
	}
	if err != nil {
		return store.WorktreeCheck{}, err
	}
	mode := adapter.WorktreeModeRecover
	if remove {
		mode = adapter.WorktreeModeApply
	}
	result := j.worker(ctx, plan, mode)
	_, err = j.store.FinishWorktreeCleanup(context.WithoutCancel(ctx), id, plan.Allocation.Generation, result)
	return result, err
}

// Cleanup is the operator's request. Without apply it only judges. The retention period is
// skipped; every other condition applies. generation must be the one the operator saw.
func (j *WorktreeJanitor) Cleanup(ctx context.Context, id string, apply bool, generation int64) (store.WorktreeCheck, error) {
	a, err := j.store.GetWorktree(ctx, id)
	if err != nil {
		return store.WorktreeCheck{}, err
	}
	if !apply {
		return j.check(ctx, id, true)
	}
	if generation <= 0 {
		return store.WorktreeCheck{}, fmt.Errorf("%w: generation is required with apply", store.ErrInvalidInput)
	}
	if a.State == store.WorktreeRemoving && a.Attention == "" && a.Generation == generation {
		result, err := j.recover(ctx, id, true)
		j.reportAttention(ctx, id)
		return result, err
	}
	result, err := j.apply(ctx, id, generation, true)
	j.reportAttention(ctx, id)
	return result, err
}

// Forget closes the ledger row of a worktree the operator removed by hand.
func (j *WorktreeJanitor) Forget(ctx context.Context, id string) (*store.WorktreeAllocation, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	a, err := j.store.GetWorktree(ctx, id)
	if err != nil {
		return nil, err
	}
	if a.State == store.WorktreeRemoved {
		return nil, fmt.Errorf("%w: allocation %s is already removed", store.ErrConflict, id)
	}
	if referenced, err := j.store.WorktreeReferenced(ctx, id); err != nil {
		return nil, err
	} else if referenced {
		return nil, fmt.Errorf("%w: allocation %s is still referenced", store.ErrConflict, id)
	}
	if a.State != store.WorktreeReserved || a.PrepareStartedAt != nil {
		result := j.worker(ctx, &store.WorktreeCleanupPlan{Allocation: a}, adapter.WorktreeModeProbe)
		if result.Result != store.WorktreeCleanupRemoved {
			return nil, fmt.Errorf("%w: the worker does not confirm that the worktree is gone: %s %s", store.ErrConflict, result.Result, result.Reason)
		}
	}
	return j.store.ForgetWorktree(ctx, id, a.Generation)
}
