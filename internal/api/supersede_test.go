package api

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

// docs/20-held-supersede.md, Issue #23. Bodies are decoded into maps to pin field names.

func postSupersede(t *testing.T, url, token string, body map[string]any, want int) map[string]any {
	t.Helper()
	resp := doJSON(t, http.MethodPost, url+"/jobs", token, body)
	if resp.StatusCode != want {
		t.Fatalf("POST %v = %d, want %d: %v", body, resp.StatusCode, want, decodeResp[map[string]any](t, resp))
	}
	out := decodeResp[map[string]any](t, resp)
	for _, k := range []string{"job", "held"} {
		if v, ok := out[k].(map[string]any); ok {
			return v
		}
	}
	return out
}

func supersedeBody(reqID, key string) map[string]any {
	return map[string]any{"request_id": reqID, "title": "publish", "agent": "claude", "supersede_key": key}
}

func supersedeServer(t *testing.T, mode string, remaining *int, tokens []config.APITokenConfig) string {
	t.Helper()
	cfg := agentChangeConfig()
	_, _, ts := newTestServer(t, Options{
		InstanceID: "supersede", Config: cfg, Pools: cfg.Pools, GateMode: mode, Tokens: tokens,
		SnapshotLoader: func() (*quota.Snapshot, error) {
			now, short := time.Now().UTC(), 80
			return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
				"claude": {MeasuredAt: now, WeeklyRemainingPercent: *remaining, ShortRemainingPercent: &short},
			}}, nil
		},
	})
	return ts.URL
}

func TestAPISupersedeResponses(t *testing.T) {
	remaining := 90
	url := supersedeServer(t, config.GateModeEnforce, &remaining, nil)

	first := postSupersede(t, url, "", supersedeBody("a", "o/r#1/publish"), http.StatusCreated)
	assertFields(t, "first", first, map[string]any{"supersede_key": "o/r#1/publish", "superseded_job_ids": nil, "superseded_by": nil})
	aID := first["id"].(float64)

	remaining = 0
	held := postSupersede(t, url, "", supersedeBody("b", "o/r#1/publish"), http.StatusAccepted)
	heldID := held["id"].(string)
	if fmt.Sprint(held["superseded_job_ids"]) != fmt.Sprint([]any{aID}) || held["supersede_key"] != "o/r#1/publish" {
		t.Fatalf("202: %v", held)
	}
	latest := postSupersede(t, url, "", supersedeBody("c", "o/r#1/publish"), http.StatusAccepted)
	if fmt.Sprint(latest["superseded_held_ids"]) != fmt.Sprint([]any{heldID}) {
		t.Fatalf("202 newest: %v", latest)
	}

	listed := listHeldByID(t, url)
	if by := fmt.Sprint(listed[heldID]["superseded_by"]); by != fmt.Sprintf("map[held_id:%s]", latest["id"]) {
		t.Errorf("list superseded_by = %s", by)
	}
	if listed[latest["id"].(string)]["supersede_key"] != "o/r#1/publish" {
		t.Errorf("list: %v", listed)
	}

	resp := doJSON(t, http.MethodGet, fmt.Sprintf("%s/jobs/%.0f", url, aID), "", nil)
	got := decodeResp[map[string]any](t, resp)
	if got["supersede_key"] != "o/r#1/publish" || got["status"] != "cancelled" ||
		fmt.Sprint(got["superseded_by"]) != fmt.Sprintf("map[held_id:%s]", heldID) {
		t.Errorf("GET job: %v", got)
	}

	// Resends.
	postSupersede(t, url, "", supersedeBody("c", "o/r#1/publish"), http.StatusAccepted)
	postSupersede(t, url, "", supersedeBody("c", ""), http.StatusConflict)
	postSupersede(t, url, "", supersedeBody("a", "other"), http.StatusConflict)
	postSupersede(t, url, "", supersedeBody("b", "o/r#1/publish"), http.StatusConflict)
	remaining = 90
	postSupersede(t, url, "", supersedeBody("a", "o/r#1/publish"), http.StatusOK)

	// Keyless responses carry none of the fields.
	plain := postSupersede(t, url, "", supersedeBody("plain", ""), http.StatusCreated)
	for key := range plain {
		if strings.HasPrefix(key, "supersede") {
			t.Errorf("keyless response has %s", key)
		}
	}
}

func TestAPISupersedeRejections(t *testing.T) {
	for _, mode := range []string{config.GateModeOff, config.GateModeDryRun, config.GateModeEnforce} {
		t.Run(mode, func(t *testing.T) {
			remaining := 90
			if mode == config.GateModeEnforce {
				remaining = 0
			}
			url := supersedeServer(t, mode, &remaining, nil)
			for name, mutate := range map[string]func(map[string]any){
				"draft":          func(b map[string]any) { b["draft"] = true },
				"spaced id":      func(b map[string]any) { b["request_id"] = " x" },
				"control":        func(b map[string]any) { b["supersede_key"] = "a\tb" },
				"missing parent": func(b map[string]any) { b["parent_id"] = 99 },
			} {
				body := supersedeBody(name, "k")
				mutate(body)
				t.Log(name)
				postSupersede(t, url, "", body, http.StatusBadRequest)
			}
		})
	}
}

func TestAPISupersedeScope(t *testing.T) {
	remaining := 90
	url := supersedeServer(t, config.GateModeOff, &remaining, []config.APITokenConfig{
		{Name: "alice", Token: "alice", Scopes: []string{config.ScopeRegister, config.ScopeRead}},
		{Name: "bob", Token: "bob", Scopes: []string{config.ScopeRegister}},
		{Name: "boss", Token: "boss", Scopes: []string{config.ScopeRegister, config.ScopeOperate}},
	})
	ids := func(v map[string]any) string { return fmt.Sprint(v["superseded_job_ids"]) }
	a := postSupersede(t, url, "alice", supersedeBody("a1", "k"), http.StatusCreated)
	b := postSupersede(t, url, "bob", supersedeBody("b1", "k"), http.StatusCreated)
	if b["superseded_job_ids"] != nil {
		t.Fatalf("register-only token cancelled another's job: %v", b)
	}
	a2 := postSupersede(t, url, "alice", supersedeBody("a2", "k"), http.StatusCreated)
	if ids(a2) != fmt.Sprint([]any{a["id"]}) {
		t.Fatalf("own: %v", a2)
	}
	boss := postSupersede(t, url, "boss", supersedeBody("o1", "k"), http.StatusCreated)
	if ids(boss) != fmt.Sprint([]any{b["id"], a2["id"]}) {
		t.Fatalf("operate: %v", boss)
	}
}

// PATCH on a superseded hold that registration missed is 409 and changes nothing.
func TestAPISupersedeReassignConflict(t *testing.T) {
	cfg := agentChangeConfig()
	now, short := time.Now().UTC(), 80
	st, ts, db := newAgentChangeTestServer(t, Options{
		Config: cfg, Pools: cfg.Pools, GateMode: config.GateModeEnforce,
		SnapshotLoader: func() (*quota.Snapshot, error) {
			return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
				"claude": {MeasuredAt: now, WeeklyRemainingPercent: 0, ShortRemainingPercent: &short},
			}}, nil
		},
	})
	old := postSupersede(t, ts.URL, "", supersedeBody("a", "k"), http.StatusAccepted)
	postSupersede(t, ts.URL, "", supersedeBody("b", "k"), http.StatusAccepted)
	id := old["id"].(string)
	if _, err := db.Exec(`UPDATE held_jobs SET status = 'held' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetHeldJob(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	resp := doJSON(t, http.MethodPatch, ts.URL+"/gate/held/"+id+"/agent", "",
		map[string]any{"agent": "claude", "model": "claude-opus", "reason": "r"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("PATCH = %d: %v", resp.StatusCode, decodeResp[map[string]any](t, resp))
	}
	after, err := st.GetHeldJob(context.Background(), id)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("hold changed: %+v %v", after, err)
	}
	assertAgentChangeCount(t, db, 0)
}

// #114 and #23 together: the secret scan covers supersede_key, and a rejected request
// supersedes nothing.
func TestAPISupersedeKeyIsSecretScanned(t *testing.T) {
	e := newScanEnv(t, "", "")
	value := dummyKey("key")
	if status, body := e.post(t, "/jobs", "tok-alice", supersedeBody("old", "k")); status != http.StatusCreated {
		t.Fatalf("old: %d %s", status, body)
	}
	before := e.rows(t)
	status, body := e.post(t, "/jobs", "tok-alice", supersedeBody("new", value))
	if status != http.StatusBadRequest || !strings.Contains(body, `"code":"secret_detected"`) ||
		!strings.Contains(body, "supersede_key") || strings.Contains(body, value) {
		t.Fatalf("%d %s", status, body)
	}
	if after := e.rows(t); after != before {
		t.Errorf("rows changed: %v -> %v", before, after)
	}
	e.absent(t, value)
}
