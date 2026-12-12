package adapter

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Issue #56 §5: before a rate-limit re-run, the previous agent.log is kept as
// agent.retry-<n>.log and the verdict file of this review step is removed, while the rest
// of the workdir (partial work, other steps' verdicts) is left alone.
func TestLaunchRateLimitRetryKeepsLogAndDropsVerdictLinux(t *testing.T) {
	ctx := context.Background()
	workdir := t.TempDir()
	fakeAgent := filepath.Join(t.TempDir(), "fake-agent.sh")
	if err := os.WriteFile(fakeAgent, []byte("#!/bin/sh\ncat >/dev/null\necho NEW_RUN_LOG\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"local-linux": {Transport: "local", OS: "linux", Agents: map[string]config.HostAgentOverride{"claude": {Command: fakeAgent}}},
		},
		Agents: map[string]config.AgentConfig{"claude": {Launch: "claude", PromptStyle: config.PromptStyleStdin}},
	}
	a := NewSSHAdapter(cfg, SSHAdapterOptions{Transport: NewLocalTransport(LocalTransportOptions{})})

	const runID = "0f8fad5b-d9cb-469f-a165-70867728950e"
	write := func(rel, body string) string {
		t.Helper()
		p := filepath.Join(workdir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	verdict := write(".qf-chain/"+runID+"/2/verdict.json", `{"verdict":"approved"}`)
	otherVerdict := write(".qf-chain/"+runID+"/4/verdict.json", `{"verdict":"changes_needed"}`)
	partial := write("summary.md", "partial work")
	// The log of the interrupted run lives in its own attempt directory and is never moved.
	oldNonce := store.ClaimNonce("old-claim")
	write(".fleet/runs/301/attempts/"+oldNonce+"/agent.log", "OLD_RUN_429_LOG\n")
	if err := os.Symlink("run", filepath.Join(workdir, ".fleet/runs/301/attempts/"+oldNonce+"/owner")); err != nil {
		t.Fatal(err)
	}
	write(".fleet/runs/301/attempts/"+oldNonce+"/done", "")

	job := &store.Job{ID: 301, Title: "review", Agent: "claude", Host: "local-linux", Workdir: workdir,
		Instructions: "review", ChainRunID: runID, ChainSeq: 2, RateLimitRetries: 1}
	if _, err := a.Launch(ctx, job, nil); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	waitForStatus(t, ctx, a, job, StateExited, 5*time.Second)

	if _, err := os.Stat(verdict); !os.IsNotExist(err) {
		t.Fatalf("verdict of the re-run step still present (err=%v)", err)
	}
	for _, keep := range []string{otherVerdict, partial} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s must be kept: %v", keep, err)
		}
	}
	runDir := filepath.Join(workdir, ".fleet", "runs", "301", "attempts", store.ClaimNonce(job.ClaimedBy))
	if b, err := os.ReadFile(filepath.Join(workdir, ".fleet", "runs", "301", "attempts", oldNonce, "agent.log")); err != nil || !strings.Contains(string(b), "OLD_RUN_429_LOG") {
		t.Fatalf("previous log not kept: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(workdir, ".fleet", "runs", "301", "agent.retry-1.log")); !os.IsNotExist(err) {
		t.Fatalf("Linux no longer archives agent.retry-<n>.log (err=%v)", err)
	}
	if b, err := os.ReadFile(filepath.Join(runDir, "agent.log")); err != nil || strings.Contains(string(b), "OLD_RUN_429_LOG") || !strings.Contains(string(b), "NEW_RUN_LOG") {
		t.Fatalf("agent.log of the re-run = %q %v", b, err)
	}

	// A first run neither moves the log nor touches verdicts.
	first := &store.Job{ID: 302, Title: "first", Agent: "claude", Host: "local-linux", Workdir: workdir,
		Instructions: "x", ChainRunID: runID, ChainSeq: 4}
	if _, err := a.Launch(ctx, first, nil); err != nil {
		t.Fatalf("Launch first: %v", err)
	}
	waitForStatus(t, ctx, a, first, StateExited, 5*time.Second)
	if _, err := os.Stat(otherVerdict); err != nil {
		t.Fatalf("first run removed a verdict: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workdir, ".fleet", "runs", "302", "agent.retry-0.log")); !os.IsNotExist(err) {
		t.Fatalf("first run archived a log (err=%v)", err)
	}
}

func TestLaunchRateLimitRetryWindowsStaging(t *testing.T) {
	ctx := context.Background()
	fake := NewFakeTransport()
	fake.SetHandler(func(_ context.Context, _ config.HostConfig, cmd string) (CommandResult, error) {
		if strings.Contains(cmd, "Win32_Process") {
			return CommandResult{Stdout: "5001\r\n"}, nil
		}
		return CommandResult{}, nil
	})
	a := NewSSHAdapter(testWindowsFleetConfig(), SSHAdapterOptions{Transport: fake})
	job := &store.Job{ID: 501, Title: "review", Agent: "codex", Host: "home-win", Workdir: `C:\w\shared`,
		Instructions: "review", ChainRunID: "0f8fad5b-d9cb-469f-a165-70867728950e", ChainSeq: 2, RateLimitRetries: 2}
	if _, err := a.Launch(ctx, job, nil); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	var stage string
	for _, c := range fake.Calls() {
		if strings.Contains(c.Command, "WriteAllBytes") {
			stage = c.Command
		}
	}
	for _, want := range []string{
		`try { Move-Item -Force -ErrorAction Stop -LiteralPath 'C:\w\shared\.fleet\runs\501\agent.log' -Destination 'C:\w\shared\.fleet\runs\501\agent.retry-2.log' } catch {`,
		`try { Move-Item -Force -ErrorAction Stop -LiteralPath 'C:\w\shared\.fleet\runs\501\agent.err.log' -Destination 'C:\w\shared\.fleet\runs\501\agent.err.retry-2.log' } catch {`,
		`$qfPresent = $false; try { $qfPresent = Test-Path -ErrorAction Stop -LiteralPath 'C:\w\shared\.fleet\runs\501\agent.log' -PathType Leaf } catch {`,
		`$qfPresent = $false; try { $qfPresent = Test-Path -ErrorAction Stop -LiteralPath 'C:\w\shared\.qf-chain\0f8fad5b-d9cb-469f-a165-70867728950e\2\verdict.json' } catch {`,
		`if ($qfPresent) { try { Remove-Item -Force -ErrorAction Stop -LiteralPath 'C:\w\shared\.qf-chain\0f8fad5b-d9cb-469f-a165-70867728950e\2\verdict.json' } catch {`,
		`exit 1`,
	} {
		if !strings.Contains(stage, want) {
			t.Errorf("staging command lacks %q:\n%s", want, stage)
		}
	}
	// A failed removal of an existing verdict must not be ignored (review of 141a80e).
	if i := strings.Index(stage, "New-Item"); i < 0 || strings.Contains(stage[:i], "SilentlyContinue") {
		t.Errorf("retry prep must not ignore errors:\n%s", stage[:i])
	}
	if i, j := strings.Index(stage, "verdict.json"), strings.Index(stage, "WriteAllBytes"); i < 0 || i > j {
		t.Errorf("stale verdict must be removed before the new run is staged:\n%s", stage)
	}
	if i, j := strings.Index(stage, "Move-Item"), strings.Index(stage, "WriteAllBytes"); i < 0 || i > j {
		t.Errorf("logs must be moved before the new run is staged:\n%s", stage)
	}
}

// TestLaunchRateLimitRetryWindowsPrepFailureStopsLaunch: when the remote staging exits
// non-zero because an existing verdict could not be removed (or a log could not be kept),
// Launch returns an error and never starts the agent.
func TestLaunchRateLimitRetryWindowsPrepFailureStopsLaunch(t *testing.T) {
	ctx := context.Background()
	fake := NewFakeTransport()
	fake.SetHandler(func(_ context.Context, _ config.HostConfig, cmd string) (CommandResult, error) {
		if strings.Contains(cmd, "Win32_Process") {
			return CommandResult{Stdout: "5001\r\n"}, nil
		}
		if strings.Contains(cmd, "WriteAllBytes") {
			return CommandResult{ExitCode: 1, Stderr: "rate-limit retry: remove stale verdict failed: Access to the path is denied."}, nil
		}
		return CommandResult{}, nil
	})
	a := NewSSHAdapter(testWindowsFleetConfig(), SSHAdapterOptions{Transport: fake})
	job := &store.Job{ID: 502, Title: "review", Agent: "codex", Host: "home-win", Workdir: `C:\w\shared`,
		Instructions: "review", ChainRunID: "0f8fad5b-d9cb-469f-a165-70867728950e", ChainSeq: 2, RateLimitRetries: 1}
	_, err := a.Launch(ctx, job, nil)
	if err == nil || !strings.Contains(err.Error(), "remove stale verdict failed") {
		t.Fatalf("Launch err = %v, want the staging failure", err)
	}
	for _, c := range fake.Calls() {
		if strings.Contains(c.Command, "Win32_Process") {
			t.Fatalf("agent launched after a failed retry prep: %s", c.Command)
		}
	}
}

func TestWindowsRetryPrepSkipsMissingFiles(t *testing.T) {
	job := &store.Job{ID: 1, ChainRunID: "0f8fad5b-d9cb-469f-a165-70867728950e", ChainSeq: 2, RateLimitRetries: 1}
	stmts, err := windowsRetryPrepStatements(`C:\w`, `C:\w\.fleet\runs\1`, job)
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 4 {
		t.Fatalf("statements = %d: %q", len(stmts), stmts)
	}
	// Every fallible action only runs when its file exists, so a missing file proceeds.
	for _, st := range stmts {
		if !strings.HasPrefix(st, "$qfPresent = $false; try { $qfPresent = Test-Path ") {
			t.Errorf("statement is not guarded by an existence check: %s", st)
		}
		if !strings.Contains(st, "; if ($qfPresent) { ") {
			t.Errorf("action is not conditional on the existence check: %s", st)
		}
		if !strings.Contains(st, "exit 1") {
			t.Errorf("statement does not stop on failure: %s", st)
		}
	}
}

// TestWindowsRetryPrepExistenceCheckErrorsStop: Test-Path reports e.g. access denied as a
// non-terminating error and evaluates to $false, which would read as "missing" and skip
// both the removal and the stale-verdict recheck (review of 91eb5b5). Every existence check
// must turn errors into terminating ones and exit 1 from its catch.
func TestWindowsRetryPrepExistenceCheckErrorsStop(t *testing.T) {
	job := &store.Job{ID: 1, ChainRunID: "0f8fad5b-d9cb-469f-a165-70867728950e", ChainSeq: 2, RateLimitRetries: 1}
	stmts, err := windowsRetryPrepStatements(`C:\w`, `C:\w\.fleet\runs\1`, job)
	if err != nil {
		t.Fatal(err)
	}
	checkRe := regexp.MustCompile(`^\$qfPresent = \$false; try \{ \$qfPresent = Test-Path -ErrorAction Stop -LiteralPath '[^']+'( -PathType Leaf)? \} catch \{ \[Console\]::Error\.WriteLine\('(rate-limit retry: [a-z. ]+ failed: )' \+ \$_\.Exception\.Message\); exit 1 \}; `)
	var prefixes []string
	for _, st := range stmts {
		if n := strings.Count(st, "Test-Path"); n != 1 {
			t.Errorf("statement has %d Test-Path calls, want exactly the checked one: %s", n, st)
		}
		m := checkRe.FindStringSubmatch(st)
		if m == nil {
			t.Errorf("existence check does not stop on error: %s", st)
			continue
		}
		prefixes = append(prefixes, m[2])
	}
	want := []string{
		"rate-limit retry: check agent.log failed: ",
		"rate-limit retry: check agent.err.log failed: ",
		"rate-limit retry: check stale verdict failed: ",
		"rate-limit retry: recheck stale verdict failed: ",
	}
	if strings.Join(prefixes, "|") != strings.Join(want, "|") {
		t.Errorf("check failure messages = %q, want %q", prefixes, want)
	}
}

// TestLaunchRateLimitRetryWindowsCheckFailureStopsLaunch: when an existence check in the
// staging script errors, the script exits 1 with that check's message and Launch must not
// go on to the WMI launch. The fake fails the staging only if the script really carries the
// failing check, so the test breaks if the check (or its exit 1) is removed.
func TestLaunchRateLimitRetryWindowsCheckFailureStopsLaunch(t *testing.T) {
	for _, tc := range []struct{ name, check string }{
		{"verdict before removal", "rate-limit retry: check stale verdict failed: "},
		{"verdict after removal", "rate-limit retry: recheck stale verdict failed: "},
		{"agent.log", "rate-limit retry: check agent.log failed: "},
		{"agent.err.log", "rate-limit retry: check agent.err.log failed: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fake := NewFakeTransport()
			staged := false
			fake.SetHandler(func(_ context.Context, _ config.HostConfig, cmd string) (CommandResult, error) {
				if strings.Contains(cmd, "Win32_Process") {
					return CommandResult{Stdout: "5001\r\n"}, nil
				}
				if strings.Contains(cmd, "WriteAllBytes") {
					staged = true
					if strings.Contains(cmd, "Test-Path -ErrorAction Stop") && strings.Contains(cmd, "'"+tc.check+"' + $_.Exception.Message); exit 1") {
						return CommandResult{ExitCode: 1, Stderr: tc.check + "Access to the path is denied."}, nil
					}
				}
				return CommandResult{}, nil
			})
			a := NewSSHAdapter(testWindowsFleetConfig(), SSHAdapterOptions{Transport: fake})
			job := &store.Job{ID: 503, Title: "review", Agent: "codex", Host: "home-win", Workdir: `C:\w\shared`,
				Instructions: "review", ChainRunID: "0f8fad5b-d9cb-469f-a165-70867728950e", ChainSeq: 2, RateLimitRetries: 1}
			_, err := a.Launch(ctx, job, nil)
			if !staged {
				t.Fatal("staging command was not run")
			}
			if err == nil || !strings.Contains(err.Error(), tc.check) {
				t.Fatalf("Launch err = %v, want the %q failure", err, tc.check)
			}
			for _, c := range fake.Calls() {
				if strings.Contains(c.Command, "Win32_Process") {
					t.Fatalf("agent launched after a failed existence check: %s", c.Command)
				}
			}
		})
	}
}

func TestRetryVerdictPathRejectsUnexpectedRunID(t *testing.T) {
	job := &store.Job{ID: 1, ChainRunID: "../../etc", ChainSeq: 1, RateLimitRetries: 1}
	if _, err := retryVerdictPath(job); err == nil {
		t.Fatal("expected an error for a run id outside the UUID alphabet")
	}
}
