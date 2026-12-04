package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// With api.job_events on, serve streams transitions made by the resident runtime, and
// open streams do not hold up shutdown.
func TestServeJobEventsStreamAndShutdown(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "fleet.yaml")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfgYAML := fmt.Sprintf(`
instance_id: "serve-events-inst"
state_dir: "%s"
api:
  listen: "%s"
  job_events: true
  token: "serve-events-token"
runtime:
  adapter: "mock"
  dispatch_interval: "15ms"
  shepherd_interval: "15ms"
  reconcile_interval: "30ms"
  stale_claimed_after: "5s"
evaluator:
  mode: "always-pass"
`, filepath.ToSlash(filepath.Join(dir, "state")), addr)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errBuf bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- runServeContext(ctx, []string{"--config", cfgPath}, &out, &errBuf)
	}()

	reqCtx, reqCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer reqCancel()
	var resp *http.Response
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/events", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer serve-events-token")
		if resp, err = http.DefaultClient.Do(req); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve did not become ready on %s: %v", addr, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /events status = %d, want 200", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || sc.Text() != ": connected" {
		t.Fatalf("first line = %q, err = %v", sc.Text(), sc.Err())
	}

	createReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://"+addr+"/jobs",
		strings.NewReader(`{"request_id":"serve-events-1","title":"Events E2E","acceptance_criteria":"build ok"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	createReq.Header.Set("Authorization", "Bearer serve-events-token")
	createReq.Header.Set("Content-Type", "application/json")
	created, err := http.DefaultClient.Do(createReq)
	if err != nil {
		t.Fatalf("POST /jobs: %v", err)
	}
	_ = created.Body.Close()

	// queued -> claimed -> done is driven by the resident runtime.
	sawDone := false
	for !sawDone && sc.Scan() {
		line := sc.Text()
		sawDone = strings.HasPrefix(line, "data: ") &&
			strings.Contains(line, `"status":"done"`) && strings.Contains(line, `"prev_status":"claimed"`)
	}
	if !sawDone {
		t.Fatalf("no done event received: %v", sc.Err())
	}

	// A spare connection that never sent a request also delays Shutdown for 5s, which
	// would mask what is measured here.
	http.DefaultClient.CloseIdleConnections()
	start := time.Now()
	cancel()
	select {
	case code := <-doneCh:
		if code != 0 {
			t.Fatalf("serve exit = %d, stderr = %s", code, errBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not shut down")
	}
	// Without closing the streams, Shutdown would wait out its 5s timeout.
	if took := time.Since(start); took >= 4*time.Second {
		t.Fatalf("shutdown took %v with an open event stream", took)
	}
	for sc.Scan() {
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("stream did not end cleanly: %v", err)
	}
}

const notifierTestRequestID = "serve-notifier-test"

type notifierTestLog struct {
	webhookFinished atomic.Bool
}

func (l *notifierTestLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("webhook delivery failed (job #")) {
		l.webhookFinished.Store(true)
	}
	return len(p), nil
}

func checkServeNotifier(t *testing.T, dir, notifierYAML string) int64 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfgPath := filepath.Join(dir, "fleet.yaml")
	cfgYAML := fmt.Sprintf(`
instance_id: serve-notifier-test
state_dir: %q
agents_check_interval: "0"
api:
  listen: %q
  token: "serve-notifier-token"
runtime:
  adapter: mock
  dispatch_interval: "15ms"
  shepherd_interval: "15ms"
evaluator:
  mode: always-pass
`, dir, addr) + notifierYAML
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	var logs notifierTestLog
	done := make(chan int, 1)
	go func() {
		done <- runServeContext(ctx, []string{"--config", cfgPath}, io.Discard, &logs)
	}()
	defer func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("serve exit = %d", code)
			}
		case <-time.After(10 * time.Second):
			t.Error("serve did not shut down")
		}
	}()

	request := func(method, path string, body io.Reader) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer serve-notifier-token")
		req.Header.Set("Content-Type", "application/json")
		return http.DefaultClient.Do(req)
	}

	var id int64
	for {
		body := fmt.Sprintf(`{"request_id":%q,"title":"Notifier E2E","acceptance_criteria":"build ok"}`, notifierTestRequestID)
		resp, err := request(http.MethodPost, "/jobs", strings.NewReader(body))
		if err == nil {
			var created struct {
				Job struct{ ID int64 } `json:"job"`
			}
			err = json.NewDecoder(resp.Body).Decode(&created)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusCreated || err != nil || created.Job.ID <= 0 {
				t.Fatalf("create job: status = %d, response = %+v, decode error = %v", resp.StatusCode, created, err)
			}
			id = created.Job.ID
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("serve did not accept job: %v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	path := fmt.Sprintf("/jobs/%d", id)
	for ctx.Err() == nil {
		resp, err := request(http.MethodGet, path, nil)
		if err != nil {
			t.Fatalf("get job %d: %v", id, err)
		}
		var job struct {
			DeliveredAt *time.Time `json:"delivered_at"`
		}
		err = json.NewDecoder(resp.Body).Decode(&job)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil {
			t.Fatalf("get job %d: status = %d, decode error = %v", id, resp.StatusCode, err)
		}
		if job.DeliveredAt != nil && (notifierYAML == "" || logs.webhookFinished.Load()) {
			return id
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("job %d delivery did not finish before timeout", id)
	return 0
}
