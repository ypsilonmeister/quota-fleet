package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestJobExplainCLI(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 12, 5, 13, 5, 21, 432, time.UTC)
	server := httptest.NewServer(api.NewServer(st, api.Options{Now: func() time.Time { return now }, Tokens: []config.APITokenConfig{
		{Name: "read", Token: "read-secret", Scopes: []string{config.ScopeRead}},
	}}).Handler())
	t.Cleanup(server.Close)
	t.Setenv("QUOTA_FLEET_API_URL", server.URL)
	t.Setenv("QUOTA_FLEET_TOKEN", "read-secret")
	j, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "draft", Draft: true, Title: "private-sentinel", Workdir: "/private-sentinel"})
	if err != nil {
		t.Fatal(err)
	}
	h, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: "hold", Pool: "p", Payload: store.CreateJobParams{Title: "private-sentinel", Pool: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
		code int
	}{
		{[]string{fmt.Sprint(j.ID)}, "job_not_queued", 0},
		{[]string{fmt.Sprint(j.ID), "--json"}, "job_not_queued", 0},
		{[]string{"--held-id", h.ID}, "held_auto_release_disabled", 0},
		{[]string{"--held-id", h.ID, "--json"}, "held_auto_release_disabled", 0},
		{[]string{"99999"}, "explain_target_not_found", 1},
		{[]string{"--held-id", "private-sentinel"}, "usage", 1},
		{[]string{fmt.Sprint(j.ID), "--held-id", ""}, "usage", 1},
	} {
		var stdout, stderr bytes.Buffer
		code := runJob(append([]string{"explain"}, tc.args...), &stdout, &stderr)
		combined := stdout.String() + stderr.String()
		if code != tc.code || !strings.Contains(combined, tc.want) ||
			strings.Contains(combined, "private-sentinel") || strings.Contains(combined, "read-secret") {
			t.Fatalf("args=%v code=%d output=%s", tc.args, code, combined)
		}
		if code == 0 && !strings.Contains(combined, now.Format(time.RFC3339Nano)) {
			t.Fatalf("observation time missing from %s", combined)
		}
		if tc.args[len(tc.args)-1] == "--json" && !json.Valid(stdout.Bytes()) {
			t.Fatalf("invalid job explain JSON: %s", stdout.Bytes())
		}
	}
}
