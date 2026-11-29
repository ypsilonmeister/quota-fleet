package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// workdirTestConfig has one Linux and one Windows host, each with an absolute workdir_root.
func workdirTestConfig() *config.Config {
	return &config.Config{
		InstanceID: "test-workdir",
		Hosts: map[string]config.HostConfig{
			"ubuntu-vm": {Transport: "ssh", OS: "linux", WorkdirRoot: "/home/worker/agent-work"},
			"home-win":  {Transport: "ssh", OS: "windows", WorkdirRoot: `C:\Users\worker\agent-work`},
		},
	}
}

func countJobs(t *testing.T, st *store.Store) int {
	t.Helper()
	n := 0
	for _, status := range []store.Status{store.StatusQueued, store.StatusWaiting, store.StatusDraft} {
		page, err := st.ListJobs(context.Background(), store.ListJobsFilter{Status: status, Limit: 100})
		if err != nil {
			t.Fatalf("ListJobs: %v", err)
		}
		n += len(page.Jobs)
	}
	return n
}

// wdBody returns the "error" field of a JSON error body, or the raw body otherwise.
func wdBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var e ErrorResponse
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return e.Error
	}
	return string(b)
}

// Issue #34: a ~/ workdir was accepted at registration and silently lost sandbox_flag at launch.
func TestCreateJobRejectsTildeWorkdir(t *testing.T) {
	_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig()})
	resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
		RequestID: "req-tilde-1",
		Title:     "tilde workdir",
		Agent:     "claude",
		Host:      "ubuntu-vm",
		Workdir:   "~/agent-work/issue-34",
	})
	body := wdBody(t, resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /jobs with ~/ workdir status = %d, want 400 (%s)", resp.StatusCode, body)
	}
	for _, want := range []string{"invalid input", "absolute path on the linux host", `"~" is not expanded`} {
		if !strings.Contains(body, want) {
			t.Errorf("error %q does not contain %q", body, want)
		}
	}
	if n := countJobs(t, st); n != 0 {
		t.Fatalf("jobs created = %d, want 0", n)
	}
}

func TestCreateJobWorkdirByHostOS(t *testing.T) {
	_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig()})
	cases := []struct {
		host, workdir string
		want          int
	}{
		// Linux host.
		{"ubuntu-vm", "/home/worker/agent-work/job-a", http.StatusCreated},
		{"ubuntu-vm", "/srv/outside-root", http.StatusCreated}, // root-outside absolute stays allowed
		{"ubuntu-vm", "", http.StatusCreated},                  // default <workdir_root>/job-<id>
		{"ubuntu-vm", "~", http.StatusBadRequest},
		{"ubuntu-vm", "~/", http.StatusBadRequest},
		{"ubuntu-vm", "agent-work/x", http.StatusBadRequest},
		{"ubuntu-vm", "/home/worker/agent-work/../x", http.StatusBadRequest},
		{"ubuntu-vm", `C:\Users\worker\agent-work\x`, http.StatusBadRequest},
		// Windows host: a Linux server must not reject a Windows absolute path.
		{"home-win", `C:\Users\worker\agent-work\job-b`, http.StatusCreated},
		{"home-win", "c:/users/worker/agent-work/job-c", http.StatusCreated},
		{"home-win", `C:work`, http.StatusBadRequest},
		{"home-win", `\Users\worker`, http.StatusBadRequest},
		{"home-win", "/home/worker/agent-work/x", http.StatusBadRequest},
		{"home-win", `~\agent-work`, http.StatusBadRequest},
		{"home-win", `\\server\share\work`, http.StatusBadRequest},
		// Host not in fleet.yaml: either absolute form, never ~ or relative.
		{"unknown-host", "/srv/x", http.StatusCreated},
		{"unknown-host", `D:\x`, http.StatusCreated},
		{"unknown-host", "~/x", http.StatusBadRequest},
		{"", "x/y", http.StatusBadRequest},
	}
	wantJobs := 0
	for i, tc := range cases {
		resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
			RequestID: "req-os-" + itoa(int64(i)),
			Title:     "os case",
			Agent:     "claude",
			Host:      tc.host,
			Workdir:   tc.workdir,
		})
		body := wdBody(t, resp)
		if resp.StatusCode != tc.want {
			t.Errorf("host=%q workdir=%q status = %d, want %d (%s)", tc.host, tc.workdir, resp.StatusCode, tc.want, body)
		}
		if tc.want == http.StatusCreated {
			wantJobs++
		}
	}
	if n := countJobs(t, st); n != wantJobs {
		t.Fatalf("jobs = %d, want %d", n, wantJobs)
	}
}

// The workdir is checked before the parent lookup, so a child job is rejected the same way.
func TestCreateJobWithParentRejectsInvalidWorkdir(t *testing.T) {
	_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig()})
	resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
		RequestID: "req-parent", Title: "parent", Host: "ubuntu-vm", Workdir: "/home/worker/agent-work/p",
	})
	parent := decodeResp[CreateJobResponse](t, resp)
	pid := parent.Job.ID
	resp = doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
		RequestID: "req-child", Title: "child", Host: "ubuntu-vm", Workdir: "~/agent-work/p", ParentID: &pid,
	})
	if body := wdBody(t, resp); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("child status = %d, want 400 (%s)", resp.StatusCode, body)
	}
	resp = doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
		RequestID: "req-child-ok", Title: "child", Host: "ubuntu-vm", Workdir: "/home/worker/agent-work/p", ParentID: &pid,
	})
	if body := wdBody(t, resp); resp.StatusCode != http.StatusCreated {
		t.Fatalf("valid child status = %d, want 201 (%s)", resp.StatusCode, body)
	}
	if n := countJobs(t, st); n != 2 {
		t.Fatalf("jobs = %d, want 2", n)
	}
}

// A repeated request_id with a valid workdir keeps returning the existing job (idempotency).
func TestCreateJobWorkdirIdempotentRepeat(t *testing.T) {
	_, _, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig()})
	req := CreateJobRequest{RequestID: "req-idem", Title: "idem", Host: "home-win", Workdir: `C:\Users\worker\agent-work\idem`}
	first := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", req)
	if first.StatusCode != http.StatusCreated {
		t.Fatalf("first status = %d", first.StatusCode)
	}
	created := decodeResp[CreateJobResponse](t, first)
	second := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", req)
	if second.StatusCode != http.StatusOK {
		t.Fatalf("repeat status = %d, want 200", second.StatusCode)
	}
	again := decodeResp[CreateJobResponse](t, second)
	if again.Created || again.Job.ID != created.Job.ID || again.Job.Workdir != req.Workdir {
		t.Fatalf("repeat = %+v, want existing job %d", again, created.Job.ID)
	}
}

// In gate_mode=enforce an exhausted pool holds the job; an invalid workdir must be rejected
// before the Gate, leaving no hold and no gate decision behind.
func TestCreateJobInvalidWorkdirLeavesNoHold(t *testing.T) {
	now := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	resetAt := now.Add(48 * time.Hour)
	shortZero := 0
	_, st, ts := newTestServer(t, Options{
		InstanceID: "test-workdir",
		Config:     workdirTestConfig(),
		GateMode:   config.GateModeEnforce,
		Pools:      map[string]config.PoolConfig{"claude": {Provider: "anthropic"}},
		Now:        func() time.Time { return now },
		SnapshotLoader: func() (*quota.Snapshot, error) {
			return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
				"claude": {WeeklyRemainingPercent: 0, WeeklyResetAt: &resetAt, ShortRemainingPercent: &shortZero, MeasuredAt: now},
			}}, nil
		},
	})
	ctx := context.Background()

	resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
		RequestID: "req-hold-bad", Title: "bad", Pool: "claude", Host: "ubuntu-vm", Workdir: "~/agent-work/x",
	})
	if body := wdBody(t, resp); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid workdir status = %d, want 400 (%s)", resp.StatusCode, body)
	}
	held, err := st.ListHeldJobs(ctx, "", 100)
	if err != nil {
		t.Fatalf("ListHeldJobs: %v", err)
	}
	decisions, err := st.ListGateDecisions(ctx, 100)
	if err != nil {
		t.Fatalf("ListGateDecisions: %v", err)
	}
	if len(held) != 0 || len(decisions) != 0 || countJobs(t, st) != 0 {
		t.Fatalf("side effects after rejected workdir: held=%d decisions=%d jobs=%d", len(held), len(decisions), countJobs(t, st))
	}

	// The same request with an absolute workdir is held as before.
	resp = doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
		RequestID: "req-hold-bad", Title: "bad", Pool: "claude", Host: "ubuntu-vm", Workdir: "/home/worker/agent-work/x",
	})
	if body := wdBody(t, resp); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("valid workdir status = %d, want 202 (%s)", resp.StatusCode, body)
	}
}

func TestCreateChainRejectsInvalidWorkdir(t *testing.T) {
	_, st, ts := newTestServer(t, Options{
		InstanceID: "test-workdir",
		Config:     workdirTestConfig(),
		Chains:     ChainOptions{MaxRoundsCap: 10},
	})
	for i, ws := range []map[string]any{
		{"host": "ubuntu-vm", "workdir": "~/agent-work/chain"},
		{"host": "ubuntu-vm", "workdir": "agent-work/chain"},
		{"host": "home-win", "workdir": `C:chain`},
		{"host": "home-win", "workdir": "/home/worker/agent-work/chain"},
	} {
		b := chainBody("c-wd-bad-"+itoa(int64(i)), nil)
		b["workspace"] = ws
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "", b)
		body := wdBody(t, resp)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "workspace.workdir") {
			t.Errorf("workspace %v: status = %d, want 400 mentioning workspace.workdir (%s)", ws, resp.StatusCode, body)
		}
	}
	if n := countJobs(t, st); n != 0 {
		t.Fatalf("jobs created by rejected chains = %d, want 0", n)
	}
	page, err := st.ListChainRunsPage(context.Background(), store.ListChainRunsFilter{Limit: 10})
	if err != nil || len(page.Runs) != 0 {
		t.Fatalf("chain runs after rejection = %+v err=%v", page, err)
	}
	for i, ws := range []map[string]any{
		{"host": "ubuntu-vm", "workdir": "/home/worker/agent-work/chain"},
		{"host": "home-win", "workdir": `C:\Users\worker\agent-work\chain`},
	} {
		b := chainBody("c-wd-ok-"+itoa(int64(i)), nil)
		b["workspace"] = ws
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "", b)
		if body := wdBody(t, resp); resp.StatusCode != http.StatusCreated {
			t.Errorf("workspace %v: status = %d, want 201 (%s)", ws, resp.StatusCode, body)
		}
	}
}

// Review r1: a linux directory name may contain a backslash. Such an external absolute
// path is registered as before (the sandbox policy simply never relaxes it).
func TestCreateJobAcceptsLinuxBackslashName(t *testing.T) {
	_, _, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig()})
	wd := `/srv/projects/team\archive`
	resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
		RequestID: "req-bs", Title: "backslash", Agent: "claude", Host: "ubuntu-vm", Workdir: wd,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", resp.StatusCode, wdBody(t, resp))
	}
	if got := decodeResp[CreateJobResponse](t, resp); got.Job.Workdir != wd {
		t.Fatalf("workdir = %q, want %q", got.Job.Workdir, wd)
	}
}

// Review r1: a job registered before Issue #34 with a ~ workdir must still be returned by
// a resend with the same request_id and body (docs/02 idempotency), in every gate mode.
// A new request_id with the same workdir is still rejected.
func TestCreateJobResendOfLegacyTildeJob(t *testing.T) {
	for _, mode := range []string{config.GateModeOff, config.GateModeDryRun, config.GateModeEnforce} {
		t.Run(mode, func(t *testing.T) {
			_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig(), GateMode: mode})
			ctx := context.Background()
			// Simulates a row written by main before the rule existed (Store does not validate).
			legacy, created, err := st.CreateJob(ctx, store.CreateJobParams{
				RequestID: "req-legacy", Title: "legacy", Agent: "claude", Host: "ubuntu-vm", Workdir: "~/agent-work/example",
			})
			if err != nil || !created {
				t.Fatalf("seed legacy job: created=%v err=%v", created, err)
			}
			req := CreateJobRequest{RequestID: "req-legacy", Title: "legacy", Agent: "claude", Host: "ubuntu-vm", Workdir: "~/agent-work/example"}
			resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", req)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("resend status = %d, want 200 (%s)", resp.StatusCode, wdBody(t, resp))
			}
			got := decodeResp[CreateJobResponse](t, resp)
			if got.Created || got.Job.ID != legacy.ID {
				t.Fatalf("resend = %+v, want existing job %d", got, legacy.ID)
			}
			// A request_id differing only in surrounding spaces follows each mode's lookup
			// key (review r2): store.CreateJob (off / dry_run) matches it as sent, so it is a
			// new registration and is validated; enforce matches the trimmed id and returns
			// the existing job, as on main.
			req.RequestID = " req-legacy "
			resp = doJSON(t, http.MethodPost, ts.URL+"/jobs", "", req)
			if mode == config.GateModeEnforce {
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("padded request_id status = %d, want 200 (%s)", resp.StatusCode, wdBody(t, resp))
				}
				if got := decodeResp[CreateJobResponse](t, resp); got.Created || got.Job.ID != legacy.ID {
					t.Fatalf("padded resend = %+v, want existing job %d", got, legacy.ID)
				}
			} else if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("padded request_id status = %d, want 400 (%s)", resp.StatusCode, wdBody(t, resp))
			}
			req.RequestID = "req-legacy-new"
			if resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", req); resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("new request_id status = %d, want 400 (%s)", resp.StatusCode, wdBody(t, resp))
			}
			if n := countJobs(t, st); n != 1 {
				t.Fatalf("jobs = %d, want 1", n)
			}
		})
	}
}

// Review r1: in enforce mode a hold created before Issue #34 with a ~ workdir is returned
// (202, created=false) on resend, without a second hold.
func TestCreateJobResendOfLegacyTildeHold(t *testing.T) {
	_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig(), GateMode: config.GateModeEnforce})
	ctx := context.Background()
	held, created, err := st.HoldJob(ctx, store.HoldJobParams{
		RequestID: "req-legacy-held",
		Payload:   store.CreateJobParams{Title: "legacy held", Agent: "claude", Host: "ubuntu-vm", Workdir: "~/agent-work/example"},
		Pool:      "claude",
		Reason:    "seeded",
	})
	if err != nil || !created {
		t.Fatalf("seed legacy hold: created=%v err=%v", created, err)
	}
	resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
		RequestID: "req-legacy-held", Title: "legacy held", Agent: "claude", Host: "ubuntu-vm", Workdir: "~/agent-work/example",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("resend status = %d, want 202 (%s)", resp.StatusCode, wdBody(t, resp))
	}
	got := decodeResp[HoldJobResponse](t, resp)
	if got.Created || got.HeldID != held.ID {
		t.Fatalf("resend = %+v, want existing hold %s", got, held.ID)
	}
	all, err := st.ListHeldJobs(ctx, "", 100)
	if err != nil || len(all) != 1 || countJobs(t, st) != 0 {
		t.Fatalf("after resend: held=%d err=%v jobs=%d, want 1 hold and no job", len(all), err, countJobs(t, st))
	}
}

// Review r1: a chain run registered before Issue #34 with a ~ workspace.workdir is
// returned (200) for the same definition and owner, and a different definition under the
// same request_id is still 409, not 400.
func TestCreateChainResendOfLegacyTildeRun(t *testing.T) {
	_, st, ts := newTestServer(t, Options{
		InstanceID: "test-workdir",
		Config:     workdirTestConfig(),
		Chains:     ChainOptions{MaxRoundsCap: 10},
	})
	ctx := context.Background()
	body := chainBody("c-legacy", nil)
	body["workspace"] = map[string]any{"host": "ubuntu-vm", "workdir": "~/agent-work/chain"}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	def, err := chain.ParseDefinition(raw, 10)
	if err != nil {
		t.Fatalf("ParseDefinition: %v", err)
	}
	defJSON, defHash, err := def.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	runID, err := chain.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	// Simulates a run written by main before the rule existed.
	run, created, err := st.CreateChainRun(ctx, store.CreateChainRunParams{
		RequestID: def.RequestID, Title: def.Title, Scope: def.Scope,
		DefinitionJSON: defJSON, DefinitionHash: defHash, DefinitionVersion: chain.DefinitionVersion,
		MaxRounds: def.MaxRounds, MaxSteps: chain.MaxSteps(def.MaxRounds), RunID: runID,
		FirstStep: store.ChainStepImplement,
		First: store.ChainStepWrite{Params: store.CreateJobParams{
			Title: "t", Agent: "codex", Host: "ubuntu-vm", Workdir: "~/agent-work/chain", Instructions: "implement",
		}},
	})
	if err != nil || !created {
		t.Fatalf("seed legacy run: created=%v err=%v", created, err)
	}

	resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resend status = %d, want 200 (%s)", resp.StatusCode, wdBody(t, resp))
	}
	detail := decodeResp[ChainDetailResponse](t, resp)
	if detail.Run.ID != run.ID || detail.Created == nil || *detail.Created {
		t.Fatalf("resend returned run %q created=%v, want existing %s", detail.Run.ID, detail.Created, run.ID)
	}

	body["title"] = "changed"
	resp = doJSON(t, http.MethodPost, ts.URL+"/chains", "", body)
	if b := wdBody(t, resp); resp.StatusCode != http.StatusConflict {
		t.Fatalf("changed definition status = %d, want 409 (%s)", resp.StatusCode, b)
	}

	body["request_id"] = "c-legacy-new"
	resp = doJSON(t, http.MethodPost, ts.URL+"/chains", "", body)
	if b := wdBody(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(b, "workspace.workdir") {
		t.Fatalf("new chain with ~ workdir status = %d, want 400 (%s)", resp.StatusCode, b)
	}
}
