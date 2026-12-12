package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type jobLogReaderFunc func(context.Context, *store.Job, adapter.LogStream, int) (adapter.JobLogChunk, error)

func (f jobLogReaderFunc) ReadJobLog(ctx context.Context, job *store.Job, stream adapter.LogStream, limit int) (adapter.JobLogChunk, error) {
	return f(ctx, job, stream, limit)
}

func TestJobLogLifecycle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	cfg := &config.Config{Hosts: map[string]config.HostConfig{"local": {Transport: "local"}}}
	_, st, ts := newTestServer(t, Options{JobLogReader: adapter.NewSSHAdapter(cfg, adapter.SSHAdapterOptions{})})
	ctx := context.Background()
	wd := t.TempDir()
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "live", Title: "Live", Host: "local", Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("%s/jobs/%d/log", ts.URL, job.ID)
	get := func(query string) JobLogResponse {
		t.Helper()
		resp := doJSON(t, http.MethodGet, path+query, "", nil)
		if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s: %d, cache control %q", query, resp.StatusCode, resp.Header.Get("Cache-Control"))
		}
		return decodeResp[JobLogResponse](t, resp)
	}
	logPath := filepath.Join(wd, ".fleet", "runs", fmt.Sprint(job.ID), "agent.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(logPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("first\n")
	if out := get(""); out.Available || out.Source != "none" || out.JobStatus != "queued" {
		t.Fatalf("queued: %+v", out)
	}
	job, ok, err := st.ClaimByID(ctx, job.ID, 1)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if out := get(""); !out.Available || out.Source != "file" || out.Content != "first\n" || out.JobStatus != "claimed" || out.UpdatedAt == "" {
		t.Fatalf("claimed: %+v", out)
	}
	const lastLine = "最終行\n"
	write(strings.Repeat("log line\n", 120000) + lastLine)
	if out := get("?max_bytes=10"); !out.Truncated || out.Content != lastLine || out.SizeBytes <= 1<<20 {
		t.Fatalf("large tail: %+v", out)
	}
	if out := get("?max_bytes=999999999999999999999"); len(out.Content) != maxJobLogBytes || !out.Truncated {
		t.Fatalf("clamped: length=%d truncated=%t", len(out.Content), out.Truncated)
	}
	if _, err := st.Complete(ctx, job.ID, job.ClaimedBy, "saved result"); err != nil {
		t.Fatal(err)
	}
	if out := get("?max_bytes=10"); out.JobStatus != "done" || out.Source != "file" || out.Content != lastLine {
		t.Fatalf("final: %+v", out)
	}
	if err := os.RemoveAll(wd); err != nil {
		t.Fatal(err)
	}
	if out := get("?max_bytes=6"); out.Source != "result_text" || out.Content != "result" || !out.Truncated || out.SizeBytes != 12 {
		t.Fatalf("fallback: %+v", out)
	}
	if out := get("?stream=stderr"); out.Available || out.Source != "none" {
		t.Fatalf("stderr: %+v", out)
	}
}

func TestJobLogValidationAndFailures(t *testing.T) {
	reader := jobLogReaderFunc(func(ctx context.Context, _ *store.Job, _ adapter.LogStream, limit int) (adapter.JobLogChunk, error) {
		switch limit {
		case 1:
			return adapter.JobLogChunk{}, adapter.ErrDeniedPath
		case 2:
			return adapter.JobLogChunk{}, errors.New("ssh unavailable")
		default:
			<-ctx.Done()
			return adapter.JobLogChunk{}, ctx.Err()
		}
	})
	_, st, ts := newTestServer(t, Options{
		JobLogReader: reader, JobLogReadTimeout: 50 * time.Millisecond,
		Tokens: []config.APITokenConfig{
			{Name: "reader", Token: "read-token", Scopes: []string{config.ScopeRead}},
			{Name: "operator", Token: "operate-token", Scopes: []string{config.ScopeOperate}},
		},
	})
	ctx := context.Background()
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "errors", Title: "Errors"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ClaimByID(ctx, job.ID, 1); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	path := fmt.Sprintf("/jobs/%d/log", job.ID)
	check := func(path, token string, want int) {
		t.Helper()
		res := doJSON(t, http.MethodGet, ts.URL+path, token, nil)
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("GET %s: got %d, want %d", path, res.StatusCode, want)
		}
	}
	check(path, "", 401)
	check(path, "operate-token", 403)
	for _, query := range []string{"?stream=file", "?stream=", "?max_bytes=-1", "?max_bytes=abc", "?max_bytes="} {
		check(path+query, "read-token", 400)
	}
	check("/jobs/bad/log", "read-token", 400)
	check("/jobs/999999/log", "read-token", 404)
	check(path+"?max_bytes=1", "read-token", 403)
	check(path+"?max_bytes=2", "read-token", 502)
	check(path, "read-token", 504)
}

func TestJobLogSharedReadSurvivesCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		calls := 0
		reads := &jobLogReads{reader: jobLogReaderFunc(func(ctx context.Context, _ *store.Job, _ adapter.LogStream, _ int) (adapter.JobLogChunk, error) {
			calls++
			<-release
			return adapter.JobLogChunk{Content: "shared"}, ctx.Err()
		})}
		job := &store.Job{ID: 1}
		first, cancel := context.WithCancel(context.Background())
		defer cancel()
		firstErr := make(chan error, 1)
		go func() {
			_, err := reads.read(first, job, adapter.LogStreamStdout, 64)
			firstErr <- err
		}()
		synctest.Wait()
		second := make(chan jobLogCall, 1)
		go func() {
			chunk, err := reads.read(context.Background(), job, adapter.LogStreamStdout, 64)
			second <- jobLogCall{chunk: chunk, err: err}
		}()
		synctest.Wait()
		cancel()
		if err := <-firstErr; !errors.Is(err, context.Canceled) {
			t.Errorf("first read error = %v", err)
		}
		close(release)
		out := <-second
		if calls != 1 || out.err != nil || out.chunk.Content != "shared" {
			t.Fatalf("shared read: calls=%d chunk=%+v err=%v", calls, out.chunk, out.err)
		}
	})
}

func TestJobLogResolvesPreviousTrackedAttempt(t *testing.T) {
	attempts := make(chan store.Job, 2)
	reader := jobLogReaderFunc(func(_ context.Context, job *store.Job, _ adapter.LogStream, _ int) (adapter.JobLogChunk, error) {
		attempts <- *job
		return adapter.JobLogChunk{Available: true, Content: "tracked log"}, nil
	})
	_, st, ts := newTestServer(t, Options{JobLogReader: reader, Config: &config.Config{
		HostGate: config.HostGateConfig{PrepareRetry: true},
		Hosts:    map[string]config.HostConfig{"local": {Transport: "local"}},
	}})
	ctx := context.Background()
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "tracked", Title: "Tracked", Host: "local"})
	if err != nil {
		t.Fatal(err)
	}
	job, ok, err := st.ClaimByID(ctx, job.ID, 1)
	if err != nil || !ok {
		t.Fatalf("claim: %t %v", ok, err)
	}
	if err := st.BeginLaunch(ctx, job, store.LaunchAttemptInput{}); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("%s/jobs/%d/log", ts.URL, job.ID)
	check := func(status string) {
		t.Helper()
		res := doJSON(t, http.MethodGet, path, "", nil)
		out := decodeResp[JobLogResponse](t, res)
		if res.StatusCode != 200 || out.JobStatus != status || out.Content != "tracked log" {
			t.Fatalf("log: status=%d out=%+v", res.StatusCode, out)
		}
		select {
		case target := <-attempts:
			if !target.LaunchTracked || target.ClaimedBy != job.ClaimedBy {
				t.Fatalf("wrong attempt passed to reader: tracked=%t token matches=%t", target.LaunchTracked, target.ClaimedBy == job.ClaimedBy)
			}
		default:
			t.Fatal("reader was not invoked")
		}
	}
	check("claimed")
	if _, err := st.Fail(ctx, job.ID, job.ClaimedBy, "failed"); err != nil {
		t.Fatal(err)
	}
	requeued, err := st.Requeue(ctx, job.ID)
	if err != nil || requeued.ClaimedBy != "" || requeued.Attempts != 0 {
		t.Fatalf("requeue: %+v %v", requeued, err)
	}
	check("queued")
}
