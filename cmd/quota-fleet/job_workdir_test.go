package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Issue #34: --direct bypasses POST /jobs, so it applies the same workdir rule locally,
// using the host's OS from fleet.yaml when it is readable.
func TestCLIJobCreateDirectWorkdirValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "fleet.yaml")
	cfgYAML := `
instance_id: "cli-wd-inst"
state_dir: "` + filepath.ToSlash(filepath.Join(dir, "state")) + `"
limits:
  max_claimed: 2
  attempts_cap: 3
hosts:
  lin:
    transport: local
    os: linux
    workdir_root: /home/worker/agent-work
  win:
    transport: ssh
    ssh: worker@win.example
    os: windows
    workdir_root: 'C:\Users\worker\agent-work'
agents:
  claude:
    launch: "claude -p"
pools:
  claude:
    provider: claude-usage
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cases := []struct {
		name, host, workdir string
		ok                  bool
		errHas              string
	}{
		{"linux tilde", "lin", "~/agent-work/x", false, `"~" is not expanded`},
		{"linux relative", "lin", "agent-work/x", false, "absolute path on the linux host"},
		{"linux windows path", "lin", `C:\x`, false, "absolute path on the linux host"},
		{"windows root relative", "win", `\Users\worker`, false, "absolute path on the windows host"},
		{"windows posix path", "win", "/home/worker/x", false, "absolute path on the windows host"},
		{"linux absolute", "lin", "/home/worker/agent-work/ok", true, ""},
		{"windows absolute", "win", `C:\Users\worker\agent-work\ok`, true, ""},
		{"empty workdir", "lin", "", true, ""},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := run([]string{
				"job", "create", "--direct", "--config", cfgPath,
				"--title", "wd " + tc.name, "--host", tc.host, "--workdir", tc.workdir,
				"--request-id", "cli-wd-" + string(rune('a'+i)),
			}, &out, &errBuf)
			if tc.ok {
				if code != 0 {
					t.Fatalf("exit=%d stderr=%q", code, errBuf.String())
				}
				return
			}
			if code == 0 {
				t.Fatalf("exit=0 for invalid workdir; stdout=%q", out.String())
			}
			if !strings.Contains(errBuf.String(), tc.errHas) {
				t.Fatalf("stderr %q does not contain %q", errBuf.String(), tc.errHas)
			}
			if strings.Contains(errBuf.String(), "WARNING: --direct") {
				t.Fatalf("store was opened before the workdir check: %q", errBuf.String())
			}
		})
	}

	// Review r1: a job written before Issue #34 with a ~ workdir is returned again for the
	// same request_id (idempotent resend); a new request_id with that workdir is rejected.
	st, _, err := openLocalStore(context.Background(), cfgPath, "")
	if err != nil {
		t.Fatalf("openLocalStore: %v", err)
	}
	legacy, _, err := st.CreateJob(context.Background(), store.CreateJobParams{
		RequestID: "cli-legacy", Title: "legacy", Host: "lin", Workdir: "~/agent-work/example",
	})
	if err != nil {
		st.Close()
		t.Fatalf("seed legacy job: %v", err)
	}
	// Review r2: store.CreateJob matches request_id as sent, so a legacy row stored with
	// surrounding spaces is found by the same padded id and by nothing else.
	padded, _, err := st.CreateJob(context.Background(), store.CreateJobParams{
		RequestID: " cli-padded ", Title: "legacy", Host: "lin", Workdir: "~/agent-work/example",
	})
	st.Close()
	if err != nil {
		t.Fatalf("seed padded legacy job: %v", err)
	}
	for _, c := range []struct {
		reqID  string
		ok     bool
		wantID int64
	}{
		{"cli-legacy", true, legacy.ID},
		{"cli-legacy-new", false, 0},
		{" cli-legacy ", false, 0}, // a new key for store.CreateJob
		{" cli-padded ", true, padded.ID},
		{"cli-padded", false, 0}, // a new key for store.CreateJob
	} {
		var out, errBuf bytes.Buffer
		code := run([]string{
			"job", "create", "--direct", "--config", cfgPath,
			"--title", "legacy", "--host", "lin", "--workdir", "~/agent-work/example",
			"--request-id", c.reqID,
		}, &out, &errBuf)
		if (code == 0) != c.ok {
			t.Fatalf("request_id %q: exit=%d, want ok=%v (stderr=%q)", c.reqID, code, c.ok, errBuf.String())
		}
		if c.ok && !strings.Contains(out.String(), "existing job #"+strconv.FormatInt(c.wantID, 10)) {
			t.Fatalf("resend output %q does not name existing job %d", out.String(), c.wantID)
		}
	}
	st, _, err = openLocalStore(context.Background(), cfgPath, "")
	if err != nil {
		t.Fatalf("openLocalStore: %v", err)
	}
	page, err := st.ListJobs(context.Background(), store.ListJobsFilter{Status: store.StatusQueued, Limit: 1000})
	st.Close()
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	var tildeJobs int
	for _, j := range page.Jobs {
		if strings.HasPrefix(j.Workdir, "~") {
			tildeJobs++
		}
	}
	if tildeJobs != 2 {
		t.Fatalf("~ jobs after resends = %d, want the 2 seeded rows only", tildeJobs)
	}

	// Without a readable fleet.yaml (only --db) the OS is unknown: ~ is still rejected and
	// either absolute form is accepted.
	dbPath := filepath.Join(dir, "nocfg.db")
	missingCfg := filepath.Join(dir, "missing.yaml")
	for i, c := range []struct {
		workdir string
		ok      bool
	}{{"~/x", false}, {"x", false}, {"/srv/x", true}, {`D:\x`, true}} {
		var out, errBuf bytes.Buffer
		code := run([]string{
			"job", "create", "--direct", "--config", missingCfg, "--db", dbPath,
			"--title", "nocfg", "--host", "anything", "--workdir", c.workdir,
			"--request-id", "cli-nocfg-" + string(rune('a'+i)),
		}, &out, &errBuf)
		if (code == 0) != c.ok {
			t.Errorf("workdir %q: exit=%d, want ok=%v (stderr=%q)", c.workdir, code, c.ok, errBuf.String())
		}
	}
}
