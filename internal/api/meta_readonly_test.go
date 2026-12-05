package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type metaCooldownFixture struct {
	srv       *Server
	st        *store.Store
	ts        *httptest.Server
	dbPath    string
	usagePath string
	jobID     int64
	fixedNow  time.Time
	cooldown  quota.CooldownState
}

func newMetaCooldownRecoveryFixture(t *testing.T) *metaCooldownFixture {
	t.Helper()
	ctx := context.Background()
	enabled := true
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fleet.db")
	usagePath := filepath.Join(dir, "usage.json")
	cfg := &config.Config{
		Pools: map[string]config.PoolConfig{
			"codex": {Provider: "codex-usage"},
		},
		Quota: config.QuotaConfig{
			GateMode: config.GateModeEnforce,
			Cooldown: config.CooldownConfig{Enabled: &enabled},
			Requeue:  config.RequeueConfig{Enabled: &enabled},
		},
	}

	var fixedNow time.Time
	srv, st, ts := newTestServerAt(t, Options{
		InstanceID:       "meta-readonly-inst",
		GateMode:         config.GateModeEnforce,
		QuotaUsageFile:   usagePath,
		QuotaUsageFormat: config.UsageFormatV1,
		QuotaStaleAfter:  30 * time.Minute,
		Pools:            cfg.Pools,
		Config:           cfg,
		Tokens: []config.APITokenConfig{
			{Name: "viewer", Token: "tok-read", Scopes: []string{config.ScopeRead}},
			{Name: "worker", Token: "tok-worker", Scopes: []string{config.ScopeWorker}},
		},
		Now: func() time.Time { return fixedNow },
	}, dbPath)

	job, _, err := st.CreateJob(ctx, store.CreateJobParams{
		RequestID:   "req-cooldown-1",
		Title:       "job with retry_after",
		Pool:        "codex",
		OnRateLimit: "requeue",
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, ok, err := st.Claim(ctx, 1)
	if err != nil || !ok {
		t.Fatalf("Claim: ok=%t err=%v", ok, err)
	}
	if _, err := st.RequeueOnRateLimit(ctx, claimed.ID, claimed.ClaimedBy, "usage limit hit", "failed", "codex:quota_limit"); err != nil {
		t.Fatalf("RequeueOnRateLimit: %v", err)
	}

	cds, err := st.ListCooldowns(ctx)
	if err != nil || len(cds) != 1 {
		t.Fatalf("ListCooldowns: len=%d err=%v", len(cds), err)
	}
	c := cds[0]
	if c.ClearedAt != nil {
		t.Fatalf("expected active cooldown, got cleared_at=%v", c.ClearedAt)
	}
	queuedJob, err := st.GetJob(ctx, job.ID)
	if err != nil || queuedJob.RetryAfter == nil {
		t.Fatalf("expected queued job with retry_after, got job=%+v err=%v", queuedJob, err)
	}

	fixedNow = c.TriggeredAt.Add(2 * time.Minute)
	if !fixedNow.Before(c.ActiveUntil) {
		t.Fatalf("fixedNow %v is not before ActiveUntil %v", fixedNow, c.ActiveUntil)
	}

	writeUsageV1Snapshot(t, usagePath, c.TriggeredAt.Add(30*time.Second), false)

	return &metaCooldownFixture{
		srv:       srv,
		st:        st,
		ts:        ts,
		dbPath:    dbPath,
		usagePath: usagePath,
		jobID:     job.ID,
		fixedNow:  fixedNow,
		cooldown:  c,
	}
}

func writeUsageV1Snapshot(t *testing.T, path string, measuredAt time.Time, stale bool) {
	t.Helper()
	status := "ok"
	if stale {
		status = "error"
	}
	payload := fmt.Sprintf(`{
		"schema_version": 1,
		"generated_at": %q,
		"pools": {
			"codex": {
				"status": %q,
				"measured_at": %q,
				"weekly": { "remaining_percent": 85 },
				"short": { "remaining_percent": 90, "window": "5h" }
			}
		}
	}`, measuredAt.UTC().Format(time.RFC3339Nano), status, measuredAt.UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func snapshotCooldownRow(t *testing.T, st *store.Store, dbPath string) (quota.CooldownState, string) {
	t.Helper()
	cds, err := st.ListCooldowns(context.Background())
	if err != nil || len(cds) != 1 {
		t.Fatalf("ListCooldowns: len=%d err=%v", len(cds), err)
	}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer rawDB.Close()
	var updatedAt string
	if err := rawDB.QueryRow(`SELECT updated_at FROM pool_cooldowns WHERE pool='codex'`).Scan(&updatedAt); err != nil {
		t.Fatalf("select updated_at: %v", err)
	}
	return cds[0], updatedAt
}

func decodeJSONUseNumber(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode JSON: %v\nraw=%s", err, raw)
	}
	return out
}

func TestMetaReadOnlySequentialObservationAndNoDBWrites(t *testing.T) {
	ctx := context.Background()
	fx := newMetaCooldownRecoveryFixture(t)

	beforeCD, beforeUpdatedAt := snapshotCooldownRow(t, fx.st, fx.dbPath)
	beforeJob, err := fx.st.GetJob(ctx, fx.jobID)
	if err != nil || beforeJob.RetryAfter == nil {
		t.Fatalf("GetJob before: job=%+v err=%v", beforeJob, err)
	}

	assertDBUnchanged := func(stage string) {
		t.Helper()
		gotCD, gotUpdatedAt := snapshotCooldownRow(t, fx.st, fx.dbPath)
		if gotCD.ClearedAt != nil || gotCD.ClearedReason != "" {
			t.Errorf("%s: pool_cooldowns cleared unexpectedly: cleared_at=%v reason=%q", stage, gotCD.ClearedAt, gotCD.ClearedReason)
		}
		if gotCD.ConsecutiveHits != beforeCD.ConsecutiveHits || gotUpdatedAt != beforeUpdatedAt {
			t.Errorf("%s: pool_cooldowns mutated: hits %d->%d updated_at %q->%q",
				stage, beforeCD.ConsecutiveHits, gotCD.ConsecutiveHits, beforeUpdatedAt, gotUpdatedAt)
		}
		gotJob, err := fx.st.GetJob(ctx, fx.jobID)
		if err != nil {
			t.Fatalf("%s: GetJob: %v", stage, err)
		}
		if gotJob.RetryAfter == nil || !gotJob.RetryAfter.Equal(*beforeJob.RetryAfter) {
			t.Errorf("%s: job retry_after changed: before=%v after=%v", stage, beforeJob.RetryAfter, gotJob.RetryAfter)
		}
	}

	// Call 1 (fresh snapshot): reports recovered healthy status without mutating DB.
	resp1 := doJSON(t, http.MethodGet, fx.ts.URL+"/meta/readonly", "tok-read", nil)
	if resp1.StatusCode != http.StatusOK {
		resp1.Body.Close()
		t.Fatalf("GET /meta/readonly (fresh) status=%d, want 200", resp1.StatusCode)
	}
	meta1 := decodeResp[MetaResponse](t, resp1)
	if len(meta1.PoolSummaries) != 1 || meta1.PoolSummaries[0].Status != "healthy" || meta1.PoolSummaries[0].Cooldown != nil {
		t.Fatalf("GET /meta/readonly (fresh) summaries=%+v, want healthy without cooldown", meta1.PoolSummaries)
	}
	assertDBUnchanged("after fresh GET /meta/readonly")

	// Call 2 (switch to stale snapshot within cooldown window): cooldown reappears, DB still untouched.
	writeUsageV1Snapshot(t, fx.usagePath, fx.fixedNow.Add(-2*time.Hour), true)
	resp2 := doJSON(t, http.MethodGet, fx.ts.URL+"/meta/readonly", "tok-read", nil)
	if resp2.StatusCode != http.StatusOK {
		resp2.Body.Close()
		t.Fatalf("GET /meta/readonly (stale) status=%d, want 200", resp2.StatusCode)
	}
	meta2 := decodeResp[MetaResponse](t, resp2)
	if len(meta2.PoolSummaries) != 1 || meta2.PoolSummaries[0].Cooldown == nil || !meta2.PoolSummaries[0].Cooldown.Active {
		t.Fatalf("GET /meta/readonly (stale) summaries=%+v, want active cooldown reappearing", meta2.PoolSummaries)
	}
	assertDBUnchanged("after stale GET /meta/readonly")

	// Call 3 (missing snapshot file within cooldown window): cooldown still reappears, DB still untouched.
	if err := os.Remove(fx.usagePath); err != nil {
		t.Fatalf("Remove usagePath: %v", err)
	}
	resp3 := doJSON(t, http.MethodGet, fx.ts.URL+"/meta/readonly", "tok-read", nil)
	if resp3.StatusCode != http.StatusOK {
		resp3.Body.Close()
		t.Fatalf("GET /meta/readonly (missing) status=%d, want 200", resp3.StatusCode)
	}
	meta3 := decodeResp[MetaResponse](t, resp3)
	if len(meta3.PoolSummaries) != 1 || meta3.PoolSummaries[0].Cooldown == nil || !meta3.PoolSummaries[0].Cooldown.Active {
		t.Fatalf("GET /meta/readonly (missing) summaries=%+v, want active cooldown reappearing", meta3.PoolSummaries)
	}
	assertDBUnchanged("after missing GET /meta/readonly")
}

func TestMetaExistingRoutePreservesRecoveryPersistence(t *testing.T) {
	ctx := context.Background()
	fx := newMetaCooldownRecoveryFixture(t)

	// Call 1 (fresh snapshot): existing GET /meta persists recovery and clears queued job retry_after.
	resp1 := doJSON(t, http.MethodGet, fx.ts.URL+"/meta", "tok-read", nil)
	if resp1.StatusCode != http.StatusOK {
		resp1.Body.Close()
		t.Fatalf("GET /meta (fresh) status=%d, want 200", resp1.StatusCode)
	}
	meta1 := decodeResp[MetaResponse](t, resp1)
	if len(meta1.PoolSummaries) != 1 || meta1.PoolSummaries[0].Status != "healthy" || meta1.PoolSummaries[0].Cooldown != nil {
		t.Fatalf("GET /meta (fresh) summaries=%+v, want healthy without cooldown", meta1.PoolSummaries)
	}

	gotCD, _ := snapshotCooldownRow(t, fx.st, fx.dbPath)
	if gotCD.ClearedAt == nil || gotCD.ClearedReason != "snapshot_recovered" {
		t.Fatalf("GET /meta did not persist cooldown recovery: cleared_at=%v reason=%q", gotCD.ClearedAt, gotCD.ClearedReason)
	}
	gotJob, err := fx.st.GetJob(ctx, fx.jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if gotJob.RetryAfter != nil {
		t.Fatalf("GET /meta did not clear queued job retry_after: %v", gotJob.RetryAfter)
	}

	// Call 2 (switch to stale snapshot): old cooldown must NOT reappear.
	writeUsageV1Snapshot(t, fx.usagePath, fx.fixedNow.Add(-2*time.Hour), true)
	resp2 := doJSON(t, http.MethodGet, fx.ts.URL+"/meta", "tok-read", nil)
	if resp2.StatusCode != http.StatusOK {
		resp2.Body.Close()
		t.Fatalf("GET /meta (stale) status=%d, want 200", resp2.StatusCode)
	}
	meta2 := decodeResp[MetaResponse](t, resp2)
	if len(meta2.PoolSummaries) != 1 || meta2.PoolSummaries[0].Cooldown != nil {
		t.Fatalf("GET /meta (stale) old cooldown reappeared: %+v", meta2.PoolSummaries)
	}
}

func TestMetaReadOnlyMatchesMetaAtSameReadStateAndScope(t *testing.T) {
	fx := newMetaCooldownRecoveryFixture(t)

	// Query /meta/readonly first (does not mutate DB), then /meta at identical fixedNow and snapshot.
	respRO := doJSON(t, http.MethodGet, fx.ts.URL+"/meta/readonly", "tok-read", nil)
	if respRO.StatusCode != http.StatusOK {
		respRO.Body.Close()
		t.Fatalf("GET /meta/readonly status=%d, want 200", respRO.StatusCode)
	}
	rawRO, err := io.ReadAll(respRO.Body)
	respRO.Body.Close()
	if err != nil {
		t.Fatalf("read /meta/readonly: %v", err)
	}

	respMeta := doJSON(t, http.MethodGet, fx.ts.URL+"/meta", "tok-read", nil)
	if respMeta.StatusCode != http.StatusOK {
		respMeta.Body.Close()
		t.Fatalf("GET /meta status=%d, want 200", respMeta.StatusCode)
	}
	rawMeta, err := io.ReadAll(respMeta.Body)
	respMeta.Body.Close()
	if err != nil {
		t.Fatalf("read /meta: %v", err)
	}

	if !reflect.DeepEqual(decodeJSONUseNumber(t, rawRO), decodeJSONUseNumber(t, rawMeta)) {
		t.Fatalf("GET /meta/readonly != GET /meta\nreadonly=%s\nmeta=%s", rawRO, rawMeta)
	}

	// Scope checks on GET /meta/readonly.
	respUnauth := doJSON(t, http.MethodGet, fx.ts.URL+"/meta/readonly", "", nil)
	respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated GET /meta/readonly status=%d, want 401", respUnauth.StatusCode)
	}

	respForbidden := doJSON(t, http.MethodGet, fx.ts.URL+"/meta/readonly", "tok-worker", nil)
	bodyForbidden, _ := io.ReadAll(respForbidden.Body)
	respForbidden.Body.Close()
	if respForbidden.StatusCode != http.StatusForbidden {
		t.Errorf("non-read GET /meta/readonly status=%d, want 403", respForbidden.StatusCode)
	}
	if !strings.Contains(string(bodyForbidden), `"required_scope":"read"`) {
		t.Errorf("403 body=%q missing required_scope read", bodyForbidden)
	}
}

func TestMetaReadOnlyInternalDBErrorNoLeak(t *testing.T) {
	const dbSecret = "nonexistent_sk_db_internal_secret"
	enabled := true
	cfg := &config.Config{
		Pools: map[string]config.PoolConfig{"codex": {Unmeasured: true}},
		Quota: config.QuotaConfig{
			GateMode: config.GateModeEnforce,
			Cooldown: config.CooldownConfig{Enabled: &enabled},
		},
	}
	dbPath := filepath.Join(t.TempDir(), "fleet.db")
	_, _, ts := newTestServerAt(t, Options{
		InstanceID: "meta-readonly-dberr",
		GateMode:   config.GateModeEnforce,
		Pools:      cfg.Pools,
		Config:     cfg,
		Tokens: []config.APITokenConfig{
			{Name: "viewer", Token: "tok-read", Scopes: []string{config.ScopeRead}},
		},
	}, dbPath)

	// Replace pool_cooldowns with a view referencing a nonexistent table containing the dummy secret.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`DROP TABLE pool_cooldowns`); err != nil {
		t.Fatalf("DROP TABLE pool_cooldowns: %v", err)
	}
	if _, err := rawDB.Exec(`CREATE VIEW pool_cooldowns AS SELECT * FROM ` + dbSecret); err != nil {
		t.Fatalf("CREATE VIEW pool_cooldowns: %v", err)
	}

	// Direct HTTP GET /meta/readonly must return fixed 500 without leaking DB error details.
	respRO := doJSON(t, http.MethodGet, ts.URL+"/meta/readonly", "tok-read", nil)
	bodyRO, err := io.ReadAll(respRO.Body)
	respRO.Body.Close()
	if err != nil {
		t.Fatalf("read /meta/readonly: %v", err)
	}
	if respRO.StatusCode != http.StatusInternalServerError {
		t.Fatalf("GET /meta/readonly status=%d, want 500 (body=%s)", respRO.StatusCode, bodyRO)
	}
	if strings.Contains(string(bodyRO), dbSecret) {
		t.Errorf("GET /meta/readonly leaked internal DB error secret in body: %s", bodyRO)
	}
	var errResp ErrorResponse
	if err := json.Unmarshal(bodyRO, &errResp); err != nil {
		t.Fatalf("unmarshal error response: %v", err)
	}
	if errResp.Error != "failed to load meta" {
		t.Errorf("GET /meta/readonly error=%q, want %q", errResp.Error, "failed to load meta")
	}

	// Existing GET /meta preserves its existing error contract.
	respMeta := doJSON(t, http.MethodGet, ts.URL+"/meta", "tok-read", nil)
	bodyMeta, _ := io.ReadAll(respMeta.Body)
	respMeta.Body.Close()
	if respMeta.StatusCode != http.StatusInternalServerError {
		t.Fatalf("GET /meta status=%d, want 500", respMeta.StatusCode)
	}
	if !strings.Contains(string(bodyMeta), dbSecret) {
		t.Errorf("GET /meta expected existing raw DB error contract, got %s", bodyMeta)
	}
}
