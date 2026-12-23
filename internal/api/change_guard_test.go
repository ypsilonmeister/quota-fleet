package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func guardJob(reqID string, guard any) map[string]any {
	m := map[string]any{"request_id": reqID, "title": "t", "agent": "codex"}
	if guard != nil {
		m["change_guard"] = guard
	}
	return m
}

func expectStatus(t *testing.T, method, url string, body any, want int) string {
	t.Helper()
	resp := doJSON(t, method, url, "", body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("%s %s: HTTP %d, want %d: %s", method, url, resp.StatusCode, want, raw)
	}
	return string(raw)
}

func TestChangeGuardJobRegistration(t *testing.T) {
	cfg := &config.Config{Hosts: map[string]config.HostConfig{"win": {OS: "windows"}}}
	_, st, ts := newTestServer(t, Options{Config: cfg})
	url := ts.URL + "/jobs"
	guard := map[string]any{"forbidden_paths": []string{"go.sum"}}
	for _, bad := range []any{map[string]any{}, map[string]any{"x": 1}, map[string]any{"allowed_paths": []string{}}} {
		expectStatus(t, http.MethodPost, url, guardJob("bad", bad), 400)
	}
	body := expectStatus(t, http.MethodPost, url, guardJob("a", guard), 201)
	if !strings.Contains(body, `"change_guard":{"declaration":{"forbidden_paths":["go.sum"]}}`) {
		t.Fatalf("response: %s", body)
	}
	expectStatus(t, http.MethodPost, url, guardJob("a", guard), 200)
	expectStatus(t, http.MethodPost, url, guardJob("a", nil), 409)
	expectStatus(t, http.MethodPost, url, guardJob("a", map[string]any{"max_diff_lines": 1}), 409)
	expectStatus(t, http.MethodPost, url, guardJob("plain", nil), 201)
	expectStatus(t, http.MethodPost, url, guardJob("plain", guard), 409)

	win := guardJob("w", guard)
	win["host"] = "win"
	expectStatus(t, http.MethodPost, url, win, 400)
	// A row registered before the host became Windows keeps its resend result.
	later := guardJob("later", guard)
	later["host"] = "h"
	expectStatus(t, http.MethodPost, url, later, 201)
	cfg.Hosts["h"] = config.HostConfig{OS: "windows"}
	expectStatus(t, http.MethodPost, url, later, 200)

	// The CLI and MCP path (Store) applies the same resend rule.
	if _, _, err := st.CreateJob(context.Background(), store.CreateJobParams{RequestID: "a", Title: "t"}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("store resend without the guard: %v", err)
	}
}

func TestChangeGuardHeldAndRelease(t *testing.T) {
	_, st, _ := newTestServer(t, Options{})
	ctx := context.Background()
	limit := 3
	params := store.CreateJobParams{RequestID: "h", Title: "t", Agent: "codex",
		ChangeGuard: &changeguard.Guard{MaxDiffLines: &limit}}
	held, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: "h", Pool: "codex", Payload: params, Reason: "quota"})
	if err != nil {
		t.Fatal(err)
	}
	other := params
	other.ChangeGuard = nil
	if _, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: "h", Pool: "codex", Payload: other}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("hold resend: %v", err)
	}
	out, err := st.ReleaseHeld(ctx, store.ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version, SelectedPool: "codex"})
	if err != nil || out.Job == nil {
		t.Fatal(out, err)
	}
	g, err := st.GetJobChangeGuard(ctx, out.Job.ID)
	if err != nil || g == nil || *g.Guard.MaxDiffLines != 3 {
		t.Fatalf("the released job lost the guard: %+v %v", g, err)
	}

	// A job left by an interrupted release is adopted only with the same guard.
	params.RequestID = "adopt"
	held, _, err = st.HoldJob(ctx, store.HoldJobParams{RequestID: "adopt", Pool: "codex", Payload: params})
	if err != nil {
		t.Fatal(err)
	}
	other.RequestID = "adopt"
	if _, _, err := st.CreateJob(ctx, other); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReleaseHeld(ctx, store.ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("adopted an unguarded job: %v", err)
	}
}

func TestChangeGuardDefinition(t *testing.T) {
	cfg := &config.Config{Hosts: map[string]config.HostConfig{"win": {OS: "windows"}}}
	_, st, ts := newTestServer(t, Options{Config: cfg, Chains: ChainOptions{MaxRoundsCap: 10},
		Tokens: []config.APITokenConfig{{Name: "a", Token: "tok", Scopes: []string{config.ScopeRegister, config.ScopeRead}}}})
	post := func(body map[string]any, want int) {
		t.Helper()
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "tok", body)
		defer resp.Body.Close()
		if raw, _ := io.ReadAll(resp.Body); resp.StatusCode != want {
			t.Fatalf("HTTP %d, want %d: %s", resp.StatusCode, want, raw)
		}
	}
	body := chainBody("g", nil)
	body["change_guard"] = nil
	post(body, 400)
	body["change_guard"] = map[string]any{"max_files_changed": -1}
	post(body, 400)
	body["change_guard"] = map[string]any{"max_files_changed": 2}
	body["workspace"].(map[string]any)["host"] = "win"
	post(body, 400)
	body["workspace"].(map[string]any)["host"] = "h1"
	post(body, 201)
	post(body, 200)
	run, err := st.GetChainRunByRequestID(context.Background(), "g")
	if err != nil {
		t.Fatal(err)
	}
	steps, err := st.ListChainSteps(context.Background(), run.ID)
	if err != nil || steps[0].JobID == nil {
		t.Fatal(err)
	}
	if g, err := st.GetJobChangeGuard(context.Background(), *steps[0].JobID); err != nil || g == nil {
		t.Fatalf("the step job has no guard: %v", err)
	}
	delete(body, "change_guard")
	post(body, 409)

	// An unguarded definition keeps its canonical form and hash.
	def, err := chain.DecodeStored(run.DefinitionJSON)
	if err != nil {
		t.Fatal(err)
	}
	def.ChangeGuard = nil
	js, _, err := def.CanonicalJSON()
	if err != nil || strings.Contains(js, "change_guard") {
		t.Fatal(js, err)
	}
}
