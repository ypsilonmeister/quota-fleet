package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

var usageT0 = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

func usageAt(pool string, at time.Time, weekly, short float64) *UsageMeasurement {
	return &UsageMeasurement{
		Pool: pool, Status: "ok", MeasuredAt: at, AccountFP: ptrStr("a"),
		WeeklyRemainingPct: ptrFloat(weekly), ResetAt: ptrStr("2026-12-25T00:00:00Z"),
		ShortRemainingPct: ptrFloat(short), ShortResetAt: ptrStr("2026-12-20T05:00:00Z"),
	}
}

func usageClaim(t *testing.T, st *Store, p CreateJobParams) *Job {
	t.Helper()
	if p.Title == "" {
		p.Title = p.RequestID
	}
	if p.Agent == "" {
		p.Agent = "codex"
	}
	if p.Pool == "" {
		p.Pool = "codex"
	}
	j, _, err := st.CreateJob(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	c, ok, err := st.ClaimByID(context.Background(), j.ID, 100)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	return c
}

// usageDone completes a measured job and pins its interval to [usageT0+from, usageT0+to] minutes.
func usageDone(t *testing.T, st *Store, id string, from, to int, start, end float64) int64 {
	t.Helper()
	ctx := context.Background()
	c := usageClaim(t, st, CreateJobParams{RequestID: id, Model: "m"})
	a, b := usageT0.Add(time.Duration(from)*time.Minute), usageT0.Add(time.Duration(to)*time.Minute)
	if err := st.RecordUsageStart(ctx, c, usageAt("codex", a, start, 90)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsageEnd(ctx, c, usageAt("codex", b, end, 80)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Complete(ctx, c.ID, c.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	usageExec(t, st, `UPDATE jobs SET claimed_at = ?, completed_at = ?, updated_at = ? WHERE id = ?`,
		formatTime(a), formatTime(b), formatTime(b), c.ID)
	usageExec(t, st, `UPDATE usage_intervals SET started_at = ?, ended_at = ? WHERE job_id = ?`,
		formatTime(a), formatTime(b), c.ID)
	return c.ID
}

func usageExec(t *testing.T, st *Store, q string, args ...any) {
	t.Helper()
	if _, err := st.writeDB.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatal(err)
	}
}

func usageRows(t *testing.T, st *Store, jobID int64) (total, open int) {
	t.Helper()
	if err := st.readDB.QueryRow(`SELECT count(*), count(*) - count(ended_at) FROM usage_intervals WHERE job_id = ?`,
		jobID).Scan(&total, &open); err != nil {
		t.Fatal(err)
	}
	return total, open
}

func usageOverlapIDs(t *testing.T, st *Store, jobID int64) []int64 {
	t.Helper()
	j, err := st.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	o, err := st.UsageOverlap(context.Background(), j)
	if err != nil || o == nil {
		t.Fatalf("UsageOverlap: %+v %v", o, err)
	}
	return o.JobIDs
}

func TestUsageIntervalClosesWhenClaimEnds(t *testing.T) {
	ctx := context.Background()
	ends := map[string]func(st *Store, c *Job) error{
		"complete": func(st *Store, c *Job) error { _, err := st.Complete(ctx, c.ID, c.ClaimedBy, "ok"); return err },
		"fail":     func(st *Store, c *Job) error { _, err := st.Fail(ctx, c.ID, c.ClaimedBy, "x"); return err },
		"cancel":   func(st *Store, c *Job) error { _, err := st.CancelClaimed(ctx, c.ID, c.ClaimedBy, "x"); return err },
		"reset":    func(st *Store, c *Job) error { _, err := st.Reset(ctx, c.ID); return err },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			st := openPlanTestStore(t)
			c := usageClaim(t, st, CreateJobParams{RequestID: "j"})
			// A failed measurement still marks the interval: the job spends quota anyway.
			if err := st.RecordUsageStart(ctx, c, &UsageMeasurement{Pool: "codex", Status: "error"}); err != nil {
				t.Fatal(err)
			}
			if total, open := usageRows(t, st, c.ID); total != 1 || open != 1 {
				t.Fatalf("after start: total=%d open=%d", total, open)
			}
			if err := end(st, c); err != nil {
				t.Fatal(err)
			}
			if total, open := usageRows(t, st, c.ID); total != 1 || open != 0 {
				t.Fatalf("after %s: total=%d open=%d", name, total, open)
			}
		})
	}
	t.Run("rate limit requeue", func(t *testing.T) {
		e := newRequeueEnv(t, true, 3)
		e.add(CreateJobParams{RequestID: "j", Pool: "p"})
		c, _, _ := e.st.ClaimForLaunch(e.ctx, 5)
		if err := e.st.RecordUsageStart(ctx, c, usageAt("p", time.Now(), 80, 80)); err != nil {
			t.Fatal(err)
		}
		if res, err := e.st.RequeueOnRateLimit(ctx, c.ID, c.ClaimedBy, "rl", "rl", "rl"); err != nil || !res.Requeued {
			t.Fatal(res, err)
		}
		if total, open := usageRows(t, e.st, c.ID); total != 1 || open != 0 {
			t.Fatalf("total=%d open=%d", total, open)
		}
	})
	t.Run("chain cancel", func(t *testing.T) {
		st := openTestStore(t)
		run, _, err := st.CreateChainRun(ctx, CreateChainRunParams{
			RequestID: "chain", Title: "chain", DefinitionJSON: "{}", DefinitionHash: "h", DefinitionVersion: 1,
			MaxRounds: 1, MaxSteps: 4, FirstStep: ChainStepImplement,
			First: ChainStepWrite{Params: CreateJobParams{Title: "implement", Host: "alpha", Workdir: "/repo", TargetRef: "refs/heads/main"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		steps, err := st.ListChainSteps(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		c := requireWorkspaceClaim(t, st, *steps[0].JobID)
		if err := st.RecordUsageStart(ctx, c, usageAt("p", time.Now(), 80, 80)); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CancelChainRun(ctx, run.ID, "stop"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CancelClaimed(ctx, c.ID, c.ClaimedBy, "stop"); err != nil {
			t.Fatal(err)
		}
		if total, open := usageRows(t, st, c.ID); total != 1 || open != 0 {
			t.Fatalf("total=%d open=%d", total, open)
		}
	})
}

// A claim that ends before its CLI started drops its own interval only.
func TestUsageIntervalUnlaunchedClaimKeepsEarlierAttempt(t *testing.T) {
	ctx := context.Background()
	for name, outcome := range map[string]PreconditionOutcome{
		"mismatch": {Result: statecheck.ResultMismatch, Code: "stale", Check: 1},
		"waiting":  {Result: statecheck.ResultUnavailable, Reason: statecheck.ReasonCheckInterrupted},
		"chain":    {},
	} {
		t.Run(name, func(t *testing.T) {
			st := openPlanTestStore(t)
			other := usageDone(t, st, "other", 0, 10, 90, 88)
			c := usageClaim(t, st, CreateJobParams{RequestID: "j"})
			if err := st.RecordUsageStart(ctx, c, usageAt("codex", usageT0, 88, 90)); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Reset(ctx, c.ID); err != nil {
				t.Fatal(err)
			}
			usageExec(t, st, `UPDATE usage_intervals SET started_at = ?, ended_at = ? WHERE job_id = ?`,
				formatTime(usageT0), formatTime(usageT0.Add(time.Minute)), c.ID)

			second, ok, err := st.ClaimByID(ctx, c.ID, 100)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			if err := st.RecordUsageStart(ctx, second, usageAt("codex", usageT0.Add(time.Hour), 80, 90)); err != nil {
				t.Fatal(err)
			}
			if total, _ := usageRows(t, st, c.ID); total != 2 {
				t.Fatalf("rows before = %d", total)
			}
			err = st.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
				now := formatTime(time.Now())
				switch name {
				case "chain":
					_, err := st.cancelUnlaunchedTx(ctx, conn, changes, second, ChainRunStopped, now)
					return err
				case "mismatch":
					if _, err := st.cancelClaimedTx(ctx, conn, changes, second.ID, second.ClaimedBy, "stale"); err != nil {
						return err
					}
					return clearUnlaunchedUsage(ctx, conn, second.ID, ClaimNonce(second.ClaimedBy))
				}
				return st.waitPreconditionsTx(ctx, conn, changes, second, &JobPreconditions{}, outcome, 1, time.Now())
			})
			if err != nil {
				t.Fatal(err)
			}
			if total, open := usageRows(t, st, c.ID); total != 1 || open != 0 {
				t.Fatalf("total=%d open=%d", total, open)
			}
			if got := usageOverlapIDs(t, st, other); !reflect.DeepEqual(got, []int64{c.ID}) {
				t.Fatalf("other overlaps %v, want [%d]", got, c.ID)
			}
		})
	}
}

func TestUsageOverlap(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)
	self := usageDone(t, st, "self", 10, 20, 90, 88)
	partial := usageDone(t, st, "partial", 15, 25, 90, 88)
	inner := usageDone(t, st, "inner", 12, 13, 90, 88)
	touching := usageDone(t, st, "touching", 20, 30, 90, 88)
	usageDone(t, st, "apart", 40, 50, 90, 88)
	usageDone(t, st, "before", 0, 9, 90, 88)

	// Unmeasured jobs are read from jobs alone: a claim by an external worker, and a done
	// job without an interval row.
	running := usageClaim(t, st, CreateJobParams{RequestID: "running"})
	usageExec(t, st, `UPDATE jobs SET claimed_at = ? WHERE id = ?`, formatTime(usageT0.Add(11*time.Minute)), running.ID)
	failed := usageClaim(t, st, CreateJobParams{RequestID: "failed"})
	if _, err := st.Fail(ctx, failed.ID, failed.ClaimedBy, "x"); err != nil {
		t.Fatal(err)
	}
	usageExec(t, st, `UPDATE jobs SET claimed_at = ?, updated_at = ? WHERE id = ?`,
		formatTime(usageT0.Add(14*time.Minute)), formatTime(usageT0.Add(16*time.Minute)), failed.ID)
	elsewhere := usageClaim(t, st, CreateJobParams{RequestID: "elsewhere", Agent: "claude", Pool: "claude"})
	usageExec(t, st, `UPDATE jobs SET claimed_at = ? WHERE id = ?`, formatTime(usageT0.Add(11*time.Minute)), elsewhere.ID)

	want := []int64{partial, inner, touching, running.ID, failed.ID}
	if got := usageOverlapIDs(t, st, self); !reflect.DeepEqual(got, want) {
		t.Fatalf("overlap = %v, want %v", got, want)
	}
}

// requeue erases claimed_at, so only usage_intervals still knows the attempt ran.
func TestUsageOverlapSurvivesRequeue(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)
	a := usageDone(t, st, "a", 0, 10, 90, 88)
	b := usageClaim(t, st, CreateJobParams{RequestID: "b"})
	if err := st.RecordUsageStart(ctx, b, usageAt("codex", usageT0, 88, 90)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Fail(ctx, b.ID, b.ClaimedBy, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Requeue(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	usageExec(t, st, `UPDATE usage_intervals SET started_at = ?, ended_at = ? WHERE job_id = ?`,
		formatTime(usageT0.Add(time.Minute)), formatTime(usageT0.Add(2*time.Minute)), b.ID)
	if got := usageOverlapIDs(t, st, a); !reflect.DeepEqual(got, []int64{b.ID}) {
		t.Fatalf("overlap = %v", got)
	}
}

// As text "...00.5Z" sorts before "...00Z".
func TestUsageOverlapComparesTimesNotText(t *testing.T) {
	st := openPlanTestStore(t)
	a := usageDone(t, st, "a", 0, 10, 90, 88)
	b := usageDone(t, st, "b", 10, 20, 90, 88)
	half := formatTime(usageT0.Add(10*time.Minute + 500*time.Millisecond))
	usageExec(t, st, `UPDATE jobs SET claimed_at = ?, usage_start = json_set(usage_start, '$.measured_at', ?) WHERE id = ?`, half, half, b)
	usageExec(t, st, `UPDATE usage_intervals SET started_at = ? WHERE job_id = ?`, half, b)
	if got := usageOverlapIDs(t, st, a); len(got) != 0 {
		t.Fatalf("overlap = %v, want none", got)
	}
}

func TestUsageConsumption(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)
	for i, used := range []float64{1, 2, 4, 0} {
		usageDone(t, st, fmt.Sprint("j", i), i*10, i*10+5, 90, 90-used)
	}
	crossed := usageDone(t, st, "crossed", 100, 105, 90, 85)
	usageExec(t, st, `UPDATE jobs SET usage_end = json_set(usage_end, '$.short_reset_at', '2026-12-20T10:00:00Z') WHERE id = ?`, crossed)
	retried := usageDone(t, st, "retried", 0, 5, 90, 80) // also overlaps j0: retried wins
	usageExec(t, st, `UPDATE jobs SET attempts = 2 WHERE id = ?`, retried)
	bad := usageDone(t, st, "bad", 200, 205, 90, 80)
	usageExec(t, st, `UPDATE jobs SET usage_end = json_set(usage_end, '$.account_fp', 'b') WHERE id = ?`, bad)

	rep, err := st.UsageConsumption(ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ScannedDoneJobs != 7 || rep.MeasuredJobs != 7 || len(rep.Groups) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	g := rep.Groups[0]
	// j0 overlaps the retried job, so 2, 4, unchanged and crossed remain.
	if g.Key != (UsageConsumptionKey{Agent: "codex", Model: "m", Pool: "codex"}) || g.JobCount != 7 ||
		g.Excluded != (UsageConsumptionExcluded{Retried: 1, NotComparable: 1, Overlapped: 1}) {
		t.Fatalf("group = %+v", g)
	}
	if g.Weekly.Status != "ok" || g.Weekly.SampleCount != 3 || *g.Weekly.Median != 4 || g.Weekly.UnchangedCount != 1 {
		t.Fatalf("weekly = %+v", g.Weekly)
	}
	if g.Short.SampleCount != 3 || g.Short.Skipped["reset_crossed"] != 1 {
		t.Fatalf("short = %+v", g.Short)
	}

	// plan --dry-run reports the same numbers from the same history.
	var ref PlanReference
	if err := st.WithPlanRead(ctx, PlanReadOptions{ObservedAt: usageT0.Add(24 * time.Hour)}, func(r *PlanReader) error {
		ref, err = r.BuildReference(200)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	u := ref.UsageConsumption
	if u.Status != "ok" || u.NonComparableCount != 2 || u.OverlapExcludedCount != 1 || len(u.Groups) != 1 ||
		!reflect.DeepEqual(u.Groups[0].Weekly, g.Weekly.PlanUsageWindowStats) ||
		!reflect.DeepEqual(u.Groups[0].Short, g.Short.PlanUsageWindowStats) {
		t.Fatalf("plan = %+v", u)
	}
}

func TestPlanUsageConsumptionUnchangedOnly(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)
	id := usageDone(t, st, "same", 0, 5, 90, 90)
	usageExec(t, st, `UPDATE jobs SET usage_end = json_set(usage_end, '$.short_remaining_pct', 90) WHERE id = ?`, id)
	var u PlanUsageConsumption
	read := func() {
		t.Helper()
		if err := st.WithPlanRead(ctx, PlanReadOptions{ObservedAt: usageT0.Add(time.Hour)}, func(r *PlanReader) error {
			ref, err := r.BuildReference(200)
			u = ref.UsageConsumption
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if u.Status != "unmeasurable" || u.Reason != "insufficient_samples" || len(u.Groups) != 1 ||
		u.Groups[0].Weekly.Reason != "no_comparable_samples" {
		t.Fatalf("unchanged: %+v", u)
	}
	usageExec(t, st, `UPDATE jobs SET attempts = 2 WHERE id = ?`, id)
	read()
	if u.Reason != "all_non_comparable" || u.NonComparableCount != 1 || len(u.Groups) != 0 {
		t.Fatalf("retried: %+v", u)
	}
}

func TestUsageIntervalMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := usageDone(t, st, "a", 0, 10, 90, 88)
	b := usageDone(t, st, "b", 5, 15, 88, 86)
	usageExec(t, st, `DROP TRIGGER trg_usage_intervals_close`)
	usageExec(t, st, `DROP TABLE usage_intervals`)
	for range 2 {
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		if st, err = Open(ctx, path, Options{}); err != nil {
			t.Fatal(err)
		}
	}
	defer st.Close()
	if got := usageOverlapIDs(t, st, a); !reflect.DeepEqual(got, []int64{b}) {
		t.Fatalf("overlap = %v", got)
	}

	// A database from before #190 has no usage columns either.
	usageExec(t, st, `DROP TRIGGER trg_usage_intervals_close`)
	usageExec(t, st, `DROP TABLE usage_intervals`)
	usageExec(t, st, `ALTER TABLE jobs DROP COLUMN usage_start`)
	usageExec(t, st, `ALTER TABLE jobs DROP COLUMN usage_end`)
	st.Close()
	if st, err = Open(ctx, path, Options{}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.readDB.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('usage_intervals', 'trg_usage_intervals_close')`).Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}
