package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

const (
	runUUIDMain = "12121212-2222-3333-4444-555555555555"
	runUUIDOld  = "34343434-2222-3333-4444-555555555555"
)

// holdDB is a fake CLI fragment that opens a conversation database and keeps it open.
func holdDB(id string, seconds int) string {
	return `d="$HOME/.gemini/antigravity-cli/conversations"; mkdir -p "$d"; : > "$d/` + id + `.db"; exec 3< "$d/` + id + `.db"; sleep ` + strconv.Itoa(seconds) + "\n"
}

func newAgyRun(t *testing.T, script string) *sessionRun {
	t.Helper()
	r := newSessionRun(t, "agy", script, nil)
	if err := os.MkdirAll(filepath.Join(r.home, ".gemini", "antigravity-cli", "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	return r
}

// procsWith lists the pids whose command line contains needle.
func procsWith(needle string) []int {
	ents, _ := os.ReadDir("/proc")
	var pids []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if b, err := os.ReadFile("/proc/" + e.Name() + "/cmdline"); err == nil && strings.Contains(string(b), needle) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func alive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	return err == nil && !strings.Contains(string(b), ") Z")
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func killGroups(pids []int) {
	for _, p := range pids {
		if pg, err := syscall.Getpgid(p); err == nil {
			_ = syscall.Kill(-pg, syscall.SIGKILL)
		}
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
}

func readTrim(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// T-A-15 (adapter side): run.sh and its CLI are killed after the CLI opened its conversation;
// the candidate is what CollectEvidence returns, and only for this attempt.
func TestSamplerInterruptedRunKeepsCandidate(t *testing.T) {
	r := newAgyRun(t, holdDB(runUUIDMain, 30))
	job := resumeJob("agy")
	job.SessionID, job.SessionSource = "", ""
	ctx := context.Background()
	if _, err := r.a.Launch(ctx, job, nil); err != nil {
		t.Fatal(err)
	}
	dir := r.runDir(job)
	t.Cleanup(func() { killGroups(procsWith(dir + "/run.sh")) })
	cand := filepath.Join(dir, sessionCandFileName)
	waitFor(t, "candidate", 10*time.Second, func() bool { return readTrim(cand) != "" })
	if got, want := readTrim(cand), claimDigest(job)+" "+runUUIDMain; got != want {
		t.Fatalf("cand = %q, want %q", got, want)
	}
	killGroups(procsWith(dir + "/run.sh"))
	waitFor(t, "processes gone", 5*time.Second, func() bool {
		for _, p := range procsWith(dir + "/run.sh") {
			if alive(p) {
				return false
			}
		}
		return true
	})
	ev, err := r.a.CollectEvidence(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	if ev.LaunchRecord != LaunchRecordOK || ev.SessionID != runUUIDMain || !ev.SessionFromCandidate {
		t.Fatalf("evidence: %+v", ev)
	}
	other := *job
	other.ClaimedBy = "claim-2"
	if ev, _ := r.a.CollectEvidence(ctx, &other); ev.SessionID != "" {
		t.Fatalf("foreign candidate used: %+v", ev)
	}
}

// T-A-18: a run.sh that is killed alone leaves no sampler behind; the CLI goes on.
func TestSamplerDoesNotOutliveRunScript(t *testing.T) {
	r := newAgyRun(t, "sleep 30\n")
	job := resumeJob("agy")
	job.SessionID, job.SessionSource = "", ""
	if _, err := r.a.Launch(context.Background(), job, nil); err != nil {
		t.Fatal(err)
	}
	dir := r.runDir(job)
	t.Cleanup(func() { killGroups(procsWith(dir + "/run.sh")) })
	// run.sh, its sampler (a fork of it) and the sh that runs the fake CLI show the script path.
	var pids []int
	waitFor(t, "sampler", 10*time.Second, func() bool {
		pids = procsWith(dir + "/run.sh")
		return len(pids) >= 2
	})
	runSh := pids[0]
	for _, p := range pids {
		if p < runSh {
			runSh = p
		}
	}
	if err := syscall.Kill(runSh, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "sampler gone", 3*time.Second, func() bool {
		for _, p := range pids {
			if alive(p) {
				return false
			}
		}
		return true
	})
}

// T-A-4, T-A-7: the capture order is the CLI's own report, the sampler's observation, and the
// database scan.
func TestAgyCaptureOrderWithCandidate(t *testing.T) {
	js := func(id string) string {
		return `echo '{"conversation_id":"` + id + `","status":"OK","response":"x","num_turns":1}'` + "\n"
	}
	for _, tc := range []struct {
		name   string
		script string
		want   string
		warn   bool
	}{
		{"report wins and a differing candidate is logged", holdDB(runUUIDOld, 2) + js(runUUIDMain), runUUIDMain, true},
		{"candidate fills a missing report", holdDB(runUUIDMain, 2) + "echo not json\n", runUUIDMain, false},
		{"broken report falls to the candidate", holdDB(runUUIDMain, 2) + "echo '{\"conversation_id\": \n", runUUIDMain, false},
		{"report and candidate agree", holdDB(runUUIDMain, 2) + js(runUUIDMain), runUUIDMain, false},
		{"neither: the database scan decides", `d="$HOME/.gemini/antigravity-cli/conversations"; : > "$d/` + runUUIDOld + `.db"` + "\necho not json\n", runUUIDOld, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgyRun(t, tc.script)
			job := resumeJob("agy")
			job.SessionID, job.SessionSource = "", ""
			ev := r.run(job)
			if ev.SessionID != tc.want || ev.SessionFromCandidate {
				t.Fatalf("evidence: %+v, want session %s", ev, tc.want)
			}
			lg, _ := os.ReadFile(filepath.Join(r.runDir(job), "agent.log"))
			if got := strings.Contains(string(lg), "session candidate"); got != tc.warn {
				t.Fatalf("warning logged = %v, want %v:\n%s", got, tc.warn, lg)
			}
		})
	}
}

// T-A-13: entering the fallback drops what the rejected invocation showed.
func TestFallbackClearsCandidate(t *testing.T) {
	const rej = `echo 'error: conversation "` + testSessionID + `" not found' >&2; echo '{"status":"ERROR","response":"","num_turns":0}'; exit 1`
	script := `case "$*" in *--conversation*)
` + holdDB(runUUIDOld, 2) + rej + `
;; esac
echo done
`
	r := newAgyRun(t, script)
	job := resumeJob("agy")
	ev := r.run(job)
	if ev.LaunchMode != LaunchModeFallback {
		t.Fatalf("evidence: %+v", ev)
	}
	if got := readTrim(filepath.Join(r.runDir(job), sessionCandFileName)); got != "" {
		t.Fatalf("candidate of the rejected invocation survived: %q", got)
	}
}

// T-A-16: no sampler without a capture method, or without a fenced attempt.
func TestSamplerOnlyForCapturingFencedRuns(t *testing.T) {
	agy := resumeDriver(t, "agy", "linux", config.AgentConfig{})
	if got := buildRunScript("/w", "/w/r", agy, runPlan{claim: "c", command: "X", fenced: true}); !strings.Contains(got, "qf_sampler_start") {
		t.Fatal("fenced run of a capturing driver has no sampler")
	}
	if got := buildRunScript("/w", "/w/r", agy, runPlan{claim: "c", command: "X"}); strings.Contains(got, "qf_sampler") {
		t.Fatal("unfenced run has a sampler")
	}
	none := AgentDriver{Name: "other", Launch: "other"}
	if got := buildRunScript("/w", "/w/r", none, runPlan{claim: "c", command: "X", fenced: true}); strings.Contains(got, "qf_sampler") || strings.Contains(got, "agent.session.cand") {
		t.Fatal("driver without a capture method has a sampler")
	}
}

// T-A-17: the sampler does not change the exit code of the CLI.
func TestSamplerKeepsExitCode(t *testing.T) {
	for _, code := range []string{"0", "1", "75"} {
		t.Run(code, func(t *testing.T) {
			r := newAgyRun(t, "echo hi\nexit "+code+"\n")
			job := resumeJob("agy")
			job.SessionID, job.SessionSource = "", ""
			r.run(job)
			if got := readTrim(filepath.Join(r.runDir(job), "agent.exit")); got != code {
				t.Fatalf("agent.exit = %q, want %s", got, code)
			}
		})
	}
}

// T-A-8: a template that drops the environment (env -i) hides the nonce from the sampler, which
// then finds no candidate. The post-run capture (report, then the database scan) and the
// liveness/exit bookkeeping of run.sh are not affected.
func TestSamplerWithoutNonceLeavesPostRunCaptureAlone(t *testing.T) {
	inner := func(tail string) string {
		return `if [ "${1:-}" != --inner ]; then exec env -i HOME="$HOME" PATH="$PATH" sh "$0" --inner; fi` + "\n" +
			holdDB(runUUIDMain, 2) + tail
	}
	for _, tc := range []struct {
		name, tail string
	}{
		{"CLI report", `echo '{"conversation_id":"` + runUUIDMain + `","status":"OK","response":"x","num_turns":1}'` + "\n"},
		{"database scan", "echo not json\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgyRun(t, inner(tc.tail))
			job := resumeJob("agy")
			job.SessionID, job.SessionSource = "", ""
			ev := r.run(job) // waits for StateExited, so run.sh's own tracking still works
			if _, err := os.Stat(filepath.Join(r.runDir(job), sessionCandFileName)); err == nil {
				t.Fatal("a candidate was written for a process without the nonce")
			}
			if ev.SessionID != runUUIDMain || ev.SessionFromCandidate || ev.LaunchRecord != LaunchRecordOK || ev.ExitCode != 0 {
				t.Fatalf("evidence: %+v", ev)
			}
		})
	}
}
