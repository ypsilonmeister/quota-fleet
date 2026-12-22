package api

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestPreconditionAuthorization(t *testing.T) {
	cfg, tokens := stateAPIConfig()
	_, st, ts := newTestServer(t, Options{Config: cfg, Tokens: tokens})
	post := func(token string, body any) int {
		t.Helper()
		resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", token, body)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	job := func(reqID string, pr int) map[string]any {
		m := map[string]any{"request_id": reqID, "title": "t", "agent": "codex"}
		if pr > 0 {
			m["preconditions"] = []any{map[string]any{"kind": "github_pr", "repo": "o/r", "pr": pr, "state": "OPEN"}}
		}
		return m
	}
	expect := func(label string, got, want int) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: HTTP %d, want %d", label, got, want)
		}
	}
	expect("disabled", post("tok-alice", job("a", 1)), 400)
	cfg.StateChecks.PreconditionsEnabled = true
	expect("unauthenticated", post("", job("a", 1)), 401)
	expect("not listed", post("tok-bob", job("a", 1)), 403)
	expect("create", post("tok-alice", job("a", 1)), 201)
	expect("resend", post("tok-alice", job("a", 1)), 200)
	expect("changed", post("tok-alice", job("a", 2)), 409)
	expect("removed", post("tok-alice", job("a", 0)), 409)
	expect("other registrant", post("tok-alias", job("a", 1)), 409)
	expect("unauthorized resend", post("tok-bob", job("a", 0)), 403)

	saved, err := st.GetJobByRequestID(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	url := ts.URL + "/jobs/" + strconv.FormatInt(saved.ID, 10)
	body := func(method, url, token string) string {
		resp := doJSON(t, method, url, token, nil)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return string(raw)
	}
	if got := body(http.MethodPost, url+"/claim", "tok-alice"); !strings.Contains(got, "precondition_requires_launcher") {
		t.Fatal(got)
	}
	if got := body(http.MethodGet, url, "tok-bob"); !strings.Contains(got, `"precondition":{"state":"pending"`) {
		t.Fatal(got)
	}

	// A chain with only workdir_repo still needs the grant, also on v1.
	step := func(instr string) map[string]any {
		return map[string]any{"title": "t", "agent": "codex", "instructions": instr}
	}
	implement := step("x")
	implement["preconditions"] = []any{map[string]any{"kind": "workdir_repo", "repo": "o/r"}}
	def := map[string]any{"request_id": "c", "title": "t", "workspace": map[string]any{"workdir": "/w"},
		"steps": map[string]any{"implement": implement, "review": step("{{verdict.path}} {{verdict.nonce}}"),
			"fix": step("f"), "publish": step("p")}}
	for token, want := range map[string]int{"": 401, "tok-bob": 403} {
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", token, def)
		resp.Body.Close()
		expect("chain "+token, resp.StatusCode, want)
	}
	for _, c := range []config.StateChecksConfig{{}, {Enabled: true}, {PreconditionsEnabled: true}} {
		cfg.StateChecks.Enabled, cfg.StateChecks.PreconditionsEnabled = c.Enabled, c.PreconditionsEnabled
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "tok-alice", def)
		resp.Body.Close()
		expect("chain disabled", resp.StatusCode, 400)
	}
}
