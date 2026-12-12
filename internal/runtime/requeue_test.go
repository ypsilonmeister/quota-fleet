package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type requeueRuntimeEnv struct {
	t        *testing.T
	ctx      context.Context
	cfg      *config.Config
	st       *store.Store
	mock     *adapter.MockAdapter
	notify   *recordingNotifier
	launch   chan struct{}
	shepherd *Shepherd

	mu        sync.Mutex
	measured  time.Time
	exhausted bool
	snapErr   error
}

func newRequeueRuntimeEnv(t *testing.T, format string) *requeueRuntimeEnv {
	t.Helper()
	yes := true
	cfg := &config.Config{
		Quota: config.QuotaConfig{
			GateMode:    config.GateModeEnforce,
			UsageFormat: format,
			Cooldown:    config.CooldownConfig{Enabled: &yes},
			Requeue:     config.RequeueConfig{Enabled: &yes},
		},
		Pools: map[string]config.PoolConfig{
			"codex": {Provider: "codex-usage", AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
			"spare": {Unmeasured: true},
		},
	}
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fleet.db"), store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e := &requeueRuntimeEnv{
		t: t, ctx: ctx, cfg: cfg, st: st,
		mock:   adapter.NewMock(adapter.MockOptions{}),
		notify: &recordingNotifier{},
		launch: make(chan struct{}, 1),
		// Measured before any 429 in the test, so it never counts as cooldown recovery.
		measured: time.Now().UTC().Add(-10 * time.Minute),
	}
	e.shepherd = NewShepherd(ShepherdOptions{
		Config: cfg, Store: st, Adapter: e.mock, Notifier: e.notify, LauncherNotify: e.launch, Logger: discardLogger(),
		Evaluator: &scriptedEvaluator{handler: func(int) (evaluator.Result, error) { return evaluator.Result{Passed: true}, nil }},
	})
	adm := admission.New(admission.Options{
		Store: st, GateMode: config.GateModeEnforce, Pools: cfg.Pools, UsageFormat: format,
		StaleAfter: 45 * time.Minute, LoadSnapshot: e.loadSnapshot,
	})
	st.SetRequeueGate(NewRequeueGate(adm, discardLogger()))
	return e
}

func (e *requeueRuntimeEnv) loadSnapshot() (*quota.Snapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.snapErr != nil {
		return nil, e.snapErr
	}
	now := e.measured
	reset := now.Add(24 * time.Hour)
	short, weekly := 90, 80
	if e.exhausted {
		weekly = 0
	}
	return &quota.Snapshot{
		MeasuredAt: now,
		Pools: map[string]quota.PoolSnapshot{
			"codex": {WeeklyRemainingPercent: weekly, WeeklyResetAt: &reset, ShortRemainingPercent: &short, MeasuredAt: now},
		},
	}, nil
}

// setSnapshot publishes a new measurement (taken now) with the given health.
func (e *requeueRuntimeEnv) setSnapshot(exhausted bool, err error) {
	e.mu.Lock()
	e.measured = time.Now().UTC()
	e.exhausted, e.snapErr = exhausted, err
	e.mu.Unlock()
}

func (e *requeueRuntimeEnv) claim() *store.Job {
	e.t.Helper()
	j, ok, err := e.st.Claim(e.ctx, 4)
	if err != nil {
		e.t.Fatal(err)
	}
	if !ok {
		return nil
	}
	return j
}

// runRateLimited launches j on the mock adapter and lets the Shepherd settle a 429 exit.
func (e *requeueRuntimeEnv) runRateLimited(j *store.Job) *store.Job {
	e.t.Helper()
	e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{ErrLogTail: "usage_limit_reached"}})
	if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
		e.t.Fatal(err)
	}
	return e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
}

func TestShepherdRequeuesRateLimitedJobWithoutDelivery(t *testing.T) {
	e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
	parent, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "parent", Title: "parent", Agent: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	child, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "child", Title: "child", Agent: "codex", ParentID: &parent.ID})
	if err != nil {
		t.Fatal(err)
	}
	j := e.claim()
	if j == nil || j.ID != parent.ID {
		t.Fatalf("claim = %+v", j)
	}
	got := e.runRateLimited(j)
	if got == nil || got.Status != store.StatusQueued || got.RateLimitRetries != 1 || got.Attempts != 0 {
		t.Fatalf("finish = %+v", got)
	}
	if d := e.notify.Deliveries(); len(d) != 0 {
		t.Fatalf("requeued job was delivered: %+v", d)
	}
	kinds := map[string]bool{}
	for _, r := range e.notify.Reports() {
		kinds[r.Kind] = true
	}
	if !kinds["pool_cooldown"] || !kinds["job_rate_limit_requeued"] {
		t.Fatalf("reports = %+v", e.notify.Reports())
	}
	select {
	case <-e.launch:
	default:
		t.Fatal("launcher was not woken after the slot freed")
	}
	if c, err := e.st.GetJob(e.ctx, child.ID); err != nil || c.Status != store.StatusWaiting {
		t.Fatalf("child = %+v %v", c, err)
	}
	if again := e.claim(); again != nil {
		t.Fatalf("claimed %d during cooldown", again.ID)
	}
}

func TestShepherdRequeueRespectsOnRateLimitFail(t *testing.T) {
	e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
	if _, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "a", Title: "a", Agent: "codex", OnRateLimit: store.OnRateLimitFail}); err != nil {
		t.Fatal(err)
	}
	got := e.runRateLimited(e.claim())
	if got == nil || got.Status != store.StatusFailed {
		t.Fatalf("finish = %+v", got)
	}
	if d := e.notify.Deliveries(); len(d) != 1 {
		t.Fatalf("failed job must be delivered once: %+v", d)
	}
}

func TestRequeueGateHoldsExhaustedPoolUntilReset(t *testing.T) {
	e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
	job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "a", Title: "a", Agent: "codex", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	e.runRateLimited(e.claim())
	// The cooldown ends early (manual clear), but the snapshot now says the pool is empty.
	if _, err := e.st.ClearCooldown(e.ctx, "codex"); err != nil {
		t.Fatal(err)
	}
	e.setSnapshot(true, nil)
	if got := e.claim(); got != nil {
		t.Fatalf("claimed %d on an exhausted pool", got.ID)
	}
	if got, err := e.st.GetJob(e.ctx, job.ID); err != nil || got.RateLimitRetries != 1 {
		t.Fatalf("retry budget consumed while held: %+v %v", got, err)
	}
	e.setSnapshot(false, nil)
	if got := e.claim(); got == nil || got.ID != job.ID || got.Attempts != 1 {
		t.Fatalf("claim after reset = %+v", got)
	}
}

func TestRequeueGateFailsClosedOnSnapshotErrorV1(t *testing.T) {
	e := newRequeueRuntimeEnv(t, config.UsageFormatV1)
	job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "a", Title: "a", Agent: "codex", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	e.runRateLimited(e.claim())
	if _, err := e.st.ClearCooldown(e.ctx, "codex"); err != nil {
		t.Fatal(err)
	}
	e.setSnapshot(false, errors.New("usage file unreadable"))
	if got := e.claim(); got != nil {
		t.Fatalf("claimed %d despite snapshot error", got.ID)
	}
	if _, ok, err := e.st.ClaimByID(e.ctx, job.ID, 4); ok || err != nil {
		t.Fatalf("ClaimByID ok=%v err=%v", ok, err)
	}
}

func TestRequeueGateFailsOverToDeclaredAltPool(t *testing.T) {
	e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
	job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "a", Title: "a", Agent: "codex", Model: "gpt-5", Pool: "codex", AltPools: []string{"spare"}})
	if err != nil {
		t.Fatal(err)
	}
	e.runRateLimited(e.claim())
	// codex is cooling down; the declared unmeasured alt pool takes the job at once.
	got := e.claim()
	if got == nil || got.ID != job.ID {
		t.Fatalf("failover claim = %+v", got)
	}
	if got.Pool != "spare" || got.Agent != "codex" || got.Model != "gpt-5" {
		t.Fatalf("failover changed pool/agent/model: pool=%s agent=%s model=%s", got.Pool, got.Agent, got.Model)
	}
	if len(got.AltPools) != 1 || got.AltPools[0] != "codex" {
		t.Fatalf("original pool must stay a candidate: %v", got.AltPools)
	}
	decs, err := e.st.ListGateDecisions(e.ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range decs {
		if d.JobID == job.ID && d.SelectedPool == "spare" && strings.HasPrefix(d.Reason, "rate_limit_requeue_failover") {
			found = true
		}
	}
	if !found {
		t.Fatalf("failover decision missing: %+v", decs)
	}
}

func TestReconcilerReportsRequeueAndStall(t *testing.T) {
	e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
	if _, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "a", Title: "a", Agent: "codex"}); err != nil {
		t.Fatal(err)
	}
	j := e.claim()
	e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{ExitCode: 1, Evidence: &adapter.Evidence{ErrLogTail: "usage_limit_reached"}})
	if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Hour)
	r := NewReconciler(ReconcilerOptions{
		Store: e.st, Adapter: e.mock, Shepherd: e.shepherd, Notifier: e.notify,
		StaleClaimedAfter: time.Minute, Now: func() time.Time { return now }, Logger: discardLogger(),
		Evaluator: &scriptedEvaluator{handler: func(int) (evaluator.Result, error) { return evaluator.Result{Passed: true}, nil }},
	})
	if err := r.ReconcileOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, rep := range e.notify.Reports() {
		kinds[rep.Kind]++
	}
	if kinds["stale_claimed_requeued"] != 1 || kinds["stale_claimed_recovered"] != 0 {
		t.Fatalf("reports = %v", kinds)
	}
	now = now.Add(7 * time.Hour)
	if err := r.ReconcileOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.ReconcileOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	kinds = map[string]int{}
	for _, rep := range e.notify.Reports() {
		kinds[rep.Kind]++
	}
	if kinds["job_rate_limit_requeue_stalled"] != 1 {
		t.Fatalf("stall reports = %v", kinds)
	}
}

// newRuntimeForRequeue builds the Runtime the way the daemon does, so the Claim-time Gate
// comes from runtime.New and not from the test helper.
func (e *requeueRuntimeEnv) newRuntime() {
	e.t.Helper()
	e.st.SetRequeueGate(nil)
	if _, err := New(Options{
		Store: e.st, Adapter: e.mock, Evaluator: evaluator.NewAlwaysPass(), Config: e.cfg,
		StateDir: e.t.TempDir(), GateMode: config.GateModeEnforce, QuotaUsageFormat: e.cfg.Quota.UsageFormat,
		QuotaStaleAfter: 45 * time.Minute, Pools: e.cfg.Pools, SnapshotLoader: e.loadSnapshot,
		Logger: discardLogger(),
	}); err != nil {
		e.t.Fatal(err)
	}
}

// Review P1: a job's own on_rate_limit=requeue must not enable requeue when the operator
// did not opt in, because that path would run outside the configured requeue guard rails.
func TestOnRateLimitRequeueNeedsConfigOptIn(t *testing.T) {
	e := newRequeueRuntimeEnv(t, config.UsageFormatV1)
	no := false
	e.cfg.Quota.Requeue.Enabled = &no
	e.newRuntime()
	job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "a", Title: "a", Agent: "codex", Pool: "codex", OnRateLimit: store.OnRateLimitRequeue})
	if err != nil {
		t.Fatal(err)
	}
	if got := e.runRateLimited(e.claim()); got.Status != store.StatusFailed || got.RateLimitRetries != 0 {
		t.Fatalf("job %d: status=%s retries=%d, want failed without requeue", job.ID, got.Status, got.RateLimitRetries)
	}
}

// Review P1: a job requeued while requeue was enabled stays gated after a restart with
// requeue switched off; runtime.New must install the Gate regardless of the requeue config.
func TestRuntimeNewGatesRequeuedJobsAfterRequeueDisabled(t *testing.T) {
	e := newRequeueRuntimeEnv(t, config.UsageFormatV1)
	job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "a", Title: "a", Agent: "codex", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if got := e.runRateLimited(e.claim()); got.Status != store.StatusQueued {
		t.Fatalf("not requeued: %+v", got)
	}

	no := false
	e.cfg.Quota.Requeue.Enabled = &no // restart with requeue disabled
	e.newRuntime()
	if _, err := e.st.ClearCooldown(e.ctx, "codex"); err != nil {
		t.Fatal(err)
	}
	e.setSnapshot(false, errors.New("usage file unreadable"))
	if got := e.claim(); got != nil {
		t.Fatalf("Claim took %d despite a v1 snapshot error", got.ID)
	}
	if got, ok, err := e.st.ClaimByID(e.ctx, job.ID, 4); ok || err != nil {
		t.Fatalf("ClaimByID despite a v1 snapshot error: job=%+v ok=%v err=%v", got, ok, err)
	}

	// The Gate installed by runtime.New lets it through once the snapshot is healthy.
	e.setSnapshot(false, nil)
	if got, ok, err := e.st.ClaimByID(e.ctx, job.ID, 4); !ok || err != nil || got.ID != job.ID {
		t.Fatalf("ClaimByID after recovery: job=%+v ok=%v err=%v", got, ok, err)
	}
}

func TestShepherdCodexCooldownUsesShortResetOffset(t *testing.T) {
	for _, tc := range []struct {
		name   string
		layout string
		delay  time.Duration
		lead   time.Duration
	}{
		{name: "minute precision", layout: "3:04 PM", delay: 30 * time.Second, lead: 4*time.Hour + 30*time.Second},
		{name: "minute precision during reset minute", layout: "3:04 PM", delay: 30 * time.Second, lead: 20 * time.Second},
		{name: "second precision", layout: "3:04:05 PM", lead: 4*time.Hour + 30*time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
			// Put the reset in the future for the store and on the same
			// calendar day in both zones for the shepherd's parser.
			tomorrow := time.Now().UTC().AddDate(0, 0, 1)
			reset := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 18, 20, 30, 0, time.FixedZone("JST", 9*60*60))
			now := reset.UTC().Add(-tc.lead)
			e.shepherd.now = func() time.Time { return now }
			want := reset.Add(tc.delay).UTC()
			e.cfg.Quota.UsageFile = filepath.Join(t.TempDir(), "usage.json")
			raw := fmt.Sprintf(`{"updatedAt":%q,"services":{"codex":{"remainingPercent":80,"subText":"5h 0%%","subResetAt":%q}}}`,
				e.measured.Format(time.RFC3339), reset.Format(time.RFC3339))
			if err := os.WriteFile(e.cfg.Quota.UsageFile, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}

			job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "offset", Title: "offset", Agent: "codex"})
			if err != nil {
				t.Fatal(err)
			}
			claimed := e.claim()
			if claimed == nil || claimed.ID != job.ID {
				t.Fatalf("claim = %+v", claimed)
			}
			msg := "ERROR: You've hit your usage limit. Try again at " + reset.Format(tc.layout) + "."
			e.mock.SetJobBehavior(job.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: msg}})
			if _, err := e.mock.Launch(e.ctx, claimed, nil); err != nil {
				t.Fatal(err)
			}
			got := e.shepherd.finishExitedJobFrom(e.ctx, claimed, adapter.RunState{ExitCode: 1}, "shepherd")
			if got == nil || got.Status != store.StatusQueued || got.RetryAfter == nil || !got.RetryAfter.Equal(want) {
				t.Fatalf("finish = %+v, want requeue until %s", got, want)
			}
			cooldowns, err := e.st.ListCooldowns(e.ctx)
			if err != nil || len(cooldowns) != 1 {
				t.Fatalf("cooldowns = %+v, err = %v", cooldowns, err)
			}
			c := cooldowns[0]
			if until := c.ActiveUntil.Format(time.RFC3339); until != want.Format(time.RFC3339) {
				t.Fatalf("active_until = %s, want %s", until, want.Format(time.RFC3339))
			}
			if !c.Active(want.Add(-time.Second)) || c.Active(want) {
				t.Fatalf("cooldown did not expire at %s", want)
			}

			adm := admission.New(admission.Options{
				Store: e.st, GateMode: config.GateModeEnforce, Pools: e.cfg.Pools,
				UsageFormat: config.UsageFormatLegacy, UsageFile: e.cfg.Quota.UsageFile,
			})
			decision := adm.Gate(store.CreateJobParams{Pool: "codex"}, nil, adm.NewUsage())
			if decision.Kind != admission.KindHold || !strings.Contains(decision.HoldSummary, `"cooldown_until":"`+want.Format(time.RFC3339)+`"`) {
				t.Fatalf("hold summary = %s, want cooldown_until %s", decision.HoldSummary, want.Format(time.RFC3339))
			}
		})
	}
}

// Issue #78: Codex usage limit output with exit code 1 and "try again at ..." is
// classified as a rate limit, requeued with the parsed retry_after, keeps children
// waiting, falls back to backoff on past/unparseable times, fails normally on
// non-rate-limit errors, fails and cancels children once max_retries is exhausted,
// and applies equally to chain publish steps with on_rate_limit: requeue.
func TestShepherdCodexUsageLimitRequeueAndRetryAfter(t *testing.T) {
	t.Run("codex usage limit requeues with parsed retry_after and preserves waiting child", func(t *testing.T) {
		e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
		parent, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "parent", Title: "parent", Agent: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		child, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "child", Title: "child", Agent: "codex", ParentID: &parent.ID})
		if err != nil {
			t.Fatal(err)
		}
		j := e.claim()
		if j == nil || j.ID != parent.ID {
			t.Fatalf("claim = %+v", j)
		}
		wantAt := time.Now().Add(2 * time.Hour).Truncate(time.Minute)
		wantDeadline := wantAt.Add(time.Minute).UTC()
		msg := "ERROR: You've hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at " + wantAt.Format("3:04 PM") + "."
		e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: msg}})
		if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
			t.Fatal(err)
		}
		got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
		if got == nil || got.Status != store.StatusQueued || got.RateLimitRetries != 1 || got.Attempts != 0 {
			t.Fatalf("finish = %+v", got)
		}
		if got.RetryAfter == nil || !got.RetryAfter.Equal(wantDeadline) {
			t.Fatalf("retry_after = %v, want %v", got.RetryAfter, wantDeadline)
		}
		cds, err := e.st.ListCooldowns(e.ctx)
		if err != nil || len(cds) != 1 || !cds[0].ActiveUntil.Equal(wantDeadline) {
			t.Fatalf("cooldowns = %+v err=%v, want active_until=%v", cds, err, wantDeadline)
		}
		if c, err := e.st.GetJob(e.ctx, child.ID); err != nil || c.Status != store.StatusWaiting {
			t.Fatalf("child = %+v %v", c, err)
		}
		if d := e.notify.Deliveries(); len(d) != 0 {
			t.Fatalf("requeued job must not be delivered: %+v", d)
		}
	})

	t.Run("past or unparseable retry time falls back to cooldown backoff", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			msg  string
		}{
			{
				name: "past timestamp",
				msg:  "You've hit your usage limit. Try again at " + time.Now().Add(-1*time.Hour).Format("Jan 2, 2006 3:04 PM") + ".",
			},
			{
				name: "unparseable phrase",
				msg:  "You've hit your usage limit. Try again at some later point.",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
				if _, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "j", Title: "j", Agent: "codex"}); err != nil {
					t.Fatal(err)
				}
				j := e.claim()
				before := time.Now().UTC()
				e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: tc.msg}})
				if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
					t.Fatal(err)
				}
				got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
				after := time.Now().UTC()
				if got == nil || got.Status != store.StatusQueued || got.RetryAfter == nil {
					t.Fatalf("finish = %+v", got)
				}
				// Default initial cooldown backoff is 5m.
				minWant := before.Add(4*time.Minute + 50*time.Second)
				maxWant := after.Add(5*time.Minute + 10*time.Second)
				if got.RetryAfter.Before(minWant) || got.RetryAfter.After(maxWant) {
					t.Fatalf("retry_after = %v, want fallback backoff in [%v, %v]", got.RetryAfter, minWant, maxWant)
				}
			})
		}
	})

	t.Run("non-rate-limit exit 1 and test failures still fail and cancel children", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			report string
		}{
			{name: "generic exit 1", report: "build failed: undefined symbol"},
			{name: "go test failure", report: "--- FAIL: TestQuota\nFAIL\tinternal/runtime\t0.02s"},
			{name: "loose limit substring", report: "error: memory limit reached during build"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
				parent, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "p", Title: "p", Agent: "codex"})
				if err != nil {
					t.Fatal(err)
				}
				child, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "c", Title: "c", Agent: "codex", ParentID: &parent.ID})
				if err != nil {
					t.Fatal(err)
				}
				j := e.claim()
				e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: tc.report}})
				if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
					t.Fatal(err)
				}
				got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
				if got == nil || got.Status != store.StatusFailed || got.RateLimitRetries != 0 {
					t.Fatalf("finish = %+v, want failed without requeue", got)
				}
				if c, err := e.st.GetJob(e.ctx, child.ID); err != nil || c.Status != store.StatusCancelled {
					t.Fatalf("child = %+v %v, want cancelled", c, err)
				}
			})
		}
	})

	t.Run("exhausting max_retries transitions to failed and cancels children only then", func(t *testing.T) {
		e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
		maxRetries := 2
		e.cfg.Quota.Requeue.MaxRetries = &maxRetries
		parent, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "p", Title: "p", Agent: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		child, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "c", Title: "c", Agent: "codex", ParentID: &parent.ID})
		if err != nil {
			t.Fatal(err)
		}
		msg := "You've hit your usage limit. Try again at " + time.Now().Add(2*time.Hour).Format("3:04 PM") + "."
		for retry := 1; retry <= maxRetries; retry++ {
			j := e.claim()
			if j == nil || j.ID != parent.ID {
				t.Fatalf("retry %d: claim = %+v", retry, j)
			}
			e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: msg}})
			if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
				t.Fatal(err)
			}
			got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
			if got == nil || got.Status != store.StatusQueued || got.RateLimitRetries != retry {
				t.Fatalf("retry %d: finish = %+v", retry, got)
			}
			if c, err := e.st.GetJob(e.ctx, child.ID); err != nil || c.Status != store.StatusWaiting {
				t.Fatalf("retry %d: child = %+v %v, want waiting", retry, c, err)
			}
			if _, err := e.st.ClearCooldown(e.ctx, "codex"); err != nil {
				t.Fatal(err)
			}
		}

		// Next hit exhausts max_retries: job fails and waiting child is cancelled now.
		j := e.claim()
		if j == nil || j.ID != parent.ID {
			t.Fatalf("final claim = %+v", j)
		}
		e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: msg}})
		if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
			t.Fatal(err)
		}
		got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
		if got == nil || got.Status != store.StatusFailed {
			t.Fatalf("exhausted finish = %+v, want failed", got)
		}
		if !strings.Contains(got.LastError, "rate limit retries exhausted (2/2)") {
			t.Fatalf("last_error = %q", got.LastError)
		}
		if c, err := e.st.GetJob(e.ctx, child.ID); err != nil || c.Status != store.StatusCancelled {
			t.Fatalf("child after exhaustion = %+v %v, want cancelled", c, err)
		}
		if d := e.notify.Deliveries(); len(d) != 1 {
			t.Fatalf("deliveries = %+v, want 1", d)
		}
	})

	t.Run("chain publish step with on_rate_limit requeue is requeued on usage limit", func(t *testing.T) {
		e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
		run, _, err := e.st.CreateChainRun(e.ctx, store.CreateChainRunParams{
			RequestID: "run-publish", Owner: "owner", Title: "chain", Scope: "o/r#78",
			DefinitionJSON: "{}", DefinitionHash: "h-pub", DefinitionVersion: 1,
			MaxRounds: 1, MaxSteps: 3, FirstStep: store.ChainStepPublish,
			First: store.ChainStepWrite{Params: store.CreateJobParams{
				Title: "publish", Agent: "codex", Pool: "codex", OnRateLimit: store.OnRateLimitRequeue,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		j := e.claim()
		if j == nil || j.ChainRunID != run.ID {
			t.Fatalf("claim = %+v", j)
		}
		wantAt := time.Now().Add(2 * time.Hour).Truncate(time.Minute)
		wantDeadline := wantAt.Add(time.Minute).UTC()
		msg := "You've hit your usage limit. Try again at " + wantAt.Format("3:04 PM") + "."
		e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: msg}})
		if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
			t.Fatal(err)
		}
		got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
		if got == nil || got.Status != store.StatusQueued || got.RateLimitRetries != 1 {
			t.Fatalf("publish finish = %+v, want queued", got)
		}
		if got.RetryAfter == nil || !got.RetryAfter.Equal(wantDeadline) {
			t.Fatalf("publish retry_after = %v, want %v", got.RetryAfter, wantDeadline)
		}
	})

	t.Run("tiny parsed retry_after respects cooldown initial floor and does not exhaust budget", func(t *testing.T) {
		e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
		parent, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "p-tiny", Title: "p", Agent: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		child, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "c-tiny", Title: "c", Agent: "codex", ParentID: &parent.ID})
		if err != nil {
			t.Fatal(err)
		}
		j := e.claim()
		before := time.Now().UTC()
		e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: "You've hit your usage limit. Try again in 0.001s."}})
		if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
			t.Fatal(err)
		}
		got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
		if got == nil || got.Status != store.StatusQueued || got.RateLimitRetries != 1 || got.RetryAfter == nil {
			t.Fatalf("finish = %+v, want queued retry=1 with retry_after", got)
		}
		if got.RetryAfter.Before(before.Add(4*time.Minute + 50*time.Second)) {
			t.Fatalf("retry_after = %v, want at least cooldown.initial (5m) from %v", got.RetryAfter, before)
		}
		time.Sleep(15 * time.Millisecond)
		if again := e.claim(); again != nil {
			t.Fatalf("claimed %d immediately after tiny retry_after", again.ID)
		}
		if c, err := e.st.GetJob(e.ctx, child.ID); err != nil || c.Status != store.StatusWaiting {
			t.Fatalf("child = %+v %v, want waiting", c, err)
		}
	})

	t.Run("grep-like and untrusted prose lines cannot freeze pool on_rate_limit fail", func(t *testing.T) {
		at := time.Now().Add(6 * 24 * time.Hour).Format("Jan 2, 2006 3:04 PM")
		t.Run("grep file:line output does not trigger cooldown", func(t *testing.T) {
			e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
			if _, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "grep", Title: "grep", Agent: "codex", OnRateLimit: store.OnRateLimitFail}); err != nil {
				t.Fatal(err)
			}
			j := e.claim()
			e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{
				FinalReport: "docs/x.md:3:Codex prints You've hit your usage limit. Try again at " + at + "\nexit status 1",
			}})
			if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
				t.Fatal(err)
			}
			got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
			if got == nil || got.Status != store.StatusFailed {
				t.Fatalf("finish = %+v, want failed", got)
			}
			cds, err := e.st.ListCooldowns(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(cds) != 0 {
				t.Fatalf("grep output must not create pool cooldown: %+v", cds)
			}
		})

		t.Run("untrusted prose line falls back to short backoff instead of multi-day freeze", func(t *testing.T) {
			e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
			if _, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "prose", Title: "prose", Agent: "codex", OnRateLimit: store.OnRateLimitFail}); err != nil {
				t.Fatal(err)
			}
			j := e.claim()
			e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{
				FinalReport: "Codex prints You've hit your usage limit. Try again at " + at + "\nexit status 1",
			}})
			if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
				t.Fatal(err)
			}
			got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
			if got == nil || got.Status != store.StatusFailed {
				t.Fatalf("finish = %+v, want failed", got)
			}
			cds, err := e.st.ListCooldowns(e.ctx)
			if err != nil || len(cds) != 1 {
				t.Fatalf("cooldowns = %+v err=%v", cds, err)
			}
			if wait := time.Until(cds[0].ActiveUntil); wait > time.Hour {
				t.Fatalf("pool frozen for %s by untrusted prose line", wait)
			}
		})

		t.Run("genuine provider error with explicit date within 7d applies parsed cooldown", func(t *testing.T) {
			e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
			if _, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "real-fail", Title: "real-fail", Agent: "codex", OnRateLimit: store.OnRateLimitFail}); err != nil {
				t.Fatal(err)
			}
			j := e.claim()
			e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{
				FinalReport: "ERROR: You've hit your usage limit. Try again at " + at + ".",
			}})
			if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
				t.Fatal(err)
			}
			got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
			if got == nil || got.Status != store.StatusFailed {
				t.Fatalf("finish = %+v, want failed", got)
			}
			cds, err := e.st.ListCooldowns(e.ctx)
			if err != nil || len(cds) != 1 {
				t.Fatalf("cooldowns = %+v err=%v", cds, err)
			}
			if wait := time.Until(cds[0].ActiveUntil); wait < 5*24*time.Hour || wait > 7*24*time.Hour {
				t.Fatalf("6d explicit date on trusted error line must set ~6d cooldown, got %s", wait)
			}
		})

		t.Run("genuine provider error with explicit date beyond 7d falls back to backoff", func(t *testing.T) {
			e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
			if _, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "real-fail-10d", Title: "real-fail-10d", Agent: "codex", OnRateLimit: store.OnRateLimitFail}); err != nil {
				t.Fatal(err)
			}
			j := e.claim()
			beyond7d := time.Now().Add(10 * 24 * time.Hour).Format("Jan 2, 2006 3:04 PM")
			e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{
				FinalReport: "ERROR: You've hit your usage limit. Try again at " + beyond7d + ".",
			}})
			if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
				t.Fatal(err)
			}
			got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
			if got == nil || got.Status != store.StatusFailed {
				t.Fatalf("finish = %+v, want failed", got)
			}
			cds, err := e.st.ListCooldowns(e.ctx)
			if err != nil || len(cds) != 1 {
				t.Fatalf("cooldowns = %+v err=%v", cds, err)
			}
			if wait := time.Until(cds[0].ActiveUntil); wait > time.Hour {
				t.Fatalf("10d date must fall back to backoff, got cooldown %s", wait)
			}
		})
	})

	t.Run("codex multi-day reset without weekly wording requeues with parsed retry_after", func(t *testing.T) {
		e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
		parent, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "weekly-p", Title: "weekly-p", Agent: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		child, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "weekly-c", Title: "weekly-c", Agent: "codex", ParentID: &parent.ID})
		if err != nil {
			t.Fatal(err)
		}
		j := e.claim()
		wantAt := time.Now().Add(72 * time.Hour).Truncate(time.Minute)
		wantDeadline := wantAt.Add(time.Minute).UTC()
		msg := "ERROR: You\u2019ve hit your usage limit. Try again at " + wantAt.Format("Jan 2, 2006 3:04 PM") + "."
		e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: msg}})
		if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
			t.Fatal(err)
		}
		got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCode: 1}, "shepherd")
		if got == nil || got.Status != store.StatusQueued || got.RateLimitRetries != 1 {
			t.Fatalf("finish = %+v, want queued retry=1", got)
		}
		if got.RetryAfter == nil || !got.RetryAfter.Equal(wantDeadline) {
			t.Fatalf("retry_after = %v, want %v", got.RetryAfter, wantDeadline)
		}
		if c, err := e.st.GetJob(e.ctx, child.ID); err != nil || c.Status != store.StatusWaiting {
			t.Fatalf("child = %+v %v, want waiting", c, err)
		}
	})

	t.Run("evaluator failure summary with empty output is not requeued as rate limit", func(t *testing.T) {
		e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
		e.shepherd = NewShepherd(ShepherdOptions{
			Config: e.cfg, Store: e.st, Adapter: e.mock, Notifier: e.notify, LauncherNotify: e.launch, Logger: discardLogger(),
			Evaluator: &scriptedEvaluator{handler: func(int) (evaluator.Result, error) {
				return evaluator.Result{Criteria: []evaluator.CriterionResult{{Criterion: "contains: docs.md :: usage_limit_reached"}}}, nil
			}},
		})
		parent, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "eval-p", Title: "eval-p", Agent: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		child, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "eval-c", Title: "eval-c", Agent: "codex", ParentID: &parent.ID})
		if err != nil {
			t.Fatal(err)
		}
		j := e.claim()
		e.mock.SetJobBehavior(j.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{}})
		if _, err := e.mock.Launch(e.ctx, j, nil); err != nil {
			t.Fatal(err)
		}
		got := e.shepherd.finishExitedJobFrom(e.ctx, j, adapter.RunState{ExitCodeUnknown: true}, "shepherd")
		if got == nil || got.Status != store.StatusFailed || got.RateLimitRetries != 0 {
			t.Fatalf("finish = %+v, want failed without requeue", got)
		}
		if c, err := e.st.GetJob(e.ctx, child.ID); err != nil || c.Status != store.StatusCancelled {
			t.Fatalf("child = %+v %v, want cancelled", c, err)
		}
		if cds, err := e.st.ListCooldowns(e.ctx); err != nil || len(cds) != 0 {
			t.Fatalf("cooldowns = %+v err=%v, want none", cds, err)
		}
	})
}
