package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func newPlanTestServerWithPath(t *testing.T, snap *quota.Snapshot, gateMode, selectorMode string, agents map[string]config.AgentConfig) (*Server, *store.Store, string) {
	t.Helper()
	enabled := true
	pools := map[string]config.PoolConfig{
		"codex":  {AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
		"claude": {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
	}
	if agents == nil {
		agents = map[string]config.AgentConfig{
			"codex":  {Launch: "codex --model {{model}}"},
			"claude": {Launch: "claude --model {{model}}"},
		}
	}
	cfg := &config.Config{
		Pools:  pools,
		Hosts:  map[string]config.HostConfig{"local": {}},
		Agents: agents,
		Quota: config.QuotaConfig{
			GateMode: gateMode,
			Cooldown: config.CooldownConfig{Enabled: &enabled},
		},
	}
	dbPath := filepath.Join(t.TempDir(), "fleet.db")
	st, err := store.Open(context.Background(), dbPath, store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	srv := NewServer(st, Options{
		Config:           cfg,
		Pools:            pools,
		GateMode:         gateMode,
		SelectorMode:     selectorMode,
		QuotaUsageFormat: quota.FormatV1,
		QuotaStaleAfter:  45 * time.Minute,
		Now:              func() time.Time { return now },
		SnapshotLoader:   func() (*quota.Snapshot, error) { return snap, nil },
		Tokens: []config.APITokenConfig{
			{Token: "read-tok", Name: "reader", Scopes: []string{config.ScopeRead}},
		},
	})
	return srv, st, dbPath
}

func newPlanTestServer(t *testing.T, snap *quota.Snapshot, gateMode string) (*Server, *store.Store) {
	srv, st, _ := newPlanTestServerWithPath(t, snap, gateMode, config.SelectorModeRecord, nil)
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

func dumpPlanTables(t *testing.T, dbPath string) map[string]string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tables := []struct {
		name  string
		order string
	}{
		{"jobs", "id"},
		{"held_jobs", "id"},
		{"gate_decisions", "id"},
		{"pool_cooldowns", "pool"},
		{"decision_log", "id"},
		{"signal_outbox", "id"},
	}
	out := make(map[string]string, len(tables))
	for _, tbl := range tables {
		rows, err := db.Query("SELECT * FROM " + tbl.name + " ORDER BY " + tbl.order)
		if err != nil {
			t.Fatalf("dump %s: %v", tbl.name, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		var sb strings.Builder
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			for i, v := range vals {
				if i > 0 {
					sb.WriteByte('|')
				}
				fmt.Fprintf(&sb, "%v", v)
			}
			sb.WriteByte('\n')
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		out[tbl.name] = sb.String()
	}
	return out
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

func TestPlanDryRunAbsentWeeklyVsRealZero(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	wReset := now.Add(72 * time.Hour).Format(time.RFC3339)
	sReset := now.Add(4 * time.Hour).Format(time.RFC3339)

	rawV1 := fmt.Sprintf(`{
		"schema_version": 1,
		"generated_at": %q,
		"pools": {
			"codex": {
				"status": "error",
				"error": "probe_timeout",
				"weekly": null,
				"short": null,
				"measured_at": null
			},
			"claude": {
				"status": "ok",
				"weekly": {"remaining_percent": 0, "reset_at": %q},
				"short": {"remaining_percent": 50, "reset_at": %q, "window": "5h"},
				"measured_at": %q
			}
		}
	}`, now.Format(time.RFC3339), wReset, sReset, now.Format(time.RFC3339))

	snap, err := quota.ParseUsageJSONV1([]byte(rawV1))
	if err != nil {
		t.Fatalf("ParseUsageJSONV1: %v", err)
	}
	if !snap.Pools["codex"].WeeklyAbsent {
		t.Fatalf("expected codex WeeklyAbsent=true")
	}
	if snap.Pools["claude"].WeeklyAbsent || snap.Pools["claude"].WeeklyRemainingPercent != 0 {
		t.Fatalf("expected claude observed zero, got %+v", snap.Pools["claude"])
	}

	srv, _ := newPlanTestServer(t, snap, config.GateModeEnforce)
	srv.nowFn = func() time.Time { return now }

	body := `{"candidates":[
		{"agent":"codex","model":"gpt-6.2-sol","pool":"codex"},
		{"agent":"claude","model":"claude-sonnet-5-5","pool":"claude"}
	]}`
	req := httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer read-tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify raw JSON distinguishes null (absent) from 0 (observed zero) in both facts and candidate Gate.
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	cands := raw["candidates"].([]any)

	// Candidate 0 (codex): status="unknown", weekly_remaining_percent=null
	c0Gate := cands[0].(map[string]any)["gate"].(map[string]any)
	c0Pool := c0Gate["pools"].([]any)[0].(map[string]any)
	if c0Pool["status"] != "unknown" {
		t.Fatalf("expected codex candidate gate pool status=unknown, got %v", c0Pool["status"])
	}
	c0Snap := c0Pool["snapshot"].(map[string]any)
	if v, present := c0Snap["weekly_remaining_percent"]; !present || v != nil {
		t.Fatalf("expected absent weekly to serialize as explicit JSON null, got present=%t val=%#v", present, v)
	}

	// Candidate 1 (claude): status="exhausted", weekly_remaining_percent=0 (non-null)
	c1Gate := cands[1].(map[string]any)["gate"].(map[string]any)
	c1Pool := c1Gate["pools"].([]any)[0].(map[string]any)
	if c1Pool["status"] != "exhausted" {
		t.Fatalf("expected claude candidate gate pool status=exhausted, got %v", c1Pool["status"])
	}
	c1Snap := c1Pool["snapshot"].(map[string]any)
	if v, ok := c1Snap["weekly_remaining_percent"].(float64); !ok || v != 0 {
		t.Fatalf("expected observed zero weekly to serialize as 0, got %#v", c1Snap["weekly_remaining_percent"])
	}

	// Verify typed decoding as well.
	var typed store.PlanResult
	if err := json.Unmarshal(rec.Body.Bytes(), &typed); err != nil {
		t.Fatal(err)
	}
	if typed.Candidates[0].Gate.Pools[0].Snapshot.WeeklyRemainingPercent != nil {
		t.Fatalf("expected nil pointer for absent weekly, got %v", *typed.Candidates[0].Gate.Pools[0].Snapshot.WeeklyRemainingPercent)
	}
	if p := typed.Candidates[1].Gate.Pools[0].Snapshot.WeeklyRemainingPercent; p == nil || *p != 0 {
		t.Fatalf("expected pointer to 0 for observed zero, got %v", p)
	}
}

func TestPlanDryRunCooldownUncertaintyScopedAndActiveOnly(t *testing.T) {
	ctx := context.Background()
	future := time.Now().UTC().Add(2 * time.Minute)
	srv, st, dbPath := newPlanTestServerWithPath(t, makePlanSnap(future, 80, 60), config.GateModeEnforce, config.SelectorModeRecord, nil)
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

	body := `{"candidates":[
		{"agent":"claude","model":"claude-sonnet-5-5","pool":"claude"},
		{"agent":"codex","model":"gpt-6.2-sol","pool":"codex"}
	]}`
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

	// Fleet-level observation reports codex cooldown recovery_pending=true.
	foundCooldown := false
	for _, p := range out.Facts.Pools {
		if p.Pool == "codex" && p.Cooldown != nil && p.Cooldown.RecoveryPending {
			foundCooldown = true
		}
	}
	if !foundCooldown || !slices.Contains(out.Uncertainties, "cooldown_recovery_pending") {
		t.Fatalf("expected fleet-wide codex cooldown recovery_pending, pools=%+v uncertainties=%v", out.Facts.Pools, out.Uncertainties)
	}
	// Candidate 0 (claude-only) must NOT get codex's cooldown_recovery_pending.
	if out.Candidates[0].Outcome != "create" {
		t.Fatalf("expected claude create, got %+v", out.Candidates[0])
	}
	if slices.Contains(out.Candidates[0].Uncertainties, "cooldown_recovery_pending") {
		t.Fatalf("unrelated claude candidate must not include cooldown_recovery_pending: %v", out.Candidates[0].Uncertainties)
	}
	// Candidate 1 (codex-only) MUST get cooldown_recovery_pending.
	if out.Candidates[1].Outcome != "create" || !slices.Contains(out.Candidates[1].Uncertainties, "cooldown_recovery_pending") {
		t.Fatalf("affected codex candidate must be create with cooldown_recovery_pending: %+v", out.Candidates[1])
	}

	// Now expire the cooldown row while leaving cleared_at NULL.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE pool_cooldowns SET active_until = ?, cleared_at = NULL WHERE pool = 'codex'`,
		future.Add(-30*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	req = httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer read-tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var expOut store.PlanResult
	if err := json.Unmarshal(rec.Body.Bytes(), &expOut); err != nil {
		t.Fatal(err)
	}
	for _, p := range expOut.Facts.Pools {
		if p.Pool == "codex" && p.Cooldown != nil {
			t.Fatalf("expired cooldown must not appear in facts.pools: %+v", p.Cooldown)
		}
	}
	if slices.Contains(expOut.Uncertainties, "cooldown_recovery_pending") {
		t.Fatalf("expired cooldown must not appear in fleet uncertainties: %v", expOut.Uncertainties)
	}
	for i, c := range expOut.Candidates {
		if slices.Contains(c.Uncertainties, "cooldown_recovery_pending") {
			t.Fatalf("candidate %d must not include cooldown_recovery_pending for expired row: %v", i, c.Uncertainties)
		}
	}
}

func TestPlanDryRunZeroSideEffectsFullTableDiff(t *testing.T) {
	ctx := context.Background()
	future := time.Now().UTC().Add(2 * time.Minute)
	srv, st, dbPath := newPlanTestServerWithPath(t, makePlanSnap(future, 80, 0), config.GateModeEnforce, config.SelectorModeRecord, nil)
	srv.nowFn = func() time.Time { return future }

	// Populate jobs, held_jobs, pool_cooldowns, signal_outbox.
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
	if _, _, err := st.HoldJob(ctx, store.HoldJobParams{
		RequestID: "held-1",
		Pool:      "claude",
		Payload:   store.CreateJobParams{RequestID: "held-1", Title: "h", Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude"},
		Reason:    "exhausted",
	}); err != nil {
		t.Fatal(err)
	}

	before := dumpPlanTables(t, dbPath)

	// GET /plan/dry-run
	req := httptest.NewRequest(http.MethodGet, "/plan/dry-run", nil)
	req.Header.Set("Authorization", "Bearer read-tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// POST /plan/dry-run exercising create (in-memory cooldown recovery), hold (exhausted), and reject (unknown pool)
	body := `{"candidates":[
		{"agent":"codex","model":"gpt-6.2-sol","pool":"codex"},
		{"agent":"claude","model":"claude-sonnet-5-5","pool":"claude"},
		{"agent":"codex","model":"gpt-6.2-sol","pool":"missing-pool"}
	]}`
	req = httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer read-tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	after := dumpPlanTables(t, dbPath)
	for tbl, beforeDump := range before {
		if after[tbl] != beforeDump {
			t.Fatalf("table %s mutated by GET/POST /plan/dry-run!\nbefore:\n%s\nafter:\n%s", tbl, beforeDump, after[tbl])
		}
	}
}

func TestPlanDryRunIntegratedSingleSnapshotIsolation(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	// Snapshot measured 1 minute BEFORE now so a freshly recorded cooldown (triggered_at ~ now) is NOT recovered.
	snap := makePlanSnap(now.Add(-1*time.Minute), 80, 70)
	srv, st, dbPath := newPlanTestServerWithPath(t, snap, config.GateModeEnforce, config.SelectorModeApply, nil)
	srv.nowFn = func() time.Time { return now }

	// Initial state:
	// - 1 done job (history count = 1)
	// - 1 queued fix-parent job on codex (queued count = 1)
	// - 0 cooldowns
	doneJob, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "done-1", Title: "d1", Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	dc, _, err := st.Claim(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Complete(ctx, dc.ID, dc.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	_ = doneJob

	fixParent, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "fix-parent", Title: "fp", Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}

	// Hook fires right after WithPlanRead pins the SQLite read snapshot (before cooldowns, loads, facts, reference, candidates).
	mutated := false
	srv.planAfterFirstReadHook = func() {
		if mutated {
			return
		}
		mutated = true
		// 1. Add a new queued job (changes facts.counts)
		if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "concurrent-q", Title: "cq", Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude"}); err != nil {
			t.Errorf("concurrent CreateJob: %v", err)
		}
		// 2. Add a new done job (changes reference.scanned_done_jobs)
		if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "concurrent-done", Title: "cd", Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"}); err != nil {
			t.Errorf("concurrent CreateJob done: %v", err)
		}
		if c, ok, err := st.Claim(ctx, 2); err == nil && ok {
			// Wait: Claim picks lowest queued job (fixParent)! Instead use direct SQL for concurrent mutations so fixParent stays queued.
			_, _ = st.Reset(ctx, c.ID)
		}
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Errorf("open db: %v", err)
			return
		}
		defer db.Close()
		// Mark concurrent-done as done directly.
		if _, err := db.Exec(`UPDATE jobs SET status='done', completed_at=? WHERE request_id='concurrent-done'`, now.Format(time.RFC3339Nano)); err != nil {
			t.Errorf("mark concurrent-done: %v", err)
		}
		// Mutate fixParent from codex -> claude (would change candidate fix parent resolution).
		if _, err := db.Exec(`UPDATE jobs SET agent='claude', model='claude-sonnet-5-5', pool='claude' WHERE id=?`, fixParent.ID); err != nil {
			t.Errorf("mutate fixParent: %v", err)
		}
		// Insert an active non-recovered cooldown on codex (triggered_at=now > snap.MeasuredAt).
		if _, err := db.Exec(`INSERT INTO pool_cooldowns(pool, active_until, triggered_at, consecutive_hits, last_agent, last_pattern, updated_at) VALUES ('codex', ?, ?, 1, 'codex', 'quota', ?)`,
			now.Add(15*time.Minute).Format(time.RFC3339Nano),
			now.Format(time.RFC3339Nano),
			now.Format(time.RFC3339Nano),
		); err != nil {
			t.Errorf("insert cooldown: %v", err)
		}
	}

	reqBody := fmt.Sprintf(`{"candidates":[{"role":"fix","parent_id":%d}]}`, fixParent.ID)
	req := httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(reqBody))
	req.Header.Set("Authorization", "Bearer read-tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !mutated {
		t.Fatalf("expected planAfterFirstReadHook to run")
	}

	var first store.PlanResult
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	// First response MUST see the pre-commit snapshot across facts, reference, and candidates!
	if first.Facts.Counts.Queued != 1 {
		t.Fatalf("expected pre-commit queued=1, got %d", first.Facts.Counts.Queued)
	}
	if first.Reference.ScannedDoneJobs != 1 {
		t.Fatalf("expected pre-commit scanned_done_jobs=1, got %d", first.Reference.ScannedDoneJobs)
	}
	for _, p := range first.Facts.Pools {
		if p.Pool == "codex" && p.Cooldown != nil {
			t.Fatalf("expected no pre-commit codex cooldown, got %+v", p.Cooldown)
		}
	}
	if len(first.Candidates) != 1 || first.Candidates[0].Outcome != "create" || first.Candidates[0].Resolved.Agent != "codex" || first.Candidates[0].Resolved.Pool != "codex" {
		t.Fatalf("expected candidate to see pre-commit fix parent (codex) and no cooldown, got %+v", first.Candidates)
	}

	// Second request (without hook) MUST see all committed mutations.
	srv.planAfterFirstReadHook = nil
	req = httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(reqBody))
	req.Header.Set("Authorization", "Bearer read-tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("second request expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var second store.PlanResult
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.Facts.Counts.Queued != 2 {
		t.Fatalf("expected post-commit queued=2, got %d", second.Facts.Counts.Queued)
	}
	if second.Reference.ScannedDoneJobs != 2 {
		t.Fatalf("expected post-commit scanned_done_jobs=2, got %d", second.Reference.ScannedDoneJobs)
	}
	codexHasCD := false
	for _, p := range second.Facts.Pools {
		if p.Pool == "codex" && p.Cooldown != nil {
			codexHasCD = true
		}
	}
	if !codexHasCD {
		t.Fatalf("expected post-commit codex cooldown in facts.pools")
	}
	if second.Candidates[0].Resolved.Agent != "claude" || second.Candidates[0].Resolved.Pool != "claude" {
		t.Fatalf("expected post-commit candidate to follow mutated claude parent, got %+v", second.Candidates[0])
	}
}

func TestPlanDryRunDeterministicBytes(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 1, 30, 0, 0, time.UTC)
	srv, st := newPlanTestServer(t, makePlanSnap(now, 80, 60), config.GateModeEnforce)
	srv.nowFn = func() time.Time { return now }

	if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "det-1", Title: "d1", Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"}); err != nil {
		t.Fatal(err)
	}

	body := `{"candidates":[{"role":"implement","weight":"standard","agent":"codex","model":"gpt-6.2-sol","pool":"codex"}]}`
	call := func() []byte {
		req := httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer read-tok")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	b1 := call()
	b2 := call()
	if !bytes.Equal(b1, b2) {
		t.Fatalf("expected byte-for-byte deterministic JSON:\n1: %s\n2: %s", b1, b2)
	}
}

func TestPlanDryRunReviewLineageParityWithLiveAdmission(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 1, 30, 0, 0, time.UTC)
	snap := makePlanSnap(now, 80, 60)

	// codex does NOT pin {{model}}; claude DOES pin {{model}}.
	agents := map[string]config.AgentConfig{
		"codex":  {Launch: "codex exec"},
		"claude": {Launch: "claude --model {{model}}"},
	}

	for _, mode := range []string{config.SelectorModeApply, config.SelectorModeRecord, config.SelectorModeOff} {
		t.Run("mode="+mode, func(t *testing.T) {
			srv, st, dbPath := newPlanTestServerWithPath(t, snap, config.GateModeOff, mode, agents)
			srv.nowFn = func() time.Time { return now }

			// Parent 1: done claude job with launched_model recorded.
			pDone, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "p-done", Title: "pd", Agent: "claude", Model: "claude-sonnet-5-5", Host: "local"})
			if err != nil {
				t.Fatal(err)
			}
			pc, _, err := st.Claim(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Complete(ctx, pc.ID, pc.ClaimedBy, "ok"); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`UPDATE jobs SET launched_model='claude-sonnet-5-5' WHERE id=?`, pDone.ID); err != nil {
				t.Fatal(err)
			}

			// Parent 2: waiting codex job (unpinned launch template).
			qAnchor, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "q-anchor", Title: "qa", Agent: "claude", Model: "claude-sonnet-5-5", Host: "local"})
			if err != nil {
				t.Fatal(err)
			}
			pWaiting, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "p-wait", Title: "pw", Agent: "codex", Model: "gpt-6.2-sol", Host: "local", ParentID: &qAnchor.ID})
			if err != nil {
				t.Fatal(err)
			}

			cases := []struct {
				name     string
				parentID int64
				agent    string
				model    string
			}{
				{name: "unpinned_review_candidate", parentID: pDone.ID, agent: "codex", model: "gpt-6.2-sol"},
				{name: "unpinned_waiting_parent", parentID: pWaiting.ID, agent: "claude", model: "claude-sonnet-5-5"},
			}

			for _, tc := range cases {
				pid := tc.parentID
				live := srv.adm.Decide(ctx, admission.Request{
					Role: "review",
					Params: store.CreateJobParams{
						Agent:    tc.agent,
						Model:    tc.model,
						Host:     "local",
						ParentID: &pid,
					},
				})

				reqBody := fmt.Sprintf(`{"candidates":[{"role":"review","agent":%q,"model":%q,"host":"local","parent_id":%d}]}`, tc.agent, tc.model, pid)
				req := httptest.NewRequest(http.MethodPost, "/plan/dry-run", bytes.NewBufferString(reqBody))
				req.Header.Set("Authorization", "Bearer read-tok")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: expected 200, got %d: %s", tc.name, rec.Code, rec.Body.String())
				}
				var plan store.PlanResult
				if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
					t.Fatal(err)
				}
				gotOutcome := plan.Candidates[0].Outcome
				if gotOutcome != string(live.Kind) {
					t.Errorf("%s (mode=%s): plan outcome=%s != live outcome=%s (plan reject=%q live reject=%v)",
						tc.name, mode, gotOutcome, live.Kind, plan.Candidates[0].RejectReason, live.Reject)
				}
				if mode == config.SelectorModeApply && gotOutcome != string(admission.KindReject) {
					t.Errorf("%s (mode=apply): expected reject, got %s", tc.name, gotOutcome)
				}
				if mode != config.SelectorModeApply && gotOutcome != string(admission.KindCreate) {
					t.Errorf("%s (mode=%s): expected create, got %s", tc.name, mode, gotOutcome)
				}
			}
		})
	}
}
