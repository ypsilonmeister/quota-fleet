package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func newPlanTestServer(t *testing.T, snap *quota.Snapshot, gateMode string) (*Server, *store.Store) {
	t.Helper()
	enabled := true
	pools := map[string]config.PoolConfig{
		"codex":  {AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
		"claude": {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
	}
	cfg := &config.Config{
		Pools: pools,
		Hosts: map[string]config.HostConfig{"local": {}},
		Agents: map[string]config.AgentConfig{
			"codex":  {Launch: "codex --model {{model}}"},
			"claude": {Launch: "claude --model {{model}}"},
		},
		Quota: config.QuotaConfig{
			GateMode: gateMode,
			Cooldown: config.CooldownConfig{Enabled: &enabled},
		},
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "fleet.db"), store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	srv := NewServer(st, Options{
		Config:           cfg,
		Pools:            pools,
		GateMode:         gateMode,
		SelectorMode:     config.SelectorModeRecord,
		QuotaUsageFormat: quota.FormatV1,
		QuotaStaleAfter:  45 * time.Minute,
		Now:              func() time.Time { return now },
		SnapshotLoader:   func() (*quota.Snapshot, error) { return snap, nil },
		Tokens: []config.APITokenConfig{
			{Token: "read-tok", Name: "reader", Scopes: []string{config.ScopeRead}},
		},
	})
	return srv, st
}

func makePlanSnap(now time.Time, codexPct, claudePct int) *quota.Snapshot {
	wReset := now.Add(72 * time.Hour)
	sReset := now.Add(4 * time.Hour)
	return &quota.Snapshot{
		Format:      quota.FormatV1,
		GeneratedAt: now,
		MeasuredAt:  now,
		Pools: map[string]quota.PoolSnapshot{
			"codex":  {Status: "ok", WeeklyRemainingPercent: codexPct, WeeklyResetAt: &wReset, ShortRemainingPercent: &codexPct, ShortResetAt: &sReset, MeasuredAt: now},
			"claude": {Status: "ok", WeeklyRemainingPercent: claudePct, WeeklyResetAt: &wReset, ShortRemainingPercent: &claudePct, ShortResetAt: &sReset, MeasuredAt: now},
		},
	}
}

func TestPlanDryRunScopeReadAndWriteStillForbidden(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := newPlanTestServer(t, makePlanSnap(now, 80, 60), config.GateModeEnforce)

	// Unauthenticated -> 401
	req := httptest.NewRequest(http.MethodGet, "/plan/dry-run", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", rec.Code)
	}

	// GET with read-only token -> 200
	req = httptest.NewRequest(http.MethodGet, "/plan/dry-run", nil)
	req.Header.Set("Authorization", "Bearer read-tok")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 GET /plan/dry-run with read token, got %d: %s", rec.Code, rec.Body.String())
	}

	// POST /plan/dry-run with read-only token -> 200 (documented read-only POST exception)
	body := `{"candidates":[{"role":"implement","weight":"standard","agent":"codex","model":"gpt-6.2-sol","pool":"codex"}]}`
	req = httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer read-tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 POST /plan/dry-run with read token, got %d: %s", rec.Code, rec.Body.String())
	}

	var out store.PlanResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.SchemaVersion != 1 || len(out.Candidates) != 1 || out.Candidates[0].Outcome != "create" {
		t.Fatalf("unexpected plan response: %+v", out)
	}
	if out.Candidates[0].GuaranteesImmediateExecution {
		t.Fatalf("expected guarantees_immediate_execution=false")
	}

	// Write POST /jobs with same read-only token -> still 403
	req = httptest.NewRequest(http.MethodPost, "/jobs", bytes.NewBufferString(`{"request_id":"r1","title":"t"}`))
	req.Header.Set("Authorization", "Bearer read-tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 POST /jobs with read token, got %d", rec.Code)
	}
}

func TestPlanDryRunValidationAndDomainReject(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := newPlanTestServer(t, makePlanSnap(now, 80, 60), config.GateModeEnforce)

	badBodies := []string{
		`{"unknown_field":true}`,
		`{"history_limit":0}`,
		`{"history_limit":1001}`,
		`{"candidates":[{"role":"bogus"}]}`,
		`{"candidates":[{"weight":"huge"}]}`,
		`{"candidates":[{"parent_id":0}]}`,
		`{"candidates":[{"title":"forbidden"}]}`,
	}
	for _, b := range badBodies {
		req := httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(b))
		req.Header.Set("Authorization", "Bearer read-tok")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body=%s: expected 400, got %d: %s", b, rec.Code, rec.Body.String())
		}
	}

	// Domain reject (undefined pool in v1 + enforce) -> HTTP 200 with candidate outcome="reject"
	req := httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(`{"candidates":[{"pool":"nope","agent":"codex","model":"m"}]}`))
	req.Header.Set("Authorization", "Bearer read-tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for domain reject, got %d: %s", rec.Code, rec.Body.String())
	}
	var out store.PlanResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Candidates) != 1 || out.Candidates[0].Outcome != "reject" {
		t.Fatalf("expected candidate outcome=reject, got %+v", out.Candidates)
	}
}

func TestPlanDryRunRecoverableCooldownZeroSideEffects(t *testing.T) {
	ctx := context.Background()
	future := time.Now().UTC().Add(2 * time.Minute)
	srv, st := newPlanTestServer(t, makePlanSnap(future, 80, 60), config.GateModeEnforce)
	srv.nowFn = func() time.Time { return future }

	if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "trig", Title: "t", Pool: "codex"}); err != nil {
		t.Fatal(err)
	}
	j, _, err := st.Claim(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FailWithCooldown(ctx, j.ID, j.ClaimedBy, "failed", "failed", "quota"); err != nil {
		t.Fatal(err)
	}

	body := `{"candidates":[{"agent":"codex","model":"gpt-6.2-sol","pool":"codex"}]}`
	req := httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer read-tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out store.PlanResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}

	// facts.pools preserves stored cooldown with recovery_pending=true
	foundCooldown := false
	for _, p := range out.Facts.Pools {
		if p.Pool == "codex" && p.Cooldown != nil && p.Cooldown.RecoveryPending {
			foundCooldown = true
		}
	}
	if !foundCooldown {
		t.Fatalf("expected facts.pools[codex].cooldown.recovery_pending=true, got %+v", out.Facts.Pools)
	}
	// candidate uses in-memory recovery -> outcome=create + cooldown_recovery_pending uncertainty
	if len(out.Candidates) != 1 || out.Candidates[0].Outcome != "create" {
		t.Fatalf("expected candidate outcome=create, got %+v", out.Candidates)
	}
	// Persisted cooldown must STILL exist in DB
	var after quota.EvalOptions
	if err := st.ReadCooldowns(ctx, &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Cooldowns) != 1 {
		t.Fatalf("expected persisted cooldown to remain unchanged, got %d", len(after.Cooldowns))
	}
}
