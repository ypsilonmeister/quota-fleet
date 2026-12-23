package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

type schedEnv struct {
	t    *testing.T
	ctx  context.Context
	path string
	cfg  *config.Config
	st   *Store
}

func schedConfig(limits, priority string, max map[string]int) *config.Config {
	return &config.Config{Scheduling: config.SchedulingConfig{
		ProjectLimits: config.ProjectLimitsConfig{Mode: limits, MaxClaimed: max},
		Priority:      config.PriorityConfig{Mode: priority},
	}}
}

func newSchedEnv(t *testing.T, cfg *config.Config) *schedEnv {
	t.Helper()
	e := &schedEnv{t: t, ctx: context.Background(), path: filepath.Join(t.TempDir(), "fleet.db"), cfg: cfg}
	e.st = e.open()
	return e
}

func (e *schedEnv) open() *Store {
	e.t.Helper()
	st, err := Open(e.ctx, e.path, Options{Config: e.cfg})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = st.Close() })
	return st
}

func (e *schedEnv) add(id, project, priority string, mod ...func(*CreateJobParams)) *Job {
	e.t.Helper()
	p := CreateJobParams{RequestID: id, Title: id, Agent: "codex", Project: project, Priority: priority}
	for _, m := range mod {
		m(&p)
	}
	j, _, err := e.st.CreateJob(e.ctx, p)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func (e *schedEnv) claim() *Job {
	e.t.Helper()
	j, _, err := e.st.Claim(e.ctx, 100)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func (e *schedEnv) wantClaim(want *Job) *Job {
	e.t.Helper()
	j := e.claim()
	switch {
	case want == nil && j != nil:
		e.t.Fatalf("claimed %s, want nothing", j.RequestID)
	case want != nil && (j == nil || j.ID != want.ID):
		e.t.Fatalf("claimed %+v, want %s", j, want.RequestID)
	}
	return j
}

func (e *schedEnv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.st.writeDB.ExecContext(e.ctx, q, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *schedEnv) age(j *Job, d time.Duration) {
	e.exec(`UPDATE jobs SET created_at=? WHERE id=?`, formatTime(time.Now().Add(-d)), j.ID)
}

func (e *schedEnv) decisions() []*ScheduleDecision {
	e.t.Helper()
	page, err := e.st.ListScheduleDecisions(e.ctx, 0, MaxListLimit)
	if err != nil {
		e.t.Fatal(err)
	}
	slices.Reverse(page.Decisions)
	return page.Decisions
}

func TestProjectLimitSkipsBlockedHead(t *testing.T) {
	e := newSchedEnv(t, schedConfig("enforce", "off", map[string]int{"a": 1}))
	var as []*Job
	for i := range 10 {
		as = append(as, e.add(fmt.Sprint("a", i), "a", ""))
	}
	b := e.add("b", "b", "")
	first := e.wantClaim(as[0])
	e.wantClaim(b)
	e.wantClaim(nil)
	if _, _, err := e.st.ClaimByID(e.ctx, as[1].ID, 100); !errors.Is(err, ErrProjectCapacity) {
		t.Fatalf("ClaimByID err=%v", err)
	}
	// limit_blocked is written once while the same projects stay blocked.
	e.wantClaim(nil)
	var blocked int
	for _, d := range e.decisions() {
		if d.Kind == "limit_blocked" {
			blocked++
			if d.Project != "a" || d.LimitJobID != nil || d.FIFOJobID == nil {
				t.Fatalf("limit_blocked=%+v", d)
			}
		}
	}
	if blocked != 1 {
		t.Fatalf("limit_blocked rows=%d", blocked)
	}
	// Lowering nothing is interrupted; the freed slot goes to the next job of the project.
	if _, err := e.st.Complete(e.ctx, first.ID, first.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	job, ok, err := e.st.ClaimByID(e.ctx, as[1].ID, 100)
	if err != nil || !ok || job.ID != as[1].ID {
		t.Fatalf("ClaimByID=%+v %t %v", job, ok, err)
	}
	last := e.decisions()
	if d := last[len(last)-1]; d.Kind != "claim_by_id" || d.FIFOJobID != nil || d.Traces["actual"].Reasons[0] != "by_id" {
		t.Fatalf("by id decision=%+v", d)
	}
}

func TestProjectLimitConcurrentStores(t *testing.T) {
	e := newSchedEnv(t, schedConfig("enforce", "off", map[string]int{"a": 2}))
	var ids []int64
	for i := range 30 {
		ids = append(ids, e.add(fmt.Sprint("a", i), "a", "").ID)
	}
	stores := []*Store{e.st, e.open()}
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := stores[i%2]
			var err error
			if i%4 < 2 {
				_, _, err = st.Claim(e.ctx, 100)
			} else if _, _, err = st.ClaimByID(e.ctx, ids[i%len(ids)], 100); errors.Is(err, ErrProjectCapacity) {
				err = nil
			}
			if err != nil {
				t.Error(err)
			}
			used, err := projectUsage(e.ctx, st.readDB)
			if err != nil || used["a"] > 2 {
				t.Errorf("used=%v err=%v", used, err)
			}
		}()
	}
	wg.Wait()
}

func TestProjectLimitRequeueAndRelease(t *testing.T) {
	e := newSchedEnv(t, schedConfig("enforce", "enforce", map[string]int{"a": 1}))
	first := e.add("a1", "a", "background")
	claimed := e.wantClaim(first)

	held, _, err := e.st.HoldJob(e.ctx, HoldJobParams{RequestID: "h", Payload: CreateJobParams{Title: "h", Project: "a", Priority: "urgent"}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.st.ReleaseHeld(e.ctx, ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version})
	if err != nil || !out.Released || out.Job.Project != "a" || out.Job.Priority != "urgent" || !out.AtProjectLimit {
		t.Fatalf("release=%+v err=%v", out, err)
	}
	e.wantClaim(nil)

	// A reset gives the slot back and keeps the labels; the claim is judged again.
	reset, err := e.st.Reset(e.ctx, claimed.ID)
	if err != nil || reset.Project != "a" || reset.Priority != "background" {
		t.Fatalf("reset=%+v err=%v", reset, err)
	}
	urgent := e.wantClaim(out.Job)
	e.wantClaim(nil)
	if _, err := e.st.Fail(e.ctx, urgent.ID, urgent.ClaimedBy, "x"); err != nil {
		t.Fatal(err)
	}
	e.wantClaim(first)
	requeued, err := e.st.Requeue(e.ctx, urgent.ID)
	if err != nil || requeued.Project != "a" || requeued.Priority != "urgent" {
		t.Fatalf("requeue=%+v err=%v", requeued, err)
	}
	e.wantClaim(nil)
}

func TestSchedulingOffAndReportOnlyKeepOrder(t *testing.T) {
	order := func(limits, priority string) ([]string, int) {
		e := newSchedEnv(t, schedConfig(limits, priority, map[string]int{"a": 1}))
		e.add("a1", "a", "")
		e.add("a2", "a", "background")
		e.add("b1", "b", "")
		e.add("u1", "a", "urgent")
		var got []string
		for j := e.claim(); j != nil; j = e.claim() {
			got = append(got, j.RequestID)
		}
		return got, len(e.decisions())
	}
	want := []string{"a1", "a2", "b1", "u1"}
	got, rows := order("", "")
	if !slices.Equal(got, want) || rows != 0 {
		t.Fatalf("off=%v rows=%d", got, rows)
	}
	got, rows = order("report-only", "report-only")
	if !slices.Equal(got, want) || rows != 4 {
		t.Fatalf("report-only=%v rows=%d", got, rows)
	}
}

func TestPriorityOrderAndAging(t *testing.T) {
	e := newSchedEnv(t, schedConfig("off", "enforce", nil))
	bg := e.add("bg", "", "background")
	n1 := e.add("n1", "", "")
	n2 := e.add("n2", "", "normal")
	u := e.add("u", "", "urgent")
	if n2.Priority != "" {
		t.Fatalf("normal stored as %q", n2.Priority)
	}
	e.wantClaim(u)
	e.wantClaim(n1)
	e.wantClaim(n2)
	// After two aging periods a background job precedes urgent jobs registered later.
	e.age(bg, 2*config.DefaultPriorityAging+time.Minute)
	e.add("u2", "", "urgent")
	e.wantClaim(bg)
	d := e.decisions()
	last := d[len(d)-1]
	if last.StrictJobID == nil || *last.StrictJobID == bg.ID || !slices.Contains(last.Traces["actual"].Reasons, "aged") || last.EffectivePriority != "urgent" {
		t.Fatalf("aged decision=%+v %+v", last, last.Traces["actual"])
	}
	// A clock that runs backwards never lowers the level.
	now := time.Now()
	if got := effectivePriority("background", now.Add(time.Hour), now, time.Hour); got != 0 {
		t.Fatalf("future created_at level=%d", got)
	}
}

func TestBlockedUrgentDoesNotBlock(t *testing.T) {
	e := newSchedEnv(t, schedConfig("enforce", "enforce", map[string]int{"a": 1}))
	e.wantClaim(e.add("a1", "a", ""))
	e.add("u", "a", "urgent")
	b := e.add("b", "b", "background")
	e.wantClaim(b)
}

func TestScheduleDecisionDifferences(t *testing.T) {
	e := newSchedEnv(t, schedConfig("report-only", "report-only", map[string]int{"a": 1}))
	e.wantClaim(e.add("a0", "a", ""))
	a := e.add("a1", "a", "")
	b := e.add("b", "b", "")
	c := e.add("c", "c", "urgent")
	e.wantClaim(a)
	d := e.decisions()
	last := d[len(d)-1]
	if *last.FIFOJobID != a.ID || *last.LimitJobID != b.ID || *last.ShadowJobID != c.ID {
		t.Fatalf("decision=%+v", last)
	}
	if !slices.Equal(last.Traces["limit"].Reasons, []string{"older_over_limit"}) ||
		!slices.Contains(last.Traces["shadow"].Reasons, "priority") {
		t.Fatalf("limit=%+v shadow=%+v", last.Traces["limit"], last.Traces["shadow"])
	}
	var lower bool
	for _, p := range last.Traces["shadow"].PassedOver {
		lower = lower || (p.JobID == b.ID && p.Reason == "lower_priority")
	}
	if !lower || *last.ProjectUsed != 1 || *last.ProjectLimit != 1 {
		t.Fatalf("shadow=%+v decision=%+v", last.Traces["shadow"], last)
	}

	periods, err := e.st.SummarizeScheduleDecisions(e.ctx, time.Time{}, time.Time{})
	if err != nil || len(periods) != 1 {
		t.Fatalf("periods=%v err=%v", periods, err)
	}
	p := periods[0]
	if p.Claims != 2 || p.LimitDifference.Count != 1 || p.PriorityDifference.Count != 1 || p.OverLimit["a"].Count != 1 ||
		p.OverLimit["a"].Total != 2 || p.HeldProbeDifference.Rate != nil || len(p.Waits) == 0 {
		t.Fatalf("summary=%+v", p)
	}
	empty, err := e.st.SummarizeScheduleDecisions(e.ctx, time.Now().Add(time.Hour), time.Time{})
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty=%v err=%v", empty, err)
	}
}

func TestPassedOverIsCapped(t *testing.T) {
	e := newSchedEnv(t, schedConfig("enforce", "off", map[string]int{"a": 1}))
	e.wantClaim(e.add("a", "a", ""))
	for i := range maxPassedOver + 5 {
		e.add(fmt.Sprint("x", i), "a", "")
	}
	e.wantClaim(e.add("b", "b", ""))
	d := e.decisions()
	trace := d[len(d)-1].Traces["actual"]
	if len(trace.PassedOver) != maxPassedOver || trace.PassedOverTotal != maxPassedOver+5 {
		t.Fatalf("passed_over=%d total=%d", len(trace.PassedOver), trace.PassedOverTotal)
	}
}

func TestProjectLimitProbeReservation(t *testing.T) {
	for _, limits := range []string{"off", "report-only", "enforce"} {
		t.Run(limits, func(t *testing.T) {
			yes := true
			cfg := schedConfig(limits, "off", map[string]int{"a": 1})
			cfg.Quota = config.QuotaConfig{GateMode: config.GateModeEnforce, Cooldown: config.CooldownConfig{Enabled: &yes}}
			cfg.Pools = map[string]config.PoolConfig{"p": {}, "q": {}}
			e := newSchedEnv(t, cfg)
			inPool := func(pool string) func(*CreateJobParams) { return func(p *CreateJobParams) { p.Pool = pool } }
			e.wantClaim(e.add("running-a", "a", "", inPool("q")))
			hit := e.wantClaim(e.add("hit", "c", "", inPool("p")))
			if _, err := e.st.FailWithCooldown(e.ctx, hit.ID, hit.ClaimedBy, "f", "f", "quota"); err != nil {
				t.Fatal(err)
			}
			e.exec("UPDATE pool_cooldowns SET active_until=? WHERE pool='p'", formatTime(time.Now().Add(-time.Second)))
			e.add("a1", "a", "", inPool("p"))
			release := func(id, project string) error {
				h, _, err := e.st.HoldJob(e.ctx, HoldJobParams{RequestID: id, Pool: "p", Payload: CreateJobParams{Title: id, Project: project, Pool: "p"}})
				if err != nil {
					t.Fatal(err)
				}
				_, err = e.st.ReleaseHeld(e.ctx, ReleaseHeldParams{HeldID: h.ID, ExpectedVersion: h.Version, SelectedPool: "p"})
				return err
			}
			if err := release("a2", "a"); !errors.Is(err, ErrCooldownBlocked) {
				t.Fatalf("release a2 err=%v", err)
			}
			explained := func(project string) bool {
				h, _, err := e.st.HoldJob(e.ctx, HoldJobParams{RequestID: "explain-" + project, Pool: "p", Payload: CreateJobParams{Title: "x", Project: project, Pool: "p"}})
				if err != nil {
					t.Fatal(err)
				}
				got, err := e.st.Explain(e.ctx, 0, h.ID, ExplainOptions{MaxClaimed: 10, GateMode: config.GateModeEnforce,
					Quota: quota.EvalOptions{Pools: map[string]config.PoolConfig{"p": {Unmeasured: true}}}})
				if err != nil {
					t.Fatal(err)
				}
				all := append(append([]ExplainReason{}, got.Blockers...), got.Observations...)
				return slices.ContainsFunc(all, func(r ExplainReason) bool { return strings.Contains(r.Code, "probe") })
			}
			if !explained("a") || explained("b") != (limits != "enforce") {
				t.Fatalf("explain a=%t b=%t", explained("a"), explained("b"))
			}
			err := release("b1", "b")
			if limits != "enforce" {
				if !errors.Is(err, ErrCooldownBlocked) {
					t.Fatalf("release b1 err=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("release b1: %v", err)
			}
			if j := e.claim(); j == nil || j.RequestID != "b1" {
				t.Fatalf("claim=%+v", j)
			}
			// One probe only, and a claimed probe stays a reservation.
			e.wantClaim(nil)
			if err := release("b2", "b"); !errors.Is(err, ErrCooldownBlocked) {
				t.Fatalf("release b2 err=%v", err)
			}
		})
	}
}

func TestJobSchedulingResendAndInheritance(t *testing.T) {
	e := newSchedEnv(t, schedConfig("off", "off", nil))
	parent := e.add("parent", "a", "urgent")
	child := e.add("child", "", "", func(p *CreateJobParams) { p.ParentID = &parent.ID })
	if child.Project != "a" || child.Priority != "" {
		t.Fatalf("child=%q/%q", child.Project, child.Priority)
	}
	base := CreateJobParams{Title: "x", ParentID: &parent.ID}
	try := func(id, project, priority string) error {
		p := base
		p.RequestID, p.Project, p.Priority = id, project, priority
		_, _, err := e.st.CreateJob(e.ctx, p)
		return err
	}
	for _, c := range []struct {
		project, priority string
		conflict          bool
	}{{"a", "urgent", false}, {"", "", false}, {"b", "", true}, {"", "normal", true}, {"", "background", true}} {
		if err := try("parent", c.project, c.priority); errors.Is(err, ErrConflict) != c.conflict {
			t.Fatalf("job resend %+v err=%v", c, err)
		}
	}
	if err := try("child", "a", "normal"); err != nil {
		t.Fatalf("inherited resend: %v", err)
	}
	if err := try("child", "", "urgent"); !errors.Is(err, ErrConflict) {
		t.Fatalf("added priority err=%v", err)
	}

	p := base
	p.RequestID = "held"
	held, _, err := e.st.HoldJob(e.ctx, HoldJobParams{RequestID: "held", Payload: p})
	if err != nil || held.Payload.Project != "a" {
		t.Fatalf("held=%+v err=%v", held, err)
	}
	p.Project = "b"
	if _, _, err := e.st.HoldJob(e.ctx, HoldJobParams{RequestID: "held", Payload: p}); !errors.Is(err, ErrConflict) {
		t.Fatalf("held resend err=%v", err)
	}
	for _, bad := range []CreateJobParams{{Project: "A"}, {Project: "-a"}, {Priority: "high"}} {
		bad.RequestID, bad.Title = "bad", "bad"
		if _, _, err := e.st.CreateJob(e.ctx, bad); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%+v err=%v", bad, err)
		}
	}
}

func TestSchedulingMigration(t *testing.T) {
	e := newSchedEnv(t, nil)
	old := e.add("old", "", "")
	e.exec(`ALTER TABLE jobs DROP COLUMN project`)
	e.exec(`ALTER TABLE jobs DROP COLUMN priority`)
	e.exec(`DROP TABLE schedule_decisions`)
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		st := e.open()
		got, err := st.GetJob(e.ctx, old.ID)
		if err != nil || got.Project != "" || got.Priority != "" {
			t.Fatalf("job=%+v err=%v", got, err)
		}
		_ = st.Close()
	}
}

func TestExplainProjectCapacity(t *testing.T) {
	for _, mode := range []string{"enforce", "report-only", "off"} {
		e := newSchedEnv(t, schedConfig(mode, mode, map[string]int{"a": 1}))
		e.add("a0", "a", "")
		e.wantClaim(e.decidedFirst())
		j := e.add("a1", "a", "")
		got, err := e.st.Explain(e.ctx, j.ID, "", ExplainOptions{MaxClaimed: 10})
		if err != nil {
			t.Fatal(err)
		}
		has := func(rs []ExplainReason, code string) bool {
			return slices.ContainsFunc(rs, func(r ExplainReason) bool { return r.Code == code })
		}
		if has(got.Blockers, "project_capacity") != (mode == "enforce") ||
			has(got.Observations, "project_capacity") != (mode == "report-only") ||
			has(got.Observations, "priority_order") != (mode != "off") {
			t.Fatalf("%s: blockers=%+v observations=%+v", mode, got.Blockers, got.Observations)
		}
		status, err := e.st.SchedulingStatus(e.ctx)
		if err != nil || (status == nil) != (mode == "off") {
			t.Fatalf("%s status=%+v err=%v", mode, status, err)
		}
		if status != nil && (status.Projects[0].Used != 1 || status.Projects[0].Queued != 1) {
			t.Fatalf("status=%+v", status)
		}
	}
}

// decidedFirst returns the oldest queued job.
func (e *schedEnv) decidedFirst() *Job {
	e.t.Helper()
	var id int64
	if err := e.st.readDB.QueryRowContext(e.ctx, `SELECT id FROM jobs WHERE status='queued' ORDER BY id LIMIT 1`).Scan(&id); err != nil && !errors.Is(err, sql.ErrNoRows) {
		e.t.Fatal(err)
	}
	j, err := e.st.GetJob(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func BenchmarkClaimScheduling(b *testing.B) {
	for _, mode := range []string{"off", "report-only", "enforce", "hostgate-enforce"} {
		b.Run(mode, func(b *testing.B) {
			ctx := context.Background()
			cfg := schedConfig(mode, mode, map[string]int{"a": 1000000})
			if mode == "hostgate-enforce" {
				cfg = &config.Config{HostGate: config.HostGateConfig{Mode: "enforce"}}
			}
			st, err := Open(ctx, filepath.Join(b.TempDir(), "fleet.db"), Options{Config: cfg})
			if err != nil {
				b.Fatal(err)
			}
			defer st.Close()
			for i := range 1000 {
				if _, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: fmt.Sprint(i), Title: "t", Project: "a"}); err != nil {
					b.Fatal(err)
				}
			}
			var times []time.Duration
			b.ResetTimer()
			for b.Loop() {
				start := time.Now()
				j, ok, err := st.Claim(ctx, 1000000)
				times = append(times, time.Since(start))
				if err != nil || !ok {
					b.Fatal(ok, err)
				}
				b.StopTimer()
				if _, err := st.Reset(ctx, j.ID); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			slices.Sort(times)
			b.ReportMetric(float64(times[(len(times)*95+99)/100-1].Microseconds()), "p95-µs")
		})
	}
}

func TestProjectLimitCountsIsolatedHost(t *testing.T) {
	cfg := schedConfig("enforce", "off", map[string]int{"a": 1})
	cfg.HostGate = config.HostGateConfig{Mode: "enforce"}
	cfg.Hosts = map[string]config.HostConfig{"h": {OS: "linux", MaxClaimed: 3}, "i": {OS: "linux", MaxClaimed: 3}}
	e := newSchedEnv(t, cfg)
	at := time.Now().Add(-time.Minute)
	for _, host := range []string{"h", "i"} {
		observeHostForTest(t, e.st, host, at, true)
		observeHostForTest(t, e.st, host, at.Add(time.Second), true)
	}
	onHost := func(h string) func(*CreateJobParams) { return func(p *CreateJobParams) { p.Host = h } }
	j := e.wantClaim(e.add("a1", "a", "", onHost("h")))
	if err := e.st.BeginLaunch(e.ctx, j, LaunchAttemptInput{}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AcknowledgeLaunch(e.ctx, j); err != nil {
		t.Fatal(err)
	}
	observeHostForTest(t, e.st, "h", at.Add(2*time.Second), false)
	observeHostForTest(t, e.st, "h", at.Add(3*time.Second), false)
	e.add("a2", "a", "", onHost("i"))
	e.wantClaim(nil)
}

func TestProbeSingleWinnerConcurrentStores(t *testing.T) {
	yes := true
	cfg := schedConfig("enforce", "off", map[string]int{"a": 1})
	cfg.Quota = config.QuotaConfig{GateMode: config.GateModeEnforce, Cooldown: config.CooldownConfig{Enabled: &yes}}
	cfg.Pools = map[string]config.PoolConfig{"p": {}, "q": {}}
	for range 5 {
		e := newSchedEnv(t, cfg)
		inPool := func(pool string) func(*CreateJobParams) { return func(p *CreateJobParams) { p.Pool = pool } }
		a := e.wantClaim(e.add("running-a", "a", "", inPool("q")))
		hit := e.wantClaim(e.add("hit", "", "", inPool("p")))
		if _, err := e.st.FailWithCooldown(e.ctx, hit.ID, hit.ClaimedBy, "f", "f", "quota"); err != nil {
			t.Fatal(err)
		}
		e.exec("UPDATE pool_cooldowns SET active_until=? WHERE pool='p'", formatTime(time.Now().Add(-time.Second)))
		a1 := e.add("a1", "a", "", inPool("p"))
		held, _, err := e.st.HoldJob(e.ctx, HoldJobParams{RequestID: "b1", Pool: "p", Payload: CreateJobParams{Title: "b1", Project: "b", Pool: "p"}})
		if err != nil {
			t.Fatal(err)
		}
		other := e.open()
		var wg sync.WaitGroup
		for _, run := range []func() error{
			func() error { _, err := e.st.Complete(e.ctx, a.ID, a.ClaimedBy, "ok"); return err },
			func() error {
				_, err := other.ReleaseHeld(e.ctx, ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version, SelectedPool: "p"})
				if errors.Is(err, ErrCooldownBlocked) {
					return nil
				}
				return err
			},
			func() error { _, _, err := e.st.Claim(e.ctx, 10); return err },
			func() error { _, _, err := other.Claim(e.ctx, 10); return err },
			func() error {
				_, _, err := other.ClaimByID(e.ctx, a1.ID, 10)
				if errors.Is(err, ErrProjectCapacity) {
					return nil
				}
				return err
			},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := run(); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		var probes int
		if err := e.st.readDB.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM jobs WHERE pool='p' AND status='claimed'`).Scan(&probes); err != nil || probes > 1 {
			t.Fatalf("probes=%d err=%v", probes, err)
		}
	}
}

func TestSchedulingConcurrentRegistration(t *testing.T) {
	e := newSchedEnv(t, schedConfig("off", "off", nil))
	stores := []*Store{e.st, e.open()}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ids, created := map[int64]bool{}, 0
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j, isNew, err := stores[i%2].CreateJob(e.ctx, CreateJobParams{RequestID: "same", Title: "same", Project: "a", Priority: "urgent"})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ids[j.ID] = true
			if isNew {
				created++
			}
		}()
	}
	wg.Wait()
	if len(ids) != 1 || created != 1 {
		t.Fatalf("ids=%v created=%d", ids, created)
	}
}
