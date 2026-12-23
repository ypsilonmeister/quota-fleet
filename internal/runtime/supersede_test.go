package runtime

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// A superseded hold that registration missed is cancelled, not released (docs/20).
func TestGateReleaseRechecksSupersede(t *testing.T) {
	for _, manual := range []bool{false, true} {
		ctx := context.Background()
		st, dir := openTestStore(t, "supersede")
		hold := func(id string) *store.HeldJob {
			h, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: id, Pool: "claude",
				Payload: store.CreateJobParams{RequestID: id, Title: "publish", SupersedeKey: "k"}})
			if err != nil {
				t.Fatal(err)
			}
			return h
		}
		old, newest := hold("old"), hold("new")
		db, err := sql.Open("sqlite", filepath.Join(dir, "fleet.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, q := range []string{
			`UPDATE held_jobs SET status = 'held' WHERE request_id = 'old'`,
			`DELETE FROM supersede_events`,
			`UPDATE supersede_registrations SET superseded_by_seq = NULL`,
		} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}

		var logs bytes.Buffer
		now := time.Now().UTC()
		short := 80
		checker := NewGateChecker(GateCheckerOptions{
			Store: st, GateMode: config.GateModeEnforce, Pools: map[string]config.PoolConfig{"claude": {}},
			Now: func() time.Time { return now }, Logger: log.New(&logs, "", 0),
			SnapshotLoader: func() (*quota.Snapshot, error) {
				return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
					"claude": {MeasuredAt: now, WeeklyRemainingPercent: 90, ShortRemainingPercent: &short},
				}}, nil
			},
		})
		if manual {
			res, err := checker.ReleaseByID(ctx, old.ID)
			if !errors.Is(err, store.ErrConflict) || res.Released || !strings.HasPrefix(res.Reason, "superseded: ") {
				t.Fatalf("manual: %+v %v", res, err)
			}
		}
		if err := checker.CheckOnce(ctx); err != nil {
			t.Fatal(err)
		}
		h, err := st.GetHeldJob(ctx, old.ID)
		if err != nil || h.Status != store.HeldStatusCancelled || h.ErrorCount != 0 {
			t.Fatalf("old: %+v %v", h, err)
		}
		if _, err := st.GetJobByRequestID(ctx, "old"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("old job: %v", err)
		}
		if h, _ := st.GetHeldJob(ctx, newest.ID); h.Status != store.HeldStatusReleased {
			t.Fatalf("newest: %s", h.Status)
		}
		if n := strings.Count(logs.String(), old.ID); n != 1 || strings.Contains(logs.String(), "WARNING") {
			t.Fatalf("logs (%d): %s", n, logs.String())
		}
	}
}
