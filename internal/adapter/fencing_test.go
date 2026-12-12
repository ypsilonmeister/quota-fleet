package adapter

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type fenceRig struct {
	t        *testing.T
	work     string
	base     string
	host     config.HostConfig
	transp   Transport
	nextByte int
}

func newFenceRig(t *testing.T) *fenceRig {
	t.Helper()
	work := t.TempDir()
	return &fenceRig{t: t, work: work, base: filepath.Join(work, ".fleet", "runs", "9"),
		host: config.HostConfig{Transport: "local", OS: "linux"}, transp: NewLocalTransport(LocalTransportOptions{})}
}

func (f *fenceRig) attempts() string { return filepath.Join(f.base, "attempts") }

// attempt creates an attempt directory in the given state, as a worker would have left it.
func (f *fenceRig) attempt(nonce, owner string, files ...string) string {
	f.t.Helper()
	dir := filepath.Join(f.attempts(), nonce)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if owner != "" {
		if err := os.Symlink(owner, filepath.Join(dir, "owner")); err != nil {
			f.t.Fatal(err)
		}
	}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	return dir
}

// stage runs the stage script for nonce on the local worker and returns its output.
func (f *fenceRig) stage(nonce string, operatorStopped ...string) string {
	f.t.Helper()
	script := base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\necho started\n"))
	prompt := base64.StdEncoding.EncodeToString([]byte("prompt\n"))
	cmd := linuxFencedStageScript(f.work, f.base, filepath.Join(f.attempts(), nonce), nonce, operatorStopped, "", prompt, script)
	res, err := f.transp.Run(context.Background(), f.host, cmd)
	if err != nil || res.ExitCode != 0 {
		f.t.Fatalf("stage %s: %+v %v", nonce, res, err)
	}
	return strings.TrimSpace(res.Stdout)
}

func (f *fenceRig) owner(nonce string) string {
	got, err := os.Readlink(filepath.Join(f.attempts(), nonce, "owner"))
	if err != nil {
		return ""
	}
	return got
}

func (f *fenceRig) exists(nonce, name string) bool {
	_, err := os.Lstat(filepath.Join(f.attempts(), nonce, name))
	return err == nil
}

// T-B1-4 and T-B1-5: the staging exclusion rules, run by a real sh.
func TestStageExclusionRules(t *testing.T) {
	t.Run("no other attempt", func(t *testing.T) {
		f := newFenceRig(t)
		if got := f.stage("new"); got != stageOK {
			t.Fatalf("stage = %q", got)
		}
		for _, name := range []string{"prompt.txt", "run.sh"} {
			if !f.exists("new", name) {
				t.Fatalf("%s not staged", name)
			}
		}
		if link, err := os.Readlink(filepath.Join(f.base, currentLinkName)); err != nil || link != "attempts/new" {
			t.Fatalf("current -> %q %v", link, err)
		}
	})
	t.Run("rule 1: no owner is revoked for good", func(t *testing.T) {
		f := newFenceRig(t)
		f.attempt("old", "")
		if got := f.stage("new"); got != stageOK {
			t.Fatalf("stage = %q", got)
		}
		if f.owner("old") != ownerRevoked || !f.exists("old", stoppedFileName) {
			t.Fatalf("old: owner=%q stopped=%v", f.owner("old"), f.exists("old", stoppedFileName))
		}
	})
	t.Run("rule 2: revoked", func(t *testing.T) {
		f := newFenceRig(t)
		f.attempt("old", ownerRevoked)
		if got := f.stage("new"); got != stageOK {
			t.Fatalf("stage = %q", got)
		}
	})
	t.Run("rule 3: run and done or stopped", func(t *testing.T) {
		for _, marker := range []string{doneFileName, stoppedFileName} {
			f := newFenceRig(t)
			f.attempt("old", ownerRun, marker)
			if got := f.stage("new"); got != stageOK {
				t.Fatalf("%s: stage = %q", marker, got)
			}
		}
	})
	t.Run("rule 3: run and agent.exit counts as ended", func(t *testing.T) {
		f := newFenceRig(t)
		f.attempt("old", ownerRun, "agent.exit")
		if got := f.stage("new"); got != stageOK {
			t.Fatalf("stage = %q", got)
		}
	})
	t.Run("rule 4: run without done or stopped blocks", func(t *testing.T) {
		f := newFenceRig(t)
		f.attempt("old", ownerRun)
		got := f.stage("new")
		if !strings.HasPrefix(got, stageBlocked+"old:") {
			t.Fatalf("stage = %q", got)
		}
		if f.exists("new", "run.sh") || f.exists("new", "prompt.txt") {
			t.Fatal("blocked staging wrote files")
		}
		if _, err := os.Stat(filepath.Join(f.attempts(), "new")); err == nil {
			t.Fatal("blocked staging created its directory")
		}
	})
	t.Run("rule 4': operator declared stopped", func(t *testing.T) {
		f := newFenceRig(t)
		f.attempt("old", ownerRun)
		if got := f.stage("new", "other"); !strings.HasPrefix(got, stageBlocked) {
			t.Fatalf("a nonce not declared stopped passed: %q", got)
		}
		if got := f.stage("new", "old"); got != stageOK {
			t.Fatalf("declared nonce blocked: %q", got)
		}
		if !f.exists("old", stoppedFileName) || f.owner("old") != ownerRun {
			t.Fatal("stopped must be written and owner left as it was")
		}
	})
	t.Run("T-B1-5: own directory exists", func(t *testing.T) {
		f := newFenceRig(t)
		f.attempt("new", "")
		got := f.stage("new")
		if got != stageBlocked+"new:attempt_dir_exists" {
			t.Fatalf("stage = %q", got)
		}
	})
}

// T-B1-9: an attempt of a build without fencing (fixed file names in the run directory).
func TestStageExclusionLegacyAttempt(t *testing.T) {
	f := newFenceRig(t)
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() })
	if err := os.MkdirAll(f.base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.base, "agent.pid"), []byte(fmt.Sprintf("%d\n", sleeper.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := f.stage("new"); !strings.HasPrefix(got, stageBlocked+"legacy:") {
		t.Fatalf("running legacy attempt: stage = %q", got)
	}
	if err := os.WriteFile(filepath.Join(f.base, "agent.exit"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := f.stage("new"); got != stageOK {
		t.Fatalf("finished legacy attempt: stage = %q", got)
	}
}

// T-B6-2: a staging that stopped half way leaves a directory without an owner; the next
// attempt revokes it and uses a directory of its own.
func TestStageAfterPartialStaging(t *testing.T) {
	f := newFenceRig(t)
	f.attempt("partial", "", "prompt.txt")
	if got := f.stage("retry"); got != stageOK {
		t.Fatalf("stage = %q", got)
	}
	if f.owner("partial") != ownerRevoked || !f.exists("partial", "prompt.txt") {
		t.Fatal("the partial attempt must be revoked and kept")
	}
	if !f.exists("retry", "run.sh") {
		t.Fatal("retry not staged in its own directory")
	}
}

func fenceJob(claim string) *store.Job {
	return &store.Job{ID: 700, Title: "t", Agent: "codex", Model: "m", Host: "w", Instructions: "do it", ClaimedBy: claim}
}

// T-B1-2 and T-B1-3: run.sh never starts the CLI once its attempt is revoked, and a late
// run.sh of a revoked attempt cannot disturb the attempt that replaced it.
func TestRunScriptRevokedAttemptDoesNotStart(t *testing.T) {
	r := newSessionRun(t, "codex", `: > "$FAKE_STATE/started-$$"`+"\n", nil)
	ctx := context.Background()
	base := filepath.Join(r.home, "agent-work", "job-700", ".fleet", "runs", "700")

	// The first attempt is staged but its detach is delayed; the fleet revokes it.
	oldJob := fenceJob("claim-old")
	plan, err := r.a.PlanLaunch(ctx, oldJob)
	if err != nil {
		t.Fatal(err)
	}
	host, launcher, workdir, spec, _, _, err := r.a.launchTarget(context.Background(), oldJob)
	if err != nil {
		t.Fatal(err)
	}
	l := launcher.(*linuxLauncher)
	stageOnly := &stageOnlyTransport{Transport: l.transport}
	l.transport = stageOnly
	if _, err := l.Launch(ctx, host, oldJob, workdir, spec, plan); err == nil {
		t.Fatal("expected the withheld detach to fail")
	}
	l.transport = stageOnly.Transport
	oldDir := filepath.Join(base, "attempts", store.ClaimNonce("claim-old"))
	if _, err := os.Stat(filepath.Join(oldDir, "run.sh")); err != nil {
		t.Fatalf("old attempt not staged: %v", err)
	}

	// Revoke the old attempt (what the reconciler does), then run the replacement.
	if err := os.Symlink(ownerRevoked, filepath.Join(oldDir, "owner")); err != nil {
		t.Fatal(err)
	}
	newJob := fenceJob("claim-new")
	r.run(newJob)
	newDir := r.runDir(newJob)
	promptBefore, _ := os.ReadFile(filepath.Join(newDir, "prompt.txt"))
	logBefore, _ := os.ReadFile(filepath.Join(newDir, "agent.log"))
	started := countFiles(t, r.state, "started-")
	if started != 1 {
		t.Fatalf("new attempt started the CLI %d times", started)
	}

	// The delayed detach of the old attempt finally runs its own run.sh.
	res, err := r.a.transport.Run(ctx, host, "sh "+shellQuote(filepath.Join(oldDir, "run.sh")))
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("old run.sh: %+v %v", res, err)
	}
	if countFiles(t, r.state, "started-") != started {
		t.Fatal("a revoked attempt started the CLI")
	}
	if _, err := os.Stat(filepath.Join(oldDir, revokedAckName)); err != nil {
		t.Fatalf("no revoked-ack: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldDir, "agent.exit")); err == nil {
		t.Fatal("a revoked attempt wrote agent.exit")
	}
	if got, _ := os.ReadFile(filepath.Join(newDir, "prompt.txt")); string(got) != string(promptBefore) {
		t.Fatal("new attempt's prompt.txt changed")
	}
	if got, _ := os.ReadFile(filepath.Join(newDir, "agent.log")); string(got) != string(logBefore) {
		t.Fatal("new attempt's agent.log changed")
	}
}

// stageOnlyTransport lets the stage script through and fails the detach command.
type stageOnlyTransport struct{ Transport }

func (s *stageOnlyTransport) Run(ctx context.Context, host config.HostConfig, cmd string) (CommandResult, error) {
	if strings.Contains(cmd, "setsid nohup") {
		return CommandResult{}, fmt.Errorf("detach withheld")
	}
	return s.Transport.Run(ctx, host, cmd)
}

func countFiles(t *testing.T, dir, prefix string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), prefix) {
			n++
		}
	}
	return n
}

// T-B1-7 and T-B6-1: the CLI sees the nonce in its exec-time environment, agent.pid records
// the start time, the log starts with the launch header, and a second attempt (after the first
// fell back) leaves the first attempt's logs alone.
func TestLaunchRecordsNonceAndKeepsAttemptLogs(t *testing.T) {
	r := newSessionRun(t, "codex", `env | grep '^QF_LAUNCH_NONCE=' > "$FAKE_STATE/env-$$"
echo "session id: 99999999-2222-3333-4444-555555555555" >&2
`, nil)
	job := fenceJob("claim-1")
	r.run(job)
	dir := r.runDir(job)
	nonce := store.ClaimNonce("claim-1")
	ents, _ := os.ReadDir(r.state)
	found := false
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "env-") {
			b, _ := os.ReadFile(filepath.Join(r.state, e.Name()))
			found = strings.TrimSpace(string(b)) == "QF_LAUNCH_NONCE="+nonce
		}
	}
	if !found {
		t.Fatal("the CLI did not see QF_LAUNCH_NONCE")
	}
	pid, _ := os.ReadFile(filepath.Join(dir, "agent.pid"))
	if f := strings.Fields(string(pid)); len(f) != 2 {
		t.Fatalf("agent.pid = %q, want \"<pid> <starttime>\"", pid)
	}
	log1, _ := os.ReadFile(filepath.Join(dir, "agent.log"))
	if !strings.HasPrefix(string(log1), "quota-fleet: launch "+nonce+"\n") {
		t.Fatalf("agent.log = %q", log1)
	}
	if _, err := os.Stat(filepath.Join(dir, doneFileName)); err != nil {
		t.Fatalf("done marker: %v", err)
	}
	if owner, _ := os.Readlink(filepath.Join(dir, "owner")); owner != ownerRun {
		t.Fatalf("owner = %q", owner)
	}

	second := fenceJob("claim-2")
	r.run(second)
	if got, _ := os.ReadFile(filepath.Join(dir, "agent.log")); string(got) != string(log1) {
		t.Fatal("the first attempt's log was touched by the second")
	}
	if cur, err := os.Readlink(filepath.Join(filepath.Dir(filepath.Dir(dir)), currentLinkName)); err != nil ||
		cur != "attempts/"+store.ClaimNonce("claim-2") {
		t.Fatalf("current -> %q %v", cur, err)
	}
}

// T-B1-6: Status identifies the process by start time and nonce, not by PID alone.
func TestStatusVerifiesStartTimeAndNonce(t *testing.T) {
	r := newSessionRun(t, "codex", "echo ok\n", nil)
	ctx := context.Background()
	job := fenceJob("claim-s")
	nonce := store.ClaimNonce("claim-s")
	dir := r.runDir(job)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	status := func() RunState {
		t.Helper()
		st, err := r.a.Status(ctx, job)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	start := func(env ...string) (int, string) {
		cmd := exec.Command("sleep", "30")
		cmd.Env = append(os.Environ(), env...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid))
		if err != nil {
			t.Skip("no /proc")
		}
		st, ok := procStatStartTime(string(stat))
		if !ok {
			t.Fatalf("unparsable stat %q", stat)
		}
		return cmd.Process.Pid, st
	}
	write := func(content string) {
		if err := os.WriteFile(filepath.Join(dir, "agent.pid"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	pid, st := start("QF_LAUNCH_NONCE=" + nonce)
	write(fmt.Sprintf("%d %s\n", pid, st))
	if got := status(); got.State != StateRunning || got.Detail != fmt.Sprintf("pid=%d", pid) {
		t.Fatalf("matching process: %+v", got)
	}
	// A reused PID has another start time.
	write(fmt.Sprintf("%d %d\n", pid, mustAtoi(t, st)+7))
	if got := status(); got.State != StateMissing || got.Detail != fmt.Sprintf("pid_dead:%d", pid) {
		t.Fatalf("reused pid: %+v", got)
	}
	// Same start time but another launch's environment.
	other, otherSt := start("QF_LAUNCH_NONCE=" + store.ClaimNonce("someone-else"))
	write(fmt.Sprintf("%d %s\n", other, otherSt))
	if got := status(); got.State != StateMissing || got.Detail != fmt.Sprintf("pid_mismatch:%d", other) {
		t.Fatalf("foreign environment: %+v", got)
	}
	// An agent.pid of the old format cannot be checked by start time.
	write(fmt.Sprintf("%d\n", pid))
	if got := status(); got.State != StateRunning || !strings.Contains(got.Detail, "pid_unverified") {
		t.Fatalf("old format: %+v", got)
	}
	// A process that has gone.
	write("99999999 1\n")
	if got := status(); got.State != StateMissing || !strings.HasPrefix(got.Detail, "pid_dead:") {
		t.Fatalf("gone process: %+v", got)
	}
	// Anything but one line of one or two fields is invalid.
	write("1\n969129\n")
	if got := status(); got.State != StateMissing || !strings.HasPrefix(got.Detail, "invalid_pid") {
		t.Fatalf("two lines: %+v", got)
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The start time is the 22nd field of /proc/PID/stat, counted after the last ")": a command
// name with spaces and parentheses must not shift it. The shell function and the Go function
// agree.
func TestProcStatStartTimeWithOddCommandName(t *testing.T) {
	const rest = "S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 4242 20 21 22"
	line := "123 (a b) (c) " + rest
	got, ok := procStatStartTime(line)
	if !ok || got != "4242" {
		t.Fatalf("procStatStartTime = %q %v", got, ok)
	}
	if _, ok := procStatStartTime("123 (x) S 1 2"); ok {
		t.Fatal("short line accepted")
	}
	shell := qfStartTimeFunc + `; qf_stt "$1"`
	// The shell function reads /proc: compare it with the Go function on this very process.
	self := fmt.Sprint(os.Getpid())
	raw, err := os.ReadFile("/proc/" + self + "/stat")
	if err != nil {
		t.Skip("no /proc")
	}
	want, _ := procStatStartTime(string(raw))
	out, err := exec.Command("sh", "-c", shell, "sh", self).Output()
	if err != nil || strings.TrimSpace(string(out)) != want {
		t.Fatalf("shell qf_stt = %q (%v), want %q", out, err, want)
	}
}

// T-L-1: the log API reads attempts/<nonce>/agent.log, falls back to the old per-job log for a
// run that began before launch fencing, and never follows `current`.
func TestJobLogReadsAttemptDirectory(t *testing.T) {
	wd := t.TempDir()
	job := &store.Job{ID: 42, ClaimedBy: "tracked", LaunchTracked: true}
	nonce := store.ClaimNonce("tracked")
	runs := filepath.Join(wd, ".fleet", "runs", "42")
	write := func(rel, body string) {
		p := filepath.Join(runs, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	l := newLinuxLauncher(NewLocalTransport(LocalTransportOptions{}), nil, 0, 0)
	read := func() JobLogChunk {
		t.Helper()
		got, err := l.readJobLog(context.Background(), config.HostConfig{}, wd, job, LogStreamStdout, 4096)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	write("attempt-"+nonce+"/agent.log", "legacy tracked log")
	if got := read(); got.Content != "legacy tracked log" {
		t.Fatalf("legacy log: %+v", got)
	}
	write("attempts/"+nonce+"/agent.log", "attempt log")
	if got := read(); got.Content != "attempt log" {
		t.Fatalf("attempt log: %+v", got)
	}
	// `current` pointing at another attempt is not followed.
	write("attempts/other/agent.log", "other attempt")
	if err := os.Symlink("attempts/other", filepath.Join(runs, currentLinkName)); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.Content != "attempt log" {
		t.Fatalf("with current -> other: %+v", got)
	}
}

// T-B3 (worker side): RevokeAttempt in a real sh against each state of an attempt directory.
func TestRevokeAttemptStates(t *testing.T) {
	r := newSessionRun(t, "codex", "echo ok\n", nil)
	ctx := context.Background()
	job := fenceJob("claim-r")
	nonce := store.ClaimNonce("claim-r")
	dir := r.runDir(job)

	// No directory yet (staging never ran): the revoke creates it and takes the start right.
	res, err := r.a.RevokeAttempt(ctx, job, nonce)
	if err != nil || res.Owner != ownerRevoked || !res.Created || !res.Stopped || len(res.Processes) != 0 {
		t.Fatalf("absent: %+v %v", res, err)
	}
	if owner, _ := os.Readlink(filepath.Join(dir, "owner")); owner != ownerRevoked {
		t.Fatalf("owner = %q", owner)
	}
	// A second revoke finds it revoked and does not create it again.
	if res, err = r.a.RevokeAttempt(ctx, job, nonce); err != nil || res.Owner != ownerRevoked || res.Created {
		t.Fatalf("again: %+v %v", res, err)
	}

	// A run attempt with a live process carrying the nonce, and one without.
	job2 := fenceJob("claim-r2")
	nonce2 := store.ClaimNonce("claim-r2")
	dir2 := r.runDir(job2)
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ownerRun, filepath.Join(dir2, "owner")); err != nil {
		t.Fatal(err)
	}
	res, err = r.a.RevokeAttempt(ctx, job2, nonce2)
	if err != nil || res.Owner != ownerRun || res.Created || res.Done || len(res.Processes) != 0 {
		t.Fatalf("run without process: %+v %v", res, err)
	}
	sleeper := exec.Command("sleep", "30")
	sleeper.Env = append(os.Environ(), "QF_LAUNCH_NONCE="+nonce2)
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() })
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	res, err = r.a.RevokeAttempt(ctx, job2, nonce2)
	if err != nil || res.Owner != ownerRun || len(res.Processes) != 1 || res.Processes[0].PID != sleeper.Process.Pid || res.Processes[0].StartTime == "" {
		t.Fatalf("run with process: %+v %v", res, err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "done"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res, _ = r.a.RevokeAttempt(ctx, job2, nonce2); !res.Done {
		t.Fatalf("done not reported: %+v", res)
	}
	if err := r.a.MarkStopped(ctx, job2, nonce2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir2, "stopped")); err != nil {
		t.Fatal("stopped marker not written")
	}
	proc := AttemptProcess{PID: sleeper.Process.Pid, StartTime: "12345"}
	if err := r.a.RecordAttemptPID(ctx, job2, nonce2, proc); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir2, "agent.pid")); strings.TrimSpace(string(b)) != fmt.Sprintf("%d 12345", proc.PID) {
		t.Fatalf("agent.pid = %q", b)
	}
	if _, err := r.a.RevokeAttempt(ctx, job2, "../escape"); err == nil {
		t.Fatal("an invalid nonce was accepted")
	}
}
