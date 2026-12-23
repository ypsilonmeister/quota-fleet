package runtime

import (
	"context"
	"database/sql"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Two holds compete for the probe of one pool: report-only keeps the FIFO winner and
// records the difference, enforce lets urgent take it.
func TestGateSweepPriorityOrder(t *testing.T) {
	for _, mode := range []string{"off", "report-only", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			yes := true
			cfg := &config.Config{
				Quota:      config.QuotaConfig{GateMode: config.GateModeEnforce, Cooldown: config.CooldownConfig{Enabled: &yes}},
				Pools:      map[string]config.PoolConfig{"p": {Unmeasured: true}},
				Scheduling: config.SchedulingConfig{Priority: config.PriorityConfig{Mode: mode}},
			}
			path := filepath.Join(t.TempDir(), "fleet.db")
			st, err := store.Open(ctx, path, store.Options{Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "hit", Title: "hit", Pool: "p"}); err != nil {
				t.Fatal(err)
			}
			job, ok, err := st.Claim(ctx, 1)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			if _, err := st.FailWithCooldown(ctx, job.ID, job.ClaimedBy, "f", "f", "quota"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "UPDATE pool_cooldowns SET active_until=?", time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
			holds := map[string]*store.HeldJob{}
			for _, h := range []struct{ id, priority string }{{"normal", ""}, {"urgent", "urgent"}} {
				held, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: h.id, Pool: "p",
					Payload: store.CreateJobParams{Title: h.id, Pool: "p", Priority: h.priority}})
				if err != nil {
					t.Fatal(err)
				}
				holds[h.id] = held
			}
			checker := NewGateChecker(GateCheckerOptions{
				Store: st, GateMode: config.GateModeEnforce, Pools: cfg.Pools, Logger: log.New(io.Discard, "", 0),
				SnapshotLoader: func() (*quota.Snapshot, error) { return &quota.Snapshot{}, nil },
			})
			if err := checker.CheckOnce(ctx); err != nil {
				t.Fatal(err)
			}
			want := "normal"
			if mode == "enforce" {
				want = "urgent"
			}
			released, err := st.GetHeldJob(ctx, holds[want].ID)
			if err != nil || released.Status != store.HeldStatusReleased {
				t.Fatalf("%s=%+v err=%v", want, released, err)
			}
			page, err := st.ListScheduleDecisions(ctx, 0, 50)
			if err != nil {
				t.Fatal(err)
			}
			var probes []*store.ScheduleDecision
			for _, d := range page.Decisions {
				if d.Kind == "held_probe" {
					probes = append(probes, d)
				}
			}
			if mode == "off" {
				if len(probes) != 0 {
					t.Fatalf("probes=%+v", probes)
				}
				return
			}
			fifo := "normal"
			if len(probes) != 1 || probes[0].Pool != "p" || probes[0].HeldID != holds[want].ID ||
				probes[0].FIFOHeldID != holds[fifo].ID || probes[0].ShadowHeldID != holds["urgent"].ID {
				t.Fatalf("probes=%+v", probes[0])
			}
		})
	}
}
