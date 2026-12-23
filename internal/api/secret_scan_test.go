package api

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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Key-shaped values are assembled at run time so that this repository stays publishable.
func dummyKey(seed string) string {
	return "gh" + "p_" + seed + strings.Repeat("Ab3", 13)
}

type scanEnv struct {
	st     *store.Store
	url    string
	dbPath string
	logs   *bytes.Buffer
}

func newScanEnv(t *testing.T, scanMode, gateMode string) *scanEnv {
	t.Helper()
	e := &scanEnv{dbPath: filepath.Join(t.TempDir(), "fleet.db"), logs: &bytes.Buffer{}}
	_, st, ts := newTestServerAt(t, Options{
		InstanceID: "scan",
		Tokens: []config.APITokenConfig{
			{Name: "alice", Token: "tok-alice", Scopes: []string{config.ScopeRegister, config.ScopeRead, config.ScopePublish}},
			{Name: "ops", Token: "tok-ops", Scopes: []string{config.ScopeRead, config.ScopeOperate}},
		},
		Config:   &config.Config{SecretScan: config.SecretScanConfig{Mode: scanMode}},
		GateMode: gateMode,
		Logger:   log.New(e.logs, "", 0),
		Chains:   ChainOptions{MaxRoundsCap: 10},
	}, e.dbPath)
	e.st, e.url = st, ts.URL
	return e
}

func (e *scanEnv) post(t *testing.T, path, token string, body any) (int, string) {
	t.Helper()
	resp := doJSON(t, http.MethodPost, e.url+path, token, body)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

func (e *scanEnv) rows(t *testing.T) [4]int {
	t.Helper()
	db, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var out [4]int
	for i, table := range []string{"jobs", "held_jobs", "chain_runs", "gate_decisions"} {
		if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&out[i]); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// absent fails when value reached the database or the log.
func (e *scanEnv) absent(t *testing.T, value string) {
	t.Helper()
	for _, path := range []string{e.dbPath, e.dbPath + "-wal"} {
		raw, err := os.ReadFile(path)
		if err == nil && bytes.Contains(raw, []byte(value)) {
			t.Errorf("value stored in %s", filepath.Base(path))
		}
	}
	if strings.Contains(e.logs.String(), value) {
		t.Error("value written to the log")
	}
}

func job(id, instructions string) map[string]any {
	return map[string]any{"request_id": id, "title": "t", "agent": "codex", "instructions": instructions}
}

func TestSecretScanRejectsRegistration(t *testing.T) {
	for _, gate := range []string{config.GateModeOff, config.GateModeDryRun, config.GateModeEnforce} {
		t.Run(gate, func(t *testing.T) {
			e := newScanEnv(t, "", gate)
			value := dummyKey("reg")
			if status, body := e.post(t, "/chains", "tok-alice", chainBody("base", nil)); status != 201 {
				t.Fatalf("chain: %d %s", status, body)
			}
			list := decodeResp[ListChainsResponse](t, doJSON(t, http.MethodGet, e.url+"/chains", "tok-alice", nil))
			before := e.rows(t)

			chain := chainBody("c2", nil)
			chain["steps"].(map[string]any)["review"].(map[string]any)["instructions"] = "{{verdict.path}} {{verdict.nonce}}\nuse " + value
			keyed := job("j3", "x")
			keyed["state_checks"] = []any{map[string]any{value: 1}}
			for name, req := range map[string]struct {
				path string
				body any
			}{
				"job":          {"/jobs", job("j1", "use "+value)},
				"job criteria": {"/jobs", map[string]any{"request_id": "j2", "title": "t", "acceptance_criteria": value}},
				"nested key":   {"/jobs", keyed},
				"chain":        {"/chains", chain},
				"resume":       {"/chains/" + list.Runs[0].ID + "/resume", map[string]any{"request_id": "r1", "reason": value}},
			} {
				status, body := e.post(t, req.path, "tok-alice", req.body)
				if status != 400 || !strings.Contains(body, `"code":"secret_detected"`) || strings.Contains(body, value) {
					t.Errorf("%s: %d %s", name, status, body)
				}
			}
			if after := e.rows(t); after != before {
				t.Errorf("rows changed: %v -> %v", before, after)
			}
			e.absent(t, value)
		})
	}
}

func TestSecretScanAllowedMatchesDoNotHideOthers(t *testing.T) {
	e := newScanEnv(t, "", "")
	first, second := dummyKey("one"), dummyKey("two")
	allow := func(text string) {
		t.Helper()
		_, body := e.post(t, "/jobs", "tok-alice", job("probe", text))
		f := decodeString[SecretRejection](t, body).Findings[0]
		if status, body := e.post(t, "/secret-allowances", "tok-ops", AllowSecretRequest{f.Fingerprint, f.Rule, "test key"}); status != 201 {
			t.Fatalf("allow: %d %s", status, body)
		}
	}
	allow(first)
	status, body := e.post(t, "/jobs", "tok-alice", job("many", strings.Repeat(first+"\n", 100)+second))
	got := decodeString[SecretRejection](t, body)
	if status != 400 || got.BlockedTotal != 1 || got.Findings[0].Line != 101 {
		t.Fatalf("%d %s", status, body)
	}
	// The same position under another rule still blocks.
	status, body = e.post(t, "/jobs", "tok-alice", job("both", "GITHUB_TOKEN="+first))
	if got := decodeString[SecretRejection](t, body); status != 400 || got.BlockedTotal != 1 || got.Findings[0].Rule != "secret-assignment" {
		t.Fatalf("%d %s", status, body)
	}
}

func TestSecretAllowanceFlow(t *testing.T) {
	e := newScanEnv(t, "", "")
	value := dummyKey("flow")
	_, body := e.post(t, "/jobs", "tok-alice", job("a", value))
	f := decodeString[SecretRejection](t, body).Findings[0]
	req := AllowSecretRequest{f.Fingerprint, f.Rule, "fixture"}
	if status, _ := e.post(t, "/secret-allowances", "tok-alice", req); status != 403 {
		t.Fatalf("register token allowed: %d", status)
	}
	if status, body := e.post(t, "/secret-allowances", "tok-ops", AllowSecretRequest{f.Fingerprint, f.Rule, value}); status != 400 || strings.Contains(body, value) {
		t.Fatalf("secret reason: %d %s", status, body)
	}
	if status, body := e.post(t, "/secret-allowances", "tok-ops", req); status != 201 {
		t.Fatalf("allow: %d %s", status, body)
	}
	if status, body := e.post(t, "/jobs", "tok-alice", job("a", value)); status != 201 {
		t.Fatalf("resend: %d %s", status, body)
	}
	resp := doJSON(t, http.MethodDelete, e.url+"/secret-allowances/"+f.Fingerprint, "tok-ops", nil)
	resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	if status, _ := e.post(t, "/jobs", "tok-alice", job("b", value)); status != 400 {
		t.Fatalf("after revoke: %d", status)
	}
	// The job registered under the allowance keeps answering its request_id.
	if status, body := e.post(t, "/jobs", "tok-alice", job("a", value)); status != 200 {
		t.Fatalf("existing row: %d", status)
	} else if !strings.Contains(body, `"created":false`) {
		t.Fatal(body)
	}
}

func TestSecretScanResendOfOlderSecretRequestID(t *testing.T) {
	for _, gate := range []string{config.GateModeOff, config.GateModeEnforce} {
		e := newScanEnv(t, "", gate)
		id := " " + dummyKey("old") + " "
		// Registered before the scan existed.
		if _, _, err := e.st.CreateJob(context.Background(), store.CreateJobParams{RequestID: id, Title: "t", Agent: "codex"}); err != nil {
			t.Fatal(err)
		}
		if status, body := e.post(t, "/jobs", "tok-alice", job(id, "")); status != 200 {
			t.Errorf("%s: %d %s", gate, status, body)
		}
		if strings.Contains(e.logs.String(), strings.TrimSpace(id)) {
			t.Errorf("%s: request_id logged", gate)
		}
	}
}

func TestSecretScanModes(t *testing.T) {
	value := dummyKey("mode")
	for _, mode := range []string{config.SecretScanOff, config.SecretScanDryRun} {
		e := newScanEnv(t, mode, "")
		if status, body := e.post(t, "/jobs", "tok-alice", job("m", value)); status != 201 {
			t.Fatalf("%s: %d %s", mode, status, body)
		}
		logged := strings.Contains(e.logs.String(), "rule=github-token")
		if logged != (mode == config.SecretScanDryRun) || strings.Contains(e.logs.String(), value) {
			t.Errorf("%s: log %q", mode, e.logs)
		}
	}
}

// Errors that are written before the rejection point never repeat input, whether or not a
// rule knows the value, in every mode.
func TestRegistrationErrorsDoNotQuoteInput(t *testing.T) {
	step := func(body map[string]any, name string) map[string]any {
		return body["steps"].(map[string]any)[name].(map[string]any)
	}
	chain := func(change func(map[string]any, string), value string) any {
		b := chainBody("err", nil)
		change(b, value)
		return b
	}
	cases := map[string]func(string) (string, any){
		"variable": func(v string) (string, any) {
			return "/chains", chain(func(b map[string]any, v string) { step(b, "fix")["instructions"] = "{{" + v + "}}" }, v)
		},
		"workdir": func(v string) (string, any) {
			return "/chains", chain(func(b map[string]any, v string) { b["workspace"] = map[string]any{"host": "h1", "workdir": v} }, v)
		},
		"unknown key": func(v string) (string, any) {
			return "/chains", chain(func(b map[string]any, v string) { step(b, "fix")[v] = 1 }, v)
		},
		"duplicate key": func(v string) (string, any) {
			return "/jobs", jsonBytes(`{"request_id":"d","title":"t","state_checks":[],"` + v + `":1,"` + v + `":2}`)
		},
		"step name": func(v string) (string, any) {
			return "/chains", chain(func(b map[string]any, v string) { b["steps"].(map[string]any)[v] = map[string]any{} }, v)
		},
		"start": func(v string) (string, any) {
			return "/chains", chain(func(b map[string]any, v string) { b["start"] = v }, v)
		},
		"effort": func(v string) (string, any) {
			return "/chains", chain(func(b map[string]any, v string) { step(b, "fix")["effort"] = v }, v)
		},
		"on_rate_limit": func(v string) (string, any) {
			b := job("o", "")
			b["on_rate_limit"] = v
			return "/jobs", b
		},
		"state check reference": func(v string) (string, any) {
			b := job("s", "")
			b["state_checks"] = []any{map[string]any{"kind": "github_pr", "repo": "o/r", "state": "OPEN", "pr": map[string]any{"from": v}}}
			return "/jobs", b
		},
		"wrong type": func(v string) (string, any) {
			b := job("w", "")
			b["parent_id"] = v
			return "/jobs", b
		},
	}
	for _, mode := range []string{config.SecretScanOff, config.SecretScanDryRun, config.SecretScanEnforce} {
		e := newScanEnv(t, mode, "")
		for _, value := range []string{dummyKey("err"), "zzUnknownSecretValue0123"} {
			for name, build := range cases {
				path, body := build(value)
				status, out := e.post(t, path, "tok-alice", body)
				if status != 400 || strings.Contains(out, value) {
					t.Errorf("%s %s %s: %d %s", mode, name, value[:3], status, out)
				}
			}
		}
		if strings.Contains(e.logs.String(), "zzUnknownSecretValue0123") || strings.Contains(e.logs.String(), dummyKey("err")) {
			t.Errorf("%s: value logged", mode)
		}
	}
}

func jsonBytes(s string) json.RawMessage { return json.RawMessage(s) }

func decodeString[T any](t *testing.T, s string) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
	return out
}

// POST /jobs keeps preconditions raw; their fields are still scanned and named.
func TestSecretScanRejectsPreconditions(t *testing.T) {
	e := newScanEnv(t, config.SecretScanEnforce, "off")
	key := dummyKey("pre")
	status, body := e.post(t, "/jobs", "tok-alice", map[string]any{"request_id": "p1", "title": "t",
		"preconditions": []any{map[string]any{"kind": "github_ref", "repo": "o/r", "branch": key}}})
	if status != http.StatusBadRequest || !strings.Contains(body, `"preconditions[0].branch"`) || strings.Contains(body, key) {
		t.Fatalf("%d %s", status, body)
	}
	if rows := e.rows(t); rows != [4]int{} {
		t.Fatalf("rows %v", rows)
	}
	e.absent(t, key)
}

// A deep unknown field must not end the scan before the fields that follow it.
func TestSecretScanReadsFieldsAfterDeepNesting(t *testing.T) {
	e := newScanEnv(t, "", "off")
	key := dummyKey("deep")
	deep := strings.Repeat("[", 200) + strings.Repeat("]", 200)
	for i, field := range []string{"instructions", "acceptance_criteria"} {
		body := jsonBytes(fmt.Sprintf(`{"request_id":"deep%d","title":"t","agent":"codex","x":%s,%q:%q}`, i, deep, field, key))
		status, got := e.post(t, "/jobs", "tok-alice", body)
		if status != http.StatusBadRequest || !strings.Contains(got, secretDetectedCode) || strings.Contains(got, key) {
			t.Fatalf("%s: %d %s", field, status, got)
		}
	}
	if rows := e.rows(t); rows != [4]int{} {
		t.Fatalf("rows %v", rows)
	}
	e.absent(t, key)
}

// Registering under an allowance still keeps the value out of the log.
func TestSecretScanAllowedValueIsNotLogged(t *testing.T) {
	for _, gate := range []string{config.GateModeDryRun, config.GateModeEnforce} {
		t.Run(gate, func(t *testing.T) {
			e := newScanEnv(t, "", gate)
			key := dummyKey("model")
			req := map[string]any{"request_id": "m", "title": "t", "agent": "codex", "model": key}
			status, body := e.post(t, "/jobs", "tok-alice", req)
			if status != http.StatusBadRequest {
				t.Fatalf("%d %s", status, body)
			}
			f := decodeString[SecretRejection](t, body).Findings[0]
			if status, body := e.post(t, "/secret-allowances", "tok-ops", AllowSecretRequest{f.Fingerprint, f.Rule, "fixture"}); status != 201 {
				t.Fatalf("allow: %d %s", status, body)
			}
			e.logs.Reset()
			if status, body := e.post(t, "/jobs", "tok-alice", req); status != 201 {
				t.Fatalf("resend: %d %s", status, body)
			}
			if !strings.Contains(e.logs.String(), "gate skipped") {
				t.Fatal("the admission line was not logged")
			}
			if strings.Contains(e.logs.String(), key) {
				t.Fatal("allowed value written to the log")
			}
		})
	}
}

// change_guard is scanned under its own field names, its errors quote no input, and its
// validation does not replace the secret rejection.
func TestSecretScanWithChangeGuard(t *testing.T) {
	for _, gate := range []string{config.GateModeOff, config.GateModeEnforce} {
		t.Run(gate, func(t *testing.T) {
			e := newScanEnv(t, "", gate)
			key := dummyKey("guard")
			guarded := func(id string, guard map[string]any) map[string]any {
				return map[string]any{"request_id": id, "title": "t", "agent": "codex", "change_guard": guard}
			}
			status, body := e.post(t, "/jobs", "tok-alice", guarded("g1", map[string]any{"forbidden_paths": []string{key}}))
			if status != http.StatusBadRequest || !strings.Contains(body, `"change_guard.forbidden_paths[0]"`) || strings.Contains(body, key) {
				t.Fatalf("%d %s", status, body)
			}
			for i, guard := range []map[string]any{
				{"forbidden_paths": []string{"!" + key}},
				{key: 1},
				{key: nil},
			} {
				status, body := e.post(t, "/jobs", "tok-alice", guarded(fmt.Sprint("bad", i), guard))
				if status != http.StatusBadRequest || strings.Contains(body, key) {
					t.Fatalf("case %d: %d %s", i, status, body)
				}
			}
			if rows := e.rows(t); rows != [4]int{} {
				t.Fatalf("rows %v", rows)
			}
			e.absent(t, key)
		})
	}
}

// A request_id stored only as sent is a new hold under the trimmed id when the Gate holds.
// The secret rejection deferred for that hold survives the workdir and change_guard checks.
func TestSecretRejectionSurvivesWorkdirCheck(t *testing.T) {
	now := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	resetAt, shortZero := now.Add(48*time.Hour), 0
	_, st, ts := newTestServerAt(t, Options{
		InstanceID: "scan",
		Config:     &config.Config{},
		GateMode:   config.GateModeEnforce,
		Pools:      map[string]config.PoolConfig{"claude": {Provider: "anthropic"}},
		Now:        func() time.Time { return now },
		SnapshotLoader: func() (*quota.Snapshot, error) {
			return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
				"claude": {WeeklyResetAt: &resetAt, ShortRemainingPercent: &shortZero, MeasuredAt: now},
			}}, nil
		},
	}, filepath.Join(t.TempDir(), "fleet.db"))
	if _, _, err := st.CreateJob(context.Background(), store.CreateJobParams{RequestID: " padded ", Title: "t", Agent: "claude"}); err != nil {
		t.Fatal(err)
	}
	key := dummyKey("padded")
	req := map[string]any{"request_id": " padded ", "title": "t", "agent": "claude", "pool": "claude",
		"instructions": key, "workdir": "relative/dir", "change_guard": map[string]any{"max_diff_lines": 1}}
	resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", req)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), secretDetectedCode) || strings.Contains(string(body), key) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if _, err := st.GetHeldJobByRequestID(context.Background(), "padded"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("held: %v", err)
	}
}

// A managed worktree chain is scanned before anything is allocated, and the worktree
// checks quote no input when the scan is off.
func TestSecretScanManagedWorktreeChain(t *testing.T) {
	for _, mode := range []string{config.SecretScanEnforce, config.SecretScanOff} {
		t.Run(mode, func(t *testing.T) {
			e := newScanEnv(t, mode, config.GateModeOff)
			key := dummyKey("tree")
			step := map[string]any{"title": "t", "instructions": "x", "acceptance_criteria": "y"}
			def := map[string]any{"request_id": "wt", "title": "t", "scope": "s", "start": "implement", "max_rounds": 1,
				"workspace": map[string]any{"host": key, "worktree_spec": map[string]any{"managed": true, "repo_path": "/srv/repo"}},
				"steps":     map[string]any{"implement": step, "review": step, "fix": step}}
			status, body := e.post(t, "/chains", "tok-alice", def)
			if status != http.StatusBadRequest || strings.Contains(body, key) {
				t.Fatalf("%d %s", status, body)
			}
			if mode == config.SecretScanEnforce && !strings.Contains(body, secretDetectedCode) {
				t.Fatal(body)
			}
			if rows := e.rows(t); rows != [4]int{} {
				t.Fatalf("rows %v", rows)
			}
		})
	}
}
