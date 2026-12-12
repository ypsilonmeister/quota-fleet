package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestHostGatePauseClaimAndResolveAPI(t *testing.T) {
	ctx := context.Background()
	_, st, ts := newTestServer(t, Options{
		RequireAuth: true,
		MaxClaimed:  3,
		Config: &config.Config{
			HostGate: config.HostGateConfig{Mode: "enforce"},
			Hosts:    map[string]config.HostConfig{"win": {OS: "windows"}},
		},
		Tokens: []config.APITokenConfig{
			{Name: "read", Token: "read-token", Scopes: []string{config.ScopeRead}},
			{Name: "operate", Token: "operate-token", Scopes: []string{config.ScopeOperate}},
			{Name: "work", Token: "worker-token", Scopes: []string{config.ScopeWorker}},
		},
	})
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "job", Title: "job", Host: "win"})
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("%s/jobs/%d", ts.URL, job.ID)
	pause := ts.URL + "/host-gate/win/pause"
	check := func(method, url, token string, body any, want int) {
		t.Helper()
		resp := doJSON(t, method, url, token, body)
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s: got %d, want %d", method, url, resp.StatusCode, want)
		}
	}
	check(http.MethodPut, pause, "read-token", nil, http.StatusForbidden)
	check(http.MethodPut, pause, "operate-token", nil, http.StatusNoContent)
	detail := decodeResp[JobDTO](t, doJSON(t, http.MethodGet, path, "read-token", nil))
	if detail.HostGate == nil || detail.HostGate.Reason != "paused" || !detail.HostGate.Applied {
		t.Fatalf("detail gate: %#v", detail.HostGate)
	}
	check(http.MethodGet, ts.URL+"/host-gate", "read-token", nil, http.StatusOK)
	blocked := decodeResp[ClaimResponse](t, doJSON(t, http.MethodPost, path+"/claim", "worker-token", nil))
	if blocked.Claimed || blocked.Reason != "paused" {
		t.Fatalf("blocked claim: %#v", blocked)
	}
	check(http.MethodDelete, pause, "operate-token", nil, http.StatusNoContent)
	claimed := decodeResp[ClaimResponse](t, doJSON(t, http.MethodPost, path+"/claim", "worker-token", nil))
	if !claimed.Claimed {
		t.Fatalf("claim after Windows resume: %#v", claimed)
	}
	j, err := st.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BeginLaunch(ctx, j, store.LaunchAttemptInput{}); err != nil {
		t.Fatal(err)
	}
	check(http.MethodPost, path+"/reset", "operate-token", nil, http.StatusConflict)
	resolve := path + "/resolve-stopped-claim"
	check(http.MethodPost, resolve, "worker-token", map[string]string{"token": claimed.Token}, http.StatusForbidden)
	check(http.MethodPost, resolve, "operate-token", map[string]string{"token": "old-owner"}, http.StatusConflict)
	check(http.MethodPost, resolve, "operate-token", map[string]string{"token": claimed.Token}, http.StatusOK)
	check(http.MethodPost, path+"/resume-preparation", "operate-token", nil, http.StatusNoContent)
}
