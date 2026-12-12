package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// T-B4-1 / T-B4-3: the plan carries the model metadata of the main command and of the
// fallback, and Launch stages exactly the plan it is given.
func TestPlanLaunchRecordsModelsAndIsStaged(t *testing.T) {
	r := newSessionRun(t, "codex", "echo ok\n", nil)
	job := resumeJob("codex")
	plan, err := r.a.PlanLaunch(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Nonce != LaunchNonce(job) || plan.Mode != LaunchModeResume || !plan.Pinned || plan.Model != "m" ||
		plan.ResumeSessionID != testSessionID || plan.CaptureMethod != "codex_log_header" {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.FallbackCommand == "" || strings.Contains(plan.FallbackCommand, "resume") {
		t.Fatalf("fallback = %q", plan.FallbackCommand)
	}
	var b launchBinding
	if err := json.Unmarshal([]byte(plan.Binding), &b); err != nil || b.OS != "linux" || plan.EndpointFP == "" {
		t.Fatalf("binding = %q err=%v fp=%q", plan.Binding, err, plan.EndpointFP)
	}
	// The command that runs is the planned command, not one built a second time.
	plan.Command = "echo planned-command-ran"
	plan.Mode = LaunchModeFresh
	plan.FallbackCommand, plan.ResumeSessionID = "", ""
	if _, err := r.a.Launch(context.Background(), job, &plan); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(r.runDir(job), "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "echo planned-command-ran") || strings.Contains(string(script), "exec resume") {
		t.Fatalf("run.sh did not stage the plan:\n%s", script)
	}
}

// T-B5-1 (plan part): a reviewer that holds a stored session plans a fresh run and says why.
func TestPlanLaunchReviewerFreshOnly(t *testing.T) {
	r := newSessionRun(t, "codex", "echo ok\n", nil)
	job := resumeJob("codex")
	job.FreshOnly = true
	plan, err := r.a.PlanLaunch(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Mode != LaunchModeFresh || plan.SessionPolicy != store.SessionPolicyReviewerFreshOnly || plan.ResumeSessionID != "" ||
		strings.Contains(plan.Command, "resume") {
		t.Fatalf("plan = %+v", plan)
	}
	job.SessionID = ""
	if plan, _ = r.a.PlanLaunch(context.Background(), job); plan.SessionPolicy != "" {
		t.Fatalf("reviewer without a stored session got policy %q", plan.SessionPolicy)
	}
}

// T-B2-4 (endpoint part): credentials are not part of the endpoint fingerprint.
func TestEndpointFingerprintIgnoresCredentials(t *testing.T) {
	r := newSessionRun(t, "codex", "echo ok\n", nil)
	job := resumeJob("codex")
	first, err := r.a.PlanLaunch(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	h := r.cfg.Hosts["w"]
	h.KeyFile, h.KnownHostsFile = "/k", "/kh"
	r.cfg.Hosts["w"] = h
	second, _ := r.a.PlanLaunch(context.Background(), job)
	if first.EndpointFP != second.EndpointFP {
		t.Fatal("key file changed the endpoint fingerprint")
	}
	h.SSH = "other"
	r.cfg.Hosts["w"] = h
	if third, _ := r.a.PlanLaunch(context.Background(), job); third.EndpointFP == first.EndpointFP {
		t.Fatal("ssh target did not change the endpoint fingerprint")
	}
}

// A Linux plan is fenced and names the attempt directory; a Windows plan has neither and
// its launcher is unchanged (T-S2-1).
func TestPlanLaunchFencingByLauncher(t *testing.T) {
	r := newSessionRun(t, "codex", "echo ok\n", nil)
	job := resumeJob("codex")
	plan, err := r.a.PlanLaunch(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Fenced || !r.a.SupportsLaunchFencing(job) ||
		!strings.HasSuffix(plan.AttemptDir, "/.fleet/runs/700/attempts/"+LaunchNonce(job)) {
		t.Fatalf("plan = %+v", plan)
	}
	win := NewSSHAdapter(testWindowsFleetConfig(), SSHAdapterOptions{Transport: NewFakeTransport()})
	wjob := &store.Job{ID: 5, Agent: "codex", Host: "home-win", Workdir: `C:\w\shared`, ClaimedBy: "c"}
	wplan, err := win.PlanLaunch(context.Background(), wjob)
	if err != nil {
		t.Fatal(err)
	}
	if wplan.Fenced || wplan.AttemptDir != "" || win.SupportsLaunchFencing(wjob) || wplan.Nonce != LaunchNonce(wjob) {
		t.Fatalf("windows plan = %+v", wplan)
	}
}
