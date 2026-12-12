package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// V10 on a local worker: the run.sh process group is killed with SIGKILL while the CLI runs.
// The reconciler sees the dead process (start time check), writes the stopped marker and
// requeues; the next attempt passes the staging exclusion and completes, and the first
// attempt's log stays in its own directory.
func TestFencedInterruptedAttemptIsRequeuedAndRerun(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t, "fenced-e2e")
	workdir := t.TempDir()
	flag := filepath.Join(t.TempDir(), "finish")
	agent := filepath.Join(t.TempDir(), "agent.sh")
	script := "#!/bin/sh\necho agent-started\nif [ -f " + flag + " ]; then echo agent-finished; exit 0; fi\nsleep 60\n"
	if err := os.WriteFile(agent, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ad := newLocalLinuxSSHAdapter(agent)
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "e2e", Title: "e2e", Agent: "claude", Host: "local-linux", Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	launcher := NewLauncher(LauncherOptions{Store: st, Adapter: ad, MaxClaimed: 2, Logger: discardLogger()})
	if n := launcher.DrainOnce(ctx); n != 1 {
		t.Fatalf("launched %d", n)
	}
	first, err := st.GetJob(ctx, job.ID)
	if err != nil || first.Status != store.StatusClaimed {
		t.Fatalf("job = %+v %v", first, err)
	}
	nonce1 := store.ClaimNonce(first.ClaimedBy)
	runs := filepath.Join(workdir, ".fleet", "runs", "1")
	dir1 := filepath.Join(runs, "attempts", nonce1)
	waitUntil(t, 10*time.Second, "agent to start", func() bool {
		b, _ := os.ReadFile(filepath.Join(dir1, "agent.log"))
		return strings.Contains(string(b), "agent-started")
	})
	raw, err := os.ReadFile(filepath.Join(dir1, "agent.pid"))
	if err != nil || len(strings.Fields(string(raw))) != 2 {
		t.Fatalf("agent.pid = %q %v", raw, err)
	}
	var pid int
	for _, c := range strings.Fields(string(raw))[0] {
		pid = pid*10 + int(c-'0')
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "process to vanish", func() bool { return syscall.Kill(pid, 0) != nil })

	fake := time.Now().UTC().Add(30 * time.Minute)
	rec := NewReconciler(ReconcilerOptions{Store: st, Adapter: ad, Notifier: &recordingNotifier{},
		StaleClaimedAfter: 10 * time.Minute, AttemptsCap: 3, Now: func() time.Time { return fake }, Logger: discardLogger()})
	if err := rec.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetJob(ctx, job.ID)
	if got.Status != store.StatusQueued {
		t.Fatalf("status = %s, want queued", got.Status)
	}
	att, err := st.LaunchAttempt(ctx, job.ID, nonce1)
	if err != nil || att.Outcome != store.AttemptOutcomeInterrupted {
		t.Fatalf("attempt = %+v %v", att, err)
	}
	if _, err := os.Stat(filepath.Join(dir1, "stopped")); err != nil {
		t.Fatalf("stopped marker: %v", err)
	}

	// The retry passes the staging exclusion (the interrupted attempt is stopped) and finishes.
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if n := launcher.DrainOnce(ctx); n != 1 {
		t.Fatalf("relaunched %d", n)
	}
	second, _ := st.GetJob(ctx, job.ID)
	dir2 := filepath.Join(runs, "attempts", store.ClaimNonce(second.ClaimedBy))
	waitUntil(t, 10*time.Second, "second attempt to finish", func() bool {
		_, err := os.Stat(filepath.Join(dir2, "done"))
		return err == nil
	})
	if b, _ := os.ReadFile(filepath.Join(dir2, "agent.log")); !strings.Contains(string(b), "agent-finished") ||
		!strings.HasPrefix(string(b), "quota-fleet: launch "+store.ClaimNonce(second.ClaimedBy)) {
		t.Fatalf("second log = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir1, "agent.log")); !strings.Contains(string(b), "agent-started") ||
		!strings.HasPrefix(string(b), "quota-fleet: launch "+nonce1) {
		t.Fatalf("first attempt's log was touched: %q", b)
	}
}
