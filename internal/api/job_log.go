package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	defaultJobLogBytes = 64 * 1024
	maxJobLogBytes     = 256 * 1024
)

type jobLogKey struct {
	id     int64
	stream adapter.LogStream
	limit  int
	// Keep terminal snapshots and new launches independent of the preceding read.
	status  store.Status
	token   string
	tracked bool
	// A read before and one after a worktree cleanup must not share a result.
	allocation string
}

type jobLogCall struct {
	deadline time.Time
	done     chan struct{}
	chunk    adapter.JobLogChunk
	err      error
}

type jobLogReads struct {
	reader  adapter.JobLogReader
	timeout time.Duration
	mu      sync.Mutex
	active  map[jobLogKey]*jobLogCall
}

func (l *jobLogReads) read(ctx context.Context, job *store.Job, stream adapter.LogStream, limit int) (adapter.JobLogChunk, error) {
	if l.reader == nil {
		return adapter.JobLogChunk{}, nil
	}
	key := jobLogKey{
		id: job.ID, stream: stream, limit: limit, status: job.Status,
		token: job.ClaimedBy, tracked: job.LaunchTracked, allocation: job.AllocationState,
	}
	l.mu.Lock()
	call := l.active[key]
	if call == nil {
		call = &jobLogCall{done: make(chan struct{})}
		if l.active == nil {
			l.active = make(map[jobLogKey]*jobLogCall)
		}
		l.active[key] = call
		timeout := l.timeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		readCtx, cancel := context.WithTimeout(context.Background(), timeout)
		call.deadline, _ = readCtx.Deadline()
		go func() {
			defer cancel()
			chunk, err := l.reader.ReadJobLog(readCtx, job, stream, limit)
			if readCtx.Err() != nil {
				err = readCtx.Err()
			}
			l.mu.Lock()
			call.chunk, call.err = chunk, err
			delete(l.active, key)
			close(call.done)
			l.mu.Unlock()
		}()
	}
	l.mu.Unlock()
	wait, cancel := context.WithDeadline(ctx, call.deadline)
	defer cancel()
	select {
	case <-wait.Done():
		return adapter.JobLogChunk{}, wait.Err()
	case <-call.done:
		return call.chunk, call.err
	}
}

func (s *Server) handleGetJobLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := parseJobID(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	stream := adapter.LogStream(query.Get("stream"))
	if !query.Has("stream") {
		stream = adapter.LogStreamStdout
	}
	if stream != adapter.LogStreamStdout && stream != adapter.LogStreamStderr {
		writeError(w, http.StatusBadRequest, "stream must be stdout or stderr")
		return
	}
	limit := defaultJobLogBytes
	if query.Has("max_bytes") {
		n, err := strconv.ParseInt(query.Get("max_bytes"), 10, 64)
		if (err != nil && !errors.Is(err, strconv.ErrRange)) || n < 0 {
			writeError(w, http.StatusBadRequest, "max_bytes must be a non-negative integer")
			return
		}
		if n > 0 {
			limit = int(min(n, maxJobLogBytes))
		}
	}

	ctx := r.Context()
	job, err := s.store.GetJob(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	token, tracked, err := s.store.JobLaunchAttempt(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	target := *job
	if tracked && token != "" && (target.ClaimedBy == "" || target.ClaimedBy == token) {
		target.ClaimedBy = token
		target.LaunchTracked = true
	}
	out := JobLogResponse{JobID: id, JobStatus: string(job.Status), Stream: string(stream), Source: "none"}
	switch job.Status {
	case store.StatusDraft, store.StatusQueued, store.StatusWaiting:
		if job.Attempts == 0 && job.RateLimitRetries == 0 && !tracked {
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	chunk, err := s.jobLogs.read(ctx, &target, stream, limit)
	switch {
	case errors.Is(err, adapter.ErrDeniedPath):
		writeError(w, http.StatusForbidden, "job log path is denied")
		return
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "job log read timed out")
		return
	case err != nil:
		writeError(w, http.StatusBadGateway, "job log read failed")
		return
	}
	out.HasStderr = chunk.HasStderr
	if chunk.Available {
		out.Available, out.Source, out.Content = true, "file", chunk.Content
		out.SizeBytes, out.Truncated = chunk.SizeBytes, chunk.Truncated
		if !chunk.ModTime.IsZero() {
			out.UpdatedAt = chunk.ModTime.UTC().Format(time.RFC3339Nano)
		}
	} else if isFinalJobLogStatus(job.Status) && stream == adapter.LogStreamStdout && job.ResultText != "" {
		out.Available, out.Source = true, "result_text"
		out.SizeBytes = int64(len(job.ResultText))
		out.Truncated = out.SizeBytes > int64(limit)
		tail := job.ResultText[max(0, len(job.ResultText)-limit):]
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
		out.Content = strings.ToValidUTF8(tail, "")
	}
	writeJSON(w, http.StatusOK, out)
}

func isFinalJobLogStatus(status store.Status) bool {
	switch status {
	case store.StatusDone, store.StatusFailed, store.StatusCancelled:
		return true
	default:
		return false
	}
}
