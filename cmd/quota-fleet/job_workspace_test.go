package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
)

func TestCLIJobReleaseWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"released", http.StatusNoContent},
		{"stale", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/jobs/42/release-workspace" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer operator" {
					t.Error("operator bearer token is missing")
				}
				var req api.ReleaseWorkspaceRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.HoldID != "public-hold" {
					t.Errorf("request = %+v, err = %v", req, err)
				}
				w.WriteHeader(tc.status)
				if tc.status == http.StatusConflict {
					fmt.Fprint(w, `{"error":"workspace hold no longer matches"}`)
				}
			}))
			defer server.Close()
			t.Setenv("QUOTA_FLEET_CONFIG", "")
			t.Setenv("QUOTA_FLEET_API_URL", server.URL)
			t.Setenv("QUOTA_FLEET_TOKEN", "operator")

			var stdout, stderr bytes.Buffer
			code := run([]string{"job", "release-workspace", "42", "--hold-id", "public-hold"}, &stdout, &stderr)
			if tc.status == http.StatusNoContent {
				if code != 0 || !strings.Contains(stdout.String(), "released workspace hold public-hold for job #42") {
					t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, &stdout, &stderr)
				}
			} else if code == 0 || !strings.Contains(stderr.String(), "HTTP 409: workspace hold no longer matches") {
				t.Fatalf("exit = %d, stderr = %q", code, &stderr)
			}
		})
	}
}
