package usagestats

import (
	"context"
	"log"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Compute reads the store and aggregates without saving.
func Compute(ctx context.Context, st *store.Store, opts Options) (Result, error) {
	jobs, launches, attempts, err := st.LoadUsageSamples(ctx)
	if err != nil {
		return Result{}, err
	}
	opts.Attempts = attempts
	return Aggregate(jobs, launches, opts), nil
}

// Loop refreshes the saved statistics at start and every Interval. A failure keeps the
// previous rows.
type Loop struct {
	Store    *store.Store
	Pools    map[string]config.PoolConfig
	Window   time.Duration
	Interval time.Duration
	Now      func() time.Time
	Logger   *log.Logger
}

// Run blocks until ctx is cancelled.
func (l *Loop) Run(ctx context.Context) error {
	ticker := time.NewTicker(l.Interval)
	defer ticker.Stop()
	for {
		if err := l.Refresh(ctx); err != nil && ctx.Err() == nil {
			l.Logger.Printf("usage stats refresh error: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Refresh recomputes and replaces the saved statistics once.
func (l *Loop) Refresh(ctx context.Context) error {
	now := l.Now
	if now == nil {
		now = time.Now
	}
	res, err := Compute(ctx, l.Store, Options{Now: now(), Window: l.Window, Pools: l.Pools})
	if err != nil {
		return err
	}
	return l.Store.ReplaceUsageStats(ctx, res.Stats)
}
