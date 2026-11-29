package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Review r2: the workdir rule must be skipped exactly when main would answer from an
// existing row, using the key each path already uses to find it:
//   - off / dry_run: store.CreateJob looks the request_id up as sent (untrimmed);
//   - enforce: the job and held lookups use the trimmed request_id.
// A legacy row with a ~ workdir is returned for the same body, and anything that would
// be a new registration is rejected with no job, hold or gate decision.

const legacyTildeWorkdir = "~/agent-work/example"

func sideEffects(t *testing.T, st *store.Store) (jobs, held, decisions int) {
	t.Helper()
	ctx := context.Background()
	h, err := st.ListHeldJobs(ctx, "all", 1000)
	if err != nil {
		t.Fatalf("ListHeldJobs: %v", err)
	}
	d, err := st.ListGateDecisions(ctx, 1000)
	if err != nil {
		t.Fatalf("ListGateDecisions: %v", err)
	}
	return countJobs(t, st), len(h), len(d)
}

func legacyReq(id string) CreateJobRequest {
	return CreateJobRequest{RequestID: id, Title: "legacy", Agent: "claude", Host: "ubuntu-vm", Workdir: legacyTildeWorkdir}
}

func TestCreateJobResendPaddedLegacyRequestID(t *testing.T) {
	for _, mode := range []string{config.GateModeOff, config.GateModeDryRun, config.GateModeEnforce} {
		t.Run(mode, func(t *testing.T) {
			_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig(), GateMode: mode})
			ctx := context.Background()
			sent := " review-legacy "
			// The key main stored and matches on for this mode.
			key := sent
			if mode == config.GateModeEnforce {
				key = strings.TrimSpace(sent)
			}
			legacy, created, err := st.CreateJob(ctx, store.CreateJobParams{
				RequestID: key, Title: "legacy", Agent: "claude", Host: "ubuntu-vm", Workdir: legacyTildeWorkdir,
			})
			if err != nil || !created {
				t.Fatalf("seed: created=%v err=%v", created, err)
			}
			j0, h0, d0 := sideEffects(t, st)

			for i := 0; i < 2; i++ {
				resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", legacyReq(sent))
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("resend #%d status = %d, want 200 (%s)", i, resp.StatusCode, wdBody(t, resp))
				}
				got := decodeResp[CreateJobResponse](t, resp)
				if got.Created || got.Job.ID != legacy.ID || got.Job.Workdir != legacyTildeWorkdir {
					t.Fatalf("resend #%d = %+v, want existing job %d", i, got.Job, legacy.ID)
				}
			}

			// Similar but new keys for this mode: rejected, no side effects.
			newIDs := []string{" review-legacy-x ", "review-legacy-new"}
			if mode != config.GateModeEnforce {
				// For CreateJob the trimmed form is a different key than the stored one.
				newIDs = append(newIDs, "review-legacy")
			}
			for _, id := range newIDs {
				resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", legacyReq(id))
				if b := wdBody(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(b, "absolute path") {
					t.Fatalf("new request_id %q status = %d, want 400 workdir error (%s)", id, resp.StatusCode, b)
				}
			}
			if j, h, d := sideEffects(t, st); j != j0 || h != h0 || d != d0 {
				t.Fatalf("side effects: jobs %d→%d held %d→%d decisions %d→%d", j0, j, h0, h, d0, d)
			}
		})
	}
}

// In enforce mode, a padded resend of a trimmed hold returns the hold (202) or, for a
// cancelled hold, the existing 409 — never 400 and never a second hold.
func TestCreateJobResendPaddedLegacyHoldEnforce(t *testing.T) {
	_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig(), GateMode: config.GateModeEnforce})
	ctx := context.Background()
	seed := func(id string) *store.HeldJob {
		h, created, err := st.HoldJob(ctx, store.HoldJobParams{
			RequestID: id,
			Payload:   store.CreateJobParams{Title: "legacy held", Agent: "claude", Host: "ubuntu-vm", Workdir: legacyTildeWorkdir},
			Pool:      "claude",
			Reason:    "seeded",
		})
		if err != nil || !created {
			t.Fatalf("seed hold %q: created=%v err=%v", id, created, err)
		}
		return h
	}
	held := seed(" review-held ") // HoldJob stores the trimmed id
	if held.RequestID != "review-held" {
		t.Fatalf("seeded request_id = %q, want trimmed", held.RequestID)
	}
	cancelled := seed("review-cancelled")
	if _, err := st.CancelHeldJob(ctx, cancelled.ID, "test"); err != nil {
		t.Fatalf("CancelHeldJob: %v", err)
	}
	j0, h0, d0 := sideEffects(t, st)

	for _, id := range []string{" review-held ", "review-held"} {
		resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", legacyReq(id))
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("%q status = %d, want 202 (%s)", id, resp.StatusCode, wdBody(t, resp))
		}
		if got := decodeResp[HoldJobResponse](t, resp); got.Created || got.HeldID != held.ID {
			t.Fatalf("%q = %+v, want existing hold %s", id, got, held.ID)
		}
	}
	resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", legacyReq(" review-cancelled "))
	if b := wdBody(t, resp); resp.StatusCode != http.StatusConflict {
		t.Fatalf("cancelled hold resend status = %d, want 409 (%s)", resp.StatusCode, b)
	}
	resp = doJSON(t, http.MethodPost, ts.URL+"/jobs", "", legacyReq(" review-held-new "))
	if b := wdBody(t, resp); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("new id status = %d, want 400 (%s)", resp.StatusCode, b)
	}
	if j, h, d := sideEffects(t, st); j != j0 || h != h0 || d != d0 {
		t.Fatalf("side effects: jobs %d→%d held %d→%d decisions %d→%d", j0, j, h0, h, d0, d)
	}
}

// In enforce mode a job stored under the untrimmed id (as the enforce pass path or
// off / dry_run wrote it) is not found by the pre-Gate lookups. main then returns it when
// the Gate passes (store.CreateJob looks it up untrimmed), but holds a new entry under the
// trimmed id when the Gate holds. The workdir rule follows that: the pass resend returns
// the existing job, and the would-be new hold is 400 with no hold, job or decision.
func TestCreateJobEnforceUntrimmedOnlyJob(t *testing.T) {
	seed := func(t *testing.T, st *store.Store) *store.Job {
		j, created, err := st.CreateJob(context.Background(), store.CreateJobParams{
			RequestID: " review-raw ", Title: "legacy", Agent: "claude", Host: "ubuntu-vm", Workdir: legacyTildeWorkdir,
		})
		if err != nil || !created {
			t.Fatalf("seed: created=%v err=%v", created, err)
		}
		return j
	}

	t.Run("gate passes", func(t *testing.T) {
		_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig(), GateMode: config.GateModeEnforce})
		legacy := seed(t, st)
		j0, h0, d0 := sideEffects(t, st)
		resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", legacyReq(" review-raw "))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", resp.StatusCode, wdBody(t, resp))
		}
		if got := decodeResp[CreateJobResponse](t, resp); got.Created || got.Job.ID != legacy.ID {
			t.Fatalf("resend = %+v, want existing job %d", got.Job, legacy.ID)
		}
		if j, h, d := sideEffects(t, st); j != j0 || h != h0 || d != d0 {
			t.Fatalf("side effects: jobs %d→%d held %d→%d decisions %d→%d", j0, j, h0, h, d0, d)
		}
	})

	t.Run("gate holds", func(t *testing.T) {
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
		seed(t, st)
		j0, h0, d0 := sideEffects(t, st)
		req := legacyReq(" review-raw ")
		req.Pool = "claude"
		resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", req)
		if b := wdBody(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(b, "absolute path") {
			t.Fatalf("status = %d, want 400 workdir error (%s)", resp.StatusCode, b)
		}
		if j, h, d := sideEffects(t, st); j != j0 || h != h0 || d != d0 {
			t.Fatalf("side effects: jobs %d→%d held %d→%d decisions %d→%d", j0, j, h0, h, d0, d)
		}
		// Control: the same request with a valid workdir is held (main's behaviour).
		req.Workdir = "/home/worker/agent-work/x"
		if resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", req); resp.StatusCode != http.StatusAccepted {
			t.Fatalf("valid workdir status = %d, want 202 (%s)", resp.StatusCode, wdBody(t, resp))
		}
	})
}

// A lookup error is not a match: the request fails instead of being answered or created.
func TestCreateJobInvalidWorkdirLookupErrorIsNotSuccess(t *testing.T) {
	for _, mode := range []string{config.GateModeOff, config.GateModeDryRun, config.GateModeEnforce} {
		t.Run(mode, func(t *testing.T) {
			_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig(), GateMode: mode})
			_ = st.Close()
			resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", legacyReq("review-dberr"))
			if resp.StatusCode < 400 {
				t.Fatalf("status = %d, want an error (%s)", resp.StatusCode, wdBody(t, resp))
			}
		})
	}
}

// Empty and whitespace-only request_ids never count as registered; they keep failing
// with 400 whatever the workdir.
func TestCreateJobBlankRequestIDWithInvalidWorkdir(t *testing.T) {
	for _, mode := range []string{config.GateModeOff, config.GateModeDryRun, config.GateModeEnforce} {
		t.Run(mode, func(t *testing.T) {
			_, st, ts := newTestServer(t, Options{InstanceID: "test-workdir", Config: workdirTestConfig(), GateMode: mode})
			for _, id := range []string{"", "   "} {
				resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", legacyReq(id))
				if resp.StatusCode != http.StatusBadRequest {
					t.Fatalf("%q status = %d, want 400 (%s)", id, resp.StatusCode, wdBody(t, resp))
				}
			}
			if j, h, d := sideEffects(t, st); j != 0 || h != 0 || d != 0 {
				t.Fatalf("side effects: jobs=%d held=%d decisions=%d", j, h, d)
			}
		})
	}
}
