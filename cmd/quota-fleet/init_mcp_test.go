package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestCLIInitCreatesMinimalSecureConfigAndGuardsOverwrite(t *testing.T) {
	dir := t.TempDir()
	workdir := t.TempDir()
	t.Chdir(workdir)
	workdir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	codex := "codex"
	if runtime.GOOS == "windows" {
		codex += ".exe"
		t.Setenv("PATHEXT", ".EXE")
	}
	if err := os.WriteFile(filepath.Join(binDir, codex), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "fleet.yaml")

	var out, errBuf bytes.Buffer
	code := run([]string{"init", "--config", cfgPath}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("init exit=%d stderr=%q", code, errBuf.String())
	}

	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("Stat(%q): %v", cfgPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("fleet.yaml perm = %#o, want 0600", perm)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load(generated fleet.yaml): %v", err)
	}
	if !strings.HasPrefix(cfg.InstanceID, "fleet-") || len(cfg.InstanceID) < len("fleet-")+16 {
		t.Errorf("unexpected instance_id = %q", cfg.InstanceID)
	}
	if launch := cfg.Agents["codex"].Launch; !strings.Contains(launch, "--model {model}") {
		t.Errorf("generated Codex launch does not pass the model: %q", launch)
	}
	if cfg.API.Token != "" {
		t.Error("init generated a legacy api.token")
	}
	wantScopes := map[string][]string{
		"coordinator": config.DefaultAPIScopes,
		"watch":       {config.ScopeRead},
	}
	if len(cfg.API.Tokens) != len(wantScopes) {
		t.Fatalf("generated %d named tokens, want %d", len(cfg.API.Tokens), len(wantScopes))
	}
	seenTokens := make(map[string]bool)
	for _, token := range cfg.API.Tokens {
		scopes, ok := wantScopes[token.Name]
		if !ok || !slices.Equal(token.Scopes, scopes) {
			t.Errorf("unexpected scopes for %q: %v", token.Name, token.Scopes)
		}
		decoded, err := hex.DecodeString(token.Token)
		if err != nil || len(decoded) < 32 {
			t.Errorf("%q token must encode at least 32 bytes as hex", token.Name)
		}
		if seenTokens[token.Token] {
			t.Error("generated tokens share a value")
		}
		seenTokens[token.Token] = true
		if strings.Contains(out.String(), token.Token) || strings.Contains(errBuf.String(), token.Token) {
			t.Errorf("init output leaked the %q token", token.Name)
		}
	}
	if !cfg.API.RequireAuth {
		t.Errorf("api.require_auth = false, want true")
	}
	if cfg.Runtime.EffectiveAdapter() != config.RuntimeAdapterSSH {
		t.Errorf("runtime.adapter = %q, want %q", cfg.Runtime.EffectiveAdapter(), config.RuntimeAdapterSSH)
	}
	if cfg.Limits.MaxClaimed != config.DefaultMaxClaimed || cfg.Limits.AttemptsCap != config.DefaultAttemptsCap {
		t.Errorf("limits = %+v, want {%d %d}", cfg.Limits, config.DefaultMaxClaimed, config.DefaultAttemptsCap)
	}
	localHost, ok := cfg.Hosts["local"]
	if !ok {
		t.Fatalf("expected hosts.local to be defined")
	}
	if localHost.Transport != "local" || localHost.OS != "linux" {
		t.Errorf("hosts.local = %+v, want transport=local os=linux", localHost)
	}
	if len(cfg.Agents) != 1 {
		t.Errorf("expected only the Codex CLI, got %v", cfg.AllAgents())
	}
	if errBuf.Len() != 0 {
		t.Errorf("unexpected init stderr with Codex on PATH: %q", errBuf.String())
	}
	if cfg.StateDir != filepath.Join(workdir, ".quota-fleet") || localHost.WorkdirRoot != workdir {
		t.Errorf("generated state_dir=%q workdir_root=%q, want paths based on %q", cfg.StateDir, localHost.WorkdirRoot, workdir)
	}
	if cfg.Evaluator.Mode != config.EvaluatorModeTypedOnly {
		t.Errorf("generated evaluator.mode = %q, want %q", cfg.Evaluator.Mode, config.EvaluatorModeTypedOnly)
	}

	if !strings.Contains(out.String(), "not printed") {
		t.Error("expected stdout to note tokens were written to file")
	}

	// Overwrite guard: running init again on the same path must fail and preserve original content.
	origBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("ReadFile original: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	code = run([]string{"init", "--config", cfgPath}, &out, &errBuf)
	if code == 0 {
		t.Fatalf("second init unexpectedly succeeded; expected overwrite guard error")
	}
	if !strings.Contains(errBuf.String(), "already exists") {
		t.Errorf("expected overwrite guard error message, got stderr=%q", errBuf.String())
	}
	afterBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("ReadFile after second init: %v", err)
	}
	if !bytes.Equal(origBytes, afterBytes) {
		t.Errorf("existing fleet.yaml was modified despite overwrite guard")
	}

	// Uniqueness: another init in a different file generates different instance_id and token.
	t.Setenv("PATH", t.TempDir())
	cfgPath2 := filepath.Join(dir, "fleet2.yaml")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"init", "--config", cfgPath2}, &out, &errBuf); code != 0 {
		t.Fatalf("second path init exit=%d stderr=%q", code, errBuf.String())
	}
	cfg2, err := config.Load(cfgPath2)
	if err != nil {
		t.Fatalf("config.Load(fleet2.yaml): %v", err)
	}
	if len(cfg2.Agents) != 0 || !strings.Contains(errBuf.String(), "no supported agent CLI found on PATH") {
		t.Errorf("expected empty agents and a PATH warning, got agents=%v stderr=%q", cfg2.AllAgents(), errBuf.String())
	}
	if cfg2.InstanceID == cfg.InstanceID {
		t.Errorf("expected distinct random instance_id across init calls")
	}
	for _, token := range cfg2.API.Tokens {
		if seenTokens[token.Token] {
			t.Errorf("second init reused a token value for %q", token.Name)
		}
		if strings.Contains(out.String(), token.Token) || strings.Contains(errBuf.String(), token.Token) {
			t.Errorf("second init output leaked the %q token", token.Name)
		}
	}
}

func TestCLIMCPConfigSnippetsAndNoTokenLeak(t *testing.T) {
	const secretToken = "qf-super-secret-token-should-never-appear"
	t.Setenv("QUOTA_FLEET_TOKEN", secretToken)
	t.Setenv("QUOTA_FLEET_API_URL", "http://127.0.0.1:9999")

	// Default format ("all") includes both Claude Code CLI and generic JSON snippets.
	var out, errBuf bytes.Buffer
	code := run([]string{"mcp", "config"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("mcp config exit=%d stderr=%q", code, errBuf.String())
	}
	allOut := out.String()
	for _, want := range []string{
		"claude mcp add quota-fleet",
		`QUOTA_FLEET_API_URL="http://127.0.0.1:9999"`,
		`QUOTA_FLEET_TOKEN="${QUOTA_FLEET_TOKEN}"`,
		`"mcpServers"`,
		`"quota-fleet"`,
		`"QUOTA_FLEET_TOKEN": "${QUOTA_FLEET_TOKEN}"`,
	} {
		if !strings.Contains(allOut, want) {
			t.Errorf("mcp config output missing %q:\n%s", want, allOut)
		}
	}
	if strings.Contains(allOut, secretToken) || strings.Contains(errBuf.String(), secretToken) {
		t.Fatalf("mcp config leaked QUOTA_FLEET_TOKEN value")
	}

	// JSON-only format must be valid JSON referencing ${QUOTA_FLEET_TOKEN}.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"mcp", "config", "--format", "json", "--url", "http://100.64.0.1:8737", "--binary", "/usr/local/bin/quota-fleet"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("mcp config --format json exit=%d stderr=%q", code, errBuf.String())
	}
	var parsed mcpClientConfigJSON
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("json.Unmarshal(mcp config --format json): %v\noutput:\n%s", err, out.String())
	}
	entry, ok := parsed.MCPServers["quota-fleet"]
	if !ok {
		t.Fatalf("missing mcpServers.quota-fleet entry")
	}
	if entry.Command != "/usr/local/bin/quota-fleet" {
		t.Errorf("command = %q, want /usr/local/bin/quota-fleet", entry.Command)
	}
	if len(entry.Args) != 1 || entry.Args[0] != "mcp" {
		t.Errorf("args = %v, want [mcp]", entry.Args)
	}
	if entry.Env["QUOTA_FLEET_API_URL"] != "http://100.64.0.1:8737" {
		t.Errorf("QUOTA_FLEET_API_URL = %q", entry.Env["QUOTA_FLEET_API_URL"])
	}
	if entry.Env["QUOTA_FLEET_TOKEN"] != "${QUOTA_FLEET_TOKEN}" {
		t.Errorf("QUOTA_FLEET_TOKEN = %q, want ${QUOTA_FLEET_TOKEN}", entry.Env["QUOTA_FLEET_TOKEN"])
	}
	if strings.Contains(out.String(), secretToken) {
		t.Fatalf("json output leaked QUOTA_FLEET_TOKEN value")
	}

	// Claude Code format only.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"mcp", "config", "--format", "claude-code"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("mcp config --format claude-code exit=%d stderr=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "claude mcp add quota-fleet") || strings.Contains(out.String(), `"mcpServers"`) {
		t.Errorf("unexpected claude-code output:\n%s", out.String())
	}

	// Invalid format fails.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"mcp", "config", "--format", "yaml"}, &out, &errBuf); code == 0 {
		t.Errorf("expected non-zero exit for invalid --format")
	}
}

func TestCLIMCPServeContextToolsListAndStatus(t *testing.T) {
	const testToken = "cli-mcp-test-token"
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/status" {
			_, _ = w.Write([]byte(`{"instance_id":"cli-mcp-inst","counts":{"queued":1},"total":1}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	t.Setenv("QUOTA_FLEET_API_URL", ts.URL)
	t.Setenv("QUOTA_FLEET_TOKEN", testToken)

	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	var errBuf bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- runMCPServeContext(ctx, st, &errBuf)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "cli-test-client", Version: "0.0.1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		cancel()
		t.Fatalf("client.Connect: %v (stderr=%q)", err, errBuf.String())
	}

	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		_ = session.Close()
		cancel()
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != 17 {
		t.Errorf("ListTools count = %d, want 17", len(listRes.Tools))
	}

	callRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fleet_status",
		Arguments: map[string]any{},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("fleet_status failed: err=%v res=%+v", err, callRes)
	}
	if gotAuth != "Bearer "+testToken {
		t.Errorf("Authorization header = %q, want %q", gotAuth, "Bearer "+testToken)
	}

	_ = session.Close()
	cancel()
	select {
	case code := <-doneCh:
		if code != 0 {
			t.Fatalf("runMCPServeContext exit=%d stderr=%q", code, errBuf.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("runMCPServeContext did not exit after cancel")
	}
}

func TestServeBannerAndMissingGeminiAPIKeyWarning(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	cfgPath := filepath.Join(dir, "fleet.yaml")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	// Intentionally omit limits to also verify serve starts with default limits (3/3).
	cfgYAML := fmt.Sprintf(`
instance_id: "serve-banner-inst"
state_dir: "%s"
api:
  listen: "%s"
  token: "test-bearer-token"
  require_auth: true
runtime:
  adapter: "ssh"
quota:
  gate_mode: "dry-run"
evaluator:
  mode: "typed+decision"
`, filepath.ToSlash(stateDir), addr)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var out, errBuf bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- runServeContext(ctx, []string{"--config", cfgPath}, &out, &errBuf)
	}()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	deadline := time.Now().Add(3 * time.Second)
	for {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/status", nil)
		req.Header.Set("Authorization", "Bearer test-bearer-token")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("serve did not become ready on %s; stderr=%s", addr, errBuf.String())
		}
		time.Sleep(15 * time.Millisecond)
	}

	cancel()
	select {
	case code := <-doneCh:
		if code != 0 {
			t.Fatalf("serve exit code = %d, want 0; stderr=%s", code, errBuf.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("serve did not shut down within timeout")
	}

	banner := out.String()
	for _, want := range []string{
		"adapter:   ssh",
		"gate_mode: dry-run",
		"evaluator: typed+decision",
		"notifier:  file",
		"api_auth:  enabled (bearer token)",
		fmt.Sprintf("ui_url:    http://%s/ui/", addr),
		"WARNING:",
		"GEMINI_API_KEY",
		"free-form acceptance criteria",
	} {
		if !strings.Contains(banner, want) {
			t.Errorf("serve banner missing %q:\n%s", want, banner)
		}
	}
	if strings.Contains(banner, "test-bearer-token") {
		t.Errorf("serve banner must not leak api.token")
	}

	// When GEMINI_API_KEY is set, warning must not appear.
	t.Setenv("GEMINI_API_KEY", "dummy-key-for-banner-test")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	var bannerWithKey bytes.Buffer
	printServeBanner(&bannerWithKey, nil, cfg, addr, cfg.DBPath(), cfg.Runtime.EffectiveDeliveriesDir(cfg.StateDir))
	if strings.Contains(bannerWithKey.String(), "WARNING:") {
		t.Errorf("unexpected warning when GEMINI_API_KEY is set:\n%s", bannerWithKey.String())
	}
}

func TestCLIMCPConfigHTTPSnippetNoTokenLeak(t *testing.T) {
	const secretToken = "qf-super-secret-token-should-never-appear"
	t.Setenv("QUOTA_FLEET_TOKEN", secretToken)

	var out, errBuf bytes.Buffer
	code := run([]string{"mcp", "config", "--format", "http", "--url", "http://100.64.0.1:8737/"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errBuf.String())
	}
	var parsed struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	e := parsed.MCPServers["quota-fleet"]
	if e.Type != "http" || e.URL != "http://100.64.0.1:8737/mcp" || e.Headers["Authorization"] != "Bearer ${QUOTA_FLEET_TOKEN}" {
		t.Fatalf("unexpected entry: %+v", e)
	}
	if strings.Contains(out.String(), secretToken) {
		t.Fatalf("http snippet leaked token value")
	}
}

func TestCLIMCPServeContextURLValidationAndNoLeak(t *testing.T) {
	// 1. Startup-rejected URLs must exit 1 with a fixed stderr error and never echo the URL or secrets (DR-12).
	for _, tc := range []struct {
		name    string
		rawURL  string
		secret  string
		wantMsg string
	}{
		{
			name:    "invalid_escape_fragment",
			rawURL:  "http://127.0.0.1:8737/meta#sk-startup-secret%ZZ",
			secret:  "sk-startup-secret",
			wantMsg: "invalid QUOTA_FLEET_API_URL: failed to parse URL",
		},
		{
			name:    "invalid_scheme",
			rawURL:  "ftp://127.0.0.1:8737?secret=sk-scheme-secret",
			secret:  "sk-scheme-secret",
			wantMsg: "invalid QUOTA_FLEET_API_URL: must include http(s) scheme and host",
		},
	} {
		t.Run("startup_"+tc.name, func(t *testing.T) {
			t.Setenv("QUOTA_FLEET_API_URL", tc.rawURL)
			t.Setenv("QUOTA_FLEET_TOKEN", "tok-read")
			_, st := mcp.NewInMemoryTransports()
			var errBuf bytes.Buffer
			code := runMCPServeContext(context.Background(), st, &errBuf)
			if code != 1 {
				t.Fatalf("exit code = %d, want 1 (stderr=%q)", code, errBuf.String())
			}
			stderr := errBuf.String()
			if !strings.Contains(stderr, tc.wantMsg) {
				t.Errorf("stderr %q missing %q", stderr, tc.wantMsg)
			}
			if strings.Contains(stderr, tc.secret) || strings.Contains(stderr, tc.rawURL) {
				t.Errorf("stderr leaked configured URL/secret: %q", stderr)
			}
		})
	}

	// 2. Startup-accepted ambiguous URLs (query/fragment) must be rejected before sending by get_meta,
	// with 0 hits to /meta, no DB mutation, and no URL/secret leak in MCP response or stderr (DR-10 / DR-12).
	ctx := context.Background()
	enabled := true
	dir := t.TempDir()
	usagePath := filepath.Join(dir, "usage.json")
	cfg := &config.Config{
		Pools: map[string]config.PoolConfig{"codex": {Provider: "codex-usage"}},
		Quota: config.QuotaConfig{
			GateMode: config.GateModeEnforce,
			Cooldown: config.CooldownConfig{Enabled: &enabled},
			Requeue:  config.RequeueConfig{Enabled: &enabled},
		},
	}
	st, err := store.Open(ctx, filepath.Join(dir, "fleet.db"), store.Options{InstanceID: "cli-mcp-url-test", Config: cfg})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	job, _, err := st.CreateJob(ctx, store.CreateJobParams{
		RequestID:   "req-cli-cd",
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
	if _, err := st.RequeueOnRateLimit(ctx, claimed.ID, claimed.ClaimedBy, "usage limit", "failed", "codex:quota_limit"); err != nil {
		t.Fatalf("RequeueOnRateLimit: %v", err)
	}
	cds, err := st.ListCooldowns(ctx)
	if err != nil || len(cds) != 1 {
		t.Fatalf("ListCooldowns: len=%d err=%v", len(cds), err)
	}
	fixedNow := cds[0].TriggeredAt.Add(2 * time.Minute)
	freshTS := cds[0].TriggeredAt.Add(30 * time.Second).UTC().Format(time.RFC3339Nano)
	v1 := fmt.Sprintf(`{"schema_version":1,"generated_at":%q,"pools":{"codex":{"status":"ok","measured_at":%q,"weekly":{"remaining_percent":85},"short":{"remaining_percent":90,"window":"5h"}}}}`, freshTS, freshTS)
	if err := os.WriteFile(usagePath, []byte(v1), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	beforeJob, err := st.GetJob(ctx, job.ID)
	if err != nil || beforeJob.RetryAfter == nil {
		t.Fatalf("GetJob before: job=%+v err=%v", beforeJob, err)
	}

	apiSrv := api.NewServer(st, api.Options{
		InstanceID:       "cli-mcp-url-test",
		GateMode:         config.GateModeEnforce,
		QuotaUsageFile:   usagePath,
		QuotaUsageFormat: config.UsageFormatV1,
		QuotaStaleAfter:  30 * time.Minute,
		Pools:            cfg.Pools,
		Config:           cfg,
		Logger:           log.New(io.Discard, "", 0),
		Tokens: []config.APITokenConfig{
			{Name: "viewer", Token: "tok-read", Scopes: []string{config.ScopeRead}},
		},
		Now: func() time.Time { return fixedNow },
	})
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		apiSrv.ServeHTTP(w, r)
	}))
	defer ts.Close()

	for _, tc := range []struct {
		name   string
		rawURL string
		secret string
	}{
		{"query", ts.URL + "/meta?secret=sk-query-secret", "sk-query-secret"},
		{"empty_query", ts.URL + "/meta?", "/meta?"},
		{"fragment", ts.URL + "/meta#sk-frag-secret", "sk-frag-secret"},
	} {
		t.Run("runtime_"+tc.name, func(t *testing.T) {
			t.Setenv("QUOTA_FLEET_API_URL", tc.rawURL)
			t.Setenv("QUOTA_FLEET_TOKEN", "tok-read")

			ct, serverTransport := mcp.NewInMemoryTransports()
			runCtx, cancel := context.WithCancel(context.Background())
			var errBuf bytes.Buffer
			doneCh := make(chan int, 1)
			go func() {
				doneCh <- runMCPServeContext(runCtx, serverTransport, &errBuf)
			}()

			client := mcp.NewClient(&mcp.Implementation{Name: "cli-url-test", Version: "0.0.1"}, nil)
			session, err := client.Connect(runCtx, ct, nil)
			if err != nil {
				cancel()
				t.Fatalf("client.Connect: %v (stderr=%q)", err, errBuf.String())
			}

			res, err := session.CallTool(runCtx, &mcp.CallToolParams{
				Name:      "get_meta",
				Arguments: map[string]any{},
			})
			_ = session.Close()
			cancel()
			code := <-doneCh
			if code != 0 {
				t.Fatalf("runMCPServeContext exit=%d stderr=%q", code, errBuf.String())
			}
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if !res.IsError || len(res.Content) == 0 {
				t.Fatalf("expected tool error, got %+v", res)
			}
			tcText := res.Content[0].(*mcp.TextContent).Text
			if tcText != "invalid base URL for read-only meta endpoint" {
				t.Errorf("tool error=%q, want fixed message", tcText)
			}
			if strings.Contains(tcText, tc.secret) || strings.Contains(tcText, tc.rawURL) {
				t.Errorf("tool error leaked URL/secret: %q", tcText)
			}
			if strings.Contains(errBuf.String(), tc.secret) || strings.Contains(errBuf.String(), tc.rawURL) {
				t.Errorf("stderr leaked URL/secret: %q", errBuf.String())
			}
		})
	}

	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for ambiguous URLs, got %d", hits.Load())
	}
	afterCDs, err := st.ListCooldowns(ctx)
	if err != nil || len(afterCDs) != 1 || afterCDs[0].ClearedAt != nil || afterCDs[0].ClearedReason != "" {
		t.Fatalf("cooldown mutated: %+v err=%v", afterCDs, err)
	}
	afterJob, err := st.GetJob(ctx, job.ID)
	if err != nil || afterJob.RetryAfter == nil || !afterJob.RetryAfter.Equal(*beforeJob.RetryAfter) {
		t.Fatalf("job retry_after mutated: before=%v after=%v err=%v", beforeJob.RetryAfter, afterJob.RetryAfter, err)
	}
}
