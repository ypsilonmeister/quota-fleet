package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"math"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const historyPruneInterval = 24 * time.Hour

// snapshotRecorder keeps the input history of docs/29: it reads the usage file on its own
// period and applies the retention. It never takes part in a decision, and its failures
// are only logged.
type snapshotRecorder struct {
	store     *store.Store
	load      func() (*quota.Snapshot, error) // nil: no usage source, record no snapshots
	format    string
	interval  time.Duration
	retention time.Duration
	now       func() time.Time
	logger    *log.Logger

	// The row this process is extending. Zero after a restart, so the time the process
	// was stopped is never covered by an older row.
	rowID      int64
	key        string
	lastSeen   time.Time
	lastPruned time.Time
}

func newSnapshotRecorder(opts Options, logger *log.Logger) *snapshotRecorder {
	r := &snapshotRecorder{store: opts.Store, load: opts.SnapshotLoader, format: opts.QuotaUsageFormat,
		interval: opts.GateCheckInterval, retention: opts.HistoryRetention, now: opts.Now, logger: logger}
	if file := opts.QuotaUsageFile; r.load == nil && strings.TrimSpace(file) != "" {
		r.load = func() (*quota.Snapshot, error) { return quota.LoadUsageFileWithFormat(file, r.format) }
	}
	if r.format == "" {
		r.format = config.UsageFormatLegacy
	}
	if r.interval <= 0 {
		r.interval = config.DefaultQuotaGateCheckInterval
	}
	if r.retention <= 0 {
		r.retention = config.DefaultQuotaHistoryRetention
	}
	if r.now == nil {
		r.now = time.Now
	}
	return r
}

// Run records once at start and then every interval until ctx is cancelled.
func (r *snapshotRecorder) Run(ctx context.Context) error {
	if err := r.store.ReconcileCooldownEvents(ctx, r.now()); err != nil {
		r.logger.Printf("warning: history: reconcile cooldown events: %v", err)
	}
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		r.tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (r *snapshotRecorder) tick(ctx context.Context) {
	now := r.now().UTC()
	if r.lastPruned.IsZero() || now.Sub(r.lastPruned) >= historyPruneInterval {
		if err := r.store.PruneHistory(ctx, now.Add(-r.retention)); err != nil {
			r.logger.Printf("warning: history: prune: %v", err)
		} else {
			r.lastPruned = now
		}
	}
	if r.load == nil {
		return
	}
	if err := r.record(ctx, now); err != nil {
		r.logger.Printf("warning: history: record usage snapshot: %v", err)
	}
}

func (r *snapshotRecorder) record(ctx context.Context, now time.Time) error {
	poll := max(1, int(math.Ceil(r.interval.Seconds())))
	o := store.UsageObservation{At: now, PollSeconds: poll, Format: r.format, Status: store.UsageHistoryOK}
	snap, err := r.load()
	if err == nil {
		var data []byte
		if data, err = quota.EncodeHistorySnapshot(snap); err == nil {
			sum := sha256.Sum256(data)
			o.ContentHash, o.SnapshotJSON = hex.EncodeToString(sum[:]), string(data)
		}
	}
	if err != nil {
		o.Status, o.ErrorCode = store.UsageHistoryError, quota.ParseErrorCode(err)
	}
	key := o.Format + "\x00" + o.Status + "\x00" + o.ErrorCode + "\x00" + o.ContentHash

	// A row is extended only while observation was continuous; after a suspend or a
	// failed write the gap has to stay visible.
	gap := now.Sub(r.lastSeen)
	if r.rowID != 0 && key == r.key && gap >= 0 && gap <= 2*time.Duration(poll)*time.Second {
		found, err := r.store.ExtendUsageObservation(ctx, r.rowID, now)
		if err != nil {
			return err
		}
		if found {
			r.lastSeen = now
			return nil
		}
	}
	id, err := r.store.InsertUsageObservation(ctx, o)
	if err != nil {
		return err
	}
	r.rowID, r.key, r.lastSeen = id, key, now
	return nil
}
