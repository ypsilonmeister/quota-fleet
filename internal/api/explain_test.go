package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestExplainAuthorizationAndPathValidation(t *testing.T) {
	srv, st, _ := newTestServer(t, Options{Tokens: []config.APITokenConfig{
		{Name: "read", Token: "tok-read", Scopes: []string{config.ScopeRead}},
		{Name: "worker", Token: "tok-worker", Scopes: []string{config.ScopeWorker}},
	}})
	job, _, err := st.CreateJob(context.Background(), store.CreateJobParams{RequestID: "draft", Title: "private-sentinel", Draft: true})
	if err != nil {
		t.Fatal(err)
	}
	valid := fmt.Sprintf("/jobs/%d/explain", job.ID)
	paths := []string{"/jobs//explain", "/jobs/./explain", "/jobs/../explain", "/jobs/%2e%2e/explain", "/jobs/0/explain", "/jobs/-1/explain",
		"/jobs/01/explain", "/jobs/+1/explain", "/jobs/9223372036854775808/explain", "/jobs/%31/explain", "/jobs/%2f/explain",
		"/jobs/%5c/explain", "/jobs/%00/explain", "//jobs/1/explain", "/./jobs/1/explain", "/gate/./held/held-0000000000000000/explain", "/jobs/1/explain/", "/jobs/1/%65xplain",
		"/gate//held/held-0000000000000000/explain", "/gate/held/held-000000000000000A/explain",
		"/gate/held/held-0/explain", "/gate/held/private-sentinel/explain"}
	for _, p := range append([]string{valid}, paths...) {
		for _, auth := range []struct {
			token string
			code  int
		}{{"", 401}, {"invalid", 401}, {"tok-worker", 403}, {"tok-read", 200}} {
			t.Run(p+"/"+auth.token, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, p, nil)
				if auth.token != "" {
					req.Header.Set("Authorization", "Bearer "+auth.token)
				}
				res := httptest.NewRecorder()
				srv.ServeHTTP(res, req)
				want := auth.code
				if p != valid && want == 200 {
					want = 400
				}
				if res.Code != want || res.Header().Get("Location") != "" || strings.Contains(res.Body.String(), "private-sentinel") {
					t.Fatalf("status=%d location=%q body=%s want=%d", res.Code, res.Header().Get("Location"), res.Body, want)
				}
			})
		}
	}
	for _, p := range []string{"/jobs/99/explain", "/gate/held/held-0000000000000000/explain"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer tok-read")
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		if res.Code != 404 || !strings.HasPrefix(res.Header().Get("Content-Type"), "application/json") ||
			strings.TrimSpace(res.Body.String()) != `{"code":"explain_target_not_found"}` {
			t.Fatalf("unexpected not found result: %d %s", res.Code, res.Body)
		}
	}
}

func TestExplainSnapshotReadFailureAndDatabaseFailure(t *testing.T) {
	var reads int
	srv, st, _ := newTestServer(t, Options{GateMode: "enforce", QuotaUsageFormat: quota.FormatV1,
		Pools: map[string]config.PoolConfig{"p": {}},
		SnapshotLoader: func() (*quota.Snapshot, error) {
			reads++
			return nil, &quota.ParseError{Code: "read_error", Err: errors.New("private-sentinel")}
		}})
	h, _, err := st.HoldJob(context.Background(), store.HoldJobParams{RequestID: "1", Pool: "p", Payload: store.CreateJobParams{Title: "private-sentinel", Pool: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/gate/held/"+h.ID+"/explain", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != 200 || reads != 1 || strings.Contains(rr.Body.String(), "private-sentinel") {
		t.Fatalf("status=%d reads=%d body=%s", rr.Code, reads, rr.Body)
	}
	var out store.ExplainResult
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Blockers) != 2 || out.Blockers[1].Code != "quota_unknown" || out.Blockers[1].Evidence[0].Classification != "read_error" {
		t.Fatalf("blockers=%+v", out.Blockers)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != 500 || strings.TrimSpace(rr.Body.String()) != `{"code":"explain_failed"}` {
		t.Fatalf("DB failure status=%d body=%s", rr.Code, rr.Body)
	}
}

func TestExplainPreservesCooldownAndRetryAfter(t *testing.T) {
	fx := newMetaCooldownRecoveryFixture(t)
	ctx := context.Background()
	before, err := fx.st.GetJob(ctx, fx.jobID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		res := doJSON(t, http.MethodGet, fmt.Sprintf("%s/jobs/%d/explain", fx.ts.URL, fx.jobID), "tok-read", nil)
		var out store.ExplainResult
		err = json.NewDecoder(res.Body).Decode(&out)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || !out.ObservedAt.Equal(fx.fixedNow) {
			t.Fatalf("result=%+v status=%d err=%v", out, res.StatusCode, err)
		}
		var blockers, obs []string
		for _, r := range out.Blockers {
			blockers = append(blockers, r.Code)
		}
		for _, r := range out.Observations {
			obs = append(obs, r.Code)
		}
		if !reflect.DeepEqual(blockers, []string{"quota_cooldown", "requeue_gate_unavailable", "retry_after"}) ||
			!reflect.DeepEqual(obs, []string{"quota_snapshot_recovered"}) {
			t.Fatalf("blockers=%v observations=%v", blockers, obs)
		}
	}
	after, err := fx.st.GetJob(ctx, fx.jobID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("job changed after Explain (err=%v)", err)
	}
	cd, err := fx.st.ListCooldowns(ctx)
	if err != nil || len(cd) != 1 || !reflect.DeepEqual(cd[0], fx.cooldown) {
		t.Fatalf("cooldown changed after Explain (err=%v)", err)
	}
}
