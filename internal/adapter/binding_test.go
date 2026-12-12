package adapter

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// hostRecorder is a transport that records the host of every command.
type hostRecorder struct {
	mu    sync.Mutex
	hosts []config.HostConfig
}

func (h *hostRecorder) Run(_ context.Context, host config.HostConfig, _ string) (CommandResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hosts = append(h.hosts, host)
	return CommandResult{Stdout: "MISSING:x"}, nil
}

func (h *hostRecorder) reset() { h.mu.Lock(); h.hosts = nil; h.mu.Unlock() }

func bindingRig(t *testing.T) (*SSHAdapter, *config.Config, *hostRecorder, *store.Job, *string, *string) {
	t.Helper()
	rec := &hostRecorder{}
	cfg := &config.Config{Hosts: map[string]config.HostConfig{"w": {Transport: "ssh", SSH: "old-alias", OS: "linux", WorkdirRoot: "/srv/w", KeyFile: "oldkey"}},
		Agents: map[string]config.AgentConfig{}}
	a := NewSSHAdapter(cfg, SSHAdapterOptions{Transport: rec})
	job := &store.Job{ID: 31, Title: "t", Agent: "codex", Model: "m", Host: "w", Instructions: "x", ClaimedBy: "claim-1"}
	// The attempt was launched against old-alias, in the workdir of that time.
	raw := `{"transport":"ssh","ssh":"old-alias","os":"linux","workdir":"/srv/w/job-31"}`
	nonce := claimDigest(job)
	a.SetLaunchBindingSource(func(context.Context, int64) (string, string, error) { return nonce, raw, nil })
	return a, cfg, rec, job, &nonce, &raw
}

// T-B2-1: after hosts.<h>.ssh changed, the operations on a claimed attempt still go to the
// endpoint it was launched with, and credentials come from the current configuration.
func TestBindingKeepsObservingTheLaunchEndpoint(t *testing.T) {
	a, cfg, rec, job, _, _ := bindingRig(t)
	cfg.Hosts["w"] = config.HostConfig{Transport: "ssh", SSH: "new-alias", OS: "linux", WorkdirRoot: "/srv/w", KeyFile: "newkey"}
	ctx := context.Background()
	_, _ = a.Status(ctx, job)
	_, _ = a.CollectEvidence(ctx, job)
	_, _ = a.RevokeAttempt(ctx, job, claimDigest(job))
	_ = a.MarkStopped(ctx, job, claimDigest(job))
	_, _ = a.ReadJobLog(ctx, job, LogStreamStdout, 1024)
	if _, err := a.FileAccessFor(job); err != nil {
		t.Fatal(err)
	}
	if len(rec.hosts) == 0 {
		t.Fatal("no command ran")
	}
	for _, h := range rec.hosts {
		if h.SSH != "old-alias" || h.KeyFile != "newkey" {
			t.Fatalf("host used: ssh=%q key=%q", h.SSH, h.KeyFile)
		}
	}
}

// T-B2-5: a claim that has not recorded its own attempt yet (workdir preparation, planning)
// resolves from the current configuration; a job with no claim (log viewing after a reset)
// uses its latest attempt.
func TestBindingNonceGuard(t *testing.T) {
	a, cfg, rec, job, _, _ := bindingRig(t)
	cfg.Hosts["w"] = config.HostConfig{Transport: "ssh", SSH: "new-alias", OS: "linux", WorkdirRoot: "/srv/w"}
	ctx := context.Background()
	fresh := *job
	fresh.ClaimedBy = "claim-2" // the previous attempt's snapshot is not this claim's
	if err := a.PrepareWorkdir(ctx, &fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PlanLaunch(ctx, &fresh); err != nil {
		t.Fatal(err)
	}
	for _, h := range rec.hosts {
		if h.SSH != "new-alias" {
			t.Fatalf("a new claim used the old snapshot: %q", h.SSH)
		}
	}
	rec.reset()
	reset := *job
	reset.ClaimedBy = ""
	_, _ = a.ReadJobLog(ctx, &reset, LogStreamStdout, 1024)
	if len(rec.hosts) == 0 || rec.hosts[0].SSH != "old-alias" {
		t.Fatalf("log of an unclaimed job: %+v", rec.hosts)
	}
}

// T-B2-11 (adapter): an unreadable snapshot is an error of the operation, never a silent
// fall back to the current configuration. Unparsable or empty snapshots mean "none".
func TestBindingSourceErrorsAndOldRows(t *testing.T) {
	a, _, rec, job, _, _ := bindingRig(t)
	ctx := context.Background()
	a.SetLaunchBindingSource(func(context.Context, int64) (string, string, error) { return "", "", errors.New("db busy") })
	if _, err := a.Status(ctx, job); err == nil || !strings.Contains(err.Error(), "db busy") {
		t.Fatalf("Status error = %v", err)
	}
	for _, raw := range []string{"", "not json", `{}`} {
		nonce := claimDigest(job)
		a.SetLaunchBindingSource(func(context.Context, int64) (string, string, error) { return nonce, raw, nil })
		rec.reset()
		if _, err := a.Status(ctx, job); err != nil {
			t.Fatalf("snapshot %q: %v", raw, err)
		}
		if rec.hosts[0].SSH != "old-alias" {
			t.Fatalf("snapshot %q: host %q", raw, rec.hosts[0].SSH)
		}
	}
}

// T-B2-2, T-B2-4: a session of another endpoint is not resumed, an unknown endpoint or a
// changed credential is not a difference.
func TestPlanLaunchEndpointMismatch(t *testing.T) {
	r := newSessionRun(t, "codex", "echo ok\n", nil)
	ctx := context.Background()
	job := resumeJob("codex")
	host := r.cfg.Hosts["w"]
	wd, err := resolveWorkdir(host, job)
	if err != nil {
		t.Fatal(err)
	}
	here := endpointFingerprint(host, wd)
	for _, tc := range []struct {
		name, endpoint string
		resume         bool
	}{{"unknown endpoint", "", true}, {"same endpoint", here, true}, {"other endpoint", "0000", false}} {
		t.Run(tc.name, func(t *testing.T) {
			j := *job
			j.SessionEndpoint = tc.endpoint
			plan, err := r.a.PlanLaunch(ctx, &j)
			if err != nil {
				t.Fatal(err)
			}
			if (plan.Mode == LaunchModeResume) != tc.resume || strings.Contains(plan.Command, "resume") == !tc.resume {
				t.Fatalf("plan mode %q command %q", plan.Mode, plan.Command)
			}
			if tc.resume && plan.SessionPolicy != "" || !tc.resume && (plan.SessionPolicy != store.SessionPolicyEndpointMismatch || plan.ResumeSessionID != "" || plan.ExpectedAccount != "") {
				t.Fatalf("plan = %+v", plan)
			}
		})
	}
	h2 := host
	h2.KeyFile, h2.KnownHostsFile, h2.StrictHostKeyChecking = "k", "kh", "no"
	if endpointFingerprint(h2, wd) != here {
		t.Fatal("credentials changed the endpoint fingerprint")
	}
	h2.SSH = "other"
	if endpointFingerprint(h2, wd) == here {
		t.Fatal("ssh alias did not change the endpoint fingerprint")
	}
}

// T-B2-9: an account is recorded for the session but the invocation has no fresh fallback to
// switch to, so it is not resumed.
func TestPlanLaunchAccountUnverifiable(t *testing.T) {
	r := newSessionRun(t, "codex", "echo ok\n", nil)
	job := resumeJob("codex")
	job.SessionAccount = "acct"
	host := r.cfg.Hosts["w"]
	driver, err := ResolveDriver(r.cfg, host, "codex")
	if err != nil {
		t.Fatal(err)
	}
	l := newLinuxLauncher(nil, nil, 0, 0)
	wd, _ := resolveWorkdir(host, job)
	plan, err := l.PlanLaunch(context.Background(), host, job, wd, LaunchSpec{Driver: driver})
	if err != nil || plan.Mode != LaunchModeResume || plan.ExpectedAccount != "acct" {
		t.Fatalf("with a fallback: %+v %v", plan, err)
	}
	driver.ResumeRejectPrefix = ""
	plan, err = l.PlanLaunch(context.Background(), host, job, wd, LaunchSpec{Driver: driver})
	if err != nil || plan.Mode != LaunchModeFresh || plan.SessionPolicy != store.SessionPolicyAccountUnverifiable || plan.ExpectedAccount != "" {
		t.Fatalf("without a fallback: %+v %v", plan, err)
	}
	// No account recorded: the old behaviour (resume without fallback).
	job.SessionAccount = ""
	if plan, err = l.PlanLaunch(context.Background(), host, job, wd, LaunchSpec{Driver: driver}); err != nil || plan.Mode != LaunchModeResume {
		t.Fatalf("no account: %+v %v", plan, err)
	}
}
