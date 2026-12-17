package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func chainTestDefinition(key string) map[string]any {
	return map[string]any{
		"definition_version": 2, "request_id": key, "title": "chain " + key, "publish_repo": "owner/repo",
		"workspace": map[string]any{"host": "h1", "workdir": "/srv/w"},
		"steps": map[string]any{
			"implement": map[string]any{"title": "implement", "agent": "codex", "instructions": "{{publish_target.path}} {{publish_target.nonce}}"},
			"review":    map[string]any{"title": "review", "agent": "codex", "instructions": "{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"},
			"fix":       map[string]any{"title": "fix", "agent": "codex", "instructions": "fix {{verdict.reviewed_commit}}"},
			"publish":   map[string]any{"action": "gh_pr_ready"},
		},
	}
}

func newChainMCPFixture(t *testing.T, wrapBackend func(http.Handler) http.Handler) (*httptest.Server, *store.Store, *config.Config) {
	t.Helper()
	tokens := []config.APITokenConfig{
		{Name: "publisher", Token: "tok-pub", Scopes: []string{"register", "publish"}},
		{Name: "other", Token: "tok-other", Scopes: []string{"register", "publish"}},
		{Name: "watch", Token: "tok-watch", Scopes: []string{"read"}},
		{Name: "ops", Token: "tok-ops", Scopes: []string{"operate"}},
		{Name: "mcp-register", Token: "tok-mcp", Scopes: []string{"read", "register", "publish"}},
		{Name: "register-only", Token: "tok-register", Scopes: []string{"register"}},
	}
	cfg := &config.Config{
		API:    config.APIConfig{Tokens: tokens},
		Chains: config.ChainsConfig{Publish: config.ChainPublishConfig{Enabled: true}},
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "fleet.db"), store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	opts := api.Options{Config: cfg, Tokens: tokens, Logger: log.New(io.Discard, "", 0), PublishGrants: fakeGrants{}}
	opts.MCPHandler = func(backend http.Handler) http.Handler {
		if wrapBackend != nil {
			backend = wrapBackend(backend)
		}
		return NewHTTPHandler(backend, nil)
	}
	ts := httptest.NewServer(api.NewServer(st, opts).Handler())
	t.Cleanup(ts.Close)
	return ts, st, cfg
}

// fakeGrants has owner/repo installed; owner/down cannot be verified.
type fakeGrants struct{}

func (fakeGrants) ResolvePublishRepo(_ context.Context, repo string) chain.PublishGrant {
	switch repo {
	case "owner/repo":
		return chain.PublishGrant{Status: chain.PublishGrantOK, RepoID: "repo-node"}
	case "owner/down":
		return chain.PublishGrant{Status: chain.PublishGrantUnavailable}
	}
	return chain.PublishGrant{Status: chain.PublishGrantNotInstalled}
}

func callChainTool(t *testing.T, session *mcp.ClientSession, name string, args any, wantError string) map[string]any {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if wantError != "" {
		if !res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, wantError) {
			t.Fatalf("%s wanted %q, got %+v", name, wantError, res)
		}
		return nil
	}
	if res.IsError {
		t.Fatalf("%s: %s", name, res.Content[0].(*mcp.TextContent).Text)
	}
	out := decodeToolResultJSON(t, res)
	structured, ok := res.StructuredContent.(map[string]any)
	if !ok || !reflect.DeepEqual(out, structured) {
		t.Fatalf("%s: structured result differs from text", name)
	}
	return out
}

func TestChainMCPWritesUseAPIAuthorizationAndIdempotency(t *testing.T) {
	ts, st, cfg := newChainMCPFixture(t, nil)
	ctx := context.Background()
	pub := connectHTTP(t, ts, "tok-pub")
	watch := connectHTTP(t, ts, "tok-watch")
	create := func(s *mcp.ClientSession, definition map[string]any, failure string) map[string]any {
		t.Helper()
		return callChainTool(t, s, "create_chain", map[string]any{"definition": definition}, failure)
	}

	def := chainTestDefinition("concurrent")
	const parallel = 6
	type reply struct {
		result *mcp.CallToolResult
		err    error
	}
	replies := make(chan reply, parallel)
	for range parallel {
		go func() {
			res, err := pub.CallTool(ctx, &mcp.CallToolParams{
				Name: "create_chain", Arguments: map[string]any{"definition": def},
			})
			replies <- reply{res, err}
		}()
	}
	created := 0
	var id string
	for range parallel {
		r := <-replies
		if r.err != nil || r.result.IsError {
			t.Fatalf("parallel registration: %+v, %v", r.result, r.err)
		}
		out := decodeToolResultJSON(t, r.result)
		runID := out["run"].(map[string]any)["id"].(string)
		if id != "" && runID != id {
			t.Fatalf("register created distinct run IDs %s and %s", runID, id)
		}
		id = runID
		if out["created"] == true {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("created=%d, want 1", created)
	}
	if create(pub, def, "")["created"] != false {
		t.Fatal("sequential resend should report created=false")
	}

	create(watch, def, "HTTP 403")
	create(connectHTTP(t, ts, "tok-mcp"), def, "HTTP 403")
	create(connectHTTP(t, ts, "tok-register"), def, "HTTP 403")
	create(connectHTTP(t, ts, "tok-other"), def, "HTTP 409")
	changed := chainTestDefinition("concurrent")
	changed["title"] = "different"
	create(pub, changed, "HTTP 409")
	unlisted := chainTestDefinition("unlisted")
	unlisted["publish_repo"] = "owner/other"
	create(pub, unlisted, "HTTP 403")
	down := chainTestDefinition("unverifiable")
	down["publish_repo"] = "owner/down"
	create(pub, down, "HTTP 503")
	badTarget := chainTestDefinition("state-target")
	badTarget["state_target"] = map[string]any{}
	create(pub, badTarget, "HTTP 400")
	badCheck := chainTestDefinition("state-check")
	badCheck["steps"].(map[string]any)["implement"].(map[string]any)["state_checks"] = []any{}
	create(pub, badCheck, "HTTP 400")

	page, err := st.ListChainRunsPage(ctx, store.ListChainRunsFilter{})
	if err != nil || len(page.Runs) != 1 {
		t.Fatalf("expected one run after resends and rejections: %+v, %v", page, err)
	}
	counts, err := st.CountByStatus(ctx)
	var total int64
	for _, count := range counts {
		total += count
	}
	if err != nil || total != 1 || counts[store.StatusQueued] != 1 {
		t.Fatalf("expected one initial job: %+v, %v", counts, err)
	}
	holds, err := st.ListHeldJobs(ctx, "", 10)
	if err != nil || len(holds) != 0 {
		t.Fatalf("unexpected held jobs: %+v, %v", holds, err)
	}

	apiDef := chainTestDefinition("api-first")
	data, err := json.Marshal(apiDef)
	if err != nil {
		t.Fatal(err)
	}
	resp := postChainTestJSON(t, ts, "/chains", "tok-pub", data)
	var first api.ChainDetailResponse
	if err := json.NewDecoder(resp.Body).Decode(&first); err != nil || resp.StatusCode != 201 {
		t.Fatalf("API first: HTTP %d, %v", resp.StatusCode, err)
	}
	resp.Body.Close()
	if out := create(pub, apiDef, ""); out["created"] != false ||
		out["run"].(map[string]any)["id"] != first.Run.ID {
		t.Fatalf("API-to-MCP resend: %+v", out)
	}

	cfg.Chains.Publish.Enabled = false
	create(pub, def, "HTTP 403")
	args := map[string]any{"id": id, "reason": "reason", "last_error": "compatibility reason"}
	callChainTool(t, pub, "get_chain", argsForChainID(id), "HTTP 403")
	callChainTool(t, watch, "get_chain", argsForChainID("missing"), "HTTP 404")
	callChainTool(t, watch, "cancel_chain", args, "HTTP 403")
	detail := callChainTool(t, watch, "get_chain", argsForChainID(id), "")
	if detail["run"].(map[string]any)["owner"] != "publisher" {
		t.Fatalf("owner lost: %+v", detail)
	}
	cancelled := callChainTool(t, pub, "cancel_chain", args, "")
	if cancelled["run"].(map[string]any)["stop_detail"] != "compatibility reason" ||
		len(cancelled["cancelled_job_ids"].([]any)) != 1 {
		t.Fatalf("cancel response: %+v", cancelled)
	}
	ops := connectHTTP(t, ts, "tok-ops")
	if again := callChainTool(t, ops, "cancel_chain", args, ""); again["already_cancelled"] != true {
		t.Fatalf("cancel resend: %+v", again)
	}

	job, claimed, err := st.ClaimByID(ctx, *first.Steps[0].JobID, 5)
	if err != nil || !claimed {
		t.Fatalf("claim initial step: %v", err)
	}
	// Rotate the registering principal to a read-only token with the same name.
	readOnlyOwner := []config.APITokenConfig{{Name: "publisher", Token: "tok-owner-read", Scopes: []string{"read"}}}
	readTS := httptest.NewServer(api.NewServer(st, api.Options{Config: cfg, Tokens: readOnlyOwner}).Handler())
	defer readTS.Close()
	owner, closeOwner := connectTestClient(t, Options{APIURL: readTS.URL, Token: "tok-owner-read"})
	defer closeOwner()
	running := callChainTool(t, owner, "cancel_chain", argsForChainID(first.Run.ID), "")
	if running["running_job_id"] != float64(job.ID) || running["warning"] == "" {
		t.Fatalf("claimed-job cancel response: %+v", running)
	}
}

func argsForChainID(id string) map[string]any { return map[string]any{"id": id} }

func postChainTestJSON(t *testing.T, ts *httptest.Server, path, token string, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestCreateChainMCPKeepsRawDefinitionAtAPILimit(t *testing.T) {
	captured := make(chan []byte, 4)
	ts, _, _ := newChainMCPFixture(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" && r.URL.Path == "/chains" {
				b, _ := io.ReadAll(r.Body)
				captured <- b
				r.Body = io.NopCloser(bytes.NewReader(b))
			}
			next.ServeHTTP(w, r)
		})
	})
	def := chainTestDefinition("raw-boundary")
	steps := def["steps"].(map[string]any)
	impl := steps["implement"].(map[string]any)
	impl["instructions"] = impl["instructions"].(string) + strings.Repeat("<>&", 10000)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(def); err != nil {
		t.Fatal(err)
	}
	start := bytes.TrimSpace(buf.Bytes())
	atLimit := append([]byte{'{'}, bytes.Repeat([]byte{' '}, chain.MaxDefinitionBytes-len(start))...)
	atLimit = append(atLimit, start[1:]...)
	oversized := append([]byte{'{', ' '}, atLimit[1:]...)
	nonIntegerVersion := bytes.Replace(start, []byte(`"definition_version":2`), []byte(`"definition_version":2.0`), 1)
	for _, test := range []struct {
		name   string
		body   []byte
		status int
		result string
	}{
		{"at limit", atLimit, 201, `"created":false`},
		{"above limit", oversized, 400, "definition exceeds"},
		{"non-integer version", nonIntegerVersion, 400, "cannot unmarshal"},
	} {
		t.Run(test.name, func(t *testing.T) {
			apiResp := postChainTestJSON(t, ts, "/chains?require_definition_version=2", "tok-pub", test.body)
			rawAPI, _ := io.ReadAll(apiResp.Body)
			apiResp.Body.Close()
			if apiResp.StatusCode != test.status {
				t.Fatalf("direct API: HTTP %d %s", apiResp.StatusCode, rawAPI)
			}
			// Send literal bytes on the RPC wire to avoid client-side HTML escaping.
			frame := append([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_chain","arguments":{"definition":`), test.body...)
			frame = append(frame, '}', '}', '}')
			mcpResp := postChainTestJSON(t, ts, "/mcp", "tok-pub", frame)
			raw, _ := io.ReadAll(mcpResp.Body)
			mcpResp.Body.Close()
			if mcpResp.StatusCode != 200 || !bytes.Contains(raw, []byte(test.result)) {
				t.Fatalf("MCP: HTTP %d %s", mcpResp.StatusCode, raw)
			}
			select {
			case forwarded := <-captured:
				if !bytes.Equal(forwarded, test.body) {
					t.Fatalf("MCP changed definition bytes: forwarded %d, sent %d", len(forwarded), len(test.body))
				}
			default:
				t.Fatal("MCP did not forward the definition")
			}
		})
	}
}
