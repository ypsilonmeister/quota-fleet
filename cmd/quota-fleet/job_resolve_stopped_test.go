package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// T-B1-10: `job resolve-stopped` posts the token to the existing API and reports its refusal
// through the exit code.
func TestCLIJobResolveStopped(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"declared", http.StatusOK},
		{"token mismatch", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/jobs/42/resolve-stopped-claim" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				var req struct {
					Token string `json:"token"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Token != "the-claim" {
					t.Errorf("request = %+v, err = %v", req, err)
				}
				w.WriteHeader(tc.status)
				if tc.status == http.StatusConflict {
					fmt.Fprint(w, `{"error":"claim token mismatch"}`)
				} else {
					fmt.Fprint(w, `{}`)
				}
			}))
			defer server.Close()
			t.Setenv("QUOTA_FLEET_CONFIG", "")
			t.Setenv("QUOTA_FLEET_API_URL", server.URL)
			t.Setenv("QUOTA_FLEET_TOKEN", "operator")

			var stdout, stderr bytes.Buffer
			code := run([]string{"job", "resolve-stopped", "42", "--token", "the-claim"}, &stdout, &stderr)
			if tc.status == http.StatusOK {
				if code != 0 || !strings.Contains(stdout.String(), "declared the attempt of job #42 stopped") {
					t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, &stdout, &stderr)
				}
			} else if code == 0 || !strings.Contains(stderr.String(), "claim token mismatch") {
				t.Fatalf("exit = %d, stderr = %q", code, &stderr)
			}
		})
	}
}
