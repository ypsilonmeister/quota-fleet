package mcpserver

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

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

func toolErrorText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil || !res.IsError || len(res.Content) == 0 {
		t.Fatalf("expected tool error result, got %+v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

type mcpCooldownFixture struct {
	st        *store.Store
	srv       *api.Server
	ts        *httptest.Server
	dbPath    string
	usagePath string
	jobID     int64
	fixedNow  time.Time
}

func newMCPCooldownRecoveryFixture(t *testing.T) *mcpCooldownFixture {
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

	st, err := store.Open(ctx, dbPath, store.Options{InstanceID: "mcp-meta-cd", Config: cfg})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var fixedNow time.Time
	srv := api.NewServer(st, api.Options{
		InstanceID:       "mcp-meta-cd",
		GateMode:         config.GateModeEnforce,
		QuotaUsageFile:   usagePath,
		QuotaUsageFormat: config.UsageFormatV1,
		QuotaStaleAfter:  30 * time.Minute,
		Pools:            cfg.Pools,
		Config:           cfg,
		Logger:           log.New(io.Discard, "", 0),
		Tokens: []config.APITokenConfig{
			{Name: "viewer", Token: "tok-read", Scopes: []string{config.ScopeRead}},
			{Name: "worker", Token: "tok-worker", Scopes: []string{config.ScopeWorker}},
		},
		Now: func() time.Time { return fixedNow },
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	job, _, err := st.CreateJob(ctx, store.CreateJobParams{
		RequestID:   "req-mcp-cd-1",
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
	fixedNow = c.TriggeredAt.Add(2 * time.Minute)
	if !fixedNow.Before(c.ActiveUntil) {
		t.Fatalf("fixedNow %v not before ActiveUntil %v", fixedNow, c.ActiveUntil)
	}
	writeMCPUsageV1(t, usagePath, c.TriggeredAt.Add(30*time.Second), false)

	return &mcpCooldownFixture{
		st:        st,
		srv:       srv,
		ts:        ts,
		dbPath:    dbPath,
		usagePath: usagePath,
		jobID:     job.ID,
		fixedNow:  fixedNow,
	}
}

func writeMCPUsageV1(t *testing.T, path string, measuredAt time.Time, stale bool) {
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

func readCooldownAndUpdatedAt(t *testing.T, st *store.Store, dbPath string) (quota.CooldownState, string) {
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

func assertCooldownFixtureUnchanged(t *testing.T, fx *mcpCooldownFixture, beforeCD quota.CooldownState, beforeUpdatedAt string, beforeRetryAfter *time.Time, stage string) {
	t.Helper()
	gotCD, gotUpdatedAt := readCooldownAndUpdatedAt(t, fx.st, fx.dbPath)
	if gotCD.ClearedAt != nil || gotCD.ClearedReason != "" {
		t.Errorf("%s: cooldown cleared unexpectedly: cleared_at=%v reason=%q", stage, gotCD.ClearedAt, gotCD.ClearedReason)
	}
	if gotCD.ConsecutiveHits != beforeCD.ConsecutiveHits || gotUpdatedAt != beforeUpdatedAt {
		t.Errorf("%s: cooldown mutated: hits %d->%d updated_at %q->%q",
			stage, beforeCD.ConsecutiveHits, gotCD.ConsecutiveHits, beforeUpdatedAt, gotUpdatedAt)
	}
	gotJob, err := fx.st.GetJob(context.Background(), fx.jobID)
	if err != nil {
		t.Fatalf("%s: GetJob: %v", stage, err)
	}
	if gotJob.RetryAfter == nil || !gotJob.RetryAfter.Equal(*beforeRetryAfter) {
		t.Errorf("%s: job retry_after changed: before=%v after=%v", stage, beforeRetryAfter, gotJob.RetryAfter)
	}
}

func TestGetMetaRealAPIFidelityAndCases(t *testing.T) {
	const geminiSecret = "sk-gemini-test-secret-do-not-leak"
	t.Setenv("GEMINI_API_KEY", geminiSecret)

	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fleet.db")
	usagePath := filepath.Join(dir, "usage-v1.json")

	// Rich Schema v1 snapshot covering healthy, approx resets, stale/missing, short_applicable=false, unmeasured, and cooldown.
	v1JSON := `{
		"schema_version": 1,
		"generated_at": "2026-11-26T20:30:12Z",
		"pools": {
			"claude": {
				"status": "ok",
				"measured_at": "2026-11-26T20:29:48Z",
				"weekly": { "remaining_percent": 75, "reset_at": "2026-12-03T11:00:00Z", "reset_at_approx": true },
				"short": { "remaining_percent": 60, "reset_at": "2026-11-26T23:00:00Z", "reset_at_approx": true, "window": "5h" }
			},
			"stale-pool": {
				"status": "error",
				"error": "probe_timeout",
				"measured_at": null,
				"weekly": null
			},
			"weekly-only": {
				"status": "ok",
				"measured_at": "2026-11-26T20:30:11Z",
				"weekly": { "remaining_percent": 80, "reset_at": "2026-12-03T00:00:00Z" },
				"short": { "applicable": false }
			},
			"cd-pool": {
				"status": "ok",
				"measured_at": "2026-11-26T20:00:00Z",
				"weekly": { "remaining_percent": 50 },
				"short": { "remaining_percent": 50, "window": "5h" }
			}
		}
	}`
	if err := os.WriteFile(usagePath, []byte(v1JSON), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	falseVal := false
	enabled := true
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"host-a": {Agents: map[string]config.HostAgentOverride{"claude": {}, "codex": {}}},
		},
		Agents: map[string]config.AgentConfig{
			"claude": {
				Models: []config.ModelConfig{
					{ID: "claude-sonnet-4-6", DisplayName: "Claude Sonnet 4.6"},
				},
			},
			"codex": {},
		},
		Pools: map[string]config.PoolConfig{
			"claude":      {Provider: "anthropic", AppliesTo: []config.PoolTarget{{Agent: "claude", ModelFamily: "claude-sonnet"}}},
			"stale-pool":  {Provider: "codex-usage", AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
			"error-pool":  {Provider: "err-prov"},
			"weekly-only": {Provider: "weekly-prov", ShortWindow: &falseVal},
			"unmeasured":  {Unmeasured: true},
			"cd-pool":     {Provider: "cd-prov"},
		},
		Quota: config.QuotaConfig{
			GateMode: config.GateModeEnforce,
			Cooldown: config.CooldownConfig{Enabled: &enabled},
		},
		Selector: config.SelectorConfig{
			Mode: config.SelectorModeRecord,
		},
		Evaluator: config.EvaluatorConfig{
			Mode: config.EvaluatorModeTypedOnly,
		},
	}

	st, err := store.Open(ctx, dbPath, store.Options{InstanceID: "mcp-meta-fidelity", Config: cfg})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Create an active cooldown on cd-pool (triggered after snapshot measured_at so it stays active).
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "req-cd", Title: "cd job", Pool: "cd-pool"})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, ok, err := st.Claim(ctx, 1)
	if err != nil || !ok {
		t.Fatalf("Claim: ok=%t err=%v", ok, err)
	}
	if _, err := st.FailWithCooldown(ctx, claimed.ID, claimed.ClaimedBy, "quota hit", "failed", "quota"); err != nil {
		t.Fatalf("FailWithCooldown: %v", err)
	}
	_ = job

	// Use a fixed clock that is within the newly created cooldown window, while keeping the
	// snapshot timestamps consistent with fixedNow.
	cds, err := st.ListCooldowns(ctx)
	if err != nil || len(cds) != 1 {
		t.Fatalf("ListCooldowns: len=%d err=%v", len(cds), err)
	}
	fixedNow := cds[0].TriggeredAt.Add(1 * time.Minute)
	// Rewrite snapshot with timestamps relative to fixedNow:
	// - claude / weekly-only: fresh (fixedNow - 1m)
	// - stale-pool: error + measured_at null
	// - cd-pool: measured_at BEFORE TriggeredAt so cooldown remains active!
	freshTS := fixedNow.Add(-30 * time.Second).UTC().Format(time.RFC3339)
	staleTS := fixedNow.Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	beforeCDTS := cds[0].TriggeredAt.Add(-5 * time.Minute).UTC().Format(time.RFC3339)
	v1JSON = fmt.Sprintf(`{
		"schema_version": 1,
		"generated_at": %q,
		"pools": {
			"claude": {
				"status": "ok",
				"measured_at": %q,
				"weekly": { "remaining_percent": 75, "reset_at": "2026-12-03T11:00:00Z", "reset_at_approx": true },
				"short": { "remaining_percent": 60, "reset_at": "2026-11-26T23:00:00Z", "reset_at_approx": true, "window": "5h" }
			},
			"stale-pool": {
				"status": "ok",
				"measured_at": %q,
				"weekly": { "remaining_percent": 40 }
			},
			"error-pool": {
				"status": "error",
				"error": "probe_timeout",
				"measured_at": null,
				"weekly": null
			},
			"weekly-only": {
				"status": "ok",
				"measured_at": %q,
				"weekly": { "remaining_percent": 80, "reset_at": "2026-12-03T00:00:00Z" },
				"short": { "applicable": false }
			},
			"cd-pool": {
				"status": "ok",
				"measured_at": %q,
				"weekly": { "remaining_percent": 50 },
				"short": { "remaining_percent": 50, "window": "5h" }
			}
		}
	}`, freshTS, freshTS, staleTS, freshTS, beforeCDTS)
	if err := os.WriteFile(usagePath, []byte(v1JSON), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	srv := api.NewServer(st, api.Options{
		InstanceID:        "mcp-meta-fidelity",
		Hosts:             []string{"host-a"},
		Agents:            []string{"claude", "codex"},
		Pools:             cfg.Pools,
		Config:            cfg,
		GateMode:          config.GateModeEnforce,
		SelectorMode:      config.SelectorModeRecord,
		EvaluatorMode:     config.EvaluatorModeTypedOnly,
		ReviewGateEnabled: true,
		QuotaUsageFile:    usagePath,
		QuotaUsageFormat:  config.UsageFormatV1,
		QuotaStaleAfter:   30 * time.Minute,
		Logger:            log.New(io.Discard, "", 0),
		Tokens: []config.APITokenConfig{
			{Name: "viewer", Token: "tok-read", Scopes: []string{config.ScopeRead}},
		},
		Now: func() time.Time { return fixedNow },
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	fetchDirect := func(path string) []byte {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer tok-read")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, resp.StatusCode, raw)
		}
		return raw
	}

	rawRO := fetchDirect("/meta/readonly")
	rawMeta := fetchDirect("/meta")

	session, cleanup := connectTestClient(t, Options{
		APIURL:     ts.URL,
		Token:      "tok-read",
		HTTPClient: ts.Client(),
	})
	defer cleanup()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_meta",
		Arguments: map[string]any{},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_meta failed: err=%v res=%+v", err, res)
	}
	if len(res.Content) != 1 {
		t.Fatalf("expected 1 content item, got %d", len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content[0] type=%T, want *mcp.TextContent", res.Content[0])
	}
	if strings.Contains(tc.Text, geminiSecret) {
		t.Fatalf("get_meta leaked GEMINI_API_KEY!")
	}
	if res.StructuredContent == nil {
		t.Fatalf("get_meta StructuredContent is nil")
	}
	structuredRaw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal StructuredContent: %v", err)
	}

	wantRO := decodeJSONUseNumber(t, rawRO)
	wantMeta := decodeJSONUseNumber(t, rawMeta)
	gotText := decodeJSONUseNumber(t, []byte(tc.Text))
	gotStructured := decodeJSONUseNumber(t, structuredRaw)

	if !reflect.DeepEqual(gotText, wantRO) {
		t.Fatalf("get_meta text != GET /meta/readonly\ngot=%s\nwant=%s", tc.Text, rawRO)
	}
	if !reflect.DeepEqual(gotText, wantMeta) {
		t.Fatalf("get_meta text != GET /meta\ngot=%s\nwant=%s", tc.Text, rawMeta)
	}
	if !reflect.DeepEqual(gotStructured, wantRO) {
		t.Fatalf("get_meta structuredContent != GET /meta/readonly\ngot=%s\nwant=%s", structuredRaw, rawRO)
	}

	// Verify key semantic fields in the decoded response.
	m := gotText.(map[string]any)
	if m["gate_mode"] != "enforce" || m["selector_mode"] != "record" || m["evaluator_mode"] != "typed-only" {
		t.Errorf("unexpected modes: gate=%v selector=%v evaluator=%v", m["gate_mode"], m["selector_mode"], m["evaluator_mode"])
	}
	rg := m["review_gate"].(map[string]any)
	if rg["enabled"] != true || rg["model"] == "" {
		t.Errorf("unexpected review_gate: %+v", rg)
	}
	byPool := map[string]map[string]any{}
	for _, item := range m["pool_summaries"].([]any) {
		pm := item.(map[string]any)
		byPool[pm["pool"].(string)] = pm
	}
	if p := byPool["claude"]; p["status"] != "healthy" || p["weekly_reset_at_approx"] != true || p["short_reset_at_approx"] != true {
		t.Errorf("claude summary=%+v", p)
	}
	if p := byPool["unmeasured"]; p["status"] != "unmeasured" || p["unmeasured"] != true {
		t.Errorf("unmeasured summary=%+v", p)
	}
	if p := byPool["stale-pool"]; p["status"] != "unknown" || p["reason"] != "stale" {
		t.Errorf("stale-pool summary=%+v", p)
	}
	if p := byPool["error-pool"]; p["status"] != "unknown" {
		t.Errorf("error-pool summary=%+v", p)
	} else if _, hasWeekly := p["weekly_remaining_percent"]; hasWeekly {
		t.Errorf("error-pool must omit missing weekly_remaining_percent, got %+v", p)
	}
	if p := byPool["weekly-only"]; p["short_applicable"] != false || p["short_window_disabled"] != true {
		t.Errorf("weekly-only summary=%+v", p)
	}
	if p := byPool["cd-pool"]; p["status"] != "cooldown" || p["cooldown"] == nil {
		t.Errorf("cd-pool summary=%+v", p)
	}

	// Verify service_stale=true end-to-end with a real legacy-format API server.
	t.Run("legacy_service_stale", func(t *testing.T) {
		legacyUsagePath := filepath.Join(t.TempDir(), "usage-legacy.json")
		legacyJSON := `{"updatedAt":"2026-11-27T08:00:00Z","services":{"codex":{"stale":true,"remainingPercent":50}}}`
		if err := os.WriteFile(legacyUsagePath, []byte(legacyJSON), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		legacySt, err := store.Open(ctx, filepath.Join(t.TempDir(), "legacy.db"), store.Options{InstanceID: "mcp-meta-legacy"})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = legacySt.Close() })
		legacyNow := time.Date(2026, 11, 27, 8, 5, 0, 0, time.UTC)
		legacySrv := api.NewServer(legacySt, api.Options{
			InstanceID:       "mcp-meta-legacy",
			GateMode:         config.GateModeEnforce,
			QuotaUsageFile:   legacyUsagePath,
			QuotaUsageFormat: config.UsageFormatLegacy,
			QuotaStaleAfter:  45 * time.Minute,
			Pools:            map[string]config.PoolConfig{"codex": {Provider: "codex-usage"}},
			Logger:           log.New(io.Discard, "", 0),
			Tokens:           []config.APITokenConfig{{Name: "viewer", Token: "tok-read", Scopes: []string{config.ScopeRead}}},
			Now:              func() time.Time { return legacyNow },
		})
		legacyTS := httptest.NewServer(legacySrv.Handler())
		t.Cleanup(legacyTS.Close)

		sess, done := connectTestClient(t, Options{APIURL: legacyTS.URL, Token: "tok-read", HTTPClient: legacyTS.Client()})
		defer done()
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
		if err != nil || res.IsError {
			t.Fatalf("get_meta (legacy): err=%v res=%+v", err, res)
		}
		got := decodeToolResultJSON(t, res)
		ps := got["pool_summaries"].([]any)[0].(map[string]any)
		if ps["status"] != "unknown" || ps["service_stale"] != true {
			t.Errorf("legacy service_stale summary=%+v, want status=unknown service_stale=true", ps)
		}
	})
}

func TestGetMetaControlledUpstreamPreservesNullFalseAndLargeInt(t *testing.T) {
	const upstreamJSON = `{"large_int":9007199254740993,"pool_summaries":[{"pool":"p1","short_applicable":false,"short_remaining_percent":null,"weekly_remaining_percent":null}]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/meta/readonly" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstreamJSON))
	}))
	defer ts.Close()

	session, cleanup := connectTestClient(t, Options{
		APIURL:     ts.URL,
		Token:      "tok-read",
		HTTPClient: ts.Client(),
	})
	defer cleanup()

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_meta",
		Arguments: map[string]any{},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_meta failed: err=%v res=%+v", err, res)
	}
	tc := res.Content[0].(*mcp.TextContent)
	if !strings.Contains(tc.Text, "9007199254740993") {
		t.Errorf("large integer precision lost in text: %s", tc.Text)
	}
	if !strings.Contains(tc.Text, `"weekly_remaining_percent":null`) || !strings.Contains(tc.Text, `"short_remaining_percent":null`) {
		t.Errorf("explicit null lost in text: %s", tc.Text)
	}
	if !strings.Contains(tc.Text, `"short_applicable":false`) {
		t.Errorf("short_applicable:false lost in text: %s", tc.Text)
	}

	gotText := decodeJSONUseNumber(t, []byte(tc.Text)).(map[string]any)
	if gotText["large_int"] != json.Number("9007199254740993") {
		t.Errorf("large_int=%v (%T), want json.Number(9007199254740993)", gotText["large_int"], gotText["large_int"])
	}
	if res.StructuredContent == nil {
		t.Fatalf("expected structuredContent")
	}
}

func TestGetMetaSequentialObservationAndNoDBWrites(t *testing.T) {
	ctx := context.Background()
	fx := newMCPCooldownRecoveryFixture(t)

	beforeCD, beforeUpdatedAt := readCooldownAndUpdatedAt(t, fx.st, fx.dbPath)
	beforeJob, err := fx.st.GetJob(ctx, fx.jobID)
	if err != nil || beforeJob.RetryAfter == nil {
		t.Fatalf("GetJob before: job=%+v err=%v", beforeJob, err)
	}

	session, cleanup := connectTestClient(t, Options{
		APIURL:     fx.ts.URL,
		Token:      "tok-read",
		HTTPClient: fx.ts.Client(),
	})
	defer cleanup()

	// Call 1 (fresh snapshot): reports healthy without cooldown, DB untouched.
	res1, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
	if err != nil || res1.IsError {
		t.Fatalf("get_meta (fresh): err=%v res=%+v", err, res1)
	}
	m1 := decodeToolResultJSON(t, res1)
	ps1 := m1["pool_summaries"].([]any)[0].(map[string]any)
	if ps1["status"] != "healthy" || ps1["cooldown"] != nil {
		t.Fatalf("get_meta (fresh) pool_summary=%+v, want healthy without cooldown", ps1)
	}
	assertCooldownFixtureUnchanged(t, fx, beforeCD, beforeUpdatedAt, beforeJob.RetryAfter, "after fresh get_meta")

	// Call 2 (switch to stale snapshot within cooldown window): cooldown reappears, DB untouched.
	writeMCPUsageV1(t, fx.usagePath, fx.fixedNow.Add(-2*time.Hour), true)
	res2, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
	if err != nil || res2.IsError {
		t.Fatalf("get_meta (stale): err=%v res=%+v", err, res2)
	}
	m2 := decodeToolResultJSON(t, res2)
	ps2 := m2["pool_summaries"].([]any)[0].(map[string]any)
	if ps2["cooldown"] == nil {
		t.Fatalf("get_meta (stale) pool_summary=%+v, want active cooldown reappearing", ps2)
	}
	assertCooldownFixtureUnchanged(t, fx, beforeCD, beforeUpdatedAt, beforeJob.RetryAfter, "after stale get_meta")
}

func TestGetMetaAmbiguousBaseURLRejectedAndPathPrefixPreserved(t *testing.T) {
	ctx := context.Background()
	fx := newMCPCooldownRecoveryFixture(t)

	beforeCD, beforeUpdatedAt := readCooldownAndUpdatedAt(t, fx.st, fx.dbPath)
	beforeJob, err := fx.st.GetJob(ctx, fx.jobID)
	if err != nil || beforeJob.RetryAfter == nil {
		t.Fatalf("GetJob before: job=%+v err=%v", beforeJob, err)
	}

	var totalHits atomic.Int32
	var metaHits atomic.Int32
	var prefixReadOnlyHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		if r.URL.Path == "/meta" || r.URL.Path == "/prefix/meta" {
			metaHits.Add(1)
			fx.srv.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/prefix/meta/readonly" {
			prefixReadOnlyHits.Add(1)
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/meta/readonly"
			fx.srv.ServeHTTP(w, r2)
			return
		}
		http.NotFound(w, r)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	for _, tc := range []struct {
		name   string
		url    string
		secret string
	}{
		{"query", ts.URL + "/meta?secret=sk-query-secret", "sk-query-secret"},
		{"empty_query", ts.URL + "/meta?", "/meta?"},
		{"fragment", ts.URL + "/meta#sk-frag-secret", "sk-frag-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, cleanup := connectTestClient(t, Options{
				APIURL:     tc.url,
				Token:      "tok-read",
				HTTPClient: ts.Client(),
			})
			defer cleanup()

			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			msg := toolErrorText(t, res)
			if msg != "invalid base URL for read-only meta endpoint" {
				t.Errorf("error=%q, want fixed message", msg)
			}
			if strings.Contains(msg, tc.secret) || strings.Contains(msg, tc.url) {
				t.Errorf("error leaked URL/secret: %q", msg)
			}
		})
	}
	if totalHits.Load() != 0 || metaHits.Load() != 0 {
		t.Fatalf("ambiguous base URLs sent HTTP requests: total=%d meta=%d", totalHits.Load(), metaHits.Load())
	}
	assertCooldownFixtureUnchanged(t, fx, beforeCD, beforeUpdatedAt, beforeJob.RetryAfter, "after ambiguous base URLs")

	// Path prefix preserved: /prefix and /prefix/ both reach /prefix/meta/readonly.
	for _, baseURL := range []string{ts.URL + "/prefix", ts.URL + "/prefix/"} {
		session, cleanup := connectTestClient(t, Options{
			APIURL:     baseURL,
			Token:      "tok-read",
			HTTPClient: ts.Client(),
		})
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
		cleanup()
		if err != nil || res.IsError {
			t.Fatalf("baseURL=%q failed: err=%v res=%+v", baseURL, err, res)
		}
	}
	if prefixReadOnlyHits.Load() != 2 || metaHits.Load() != 0 {
		t.Fatalf("prefix hits=%d (want 2), metaHits=%d (want 0)", prefixReadOnlyHits.Load(), metaHits.Load())
	}

	// Request construction error (nil context) returns fixed message without leaking URL or raw error.
	c, err := NewClient("http://127.0.0.1:8737/secret-prefix", "tok-read", ts.Client())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	//nolint:staticcheck // intentionally passing nil context to trigger http.NewRequestWithContext failure
	_, err = c.GetMeta(nil)
	if err == nil || err.Error() != "build request for GET /meta/readonly failed" {
		t.Fatalf("GetMeta(nil) err=%v, want fixed build request error", err)
	}
}

func TestGetMetaOldAPI404NoFallbackAndNoDBWrites(t *testing.T) {
	ctx := context.Background()
	fx := newMCPCooldownRecoveryFixture(t)

	beforeCD, beforeUpdatedAt := readCooldownAndUpdatedAt(t, fx.st, fx.dbPath)
	beforeJob, err := fx.st.GetJob(ctx, fx.jobID)
	if err != nil || beforeJob.RetryAfter == nil {
		t.Fatalf("GetJob before: job=%+v err=%v", beforeJob, err)
	}

	const secret404 = "sk-404-upstream-secret"
	var metaHits atomic.Int32
	var readonlyHits atomic.Int32

	// Old API server: exposes GET /meta (wired to real recovery handler) but NOT /meta/readonly.
	oldMux := http.NewServeMux()
	oldMux.HandleFunc("GET /meta", func(w http.ResponseWriter, r *http.Request) {
		metaHits.Add(1)
		fx.srv.ServeHTTP(w, r)
	})
	oldMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/meta/readonly" {
			readonlyHits.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, `{"error":"not found %s"}`, secret404)
	})
	oldTS := httptest.NewServer(oldMux)
	defer oldTS.Close()

	session, cleanup := connectTestClient(t, Options{
		APIURL:     oldTS.URL,
		Token:      "tok-read",
		HTTPClient: oldTS.Client(),
	})
	defer cleanup()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	msg := toolErrorText(t, res)
	for _, want := range []string{"HTTP 404", "read-only meta endpoint not supported by server"} {
		if !strings.Contains(msg, want) {
			t.Errorf("404 tool error %q missing %q", msg, want)
		}
	}
	if strings.Contains(msg, secret404) {
		t.Errorf("404 tool error leaked upstream body: %q", msg)
	}
	if readonlyHits.Load() != 1 || metaHits.Load() != 0 {
		t.Fatalf("readonlyHits=%d (want 1), metaHits=%d (want 0)", readonlyHits.Load(), metaHits.Load())
	}
	assertCooldownFixtureUnchanged(t, fx, beforeCD, beforeUpdatedAt, beforeJob.RetryAfter, "after old API 404")
}

func TestGetMetaRedirectBlockedAndNoLocationLeak(t *testing.T) {
	ctx := context.Background()
	fx := newMCPCooldownRecoveryFixture(t)

	beforeCD, beforeUpdatedAt := readCooldownAndUpdatedAt(t, fx.st, fx.dbPath)
	beforeJob, err := fx.st.GetJob(ctx, fx.jobID)
	if err != nil || beforeJob.RetryAfter == nil {
		t.Fatalf("GetJob before: job=%+v err=%v", beforeJob, err)
	}

	const locSecret = "sk-redirect-secret"
	const bodySecret = "sk-redirect-body-secret"
	var metaHits atomic.Int32

	redirMux := http.NewServeMux()
	redirMux.HandleFunc("GET /meta", func(w http.ResponseWriter, r *http.Request) {
		metaHits.Add(1)
		fx.srv.ServeHTTP(w, r)
	})
	redirMux.HandleFunc("GET /meta/readonly", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/meta?secret="+locSecret)
		w.WriteHeader(http.StatusFound)
		_, _ = fmt.Fprintf(w, `{"error":"%s"}`, bodySecret)
	})
	redirTS := httptest.NewServer(redirMux)
	defer redirTS.Close()

	session, cleanup := connectTestClient(t, Options{
		APIURL:     redirTS.URL,
		Token:      "tok-read",
		HTTPClient: redirTS.Client(),
	})
	defer cleanup()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	msg := toolErrorText(t, res)
	for _, want := range []string{"HTTP 302", "redirect not allowed for read-only meta endpoint"} {
		if !strings.Contains(msg, want) {
			t.Errorf("302 tool error %q missing %q", msg, want)
		}
	}
	if strings.Contains(msg, locSecret) || strings.Contains(msg, bodySecret) {
		t.Errorf("302 tool error leaked Location/body secret: %q", msg)
	}
	if metaHits.Load() != 0 {
		t.Fatalf("redirect followed to /meta: metaHits=%d, want 0", metaHits.Load())
	}
	assertCooldownFixtureUnchanged(t, fx, beforeCD, beforeUpdatedAt, beforeJob.RetryAfter, "after 302 redirect")
}

type failingRoundTripper struct {
	err error
}

func (f failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestGetMetaTransportErrorNoLeak(t *testing.T) {
	const urlSecret = "sk-transport-url-secret"
	const locSecret = "sk-bad-location-secret"

	httpClient := &http.Client{
		Transport: failingRoundTripper{
			err: &url.Error{
				Op:  "Get",
				URL: "http://127.0.0.1:8737/meta/readonly?secret=" + urlSecret,
				Err: errors.New("malformed Location: /meta?k=" + locSecret),
			},
		},
	}

	session, cleanup := connectTestClient(t, Options{
		APIURL:     "http://127.0.0.1:8737",
		Token:      "tok-read",
		HTTPClient: httpClient,
	})
	defer cleanup()

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	msg := toolErrorText(t, res)
	if msg != "request GET /meta/readonly failed" {
		t.Errorf("transport error=%q, want fixed message", msg)
	}
	if strings.Contains(msg, urlSecret) || strings.Contains(msg, locSecret) {
		t.Errorf("transport error leaked secret: %q", msg)
	}
}

func TestGetMetaAuthErrorsUpstreamErrorsAndDecodeErrors(t *testing.T) {
	ctx := context.Background()

	// 1. Stdio against token-configured real API: 401 (no/wrong token) and 403 (non-read token).
	fx := newMCPCooldownRecoveryFixture(t)
	for _, tc := range []struct {
		name  string
		token string
		wants []string
	}{
		{"no_token", "", []string{"HTTP 401", "unauthorized"}},
		{"wrong_token", "tok-wrong", []string{"HTTP 401", "unauthorized"}},
		{"non_read_token", "tok-worker", []string{"HTTP 403", `missing required scope "read"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, cleanup := connectTestClient(t, Options{
				APIURL:     fx.ts.URL,
				Token:      tc.token,
				HTTPClient: fx.ts.Client(),
			})
			defer cleanup()

			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			msg := toolErrorText(t, res)
			for _, w := range tc.wants {
				if !strings.Contains(msg, w) {
					t.Errorf("%s error=%q missing %q", tc.name, msg, w)
				}
			}
		})
	}

	// 2. Real API internal DB error in ReadCooldowns (DR-13): MCP get_meta must not leak DB secret.
	t.Run("real_api_db_error_no_leak", func(t *testing.T) {
		const dbSecret = "nonexistent_sk_db_internal_secret"
		rawDB, err := sql.Open("sqlite", fx.dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer rawDB.Close()
		if _, err := rawDB.Exec(`DROP TABLE pool_cooldowns`); err != nil {
			t.Fatalf("DROP TABLE: %v", err)
		}
		if _, err := rawDB.Exec(`CREATE VIEW pool_cooldowns AS SELECT * FROM ` + dbSecret); err != nil {
			t.Fatalf("CREATE VIEW: %v", err)
		}

		session, cleanup := connectTestClient(t, Options{
			APIURL:     fx.ts.URL,
			Token:      "tok-read",
			HTTPClient: fx.ts.Client(),
		})
		defer cleanup()

		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		msg := toolErrorText(t, res)
		if !strings.Contains(msg, "HTTP 500") {
			t.Errorf("expected HTTP 500 in %q", msg)
		}
		if strings.Contains(msg, dbSecret) {
			t.Errorf("MCP get_meta leaked DB secret: %q", msg)
		}
	})

	// 3. Mock upstream 500 & 404 containing caller token + another dummy secret: neither leaks.
	t.Run("upstream_500_404_no_secret_leak", func(t *testing.T) {
		const callerTok = "caller-secret-tok-123"
		const otherSecret = "sk-dummy-secret-value"
		for _, status := range []int{http.StatusInternalServerError, http.StatusNotFound} {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, `{"error":"boom %s %s","reason":"why %s"}`, callerTok, otherSecret, otherSecret)
			}))
			session, cleanup := connectTestClient(t, Options{
				APIURL:     ts.URL,
				Token:      callerTok,
				HTTPClient: ts.Client(),
			})
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
			cleanup()
			ts.Close()
			if err != nil {
				t.Fatalf("CallTool(status=%d): %v", status, err)
			}
			msg := toolErrorText(t, res)
			if strings.Contains(msg, callerTok) || strings.Contains(msg, otherSecret) {
				t.Errorf("status=%d leaked secret in %q", status, msg)
			}
		}
	})

	// 4. Malformed JSON, top-level null, and response size limit exceeded.
	t.Run("decode_and_size_errors", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			want string
		}{
			{"malformed_json", `{"broken":`, "decode response from GET /meta/readonly failed"},
			{"top_level_null", `null`, "expected JSON object"},
		} {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			session, cleanup := connectTestClient(t, Options{
				APIURL:     ts.URL,
				Token:      "tok-read",
				HTTPClient: ts.Client(),
			})
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_meta", Arguments: map[string]any{}})
			cleanup()
			ts.Close()
			if err != nil {
				t.Fatalf("%s: CallTool: %v", tc.name, err)
			}
			msg := toolErrorText(t, res)
			if !strings.Contains(msg, tc.want) {
				t.Errorf("%s: error=%q missing %q", tc.name, msg, tc.want)
			}
		}

		// Oversized response body (> maxResponseBytes) returns errResponseTooLarge.
		bigBody := `{"pad":"` + strings.Repeat("a", 2048) + `"}`
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(bigBody))
		}))
		defer ts.Close()

		c, err := NewClient(ts.URL, "tok-read", ts.Client())
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		c.maxResponseBytes = 256
		_, err = c.GetMeta(ctx)
		if !errors.Is(err, errResponseTooLarge) {
			t.Errorf("oversized HTTP body err=%v, want errResponseTooLarge", err)
		}

		// Exceeding MCP frame budget returns errResponseTooLarge.
		c.maxResponseBytes = 0
		c.maxMCPFrameBytes = 1024
		_, err = c.GetMeta(ctx)
		if !errors.Is(err, errResponseTooLarge) {
			t.Errorf("oversized MCP frame err=%v, want errResponseTooLarge", err)
		}
	})
}
