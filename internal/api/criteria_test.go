package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func newCriteriaScanEnv(t *testing.T, scanCfg config.SecretScanConfig, gateMode string) *scanEnv {
	t.Helper()
	e := &scanEnv{dbPath: filepath.Join(t.TempDir(), "fleet.db"), logs: &bytes.Buffer{}}
	_, st, ts := newTestServerAt(t, Options{
		InstanceID: "criteria",
		Tokens: []config.APITokenConfig{
			{Name: "alice", Token: "tok-alice", Scopes: []string{config.ScopeRegister, config.ScopeRead, config.ScopePublish}},
			{Name: "ops", Token: "tok-ops", Scopes: []string{config.ScopeRead, config.ScopeOperate}},
		},
		Config:   &config.Config{SecretScan: scanCfg},
		GateMode: gateMode,
		Logger:   log.New(e.logs, "", 0),
		Chains:   ChainOptions{MaxRoundsCap: 10},
	}, e.dbPath)
	e.st, e.url = st, ts.URL
	return e
}

func errMsg(t *testing.T, body string) string {
	t.Helper()
	return decodeString[ErrorResponse](t, body).Error
}

func TestPostJobsAcceptanceCriteriaValidation(t *testing.T) {
	t.Run("rejects malformed criteria with no side effects", func(t *testing.T) {
		for _, scanMode := range []string{config.SecretScanEnforce, config.SecretScanDryRun} {
			for _, gateMode := range []string{config.GateModeOff, config.GateModeEnforce} {
				t.Run(scanMode+"/"+gateMode, func(t *testing.T) {
					e := newScanEnv(t, scanMode, gateMode)
					cases := []struct {
						name string
						raw  string
						exp  string
					}{
						{"missing space before", "contains: summary.md:: #issuecomment", "contains: <path> :: <text>"},
						{"missing space after", "contains: summary.md ::#issuecomment", "contains: <path> :: <text>"},
						{"missing both", "contains: summary.md::#issuecomment", "contains: <path> :: <text>"},
						{"empty file_exists", "file_exists:   ", "file_exists: <path>"},
						{"empty file_nonempty", "file_nonempty:", "file_nonempty: <path>"},
						{"empty command", "command:  ", "command: <command>"},
					}
					for i, tc := range cases {
						req := job("bad-"+string(rune('a'+i)), "run task")
						req["acceptance_criteria"] = "freeform line\n" + tc.raw
						status, body := e.post(t, "/jobs", "tok-alice", req)
						if status != http.StatusBadRequest {
							t.Fatalf("%s: status = %d, body = %s", tc.name, status, body)
						}
						msg := errMsg(t, body)
						if !strings.Contains(msg, "line 2") || !strings.Contains(msg, strings.TrimSpace(tc.raw)) || !strings.Contains(msg, tc.exp) {
							t.Fatalf("%s: unexpected error %q", tc.name, msg)
						}
					}
					if rows := e.rows(t); rows != [4]int{0, 0, 0, 0} {
						t.Fatalf("unexpected side effects (jobs, holds, chains, gate_decisions): %v", rows)
					}
				})
			}
		}
	})

	t.Run("accepts valid criteria", func(t *testing.T) {
		e := newScanEnv(t, config.SecretScanEnforce, config.GateModeOff)
		for i, crit := range []string{
			"",
			"freeform only",
			"file_exists: a.txt\nfile_nonempty: b.txt\ncontains: c.txt :: hello\ncommand: go test ./...\nfreeform",
			"contains: c.txt :: foo :: bar",
		} {
			req := job("ok-"+string(rune('a'+i)), "run")
			req["acceptance_criteria"] = crit
			if status, body := e.post(t, "/jobs", "tok-alice", req); status != http.StatusCreated {
				t.Fatalf("crit %q: status=%d body=%s", crit, status, body)
			}
		}
	})

	t.Run("preserves legacy resend for job and held job", func(t *testing.T) {
		e := newScanEnv(t, config.SecretScanEnforce, config.GateModeEnforce)
		ctx := context.Background()
		bad := "contains: summary.md:: #issuecomment"

		if _, _, err := e.st.CreateJob(ctx, store.CreateJobParams{
			RequestID:          "legacy-job",
			Title:              "legacy",
			Agent:              "codex",
			AcceptanceCriteria: bad,
		}); err != nil {
			t.Fatalf("seed job: %v", err)
		}
		if _, _, err := e.st.HoldJob(ctx, store.HoldJobParams{
			RequestID: "legacy-held",
			Pool:      "p1",
			Payload: store.CreateJobParams{
				RequestID:          "legacy-held",
				Title:              "legacy held",
				Agent:              "codex",
				AcceptanceCriteria: bad,
			},
			Reason: "quota",
		}); err != nil {
			t.Fatalf("seed held: %v", err)
		}

		reqJob := map[string]any{"request_id": "legacy-job", "title": "legacy", "agent": "codex", "acceptance_criteria": bad}
		if status, body := e.post(t, "/jobs", "tok-alice", reqJob); status != http.StatusOK {
			t.Fatalf("legacy job resend: %d %s", status, body)
		}
		reqHeld := map[string]any{"request_id": "legacy-held", "title": "legacy held", "agent": "codex", "acceptance_criteria": bad}
		if status, body := e.post(t, "/jobs", "tok-alice", reqHeld); status != http.StatusAccepted {
			t.Fatalf("legacy held resend: %d %s", status, body)
		}
		reqNew := map[string]any{"request_id": "new-bad", "title": "new", "agent": "codex", "acceptance_criteria": bad}
		if status, body := e.post(t, "/jobs", "tok-alice", reqNew); status != http.StatusBadRequest {
			t.Fatalf("new bad: %d %s", status, body)
		}
	})

	t.Run("secret withholding matrix", func(t *testing.T) {
		secret := dummyKey("critjob")
		bad := "contains: summary.md:: " + secret

		t.Run("enforce blocks with secret_detected", func(t *testing.T) {
			e := newScanEnv(t, config.SecretScanEnforce, config.GateModeOff)
			req := job("s-enforce", "x")
			req["acceptance_criteria"] = bad
			status, body := e.post(t, "/jobs", "tok-alice", req)
			if status != http.StatusBadRequest || !strings.Contains(body, `"code":"secret_detected"`) || strings.Contains(body, secret) {
				t.Fatalf("%d %s", status, body)
			}
			e.absent(t, secret)
		})

		t.Run("off redacts offending line", func(t *testing.T) {
			e := newScanEnv(t, config.SecretScanOff, config.GateModeOff)
			req := job("s-off", "x")
			req["acceptance_criteria"] = bad
			status, body := e.post(t, "/jobs", "tok-alice", req)
			msg := errMsg(t, body)
			if status != http.StatusBadRequest || strings.Contains(body, secret) || !strings.Contains(msg, "line 1") || !strings.Contains(msg, "contains: <path> :: <text>") {
				t.Fatalf("%d %s", status, body)
			}
			e.absent(t, secret)
		})

		t.Run("dry_run hit redacts offending line", func(t *testing.T) {
			e := newScanEnv(t, config.SecretScanDryRun, config.GateModeOff)
			req := job("s-dry-hit", "x")
			req["acceptance_criteria"] = bad
			status, body := e.post(t, "/jobs", "tok-alice", req)
			msg := errMsg(t, body)
			if status != http.StatusBadRequest || strings.Contains(body, secret) || !strings.Contains(msg, "line 1") || !strings.Contains(msg, "contains: <path> :: <text>") {
				t.Fatalf("%d %s", status, body)
			}
			e.absent(t, secret)
		})

		t.Run("dry_run scanner failure redacts offending line", func(t *testing.T) {
			e := newCriteriaScanEnv(t, config.SecretScanConfig{
				Mode:     config.SecretScanDryRun,
				EnvFiles: []string{filepath.Join(t.TempDir(), "missing.env")},
			}, config.GateModeOff)
			req := job("s-dry-fail", "x")
			req["acceptance_criteria"] = bad
			status, body := e.post(t, "/jobs", "tok-alice", req)
			msg := errMsg(t, body)
			if status != http.StatusBadRequest || strings.Contains(body, secret) || !strings.Contains(msg, "line 1") || !strings.Contains(msg, "contains: <path> :: <text>") {
				t.Fatalf("%d %s", status, body)
			}
			if !strings.Contains(e.logs.String(), "secret scan (dry_run) could not run") {
				t.Fatalf("expected dry_run scan failure warning, got log %q", e.logs.String())
			}
			e.absent(t, secret)
		})

		t.Run("allowed secret redacts offending line", func(t *testing.T) {
			e := newScanEnv(t, config.SecretScanEnforce, config.GateModeOff)
			_, probeBody := e.post(t, "/jobs", "tok-alice", job("probe", secret))
			f := decodeString[SecretRejection](t, probeBody).Findings[0]
			if status, body := e.post(t, "/secret-allowances", "tok-ops", AllowSecretRequest{f.Fingerprint, f.Rule, "fixture"}); status != http.StatusCreated {
				t.Fatalf("allow: %d %s", status, body)
			}
			req := job("s-allowed", "x")
			req["acceptance_criteria"] = bad
			status, body := e.post(t, "/jobs", "tok-alice", req)
			msg := errMsg(t, body)
			if status != http.StatusBadRequest || strings.Contains(body, secret) || !strings.Contains(msg, "line 1") || !strings.Contains(msg, "contains: <path> :: <text>") {
				t.Fatalf("%d %s", status, body)
			}
			e.absent(t, secret)
		})
	})
}

func TestPostChainsAcceptanceCriteriaValidation(t *testing.T) {
	t.Run("rejects malformed criteria in any step with no side effects", func(t *testing.T) {
		e := newScanEnv(t, config.SecretScanEnforce, config.GateModeEnforce)
		for _, stepName := range []string{"implement", "review", "fix", "publish"} {
			bodyReq := chainBody("bad-"+stepName, nil)
			badLine := "contains: summary.md:: #issuecomment"
			bodyReq["steps"].(map[string]any)[stepName].(map[string]any)["acceptance_criteria"] = "file_exists: ok.txt\n" + badLine
			status, body := e.post(t, "/chains", "tok-alice", bodyReq)
			if status != http.StatusBadRequest {
				t.Fatalf("%s: status=%d body=%s", stepName, status, body)
			}
			msg := errMsg(t, body)
			if !strings.Contains(msg, "steps."+stepName+".") || !strings.Contains(msg, "line 2") || !strings.Contains(msg, badLine) || !strings.Contains(msg, "contains: <path> :: <text>") {
				t.Fatalf("%s: unexpected error %q", stepName, msg)
			}
		}
		if rows := e.rows(t); rows != [4]int{0, 0, 0, 0} {
			t.Fatalf("unexpected side effects: %v", rows)
		}
	})

	t.Run("accepts valid criteria with placeholders", func(t *testing.T) {
		e := newScanEnv(t, config.SecretScanEnforce, config.GateModeOff)
		bodyReq := chainBody("valid-c", nil)
		bodyReq["steps"].(map[string]any)["review"].(map[string]any)["acceptance_criteria"] = "file_nonempty: {{verdict.path}}\ncontains: .qf-chain/{{run.id}}/review.md :: https://example.com"
		if status, body := e.post(t, "/chains", "tok-alice", bodyReq); status != http.StatusCreated {
			t.Fatalf("%d %s", status, body)
		}
	})

	t.Run("preserves legacy chain resend", func(t *testing.T) {
		e := newScanEnv(t, config.SecretScanEnforce, config.GateModeOff)
		bodyReq := chainBody("legacy-c", nil)
		bodyReq["steps"].(map[string]any)["review"].(map[string]any)["acceptance_criteria"] = "contains: summary.md:: #issuecomment"
		raw, _ := json.Marshal(bodyReq)
		def, err := chain.ParseDefinition(raw, 10)
		if err != nil {
			t.Fatalf("ParseDefinition: %v", err)
		}
		defJSON, defHash, err := def.CanonicalJSON()
		if err != nil {
			t.Fatalf("CanonicalJSON: %v", err)
		}
		runID, _ := chain.NewRunID()
		if _, _, err := e.st.CreateChainRun(context.Background(), store.CreateChainRunParams{
			RequestID:         def.RequestID,
			Owner:             "alice",
			Title:             def.Title,
			Scope:             def.Scope,
			DefinitionJSON:    defJSON,
			DefinitionHash:    defHash,
			DefinitionVersion: def.EffectiveVersion(),
			WorkspaceKey:      store.ChainWorkspaceKey(def.Workspace.Host, def.Workspace.Workdir),
			MaxRounds:         def.MaxRounds,
			MaxSteps:          def.StepBudget(),
			RunID:             runID,
			FirstStep:         def.Start,
			First:             store.ChainStepWrite{Params: store.CreateJobParams{Title: "t", Agent: "codex", Instructions: "x"}},
		}); err != nil {
			t.Fatalf("seed chain: %v", err)
		}

		// Same definition returns 200.
		if status, body := e.post(t, "/chains", "tok-alice", bodyReq); status != http.StatusOK {
			t.Fatalf("same resend: %d %s", status, body)
		}
		// Different definition returns 409.
		diffReq := chainBody("legacy-c", 2)
		diffReq["steps"].(map[string]any)["review"].(map[string]any)["acceptance_criteria"] = "contains: summary.md:: #issuecomment"
		if status, body := e.post(t, "/chains", "tok-alice", diffReq); status != http.StatusConflict {
			t.Fatalf("diff resend: %d %s", status, body)
		}
		// New request_id returns 400.
		newReq := chainBody("new-legacy-c", nil)
		newReq["steps"].(map[string]any)["review"].(map[string]any)["acceptance_criteria"] = "contains: summary.md:: #issuecomment"
		if status, body := e.post(t, "/chains", "tok-alice", newReq); status != http.StatusBadRequest {
			t.Fatalf("new bad: %d %s", status, body)
		}
	})

	t.Run("secret withholding matrix", func(t *testing.T) {
		secret := dummyKey("critchain")
		bad := "contains: summary.md:: " + secret

		makeReq := func(id string) map[string]any {
			m := chainBody(id, nil)
			m["steps"].(map[string]any)["review"].(map[string]any)["acceptance_criteria"] = bad
			return m
		}

		t.Run("enforce blocks with secret_detected", func(t *testing.T) {
			e := newScanEnv(t, config.SecretScanEnforce, config.GateModeOff)
			status, body := e.post(t, "/chains", "tok-alice", makeReq("sc-enforce"))
			if status != http.StatusBadRequest || !strings.Contains(body, `"code":"secret_detected"`) || strings.Contains(body, secret) {
				t.Fatalf("%d %s", status, body)
			}
			e.absent(t, secret)
		})

		for name, cfg := range map[string]config.SecretScanConfig{
			"off":         {Mode: config.SecretScanOff},
			"dry_run hit": {Mode: config.SecretScanDryRun},
			"dry_run err": {Mode: config.SecretScanDryRun, EnvFiles: []string{filepath.Join(t.TempDir(), "missing.env")}},
		} {
			t.Run(name, func(t *testing.T) {
				e := newCriteriaScanEnv(t, cfg, config.GateModeOff)
				status, body := e.post(t, "/chains", "tok-alice", makeReq("sc-"+name))
				msg := errMsg(t, body)
				if status != http.StatusBadRequest || strings.Contains(body, secret) || !strings.Contains(msg, "steps.review.") || !strings.Contains(msg, "line 1") || !strings.Contains(msg, "contains: <path> :: <text>") {
					t.Fatalf("%s: %d %s", name, status, body)
				}
				if name == "dry_run err" && !strings.Contains(e.logs.String(), "secret scan (dry_run) could not run") {
					t.Fatalf("expected dry_run scan failure warning, got log %q", e.logs.String())
				}
				e.absent(t, secret)
			})
		}

		t.Run("allowed secret", func(t *testing.T) {
			e := newScanEnv(t, config.SecretScanEnforce, config.GateModeOff)
			_, probeBody := e.post(t, "/jobs", "tok-alice", job("probe", secret))
			f := decodeString[SecretRejection](t, probeBody).Findings[0]
			if status, body := e.post(t, "/secret-allowances", "tok-ops", AllowSecretRequest{f.Fingerprint, f.Rule, "fixture"}); status != http.StatusCreated {
				t.Fatalf("allow: %d %s", status, body)
			}
			status, body := e.post(t, "/chains", "tok-alice", makeReq("sc-allowed"))
			msg := errMsg(t, body)
			if status != http.StatusBadRequest || strings.Contains(body, secret) || !strings.Contains(msg, "steps.review.") || !strings.Contains(msg, "line 1") || !strings.Contains(msg, "contains: <path> :: <text>") {
				t.Fatalf("%d %s", status, body)
			}
			e.absent(t, secret)
		})
	})
}
