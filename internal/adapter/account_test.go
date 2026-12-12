package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const freshAccountID = "99999999-2222-3333-4444-555555555555"

// accountRun runs a codex job whose stored session was recorded under expected, and returns
// the evidence, the calls the fake CLI saw and the run directory.
func accountRun(t *testing.T, expected string, env map[string]string) (Evidence, string, string) {
	t.Helper()
	r := newSessionRun(t, "codex", `echo "$*" >> "$FAKE_STATE/calls"
echo "session id: `+freshAccountID+`" >&2
`, env)
	job := resumeJob("codex")
	job.SessionAccount = expected
	ev := r.run(job)
	calls, _ := os.ReadFile(filepath.Join(r.state, "calls"))
	return ev, string(calls), r.runDir(job)
}

// T-B2-6: agent.launch is read in its three-field and four-field forms.
func TestAgentLaunchRecordForms(t *testing.T) {
	r := newSessionRun(t, "codex", "echo ok\n", nil)
	job := resumeJob("codex")
	ev := r.run(job)
	dir := r.runDir(job)
	claim := claimDigest(job)
	raw, _ := os.ReadFile(filepath.Join(dir, "agent.launch"))
	if f := strings.Fields(string(raw)); len(f) != 4 || !strings.HasPrefix(f[3], "acct=") || len(f[3]) != len("acct=")+32 {
		t.Fatalf("agent.launch = %q", raw)
	}
	if ev.AccountFP == "" {
		t.Fatalf("evidence: %+v", ev)
	}
	for _, tc := range []struct {
		name, line, acct string
		ok               bool
	}{
		{"three fields", claim + " fresh pinned", "", true},
		{"four fields", claim + " fresh pinned acct=abc", "abc", true},
		{"empty account", claim + " resume - acct=", "", true},
		{"fourth field is not an account", claim + " fresh pinned extra", "", false},
		{"five fields", claim + " fresh pinned acct=a b", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "agent.launch"), []byte(tc.line+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := r.a.CollectEvidence(context.Background(), job)
			if err != nil {
				t.Fatal(err)
			}
			if (got.LaunchRecord == LaunchRecordOK) != tc.ok || (tc.ok && got.AccountFP != tc.acct) {
				t.Fatalf("evidence: record=%s acct=%q", got.LaunchRecord, got.AccountFP)
			}
		})
	}
}

// T-B2-3: run.sh compares the account before it resumes.
func TestRunScriptAccountComparison(t *testing.T) {
	// The CLI runs under one fixed HOME in every sub-test, as one worker account would.
	cliHome := t.TempDir()
	with := func(env map[string]string) map[string]string {
		out := map[string]string{"HOME": cliHome}
		for k, v := range env {
			out[k] = v
		}
		return out
	}
	// A fresh run tells what this worker account's fingerprint is.
	ev, _, _ := accountRun(t, "", with(nil))
	here := ev.AccountFP
	if len(here) != 32 {
		t.Fatalf("fingerprint %q", here)
	}
	t.Run("same account resumes", func(t *testing.T) {
		ev, calls, dir := accountRun(t, here, with(nil))
		if ev.LaunchMode != LaunchModeResume || !strings.Contains(calls, "resume") {
			t.Fatalf("mode %s calls %q", ev.LaunchMode, calls)
		}
		if _, err := os.Stat(filepath.Join(dir, "agent.resume-rejected.log")); err == nil {
			t.Fatal("rejected log")
		}
	})
	t.Run("another account starts fresh without a resume", func(t *testing.T) {
		ev, calls, dir := accountRun(t, "0123456789abcdef0123456789abcdef", with(nil))
		if ev.LaunchMode != LaunchModeFallback || ev.AccountFP != here || ev.RejectedLog || ev.SessionID != freshAccountID {
			t.Fatalf("evidence: %+v", ev)
		}
		if strings.Contains(calls, "resume") || strings.Count(calls, "\n") != 1 {
			t.Fatalf("calls: %q", calls)
		}
		if _, err := os.Stat(filepath.Join(dir, "agent.resume-rejected.log")); err == nil {
			t.Fatal("rejected log of a resume that never ran")
		}
		if lg, _ := os.ReadFile(filepath.Join(dir, "agent.log")); !strings.HasPrefix(string(lg), "quota-fleet: launch ") {
			t.Fatalf("agent.log lost its header: %q", lg)
		}
	})
	t.Run("another HOME is another account", func(t *testing.T) {
		other := t.TempDir()
		ev, calls, _ := accountRun(t, here, with(map[string]string{"CODEX_HOME": other}))
		if ev.LaunchMode != LaunchModeFallback || ev.AccountFP == here || strings.Contains(calls, "resume") {
			t.Fatalf("evidence: %+v calls %q", ev, calls)
		}
	})
	t.Run("no expectation or no sha256sum compares nothing", func(t *testing.T) {
		if ev, _, _ := accountRun(t, "", with(nil)); ev.LaunchMode != LaunchModeResume {
			t.Fatalf("no expectation: %+v", ev)
		}
		bin := t.TempDir()
		for _, dir := range []string{"/usr/bin", "/bin"} {
			ents, _ := os.ReadDir(dir)
			for _, e := range ents {
				if e.Name() != "sha256sum" {
					_ = os.Symlink(filepath.Join(dir, e.Name()), filepath.Join(bin, e.Name()))
				}
			}
		}
		ev, calls, _ := accountRun(t, "0123456789abcdef0123456789abcdef", with(map[string]string{"PATH": bin}))
		if ev.LaunchMode != LaunchModeResume || ev.AccountFP != "" || !strings.Contains(calls, "resume") {
			t.Fatalf("without sha256sum: %+v calls %q", ev, calls)
		}
	})
}
