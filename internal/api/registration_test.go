package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func newRegistrationTestEnv(t *testing.T, cfg *config.Config) (*store.Store, string) {
	t.Helper()
	_, st, ts := newTestServer(t, Options{
		InstanceID: "reg-test",
		Config:     cfg,
		Tokens: []config.APITokenConfig{
			{Name: "alice", Token: "tok-alice", Scopes: []string{config.ScopeRegister, config.ScopeRead}},
			{Name: "ops", Token: "tok-ops", Scopes: []string{config.ScopeRegister, config.ScopeRead, config.ScopeOperate}},
		},
		Chains: ChainOptions{MaxRoundsCap: 10},
	})
	return st, ts.URL
}

func regChainBody(reqID, host, workdir string) map[string]any {
	m := chainBody(reqID, 3)
	m["workspace"] = map[string]any{"host": host, "workdir": workdir}
	return m
}

func TestRegistrationParityAndContracts(t *testing.T) {
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"linux-host": {OS: "linux"},
			"win-host":   {OS: "windows"},
		},
		Projects: map[string]config.ProjectConfig{
			"alpha": {},
		},
		SecretScan: config.SecretScanConfig{Mode: config.SecretScanEnforce},
	}

	t.Run("response JSON keys and idempotent resend", func(t *testing.T) {
		_, base := newRegistrationTestEnv(t, cfg)

		jobReq := map[string]any{
			"request_id":   "reg-job-1",
			"title":        "job title",
			"agent":        "codex",
			"host":         "linux-host",
			"workdir":      "/srv/work",
			"instructions": "do work",
			"project":      "alpha",
		}
		resp := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", jobReq)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST /jobs status = %d", resp.StatusCode)
		}
		var rawJob map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&rawJob); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		for _, k := range []string{"job", "created"} {
			if _, ok := rawJob[k]; !ok {
				t.Errorf("POST /jobs missing key %q in %v", k, rawJob)
			}
		}
		if created, _ := rawJob["created"].(bool); !created {
			t.Fatalf("expected created=true, got %v", rawJob["created"])
		}
		resend := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", jobReq)
		if resend.StatusCode != http.StatusOK {
			t.Fatalf("POST /jobs resend status = %d", resend.StatusCode)
		}
		if got := decodeResp[CreateJobResponse](t, resend); got.Created {
			t.Fatalf("expected created=false on resend")
		}

		chainReq := regChainBody("reg-chain-1", "linux-host", "/srv/work")
		chainReq["project"] = "alpha"
		cresp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", chainReq)
		if cresp.StatusCode != http.StatusCreated {
			t.Fatalf("POST /chains status = %d", cresp.StatusCode)
		}
		var rawChain map[string]any
		if err := json.NewDecoder(cresp.Body).Decode(&rawChain); err != nil {
			t.Fatal(err)
		}
		cresp.Body.Close()
		for _, k := range []string{"run", "steps", "notifications", "created"} {
			if _, ok := rawChain[k]; !ok {
				t.Errorf("POST /chains missing key %q in %v", k, rawChain)
			}
		}
		cresend := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", chainReq)
		if cresend.StatusCode != http.StatusOK {
			t.Fatalf("POST /chains resend status = %d", cresend.StatusCode)
		}
		if got := decodeResp[ChainDetailResponse](t, cresend); got.Created == nil || *got.Created {
			t.Fatalf("expected created=false on chain resend")
		}
	})

	t.Run("workdir validation", func(t *testing.T) {
		_, base := newRegistrationTestEnv(t, cfg)

		resp := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", map[string]any{
			"request_id": "wd-job", "title": "t", "agent": "codex",
			"host": "linux-host", "workdir": "relative/path", "instructions": "do",
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /jobs workdir status = %d", resp.StatusCode)
		}
		msg := decodeResp[ErrorResponse](t, resp).Error
		if !strings.HasPrefix(msg, store.ErrInvalidInput.Error()+":") {
			t.Fatalf("POST /jobs workdir error = %q, want prefix %q", msg, store.ErrInvalidInput.Error()+":")
		}

		cresp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", regChainBody("wd-chain", "linux-host", "relative/path"))
		if cresp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /chains workdir status = %d", cresp.StatusCode)
		}
		cmsg := decodeResp[ErrorResponse](t, cresp).Error
		wantPrefix := chain.ErrInvalidDefinition.Error() + ": workspace.workdir:"
		if !strings.HasPrefix(cmsg, wantPrefix) {
			t.Fatalf("POST /chains workdir error = %q, want prefix %q", cmsg, wantPrefix)
		}
	})

	t.Run("change_guard on windows error prefix difference", func(t *testing.T) {
		_, base := newRegistrationTestEnv(t, cfg)
		guard := map[string]any{"allowed_paths": []string{"internal/**"}}

		resp := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", map[string]any{
			"request_id": "cg-job", "title": "t", "agent": "codex",
			"host": "win-host", "workdir": `C:\repo`, "instructions": "do",
			"change_guard": guard,
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /jobs change_guard status = %d", resp.StatusCode)
		}
		msg := decodeResp[ErrorResponse](t, resp).Error
		if msg != changeGuardWindowsMessage {
			t.Fatalf("POST /jobs change_guard error = %q, want exact %q (no store.ErrInvalidInput prefix)", msg, changeGuardWindowsMessage)
		}

		creq := regChainBody("cg-chain", "win-host", `C:\repo`)
		creq["change_guard"] = guard
		cresp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", creq)
		if cresp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /chains change_guard status = %d", cresp.StatusCode)
		}
		cmsg := decodeResp[ErrorResponse](t, cresp).Error
		want := chain.ErrInvalidDefinition.Error() + ": " + changeGuardWindowsMessage
		if cmsg != want {
			t.Fatalf("POST /chains change_guard error = %q, want exact %q", cmsg, want)
		}
	})

	t.Run("project explicit rejection vs parent inheritance", func(t *testing.T) {
		st, base := newRegistrationTestEnv(t, cfg)

		// Explicit unknown project rejected on both endpoints with their respective prefixes.
		resp := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", map[string]any{
			"request_id": "proj-bad-job", "title": "t", "agent": "codex",
			"host": "linux-host", "workdir": "/srv/work", "instructions": "do",
			"project": "removed-proj",
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /jobs unknown project status = %d", resp.StatusCode)
		}
		if msg := decodeResp[ErrorResponse](t, resp).Error; msg != store.ErrInvalidInput.Error()+`: unknown project "removed-proj" (declare it in projects)` {
			t.Fatalf("POST /jobs unknown project error = %q", msg)
		}

		creq := regChainBody("proj-bad-chain", "linux-host", "/srv/work")
		creq["project"] = "removed-proj"
		cresp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", creq)
		if cresp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /chains unknown project status = %d", cresp.StatusCode)
		}
		if cmsg := decodeResp[ErrorResponse](t, cresp).Error; cmsg != chain.ErrInvalidDefinition.Error()+`: unknown project "removed-proj" (declare it in projects)` {
			t.Fatalf("POST /chains unknown project error = %q", cmsg)
		}

		// Inheriting a removed project from parent_id on POST /jobs MUST be allowed.
		parent, _, err := st.CreateJob(context.Background(), store.CreateJobParams{
			RequestID: "parent-removed-proj", Title: "parent", Agent: "codex",
			Host: "linux-host", Workdir: "/srv/work", Instructions: "p",
			Project: "removed-proj",
		})
		if err != nil {
			t.Fatalf("seed parent job: %v", err)
		}
		childResp := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", map[string]any{
			"request_id": "child-inherits-removed-proj", "title": "child", "agent": "codex",
			"host": "linux-host", "workdir": "/srv/work", "instructions": "c",
			"parent_id": parent.ID,
		})
		if childResp.StatusCode != http.StatusCreated {
			t.Fatalf("POST /jobs child inheriting removed project status = %d, body = %s",
				childResp.StatusCode, decodeResp[ErrorResponse](t, childResp).Error)
		}
		child := decodeResp[CreateJobResponse](t, childResp)
		if child.Job.Project != "removed-proj" {
			t.Fatalf("child project = %q, want %q", child.Job.Project, "removed-proj")
		}
	})

	t.Run("acceptance_criteria secret withhold redaction", func(t *testing.T) {
		dryCfg := &config.Config{
			Hosts: map[string]config.HostConfig{
				"linux-host": {OS: "linux"},
			},
			SecretScan: config.SecretScanConfig{Mode: config.SecretScanDryRun},
		}
		_, base := newRegistrationTestEnv(t, dryCfg)
		secret := dummyKey("regtest")
		secretLine := "contains: out.md:: " + secret

		resp := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", map[string]any{
			"request_id": "crit-sec-job", "title": "t", "agent": "codex",
			"host": "linux-host", "workdir": "/srv/work", "instructions": "do",
			"acceptance_criteria": secretLine,
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /jobs secret criteria status = %d", resp.StatusCode)
		}
		if msg := decodeResp[ErrorResponse](t, resp).Error; strings.Contains(msg, secret) || !strings.Contains(msg, "line 1") {
			t.Fatalf("POST /jobs leaked secret or lost line info: %q", msg)
		}

		creq := regChainBody("crit-sec-chain", "linux-host", "/srv/work")
		creq["steps"].(map[string]any)["implement"].(map[string]any)["acceptance_criteria"] = secretLine
		cresp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", creq)
		if cresp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /chains secret criteria status = %d", cresp.StatusCode)
		}
		if cmsg := decodeResp[ErrorResponse](t, cresp).Error; strings.Contains(cmsg, secret) || !strings.Contains(cmsg, "steps.implement.") {
			t.Fatalf("POST /chains leaked secret or lost step info: %q", cmsg)
		}
	})

	t.Run("urgent priority requires operate scope and effort validation", func(t *testing.T) {
		_, base := newRegistrationTestEnv(t, cfg)

		// Urgent without operate scope -> 403 on both.
		resp := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", map[string]any{
			"request_id": "urg-job", "title": "t", "agent": "codex",
			"host": "linux-host", "workdir": "/srv/work", "instructions": "do",
			"priority": "urgent",
		})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /jobs urgent without operate status = %d", resp.StatusCode)
		}
		resp.Body.Close()

		creq := regChainBody("urg-chain", "linux-host", "/srv/work")
		creq["priority"] = "urgent"
		cresp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", creq)
		if cresp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /chains urgent without operate status = %d", cresp.StatusCode)
		}
		cresp.Body.Close()

		// Invalid effort -> 400 on both.
		eresp := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", map[string]any{
			"request_id": "eff-job", "title": "t", "agent": "codex",
			"host": "linux-host", "workdir": "/srv/work", "instructions": "do",
			"effort": "bogus",
		})
		if eresp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /jobs bad effort status = %d", eresp.StatusCode)
		}
		eresp.Body.Close()

		ecreq := regChainBody("eff-chain", "linux-host", "/srv/work")
		ecreq["steps"].(map[string]any)["implement"].(map[string]any)["effort"] = "bogus"
		ecresp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", ecreq)
		if ecresp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /chains bad effort status = %d", ecresp.StatusCode)
		}
		ecresp.Body.Close()
	})
}
