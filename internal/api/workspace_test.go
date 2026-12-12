package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestWorkspaceBlockerAndManualRelease(t *testing.T) {
	ctx := context.Background()
	_, st, ts := newTestServer(t, Options{Token: "operator"})
	params := store.CreateJobParams{
		RequestID: "owner", Title: "owner", Host: "worker", Workdir: "/srv/repo", TargetRef: "refs/heads/topic",
	}
	owner, _, err := st.CreateJob(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	params.RequestID = "queued"
	waiting, _, err := st.CreateJob(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	params.RequestID = "held"
	_, _, err = st.HoldJob(ctx, store.HoldJobParams{
		RequestID: params.RequestID, Pool: "claude", Payload: params, Reason: "exhausted:weekly",
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, ok, err := st.ClaimForLaunch(ctx, 2)
	if err != nil || !ok || claim.ID != owner.ID {
		t.Fatalf("claim = %+v, ok = %v, err = %v", claim, ok, err)
	}

	read := func(path string) *http.Response {
		t.Helper()
		resp := doJSON(t, http.MethodGet, ts.URL+path, "operator", nil)
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("GET %s = %d", path, resp.StatusCode)
		}
		return resp
	}
	assertBlocker := func(blocker *store.WorkspaceBlocker) {
		t.Helper()
		if blocker == nil || blocker.Kind != "workspace_conflict" ||
			blocker.Host != params.Host || blocker.Workdir != params.Workdir || blocker.Branch != params.TargetRef ||
			blocker.JobID != owner.ID || blocker.HoldID == "" || blocker.AcquiredAt.IsZero() {
			t.Fatalf("unexpected workspace blocker: %+v", blocker)
		}
		raw, err := json.Marshal(blocker)
		if err != nil || strings.Contains(string(raw), claim.ClaimedBy) {
			t.Fatalf("workspace blocker must use a separate public hold ID: %s (%v)", raw, err)
		}
	}
	detailPath := fmt.Sprintf("/jobs/%d", waiting.ID)
	detail := decodeResp[JobDTO](t, read(detailPath))
	assertBlocker(detail.WorkspaceConflict)
	queued := decodeResp[ListJobsResponse](t, read("/jobs?status=queued"))
	if len(queued.Jobs) != 1 || queued.Jobs[0].ID != waiting.ID {
		t.Fatalf("unexpected queued jobs: %+v", queued)
	}
	assertBlocker(queued.Jobs[0].WorkspaceConflict)
	held := decodeResp[ListHeldJobsResponse](t, read("/gate/held"))
	if len(held.Held) != 1 || held.Held[0].Reason != "exhausted:weekly" {
		t.Fatalf("unexpected Gate holds: %+v", held)
	}
	assertBlocker(held.Held[0].WorkspaceConflict)

	releasePath := fmt.Sprintf("%s/jobs/%d/release-workspace", ts.URL, owner.ID)
	release := func(holdID string, want int) {
		t.Helper()
		resp := doJSON(t, http.MethodPost, releasePath, "operator", ReleaseWorkspaceRequest{HoldID: holdID})
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("release hold %q status = %d, want %d", holdID, resp.StatusCode, want)
		}
	}
	release("", http.StatusBadRequest)
	release("stale", http.StatusConflict)
	assertBlocker(decodeResp[JobDTO](t, read(detailPath)).WorkspaceConflict)
	release(detail.WorkspaceConflict.HoldID, http.StatusNoContent)
	release(detail.WorkspaceConflict.HoldID, http.StatusConflict)
	if got := decodeResp[JobDTO](t, read(detailPath)); got.WorkspaceConflict != nil || got.Status != "queued" {
		t.Fatalf("queued job after release: %+v", got)
	}
	if got := decodeResp[ListHeldJobsResponse](t, read("/gate/held")); len(got.Held) != 1 ||
		got.Held[0].WorkspaceConflict != nil || got.Held[0].Reason != "exhausted:weekly" {
		t.Fatalf("held job after release: %+v", got)
	}
}

func TestWorkspaceBodylessResetAllowsReclaim(t *testing.T) {
	ctx := context.Background()
	_, st, ts := newTestServer(t, Options{Token: "operator"})
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{
		RequestID: "owner", Title: "owner", Host: "worker", Workdir: "/srv/repo", TargetRef: "refs/heads/topic",
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, ok, err := st.ClaimForLaunch(ctx, 2)
	if err != nil || !ok || claim.ID != job.ID || claim.WorkspaceHoldID == "" {
		t.Fatalf("initial claim = %+v, %v, %v", claim, ok, err)
	}
	if err := st.BeginLaunch(ctx, claim, store.LaunchAttemptInput{}); err != nil {
		t.Fatal(err)
	}
	if err := st.AcknowledgeLaunch(ctx, claim); err != nil {
		t.Fatal(err)
	}
	resp := doJSON(t, http.MethodPost, fmt.Sprintf("%s/jobs/%d/reset", ts.URL, job.ID), "operator", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bodyless reset status = %d", resp.StatusCode)
	}
	next, ok, err := st.ClaimForLaunch(ctx, 2)
	if err != nil || !ok || next.ID != job.ID || next.WorkspaceHoldID == "" || next.WorkspaceHoldID == claim.WorkspaceHoldID {
		t.Fatalf("successor claim = %+v, %v, %v", next, ok, err)
	}
}
