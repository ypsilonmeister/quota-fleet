package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/reviewoutcome/outcometest"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestReviewOutcomesAPI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "x.db")
	st, err := store.Open(ctx, path, store.Options{InstanceID: "i"})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	srv := api.NewServer(st, api.Options{
		Now:                   func() time.Time { return now },
		ReviewOutcomesEnabled: true,
		Tokens: []config.APITokenConfig{
			{Name: "r", Token: "reader", Scopes: []string{config.ScopeRead}},
			{Name: "w", Token: "worker", Scopes: []string{config.ScopeWorker}},
		},
	})
	get := func(url, token string, out any) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatalf("%s: %v: %s", url, err, rec.Body)
			}
		}
		return rec.Code
	}

	var empty map[string]any
	if code := get("/review-outcomes", "reader", &empty); code != 200 {
		t.Fatalf("status %d", code)
	}
	totals := empty["totals"].(map[string]any)
	if empty["enabled"] != true || empty["basis"] != "pr_outcome_proxy" || totals["agreement"] != nil ||
		len(empty["mismatches"].([]any)) != 0 || len(empty["decision1"].([]any)) != 0 {
		t.Fatalf("empty = %v", empty)
	}
	if code := get("/review-outcomes", "worker", nil); code != http.StatusForbidden {
		t.Fatalf("worker status %d", code)
	}
	for _, q := range []string{"from=x", "to=2026-12-01", "from=2026-12-02T00:00:00Z&to=2026-12-02T00:00:00Z"} {
		if code := get("/review-outcomes?"+q, "reader", nil); code != http.StatusBadRequest {
			t.Errorf("%s: status %d", q, code)
		}
	}

	db := outcometest.DB(t, path)
	outcometest.Seed(t, db, outcometest.Review{JobID: 1, PR: 7, Verdict: "ok_to_merge", ReviewedCommit: "a",
		CapturedAt: now.Add(-48 * time.Hour), Agent: "codex", Model: "gpt-5"})
	var before api.ChainDetailResponse
	if get("/chains/run-1", "reader", &before); before.PROutcome != nil || before.Run == nil {
		t.Fatalf("untracked run = %+v", before)
	}
	if err := st.SyncPROutcomeCandidates(ctx, now); err != nil {
		t.Fatal(err)
	}
	due, err := st.ListDuePROutcomes(ctx, now, 1)
	if err != nil || len(due) != 1 {
		t.Fatal(err)
	}
	decided := now.Add(-24 * time.Hour)
	o := *due[0]
	o.State, o.DecidedAt, o.ObservedAt, o.HeadSHA = "closed", &decided, &now, "h"
	if err := st.SavePRObservation(ctx, o, func(string) string { return "none" }); err != nil {
		t.Fatal(err)
	}
	var got api.ReviewOutcomesResponse
	get("/review-outcomes", "reader", &got)
	if got.Totals.Counts.OKThenClosed != 1 || len(got.Mismatches) != 1 || got.Mismatches[0].PR != 7 ||
		got.ByReviewer[0].Family != "gpt" || !got.From.Equal(now.Add(-90*24*time.Hour)) {
		t.Fatalf("got = %+v", got)
	}
	get("/review-outcomes?to="+decided.Format(time.RFC3339), "reader", &got)
	if got.Totals.Evaluated != 0 {
		t.Fatal("to must be exclusive")
	}
	var after api.ChainDetailResponse
	get("/chains/run-1", "reader", &after)
	if after.PROutcome == nil || after.PROutcome.State != "closed" || after.Run.Status != before.Run.Status || len(after.Steps) != len(before.Steps) {
		t.Fatalf("detail = %+v", after.PROutcome)
	}
}
