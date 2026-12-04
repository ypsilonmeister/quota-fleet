package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/runtime"
)

func TestNewNotifier(t *testing.T) {
	for _, url := range []string{"", " \t "} {
		t.Run(fmt.Sprintf("file_only_%q", url), func(t *testing.T) {
			n := newNotifier(config.NotifierConfig{WebhookURL: url}, t.TempDir(), nil, nil)
			if _, ok := n.(*runtime.FileNotifier); !ok {
				t.Fatalf("got %T, want *runtime.FileNotifier", n)
			}
		})
	}

	zero, one := 0, 1
	for _, tc := range []struct {
		name     string
		retries  *int
		attempts int32
	}{
		{"default", nil, 3},
		{"zero", &zero, 1},
		{"one", &one, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer server.Close()

			var logs bytes.Buffer
			cfg := config.NotifierConfig{WebhookURL: server.URL, WebhookRetries: tc.retries}
			n := newNotifier(cfg, t.TempDir(), nil, log.New(&logs, "test: ", 0))
			if _, ok := n.(*runtime.MultiNotifier); !ok {
				t.Fatalf("got %T, want *runtime.MultiNotifier", n)
			}
			if err := n.Report(context.Background(), runtime.Report{DedupKey: "test"}); err != nil {
				t.Fatalf("Report: %v", err)
			}
			if got := posts.Load(); got != tc.attempts {
				t.Errorf("got %d POSTs, want %d", got, tc.attempts)
			}
			if !strings.Contains(logs.String(), "test: webhook delivery failed") {
				t.Errorf("missing webhook failure in supplied logger: %q", logs.String())
			}
		})
	}
}

func TestCommandNotifiers(t *testing.T) {
	for _, command := range []string{"serve", "agents_check"} {
		for _, tc := range []struct {
			name        string
			retriesYAML string
			attempts    int32
		}{
			{"file_only", "", 0},
			{"default_retries", "", 3},
			{"zero_retries", "  webhook_retries: 0\n", 1},
		} {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				deliveries := filepath.Join(dir, "deliveries")
				var posts atomic.Int32
				var postedJobID atomic.Int64
				var notifierYAML string
				if tc.attempts != 0 {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.WriteHeader(http.StatusServiceUnavailable)
						var payload struct {
							Kind      string `json:"kind"`
							JobID     int64  `json:"job_id"`
							RequestID string `json:"request_id"`
						}
						if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&payload) != nil {
							t.Error("expected a POST with a JSON payload")
							return
						}
						var path, want string
						switch {
						case command == "serve" && payload.RequestID == notifierTestRequestID && payload.JobID > 0:
							postedJobID.Store(payload.JobID)
							path = fmt.Sprintf("job-%d.json", payload.JobID)
							want = `"status": "done"`
						case command == "agents_check" && payload.Kind == "agent_drift_started":
							path = "reports.jsonl"
							want = `"kind":"agent_drift_started"`
						default:
							return
						}
						if posts.Add(1) == 1 {
							assertNotificationFile(t, filepath.Join(deliveries, path), want)
						}
					}))
					defer server.Close()
					notifierYAML = fmt.Sprintf("notifier:\n  webhook_url: %q\n%s", server.URL, tc.retriesYAML)
				}

				if command == "serve" {
					id := checkServeNotifier(t, dir, notifierYAML)
					assertNotificationFile(t, filepath.Join(deliveries, fmt.Sprintf("job-%d.json", id)), `"status": "done"`)
					if tc.attempts != 0 && postedJobID.Load() != id {
						t.Errorf("webhook job ID = %d, want %d", postedJobID.Load(), id)
					}
				} else {
					checkAgentsNotifier(t, dir, notifierYAML)
					assertNotificationFile(t, filepath.Join(deliveries, "reports.jsonl"), `"kind":"agent_drift_started"`)
				}
				if got := posts.Load(); got != tc.attempts {
					t.Errorf("got %d matching POSTs, want %d", got, tc.attempts)
				}
			})
		}
	}
}

func assertNotificationFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("read notification: %v", err)
	} else if !strings.Contains(string(data), want) {
		t.Errorf("%s missing %q: %s", path, want, data)
	}
}
