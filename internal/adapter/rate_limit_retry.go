package adapter

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// chainRunIDPattern bounds the run id that is placed into a path to delete (run ids are
// UUIDs, chain.NewRunID); anything else is refused instead of being interpolated.
var chainRunIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// retryLogName is where the log of the run that ended in requeue n is kept (Issue #56 §5).
func retryLogName(base string, n int) string {
	return fmt.Sprintf("%s.retry-%d.log", strings.TrimSuffix(base, ".log"), n)
}

// retryVerdictPath returns the workdir-relative verdict file of the job's chain step that
// must be removed before a rate-limit re-run, or "" when there is none. The path is the
// job's own seq, so only a review step can have a file there; other seqs are not touched.
// The step keeps its verdict nonce across a requeue, so a verdict left by the interrupted
// run would otherwise be accepted although the re-run did not write it.
func retryVerdictPath(job *store.Job) (string, error) {
	if job.RateLimitRetries <= 0 || job.ChainRunID == "" || job.ChainSeq <= 0 {
		return "", nil
	}
	if !chainRunIDPattern.MatchString(job.ChainRunID) {
		return "", fmt.Errorf("adapter: refusing verdict cleanup for unexpected chain run id %q", job.ChainRunID)
	}
	return chain.VerdictPath(job.ChainRunID, job.ChainSeq), nil
}

// linuxRetryPrepCommand returns the shell commands run before staging a rate-limit re-run:
// the previous agent.log is moved to agent.retry-<n>.log and the chain review verdict of
// this step is removed. It is "" for a first run.
func linuxRetryPrepCommand(workdir, runDir string, job *store.Job) (string, error) {
	if job.RateLimitRetries <= 0 {
		return "", nil
	}
	logPath := joinRemotePath(runDir, logFileName)
	keepPath := joinRemotePath(runDir, retryLogName(logFileName, job.RateLimitRetries))
	cmds := []string{fmt.Sprintf("if [ -f %s ]; then mv -f %s %s; fi", shellPath(logPath), shellPath(logPath), shellPath(keepPath))}
	verdict, err := retryVerdictPath(job)
	if err != nil {
		return "", err
	}
	if verdict != "" {
		cmds = append(cmds, "rm -f "+shellPath(joinRemotePath(workdir, verdict)))
	}
	return strings.Join(cmds, " && "), nil
}

// windowsRetryPrepStatements is the PowerShell counterpart of linuxRetryPrepCommand
// (agent.log and agent.err.log are both kept). A missing file is skipped, but anything
// else aborts the staging with exit 1 so the agent is never launched: an existence check
// that errors (e.g. access denied while reading the path's attributes), or a file that
// exists and cannot be moved or removed (locked, access denied). An unarchived log would be
// overwritten, and a verdict left behind would be accepted for the re-run because the step
// keeps its nonce. Test-Path reports such errors as non-terminating and evaluates to
// $false, which would read as "missing"; psExistsCheck makes them terminating.
func windowsRetryPrepStatements(winWorkdir, winRunDir string, job *store.Job) ([]string, error) {
	if job.RateLimitRetries <= 0 {
		return nil, nil
	}
	var stmts []string
	for _, name := range []string{logFileName, errLogFileName} {
		from := joinWindowsPath(winRunDir, name)
		to := joinWindowsPath(winRunDir, retryLogName(name, job.RateLimitRetries))
		stmts = append(stmts, fmt.Sprintf(
			"%s; if ($qfPresent) { try { Move-Item -Force -ErrorAction Stop -LiteralPath %s -Destination %s } catch { %s } }",
			psExistsCheck(from, "Leaf", "rate-limit retry: check "+name+" failed: "),
			psExpr(from), psExpr(to), psFail("rate-limit retry: keep "+name+" failed: ")))
	}
	verdict, err := retryVerdictPath(job)
	if err != nil {
		return nil, err
	}
	if verdict != "" {
		path := joinWindowsPath(winWorkdir, verdict)
		p := psExpr(path)
		stmts = append(stmts,
			fmt.Sprintf("%s; if ($qfPresent) { try { Remove-Item -Force -ErrorAction Stop -LiteralPath %s } catch { %s } }",
				psExistsCheck(path, "", "rate-limit retry: check stale verdict failed: "),
				p, psFail("rate-limit retry: remove stale verdict failed: ")),
			// Belt and braces: never stage the re-run while the old verdict is still there.
			fmt.Sprintf("%s; if ($qfPresent) { [Console]::Error.WriteLine('rate-limit retry: stale verdict still present'); exit 1 }",
				psExistsCheck(path, "", "rate-limit retry: recheck stale verdict failed: ")))
	}
	return stmts, nil
}

// psExistsCheck sets $qfPresent to whether path exists (optionally of pathType). An error
// while checking (not a missing file) is reported on stderr and exits 1 instead of being
// read as "missing". $qfPresent is reset first so a failed check never sees an old value.
func psExistsCheck(path, pathType, failPrefix string) string {
	typ := ""
	if pathType != "" {
		typ = " -PathType " + pathType
	}
	return fmt.Sprintf("$qfPresent = $false; try { $qfPresent = Test-Path -ErrorAction Stop -LiteralPath %s%s } catch { %s }",
		psExpr(path), typ, psFail(failPrefix))
}

// psFail is a catch body that reports the caught error on stderr and exits 1.
func psFail(prefix string) string {
	return fmt.Sprintf("[Console]::Error.WriteLine(%s + $_.Exception.Message); exit 1", psExpr(prefix))
}
