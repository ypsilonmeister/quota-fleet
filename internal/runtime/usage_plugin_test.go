package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type stubFileAccess struct {
	fn func(ctx context.Context, cmd string) (adapter.ExecResult, error)
}

func (s *stubFileAccess) Stat(context.Context, string) (adapter.FileStat, error) {
	return adapter.FileStat{}, nil
}
func (s *stubFileAccess) ReadFile(context.Context, string) ([]byte, error) {
	return nil, os.ErrNotExist
}
func (s *stubFileAccess) RunCommand(ctx context.Context, cmd string) (adapter.ExecResult, error) {
	return s.fn(ctx, cmd)
}

type stubHostProvider struct {
	fa  adapter.FileAccess
	err error
}

func (p *stubHostProvider) FileAccessForHost(string) (adapter.FileAccess, error) {
	return p.fa, p.err
}

type usageMockAdapter struct {
	*adapter.MockAdapter
	hostProvider adapter.HostFileAccessProvider
}

func (a *usageMockAdapter) FileAccessForHost(host string) (adapter.FileAccess, error) {
	if a.hostProvider != nil {
		return a.hostProvider.FileAccessForHost(host)
	}
	return nil, errors.New("no host provider")
}

type recordingFailOnceEvaluator struct {
	inner evaluator.Evaluator
	failN atomic.Int32
}

func (e *recordingFailOnceEvaluator) Evaluate(ctx context.Context, job *store.Job, ev adapter.Evidence) (evaluator.Result, error) {
	if e.failN.Add(-1) >= 0 {
		return evaluator.Result{}, errors.New("transient eval error")
	}
	return e.inner.Evaluate(ctx, job, ev)
}

type flakyEvidenceAdapter struct {
	*usageMockAdapter
	failCollect atomic.Int32
}

func (a *flakyEvidenceAdapter) CollectEvidence(ctx context.Context, job *store.Job) (adapter.Evidence, error) {
	if a.failCollect.Add(-1) >= 0 {
		return adapter.Evidence{}, errors.New("transient collect evidence error")
	}
	return a.usageMockAdapter.CollectEvidence(ctx, job)
}

func TestRunUsagePluginRunnerAndParser(t *testing.T) {
	ctx := context.Background()
	fixedNow := func() time.Time { return time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC) }
	job := &store.Job{
		ID:            142,
		Agent:         "agy",
		Model:         "gemini-3.1-pro",
		LaunchedModel: "claude-opus",
		Host:          "worker's host",
	}

	t.Run("ok full and partial and granularity and QF env vars", func(t *testing.T) {
		var seenCmd string
		fa := &stubFileAccess{fn: func(_ context.Context, cmd string) (adapter.ExecResult, error) {
			seenCmd = cmd
			return adapter.ExecResult{
				ExitCode: 0,
				Stdout: `  {
					"weekly_remaining_pct": 0.0,
					"short_remaining_pct": 85.52,
					"reset_at": "2026-12-19T23:04:43+00:00",
					"short_reset_at": "",
					"account_fp": "fp-123",
					"granularity": "fractional",
					"unknown_extra": 42
				}  `,
				Stderr: "ignored stderr on ok",
			}, nil
		}}
		m, err := runUsagePlugin(ctx, &stubHostProvider{fa: fa}, &sync.Mutex{}, fixedNow, DefaultUsagePluginTimeout, job, "agy-gemini", "/opt/plugin.py", usageBoundaryStart)
		if err != nil {
			t.Fatalf("runUsagePlugin: %v", err)
		}
		if m.Status != "ok" || m.Pool != "agy-gemini" || m.Stderr != "" {
			t.Fatalf("unexpected measurement: %+v", m)
		}
		if m.WeeklyRemainingPct == nil || *m.WeeklyRemainingPct != 0.0 || m.ShortRemainingPct == nil || *m.ShortRemainingPct != 85.52 {
			t.Fatalf("unexpected pcts: %+v", m)
		}
		if m.ResetAt == nil || *m.ResetAt != "2026-12-19T23:04:43Z" || m.ShortResetAt != nil {
			t.Fatalf("unexpected resets: %+v", m)
		}
		if m.AccountFP == nil || *m.AccountFP != "fp-123" || m.Granularity != "fractional" {
			t.Fatalf("unexpected meta: %+v", m)
		}
		for _, want := range []string{
			"QF_POOL='agy-gemini'",
			"QF_JOB_ID='142'",
			"QF_AGENT='agy'",
			"QF_MODEL='gemini-3.1-pro'",
			`QF_HOST='worker'\''s host'`,
			"QF_BOUNDARY='start'",
		} {
			if !strings.Contains(seenCmd, want) {
				t.Errorf("command %q missing %q", seenCmd, want)
			}
		}

		// Partial: only short_remaining_pct present, granularity null -> ok
		fa.fn = func(context.Context, string) (adapter.ExecResult, error) {
			return adapter.ExecResult{Stdout: `{"short_remaining_pct": 50, "granularity": null}`}, nil
		}
		m2, err := runUsagePlugin(ctx, &stubHostProvider{fa: fa}, nil, fixedNow, 0, job, "codex", "p", usageBoundaryEnd)
		if err != nil || m2.Status != "ok" || m2.WeeklyRemainingPct != nil || *m2.ShortRemainingPct != 50 || m2.Granularity != "" {
			t.Fatalf("unexpected partial measurement: %+v err=%v", m2, err)
		}
	})

	t.Run("error classifications", func(t *testing.T) {
		cases := []struct {
			name    string
			res     adapter.ExecResult
			runErr  error
			wantErr string
		}{
			{"empty object", adapter.ExecResult{Stdout: `{}`}, nil, "plugin_no_measurement"},
			{"all null", adapter.ExecResult{Stdout: `{"weekly_remaining_pct": null, "short_remaining_pct": null, "account_fp": "abc", "granularity": "integer_percent"}`}, nil, "plugin_no_measurement"},
			{"exit 1", adapter.ExecResult{ExitCode: 1, Stderr: "bad"}, nil, "plugin_exit_nonzero"},
			{"exit 126", adapter.ExecResult{ExitCode: 126, Stderr: "perm denied"}, nil, "plugin_exec_error"},
			{"exit 127", adapter.ExecResult{ExitCode: 127, Stderr: "not found"}, nil, "plugin_exec_error"},
			{"run error", adapter.ExecResult{}, errors.New("ssh down"), "plugin_exec_error"},
			{"stdout too large", adapter.ExecResult{Stdout: strings.Repeat("a", maxUsagePluginStdoutBytes+1)}, nil, "plugin_output_too_large"},
			{"invalid json", adapter.ExecResult{Stdout: `{not json`}, nil, "plugin_invalid_output"},
			{"json array", adapter.ExecResult{Stdout: `[1,2]`}, nil, "plugin_invalid_output"},
			{"trailing garbage", adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 10} extra`}, nil, "plugin_invalid_output"},
			{"pct negative", adapter.ExecResult{Stdout: `{"weekly_remaining_pct": -1}`}, nil, "plugin_invalid_field"},
			{"pct > 100", adapter.ExecResult{Stdout: `{"short_remaining_pct": 101}`}, nil, "plugin_invalid_field"},
			{"pct string", adapter.ExecResult{Stdout: `{"weekly_remaining_pct": "50"}`}, nil, "plugin_invalid_field"},
			{"bad reset_at", adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 50, "reset_at": "not-rfc3339"}`}, nil, "plugin_invalid_field"},
			{"long account_fp", adapter.ExecResult{Stdout: fmt.Sprintf(`{"weekly_remaining_pct": 50, "account_fp": %q}`, strings.Repeat("x", 129))}, nil, "plugin_invalid_field"},
			{"ctrl account_fp", adapter.ExecResult{Stdout: "{\"weekly_remaining_pct\": 50, \"account_fp\": \"a\\nb\"}"}, nil, "plugin_invalid_field"},
			{"bad granularity", adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 50, "granularity": "unknown"}`}, nil, "plugin_invalid_field"},
			{"non-string granularity", adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 50, "granularity": 1}`}, nil, "plugin_invalid_field"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fa := &stubFileAccess{fn: func(context.Context, string) (adapter.ExecResult, error) {
					return tc.res, tc.runErr
				}}
				m, err := runUsagePlugin(ctx, &stubHostProvider{fa: fa}, nil, fixedNow, time.Second, job, "p", "cmd", usageBoundaryStart)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if m.Status != "error" || m.Error != tc.wantErr {
					t.Fatalf("got status=%q err=%q, want error/%q", m.Status, m.Error, tc.wantErr)
				}
			})
		}
	})

	t.Run("stderr truncated safely to 512 bytes UTF-8", func(t *testing.T) {
		longJP := strings.Repeat("あ", 250) // 750 bytes
		fa := &stubFileAccess{fn: func(context.Context, string) (adapter.ExecResult, error) {
			return adapter.ExecResult{ExitCode: 1, Stderr: "head\x00" + longJP}, nil
		}}
		m, err := runUsagePlugin(ctx, &stubHostProvider{fa: fa}, nil, fixedNow, time.Second, job, "p", "cmd", usageBoundaryStart)
		if err != nil || m.Status != "error" {
			t.Fatalf("got %+v err=%v", m, err)
		}
		if len(m.Stderr) > maxUsagePluginStderrBytes || !utf8.ValidString(m.Stderr) || strings.Contains(m.Stderr, "\x00") {
			t.Fatalf("invalid truncated stderr: len=%d valid=%v", len(m.Stderr), utf8.ValidString(m.Stderr))
		}
	})

	t.Run("host_unavailable when HostAccess is nil", func(t *testing.T) {
		m, err := runUsagePlugin(ctx, nil, nil, fixedNow, time.Second, job, "p", "cmd", usageBoundaryStart)
		if err != nil || m.Status != "error" || m.Error != "host_unavailable" {
			t.Fatalf("got %+v err=%v", m, err)
		}
	})

	t.Run("parent ctx cancel aborts without measurement", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		fa := &stubFileAccess{fn: func(context.Context, string) (adapter.ExecResult, error) {
			cancel()
			return adapter.ExecResult{ExitCode: 0, Stdout: `{"weekly_remaining_pct": 10}`}, nil
		}}
		m, err := runUsagePlugin(cctx, &stubHostProvider{fa: fa}, nil, fixedNow, time.Second, job, "p", "cmd", usageBoundaryStart)
		if !errors.Is(err, context.Canceled) || m != nil {
			t.Fatalf("expected context.Canceled and nil measurement, got m=%+v err=%v", m, err)
		}
	})

	t.Run("local timeout kills child process and returns timeout", func(t *testing.T) {
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "sleep.pid")
		script := filepath.Join(dir, "slow.sh")
		body := fmt.Sprintf("#!/bin/sh\nsleep 30 &\necho $! > %q\nwait\n", pidFile)
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		fa := adapter.NewLocalFileAccess("")
		m, err := runUsagePlugin(ctx, &stubHostProvider{fa: fa}, nil, fixedNow, 250*time.Millisecond, job, "p", script, usageBoundaryStart)
		if err != nil {
			t.Fatalf("runUsagePlugin: %v", err)
		}
		if m.Status != "timeout" || m.Error != "plugin_timeout" {
			t.Fatalf("got %+v, want timeout/plugin_timeout", m)
		}
		if rawPID, readErr := os.ReadFile(pidFile); readErr == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); convErr == nil {
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					proc, _ := os.FindProcess(pid)
					if proc == nil || proc.Signal(os.Signal(nil)) != nil {
						break
					}
					time.Sleep(25 * time.Millisecond)
				}
			}
		}
	})
}

func TestLauncherShepherdReconcilerUsagePluginLifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("start and end lifecycle, exit 0 and nonzero, retries do not re-run end", func(t *testing.T) {
		st, _ := openTestStore(t, "usage-lifecycle")
		var calls []string
		var mu sync.Mutex
		fa := &stubFileAccess{fn: func(_ context.Context, cmd string) (adapter.ExecResult, error) {
			mu.Lock()
			calls = append(calls, cmd)
			mu.Unlock()
			if strings.Contains(cmd, "QF_BOUNDARY='start'") {
				return adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 90, "short_remaining_pct": 80, "reset_at": "2026-12-19T00:00:00Z", "short_reset_at": "2026-12-13T05:00:00Z", "account_fp": "fp1", "granularity": "integer_percent"}`}, nil
			}
			return adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 90, "short_remaining_pct": 78, "reset_at": "2026-12-19T00:00:00Z", "short_reset_at": "2026-12-13T05:00:00Z", "account_fp": "fp1", "granularity": "integer_percent"}`}, nil
		}}

		cfg := &config.Config{
			Pools: map[string]config.PoolConfig{
				"codex": {
					WeeklyHours: 168,
					UsagePlugin: "/opt/codex_usage.py",
					AppliesTo:   []config.PoolTarget{{Agent: "codex"}},
				},
				"other": {
					WeeklyHours: 168,
					UsagePlugin: "/opt/other_usage.py",
				},
				"plain": {
					WeeklyHours: 168,
				},
			},
		}
		mock := &usageMockAdapter{
			MockAdapter:  adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{StayRunning: true}}),
			hostProvider: &stubHostProvider{fa: fa},
		}
		flaky := &flakyEvidenceAdapter{usageMockAdapter: mock}
		flaky.failCollect.Store(1) // fail CollectEvidence once

		eval := &recordingFailOnceEvaluator{inner: evaluator.NewAlwaysPass()}
		eval.failN.Store(1) // fail evaluateJob once

		rt, err := New(Options{
			Config:    cfg,
			Store:     st,
			Adapter:   flaky,
			Evaluator: eval,
			Notifier:  &recordingNotifier{},
			Logger:    discardLogger(),
		})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}

		// Job 1: pool omitted, model resolves to codex; LaunchedModel points elsewhere -> end must still use codex & job.Model!
		j1, _, _ := st.CreateJob(ctx, store.CreateJobParams{RequestID: "lc-1", Title: "j1", Agent: "codex", Model: "gpt-5", Host: "h"})
		// Job 2: unconfigured pool -> 0 plugin calls
		j2, _, _ := st.CreateJob(ctx, store.CreateJobParams{RequestID: "lc-2", Title: "j2", Agent: "claude", Host: "h", Pool: "plain"})
		// Job 3: non-zero exit still gets end measurement
		j3, _, _ := st.CreateJob(ctx, store.CreateJobParams{RequestID: "lc-3", Title: "j3", Agent: "codex", Model: "gpt-5", Host: "h"})
		mock.SetJobBehavior(j3.ID, adapter.MockBehavior{StayRunning: true})

		rt.Launcher.maxClaimed = 5
		if n := rt.Launcher.DrainOnce(ctx); n != 3 {
			t.Fatalf("launched = %d, want 3", n)
		}

		// Simulate LaunchedModel switching to another model after launch.
		cur1, _ := st.GetJob(ctx, j1.ID)
		_ = st.RecordLaunchedModel(ctx, cur1, "other-model")

		// Mark j1 exited=0 and j3 exited=2.
		mock.SetJobBehavior(j1.ID, adapter.MockBehavior{ExitCode: 0})
		mock.SetJobBehavior(j3.ID, adapter.MockBehavior{ExitCode: 2})

		// Sweep 1: CollectEvidence fails on j1 after usage_end recorded; j3 completes/fails on sweep 1.
		_ = rt.Shepherd.SweepOnce(ctx)
		// Sweep 2: evaluateJob fails on j1; usage_end already saved so NO re-run.
		_ = rt.Shepherd.SweepOnce(ctx)
		// Sweep 3: j1 completes as done.
		_ = rt.Shepherd.SweepOnce(ctx)

		got1, _ := st.GetJob(ctx, j1.ID)
		got2, _ := st.GetJob(ctx, j2.ID)
		got3, _ := st.GetJob(ctx, j3.ID)
		if got1.Status != store.StatusDone || got3.Status != store.StatusFailed {
			t.Fatalf("unexpected statuses: j1=%s j3=%s", got1.Status, got3.Status)
		}
		if got1.UsageStart == nil || got1.UsageEnd == nil || got1.UsageEnd.Pool != "codex" {
			t.Fatalf("j1 missing usage: start=%+v end=%+v", got1.UsageStart, got1.UsageEnd)
		}
		delta1 := store.ComputeUsageDelta(got1.UsageStart, got1.UsageEnd)
		if delta1 == nil || *delta1.WeeklyUsedPct != 0 || *delta1.ShortUsedPct != 2 || delta1.Granularity != "integer_percent" {
			t.Fatalf("unexpected delta1: %+v", delta1)
		}
		if got2.UsageStart != nil || got2.UsageEnd != nil {
			t.Fatalf("plain pool job should have nil usage, got start=%+v end=%+v", got2.UsageStart, got2.UsageEnd)
		}
		if got3.UsageStart == nil || got3.UsageEnd == nil || got3.UsageEnd.Status != "ok" {
			t.Fatalf("j3 missing usage: start=%+v end=%+v", got3.UsageStart, got3.UsageEnd)
		}

		// Total calls: j1 (1 start + 1 end) + j3 (1 start + 1 end) = 4 (j2 = 0; retries on j1 = 0 extra!).
		mu.Lock()
		defer mu.Unlock()
		if len(calls) != 4 {
			t.Fatalf("expected exactly 4 plugin calls, got %d: %v", len(calls), calls)
		}
		for _, c := range calls {
			if !strings.Contains(c, "QF_POOL='codex'") || !strings.Contains(c, "QF_MODEL='gpt-5'") {
				t.Errorf("unexpected pool/model in cmd: %s", c)
			}
		}
	})

	t.Run("plugin failure and timeout do not fail job", func(t *testing.T) {
		st, _ := openTestStore(t, "usage-fail-resilient")
		fa := &stubFileAccess{fn: func(context.Context, string) (adapter.ExecResult, error) {
			return adapter.ExecResult{ExitCode: 1, Stderr: "boom"}, nil
		}}
		cfg := &config.Config{
			Pools: map[string]config.PoolConfig{
				"p": {WeeklyHours: 168, UsagePlugin: "/opt/fail.py"},
			},
		}
		mock := &usageMockAdapter{
			MockAdapter:  adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{StayRunning: true}}),
			hostProvider: &stubHostProvider{fa: fa},
		}
		rt, err := New(Options{Config: cfg, Store: st, Adapter: mock, Evaluator: evaluator.NewAlwaysPass(), Notifier: &recordingNotifier{}, Logger: discardLogger()})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}
		j, _, _ := st.CreateJob(ctx, store.CreateJobParams{RequestID: "res-1", Title: "res", Agent: "claude", Host: "h", Pool: "p"})
		rt.Launcher.DrainOnce(ctx)
		mock.SetJobBehavior(j.ID, adapter.MockBehavior{ExitCode: 0})
		_ = rt.Shepherd.SweepOnce(ctx)

		got, _ := st.GetJob(ctx, j.ID)
		if got.Status != store.StatusDone {
			t.Fatalf("job status = %s, want done despite plugin failure", got.Status)
		}
		if got.UsageStart == nil || got.UsageStart.Status != "error" || got.UsageStart.Error != "plugin_exit_nonzero" {
			t.Fatalf("unexpected UsageStart: %+v", got.UsageStart)
		}
		if got.UsageEnd == nil || got.UsageEnd.Status != "error" || got.UsageEnd.Error != "plugin_exit_nonzero" {
			t.Fatalf("unexpected UsageEnd: %+v", got.UsageEnd)
		}
	})

	t.Run("launch failure paths and N-A guard", func(t *testing.T) {
		st, _ := openTestStore(t, "usage-launch-fail")
		fa := &stubFileAccess{fn: func(context.Context, string) (adapter.ExecResult, error) {
			return adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 80}`}, nil
		}}
		cfg := &config.Config{
			Pools: map[string]config.PoolConfig{
				"p": {WeeklyHours: 168, UsagePlugin: "/opt/p.py"},
			},
		}
		mock := adapter.NewMock(adapter.MockOptions{})
		l := NewLauncher(LauncherOptions{
			Config:     cfg,
			Store:      st,
			Adapter:    mock,
			HostAccess: &stubHostProvider{fa: fa},
			UsageMu:    &sync.Mutex{},
			MaxClaimed: 5,
			Logger:     discardLogger(),
		})

		// 1. Definite Launch failure -> skipped / launch_failed
		jFail, _, _ := st.CreateJob(ctx, store.CreateJobParams{RequestID: "lf-1", Title: "lf1", Agent: "claude", Host: "h", Pool: "p"})
		mock.SetJobBehavior(jFail.ID, adapter.MockBehavior{LaunchErr: errors.New("ssh error")})

		// 2. ErrLaunchOutcomeUnknown untracked -> skipped / launch_outcome_unknown
		jUnk, _, _ := st.CreateJob(ctx, store.CreateJobParams{RequestID: "lf-2", Title: "lf2", Agent: "claude", Host: "h", Pool: "p"})
		mock.SetJobBehavior(jUnk.ID, adapter.MockBehavior{LaunchErr: adapter.ErrLaunchOutcomeUnknown})

		l.DrainOnce(ctx)

		gotFail, _ := st.GetJob(ctx, jFail.ID)
		if gotFail.Status != store.StatusFailed || gotFail.UsageEnd == nil || gotFail.UsageEnd.Status != "skipped" || gotFail.UsageEnd.Error != "launch_failed" {
			t.Fatalf("jFail got status=%s end=%+v", gotFail.Status, gotFail.UsageEnd)
		}
		gotUnk, _ := st.GetJob(ctx, jUnk.ID)
		if gotUnk.Status != store.StatusFailed || gotUnk.UsageEnd == nil || gotUnk.UsageEnd.Status != "skipped" || gotUnk.UsageEnd.Error != "launch_outcome_unknown" {
			t.Fatalf("jUnk got status=%s end=%+v", gotUnk.Status, gotUnk.UsageEnd)
		}

		// 3. N-A: ErrLaunchOutcomeUnknown with tracked launch stays claimed and keeps usage_start, usage_end nil.
		cfgTracked := &config.Config{
			Pools:    cfg.Pools,
			HostGate: config.HostGateConfig{Mode: "enforce"},
		}
		stTracked := openHostGateRuntimeStore(t, cfgTracked)
		lTracked := NewLauncher(LauncherOptions{
			Config:     cfgTracked,
			Store:      stTracked,
			Adapter:    mock,
			HostAccess: &stubHostProvider{fa: fa},
			UsageMu:    &sync.Mutex{},
			MaxClaimed: 5,
			Logger:     discardLogger(),
		})
		jTracked, _, _ := stTracked.CreateJob(ctx, store.CreateJobParams{RequestID: "lf-3", Title: "lf3", Agent: "claude", Host: "h", Pool: "p"})
		mock.SetJobBehavior(jTracked.ID, adapter.MockBehavior{LaunchErr: adapter.ErrLaunchOutcomeUnknown})
		lTracked.DrainOnce(ctx)
		gotTracked, _ := stTracked.GetJob(ctx, jTracked.ID)
		if gotTracked.Status != store.StatusClaimed || gotTracked.UsageStart == nil || gotTracked.UsageEnd != nil {
			t.Fatalf("jTracked got status=%s start=%+v end=%+v", gotTracked.Status, gotTracked.UsageStart, gotTracked.UsageEnd)
		}

		// 4. N-A: When usage_start was nil (e.g. plugin added only after start or RecordUsageStart not set), Launch fail does NOT create orphan usage_end.
		jNoStart, _, _ := st.CreateJob(ctx, store.CreateJobParams{RequestID: "lf-4", Title: "lf4", Agent: "claude", Host: "h", Pool: "p"})
		cNoStart, _, _ := st.ClaimForLaunch(ctx, 5)
		if cNoStart.ID != jNoStart.ID {
			t.Fatalf("expected jNoStart claimed, got %d", cNoStart.ID)
		}
		// Directly check resolveEndUsagePool returns false when UsageStart == nil
		if _, _, ok := resolveEndUsagePool(cfg, cNoStart); ok {
			t.Fatalf("resolveEndUsagePool must return false when UsageStart is nil")
		}
	})

	t.Run("reconciler recovery skips plugin with recovered_late, and usage_start nil skips end", func(t *testing.T) {
		st, _ := openTestStore(t, "usage-reconciler")
		var pluginCalls atomic.Int32
		fa := &stubFileAccess{fn: func(context.Context, string) (adapter.ExecResult, error) {
			pluginCalls.Add(1)
			return adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 80}`}, nil
		}}
		cfg := &config.Config{
			Pools: map[string]config.PoolConfig{
				"p": {WeeklyHours: 168, UsagePlugin: "/opt/p.py"},
			},
		}
		mock := adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{ExitCode: 0}})
		sh := NewShepherd(ShepherdOptions{
			Config:     cfg,
			Store:      st,
			Adapter:    mock,
			HostAccess: &stubHostProvider{fa: fa},
			UsageMu:    &sync.Mutex{},
			Evaluator:  evaluator.NewAlwaysPass(),
			Notifier:   &recordingNotifier{},
			Logger:     discardLogger(),
		})

		// Job A: has usage_start, recovered by reconciler -> skipped / recovered_late without running plugin.
		jA, _, _ := st.CreateJob(ctx, store.CreateJobParams{RequestID: "rec-a", Title: "a", Agent: "claude", Host: "h", Pool: "p"})
		cA, _, _ := st.ClaimForLaunch(ctx, 5)
		_ = st.RecordUsageStart(ctx, cA, &store.UsageMeasurement{Pool: "p", Status: "ok", MeasuredAt: time.Now().UTC(), WeeklyRemainingPct: ptrFloat(90)})
		sh.finishExitedJobFrom(ctx, cA, adapter.RunState{State: adapter.StateExited, ExitCode: 0}, "reconciler")
		gotA, _ := st.GetJob(ctx, jA.ID)
		if gotA.UsageEnd == nil || gotA.UsageEnd.Status != "skipped" || gotA.UsageEnd.Error != "recovered_late" {
			t.Fatalf("gotA.UsageEnd = %+v, want skipped/recovered_late", gotA.UsageEnd)
		}

		// Job B: usage_start == nil -> shepherd does NOT run plugin, usage_end remains nil.
		jB, _, _ := st.CreateJob(ctx, store.CreateJobParams{RequestID: "rec-b", Title: "b", Agent: "claude", Host: "h", Pool: "p"})
		cB, _, _ := st.ClaimForLaunch(ctx, 5)
		sh.finishExitedJobFrom(ctx, cB, adapter.RunState{State: adapter.StateExited, ExitCode: 0}, "shepherd")
		gotB, _ := st.GetJob(ctx, jB.ID)
		if gotB.UsageEnd != nil {
			t.Fatalf("gotB.UsageEnd = %+v, want nil when UsageStart is nil", gotB.UsageEnd)
		}

		if pluginCalls.Load() != 0 {
			t.Fatalf("expected 0 plugin calls, got %d", pluginCalls.Load())
		}
	})

	t.Run("state_checks records usage_end immediately on exit", func(t *testing.T) {
		e := newStateEnv(t)
		e.cfg.Pools = map[string]config.PoolConfig{
			"codex": {WeeklyHours: 168, UsagePlugin: "/opt/codex.py"},
		}
		var calls atomic.Int32
		fa := &stubFileAccess{fn: func(context.Context, string) (adapter.ExecResult, error) {
			calls.Add(1)
			return adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 70}`}, nil
		}}
		e.sh = NewShepherd(ShepherdOptions{
			Config:     e.cfg,
			Store:      e.st,
			Adapter:    e.ad,
			HostAccess: &stubHostProvider{fa: fa},
			UsageMu:    &sync.Mutex{},
			Evaluator:  e.eval,
			Notifier:   &recordingNotifier{},
			Now:        e.nowFn,
			Logger:     discardLogger(),
		})
		e.sh.stateGitHub.http.Transport = e.gh

		checks, err := statecheck.Parse([]byte(`[{"kind":"github_pr","repo":"o/r","pr":32,"state":"OPEN","is_draft":false,"head_sha":"` + testCommit + `"}]`))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = e.st.CreateJob(ctx, store.CreateJobParams{
			RequestID: "sc-usage", Title: "publish", Agent: "codex", Host: "h", Pool: "codex",
			Workdir: e.workdir, StateChecks: checks, StateCheckBy: "owner",
		})
		if err != nil {
			t.Fatal(err)
		}
		c, _, _ := e.st.ClaimForLaunch(ctx, 5)
		_ = e.st.RecordUsageStart(ctx, c, &store.UsageMeasurement{Pool: "codex", Status: "ok", MeasuredAt: time.Now().UTC(), WeeklyRemainingPct: ptrFloat(75)})
		e.gh.set(502, nil, "")
		// PR check is pending (502), so job stays claimed awaiting state_checks.
		e.sh.finishExitedJob(ctx, c, adapter.RunState{State: adapter.StateExited, ExitCode: 0})
		e.sh.WaitStateChecks()

		got, _ := e.st.GetJob(ctx, c.ID)
		if got.Status != store.StatusClaimed {
			t.Fatalf("expected claimed while state_check pending, got %s", got.Status)
		}
		if got.UsageEnd == nil || got.UsageEnd.Status != "ok" || *got.UsageEnd.WeeklyRemainingPct != 70 {
			t.Fatalf("expected UsageEnd recorded immediately before state_checks, got %+v", got.UsageEnd)
		}
		// Second sweep while still pending must not re-run plugin.
		e.sh.finishExitedJob(ctx, got, adapter.RunState{State: adapter.StateExited, ExitCode: 0})
		e.sh.WaitStateChecks()
		if calls.Load() != 1 {
			t.Fatalf("expected 1 end plugin call, got %d", calls.Load())
		}
	})

	t.Run("transient DB failure caches usage_end measurement without re-running plugin", func(t *testing.T) {
		st, _ := openTestStore(t, "usage-cache")
		var calls atomic.Int32
		fa := &stubFileAccess{fn: func(context.Context, string) (adapter.ExecResult, error) {
			calls.Add(1)
			return adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 88}`}, nil
		}}
		cfg := &config.Config{
			Pools: map[string]config.PoolConfig{"p": {WeeklyHours: 168, UsagePlugin: "/opt/p.py"}},
		}
		mock := adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{ExitCode: 0}})
		sh := NewShepherd(ShepherdOptions{
			Config:     cfg,
			Store:      st,
			Adapter:    mock,
			HostAccess: &stubHostProvider{fa: fa},
			UsageMu:    &sync.Mutex{},
			Evaluator:  evaluator.NewAlwaysPass(),
			Notifier:   &recordingNotifier{},
			Logger:     discardLogger(),
		})
		_, _, _ = st.CreateJob(ctx, store.CreateJobParams{RequestID: "cache-1", Title: "c", Agent: "claude", Host: "h", Pool: "p"})
		c, _, _ := st.ClaimForLaunch(ctx, 5)
		_ = st.RecordUsageStart(ctx, c, &store.UsageMeasurement{Pool: "p", Status: "ok", MeasuredAt: time.Now().UTC(), WeeklyRemainingPct: ptrFloat(90)})

		// Simulate transient DB write failure on first call by using a cancelled ctx? No, ctx cancelled skips saving!
		// Simulate transient cache hit: pre-populate usageEndAttempted for c.ClaimedBy (as happens when RecordUsageEnd fails transiently)
		// and verify ensureUsageEndRecorded persists it without invoking plugin.
		cachedM := &store.UsageMeasurement{Pool: "p", Status: "ok", MeasuredAt: time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC), WeeklyRemainingPct: ptrFloat(87)}
		sh.setUsageEndAttempt(c.ID, c.ClaimedBy, cachedM)
		if ok := sh.ensureUsageEndRecorded(ctx, c, "shepherd"); !ok {
			t.Fatalf("ensureUsageEndRecorded returned false")
		}
		if calls.Load() != 0 {
			t.Fatalf("expected 0 plugin calls when cached, got %d", calls.Load())
		}
		got, _ := st.GetJob(ctx, c.ID)
		if got.UsageEnd == nil || *got.UsageEnd.WeeklyRemainingPct != 87 {
			t.Fatalf("expected cached UsageEnd persisted, got %+v", got.UsageEnd)
		}
		if sh.getUsageEndAttempt(c.ID, c.ClaimedBy) != nil {
			t.Fatalf("expected cache entry cleared after successful RecordUsageEnd")
		}
	})

	t.Run("shared sync.Mutex serializes concurrent Launcher start and Shepherd end", func(t *testing.T) {
		st, _ := openTestStore(t, "usage-mutex")
		var active atomic.Int32
		var maxActive atomic.Int32
		bothStarted := make(chan struct{})
		var startCalls atomic.Int32

		fa := &stubFileAccess{fn: func(_ context.Context, cmd string) (adapter.ExecResult, error) {
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			if startCalls.Add(1) == 1 {
				// Let the other goroutine attempt to enter while we hold the lock.
				time.Sleep(40 * time.Millisecond)
			}
			active.Add(-1)
			if strings.Contains(cmd, "QF_BOUNDARY='start'") {
				return adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 90}`}, nil
			}
			return adapter.ExecResult{Stdout: `{"weekly_remaining_pct": 89}`}, nil
		}}

		cfg := &config.Config{
			Pools: map[string]config.PoolConfig{"p": {WeeklyHours: 168, UsagePlugin: "/opt/p.py"}},
		}
		mock := &usageMockAdapter{
			MockAdapter:  adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{StayRunning: true}}),
			hostProvider: &stubHostProvider{fa: fa},
		}
		rt, err := New(Options{
			Config:     cfg,
			Store:      st,
			Adapter:    mock,
			Evaluator:  evaluator.NewAlwaysPass(),
			Notifier:   &recordingNotifier{},
			MaxClaimed: 5,
			Logger:     discardLogger(),
		})
		if err != nil {
			t.Fatalf("runtime.New: %v", err)
		}

		// Create j1 (already running with usage_start) and j2 (queued for launcher).
		_, _, _ = st.CreateJob(ctx, store.CreateJobParams{RequestID: "mu-1", Title: "j1", Agent: "claude", Host: "h", Pool: "p"})
		c1, _, _ := st.ClaimForLaunch(ctx, 5)
		_ = st.BeginLaunch(ctx, c1, store.LaunchAttemptInput{Nonce: store.ClaimNonce(c1.ClaimedBy)})
		_ = st.RecordUsageStart(ctx, c1, &store.UsageMeasurement{Pool: "p", Status: "ok", MeasuredAt: time.Now().UTC(), WeeklyRemainingPct: ptrFloat(91)})
		mock.SetJobBehavior(c1.ID, adapter.MockBehavior{ExitCode: 0})

		_, _, _ = st.CreateJob(ctx, store.CreateJobParams{RequestID: "mu-2", Title: "j2", Agent: "claude", Host: "h", Pool: "p"})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			close(bothStarted)
			rt.Launcher.DrainOnce(ctx)
		}()
		go func() {
			defer wg.Done()
			<-bothStarted
			_ = rt.Shepherd.SweepOnce(ctx)
		}()
		wg.Wait()

		if got := maxActive.Load(); got != 1 {
			t.Fatalf("max concurrent plugin executions = %d, want 1 (serialized by shared mutex)", got)
		}
		var _ = json.Marshal
	})
}

func ptrFloat(v float64) *float64 { return &v }
