package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func openHostGateRuntimeStore(t *testing.T, cfg *config.Config) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "fleet.db"), store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestHostGateLauncherAndStaleReconciler(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{
		Hosts:    map[string]config.HostConfig{"linux": {OS: "linux"}},
		HostGate: config.HostGateConfig{PrepareRetry: true},
	}
	for _, tt := range []struct {
		name     string
		behavior adapter.MockBehavior
		status   store.Status
		attempts int
	}{
		{"unconfirmed preparation", adapter.MockBehavior{PrepareErr: adapter.ErrPreparationUnconfirmed}, store.StatusQueued, 0},
		{"definitive preparation failure", adapter.MockBehavior{PrepareErr: errors.New("permission denied")}, store.StatusFailed, 1},
		{"unconfirmed launch", adapter.MockBehavior{LaunchErr: adapter.ErrLaunchOutcomeUnknown}, store.StatusClaimed, 1},
		{"acknowledged launch then missing", adapter.MockBehavior{ForceMissing: true}, store.StatusQueued, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := openHostGateRuntimeStore(t, cfg)
			job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "job", Title: "job", Host: "linux"})
			if err != nil {
				t.Fatal(err)
			}
			worker := adapter.NewMock(adapter.MockOptions{Default: tt.behavior})
			launcher := NewLauncher(LauncherOptions{Store: st, Adapter: worker, MaxClaimed: 3, Logger: discardLogger()})
			launcher.DrainOnce(ctx)

			r := NewReconciler(ReconcilerOptions{Store: st, Adapter: worker,
				Now: func() time.Time { return time.Now().Add(time.Hour) }, Logger: discardLogger()})
			if err := r.ReconcileOnce(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetJob(ctx, job.ID)
			if err != nil || got.Status != tt.status || got.Attempts != tt.attempts {
				t.Fatalf("after launch and stale sweep: %#v %v", got, err)
			}
		})
	}
}

type hostGateProbeTransport struct {
	err   error
	calls []string
}

func (p *hostGateProbeTransport) Run(ctx context.Context, host config.HostConfig, command string) (adapter.CommandResult, error) {
	p.calls = append(p.calls, host.OS+":"+command)
	return adapter.CommandResult{}, p.err
}

func TestHostGateProbeNotificationsAndHeartbeat(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{"linux": {OS: "linux", Transport: "ssh"}, "win": {OS: "windows", Transport: "ssh"}},
		API:   config.APIConfig{Token: "private-test-token"},
	}
	st := openHostGateRuntimeStore(t, cfg)
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "job", Title: "job", Host: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := st.Claim(ctx, 1)
	if err != nil || !ok || claimed.ID != job.ID {
		t.Fatalf("claim: %#v %v %v", claimed, ok, err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := st.ObserveHost(ctx, "linux", 0, old, false, "old outage"); err != nil {
		t.Fatal(err)
	}
	transport := &hostGateProbeTransport{err: fmt.Errorf("network: private-test-token %s", strings.Repeat("x", 700))}
	worker := adapter.NewSSHAdapter(cfg, adapter.SSHAdapterOptions{Transport: transport})
	notifier := &recordingNotifier{}
	checker := &hostChecker{cfg: cfg, store: st, provider: worker, wake: func() {}, logger: discardLogger(), notifier: notifier}
	checker.sweep(ctx, "")
	checker.reportIncidents(ctx)
	checker.sweep(ctx, "")
	checker.reportIncidents(ctx)
	if len(transport.calls) != 2 || !strings.Contains(transport.calls[0], "true") || !strings.HasPrefix(transport.calls[0], "linux:") {
		t.Fatalf("probe calls = %v", transport.calls)
	}
	states, err := st.HostGateStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := states["linux"]
	if !h.Isolated || h.Responded || len(h.Diagnostic) != 512 || strings.Contains(h.Diagnostic, "private-test-token") {
		t.Fatalf("probe state: %#v", h)
	}
	reports := notifier.Reports()
	kinds := map[string]int{}
	for _, report := range reports {
		kinds[report.Kind]++
		if report.Kind == "host_hold_24h" && !strings.Contains(report.Message, fmt.Sprintf("unreconciled=[%d]", job.ID)) {
			// The 24h notification is emitted on the first new sweep, before
			// isolation, but loss of reachability still leaves execution unconfirmed.
			t.Fatalf("24h report: %#v", report)
		}
	}
	for _, kind := range []string{"host_unreachable", "host_execution_unknown", "host_hold_24h"} {
		if kinds[kind] != 1 {
			t.Errorf("%s: got %d notifications", kind, kinds[kind])
		}
	}
	r := NewReconciler(ReconcilerOptions{Store: st, Notifier: notifier, Logger: discardLogger()})
	r.hostHeartbeat = old
	r.checkHostHeartbeat(ctx)
	if len(notifier.Reports()) != len(reports) {
		t.Fatal("fresh heartbeat reported stale")
	}
	if err := st.SetMeta(ctx, store.MetaKeyHostGateHeartbeat, old.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	r.checkHostHeartbeat(ctx)
	r.checkHostHeartbeat(ctx)
	reports = notifier.Reports()
	if len(reports) != 4 || reports[3].Kind != "host_checker_stale" {
		t.Fatalf("heartbeat reports: %#v", reports)
	}
}

func TestStalePreparingWithoutPreparationRetry(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{
		Hosts:    map[string]config.HostConfig{"linux": {OS: "linux", MaxClaimed: 1}},
		HostGate: config.HostGateConfig{Mode: "enforce"},
	}
	st := openHostGateRuntimeStore(t, cfg)
	for range 2 {
		if err := st.ObserveHost(ctx, "linux", 0, time.Now(), true, ""); err != nil {
			t.Fatal(err)
		}
	}
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "job", Title: "job", Host: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.Claim(ctx, 3); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	r := NewReconciler(ReconcilerOptions{Store: st,
		Adapter: adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{ForceMissing: true}}),
		Now:     func() time.Time { return time.Now().Add(time.Hour) }, Logger: discardLogger()})
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetJob(ctx, job.ID)
	if err != nil || got.Status != store.StatusQueued || got.Attempts != 1 {
		t.Fatalf("after stale sweep: %#v %v", got, err)
	}
}

func TestStagingDisconnectPreservesDescendants(t *testing.T) {
	for _, os := range []string{"linux", "windows"} {
		t.Run(os, func(t *testing.T) {
			ctx := context.Background()
			workdir, stageMarker := "/work", "base64 -d"
			if os == "windows" {
				workdir, stageMarker = `C:\work`, "WriteAllBytes"
			}
			cfg := &config.Config{
				Hosts:    map[string]config.HostConfig{"worker": {OS: os, Transport: "ssh"}},
				Agents:   map[string]config.AgentConfig{"codex": {Launch: "codex exec"}},
				HostGate: config.HostGateConfig{PrepareRetry: true},
			}
			st := openHostGateRuntimeStore(t, cfg)
			job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "job", Title: "job", Host: "worker", Agent: "codex", Workdir: workdir})
			if err != nil {
				t.Fatal(err)
			}
			child, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "child", Title: "child", Host: "worker", ParentID: &job.ID})
			if err != nil {
				t.Fatal(err)
			}
			transport := adapter.NewFakeTransport()
			stagingFailed := false
			transport.SetHandler(func(_ context.Context, _ config.HostConfig, command string) (adapter.CommandResult, error) {
				if stagingFailed {
					t.Fatalf("command after staging disconnect: %s", command)
				}
				if strings.Contains(command, stageMarker) {
					stagingFailed = true
					return adapter.CommandResult{}, errors.New("connection lost")
				}
				return adapter.CommandResult{}, nil
			})
			worker := adapter.NewSSHAdapter(cfg, adapter.SSHAdapterOptions{Transport: transport})
			launcher := NewLauncher(LauncherOptions{Store: st, Adapter: worker, MaxClaimed: 3, Logger: discardLogger()})
			if launched := launcher.DrainOnce(ctx); launched != 0 || !stagingFailed {
				t.Fatalf("launched=%d stagingFailed=%v", launched, stagingFailed)
			}
			got, err := st.GetJob(ctx, job.ID)
			if err != nil || got.Status != store.StatusQueued || got.Attempts != 0 {
				t.Errorf("parent after staging disconnect: %#v %v", got, err)
			}
			got, err = st.GetJob(ctx, child.ID)
			if err != nil || got.Status != store.StatusWaiting {
				t.Errorf("child after staging disconnect: %#v %v", got, err)
			}
		})
	}
}

type preparationLimitNotifier struct {
	recordingNotifier
	fail bool
}

func (n *preparationLimitNotifier) Report(ctx context.Context, report Report) error {
	if err := n.recordingNotifier.Report(ctx, report); err != nil {
		return err
	}
	if n.fail {
		return errors.New("notification sink unavailable")
	}
	return nil
}

func TestHostGateReportsPreparationLimitsByHostAndRetries(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	cfg := &config.Config{
		Hosts:    map[string]config.HostConfig{"worker": {OS: "linux"}},
		HostGate: config.HostGateConfig{PrepareRetry: true},
	}
	st, err := store.Open(ctx, path, store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var ids []int64
	for i := range 2 {
		job, _, err := st.CreateJob(ctx, store.CreateJobParams{
			RequestID: fmt.Sprintf("job-%d", i), Title: "job", Host: "worker",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, job.ID)
		for range config.HostGatePrepareLimit {
			claim, ok, err := st.Claim(ctx, 3)
			if err != nil || !ok || claim.ID != job.ID {
				t.Fatalf("claim %d: %v %v", job.ID, ok, err)
			}
			if _, err := st.RetryPreparation(ctx, claim, false); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "UPDATE host_gate SET backoff_until=0 WHERE host='worker'"); err != nil {
				t.Fatal(err)
			}
		}
	}

	notifier := &preparationLimitNotifier{fail: true}
	checker := &hostChecker{store: st, notifier: notifier, logger: discardLogger()}
	checker.reportPreparationLimits(ctx)
	notifier.fail = false
	checker.reportPreparationLimits(ctx)
	checker.reportPreparationLimits(ctx)
	reports := notifier.Reports()
	if len(reports) != 2 {
		t.Fatalf("expected one failed and one delivered report, got %#v", reports)
	}
	if reports[0].EventID == "" || reports[0].EventID != reports[1].EventID {
		t.Fatalf("event ID changed on retry: %#v", reports)
	}
	if reports[1].Kind != "host_hold_expired" || !strings.Contains(reports[1].Message, fmt.Sprintf("host worker jobs %v", ids)) {
		t.Fatalf("expected both jobs in one host report: %#v", reports[1])
	}
}

func TestHostGateProbeDuringBlockedPreparationWebhook(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{
		Hosts:    map[string]config.HostConfig{"worker": {OS: "linux", Transport: "ssh"}},
		HostGate: config.HostGateConfig{Mode: "enforce", PrepareRetry: true},
	}
	path := filepath.Join(t.TempDir(), "fleet.db")
	st, err := store.Open(ctx, path, store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := time.Now().Add(-config.HostGateTTL - time.Minute)
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "job", Title: "job", Host: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "INSERT INTO host_gate_preparations(job_id, failures, repair) VALUES (?, ?, 0)", job.ID, config.HostGatePrepareLimit); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	defer close(release)
	worker := adapter.NewSSHAdapter(cfg, adapter.SSHAdapterOptions{Transport: &hostGateProbeTransport{}})
	wakes := make(chan struct{}, 4)
	checker := &hostChecker{cfg: cfg, store: st, provider: worker, wake: func() { wakes <- struct{}{} }, requests: make(chan string, 1), logger: discardLogger(), notifier: NewWebhookNotifier(WebhookNotifierOptions{URL: server.URL, Timeout: 10 * time.Second, RetriesSet: true, Logger: discardLogger()})}
	done := make(chan error, 1)
	go func() { done <- checker.run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("preparation webhook did not start")
	}
	select {
	case <-wakes:
	case <-time.After(3 * time.Second):
		t.Fatal("initial probe did not finish")
	}
	if err := st.ObserveHost(ctx, "worker", 0, old, true, ""); err != nil {
		t.Fatal(err)
	}
	checker.request("worker")
	select {
	case <-wakes:
	case <-time.After(time.Second):
		t.Fatal("requested probe blocked by preparation webhook")
	}
	states, err := st.HostGateStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if states["worker"].ObservedAt <= old.Unix() {
		t.Fatal("requested probe did not update observation")
	}
}

func TestPreparationReportFileIsIdempotentAcrossWebhookRetry(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	dir := t.TempDir()
	webhook := NewWebhookNotifier(WebhookNotifierOptions{URL: server.URL, RetriesSet: true, Logger: discardLogger()})
	report := Report{Kind: "host_hold_expired", EventID: "host-gate:prepare-limit:test"}
	ctx := context.Background()
	for attempt := 1; attempt <= 2; attempt++ {
		n := NewMultiNotifier(NewFileNotifier(dir, nil), webhook)
		if err := n.ReportChecked(ctx, report); (err != nil) != (attempt == 1) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "reports.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(data), "\n"); lines != 1 {
		t.Fatalf("report file has %d lines, want 1", lines)
	}
}

func TestHostGateUnreachableNotifiedAfterRecoveryDuringBlockedWebhook(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{
		Hosts:    map[string]config.HostConfig{"worker": {OS: "linux", Transport: "ssh"}},
		HostGate: config.HostGateConfig{Mode: "enforce", PrepareRetry: true},
	}
	path := filepath.Join(t.TempDir(), "fleet.db")
	st, err := store.Open(ctx, path, store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "job", Title: "job", Host: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "INSERT INTO host_gate_preparations(job_id, failures, repair) VALUES (?, ?, 0)", job.ID, config.HostGatePrepareLimit); err != nil {
		t.Fatal(err)
	}

	prepBlocked := make(chan struct{}, 1)
	releasePrep := make(chan struct{})
	var releaseOnce sync.Once
	unlockPrep := func() { releaseOnce.Do(func() { close(releasePrep) }) }
	received := make(chan Report, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rep Report
		if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if rep.Kind == "host_hold_expired" {
			select {
			case prepBlocked <- struct{}{}:
			default:
			}
			select {
			case <-releasePrep:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		received <- rep
	}))
	defer server.Close()
	defer unlockPrep()

	allowFail := make(chan struct{})
	allowRecover := make(chan struct{})
	var failOnce, recoverOnce sync.Once
	unlockFail := func() { failOnce.Do(func() { close(allowFail) }) }
	unlockRecover := func() { recoverOnce.Do(func() { close(allowRecover) }) }
	defer unlockFail()
	defer unlockRecover()

	var probes atomic.Int32
	transport := adapter.NewFakeTransport()
	transport.SetHandler(func(probeCtx context.Context, _ config.HostConfig, _ string) (adapter.CommandResult, error) {
		switch probes.Add(1) {
		case 1:
			return adapter.CommandResult{}, nil
		case 2:
			select {
			case <-allowFail:
			case <-probeCtx.Done():
				return adapter.CommandResult{}, probeCtx.Err()
			}
			return adapter.CommandResult{}, errors.New("connection refused")
		case 3:
			select {
			case <-allowRecover:
			case <-probeCtx.Done():
				return adapter.CommandResult{}, probeCtx.Err()
			}
			return adapter.CommandResult{}, nil
		default:
			return adapter.CommandResult{}, nil
		}
	})

	var wakeCount atomic.Int32
	wakePing := make(chan struct{}, 1)
	waitWake := func(target int32) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for wakeCount.Load() < target {
			select {
			case <-wakePing:
			case <-deadline:
				t.Fatalf("timed out waiting for sweep %d (at %d)", target, wakeCount.Load())
			}
		}
	}

	worker := adapter.NewSSHAdapter(cfg, adapter.SSHAdapterOptions{Transport: transport})
	checker := &hostChecker{
		cfg:      cfg,
		store:    st,
		provider: worker,
		wake: func() {
			wakeCount.Add(1)
			select {
			case wakePing <- struct{}{}:
			default:
			}
		},
		requests:      make(chan string, 1),
		logger:        discardLogger(),
		notifier:      NewWebhookNotifier(WebhookNotifierOptions{URL: server.URL, Timeout: 10 * time.Second, RetriesSet: true, Logger: discardLogger()}),
		probeInterval: 10 * time.Millisecond,
	}
	done := make(chan error, 1)
	go func() { done <- checker.run(ctx) }()
	defer func() {
		cancel()
		unlockFail()
		unlockRecover()
		unlockPrep()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	select {
	case <-prepBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("preparation webhook did not start")
	}
	waitWake(1)

	unlockFail()
	waitWake(2)
	states, err := st.HostGateStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	incidentAt := states["worker"].IncidentAt
	if states["worker"].Responded || incidentAt == 0 {
		t.Fatalf("expected unreachable state with incident_at after probe 2, got %#v", states["worker"])
	}

	unlockRecover()
	waitWake(4)
	states, err = st.HostGateStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !states["worker"].Responded || states["worker"].IncidentAt != 0 {
		t.Fatalf("expected recovered state before releasing webhook, got %#v", states["worker"])
	}

	unlockPrep()
	wantKey := fmt.Sprintf("host-gate:worker:%d:host_unreachable", incidentAt)
	select {
	case rep := <-received:
		if rep.Kind != "host_unreachable" || rep.DedupKey != wantKey {
			t.Fatalf("got report %#v, want kind=host_unreachable dedup_key=%q", rep, wantKey)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host_unreachable notification was dropped after recovery during blocked webhook")
	}
}

// S1: a staging blocked by another attempt is held and retried even when host_gate.prepare_retry
// is off; failing the job there would burn an attempt for a launch that never started.
func TestBlockedStagingHeldWithoutPrepareRetry(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{Hosts: map[string]config.HostConfig{"linux": {OS: "linux"}}}
	st := openHostGateRuntimeStore(t, cfg)
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "job", Title: "job", Host: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	blocked := fmt.Errorf("stage prompt.txt and run.sh: %w: %w: old", adapter.ErrPreparationUnconfirmed, adapter.ErrStagingBlocked)
	worker := adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{LaunchErr: blocked}})
	NewLauncher(LauncherOptions{Store: st, Adapter: worker, MaxClaimed: 3, Logger: discardLogger()}).DrainOnce(ctx)
	got, err := st.GetJob(ctx, job.ID)
	if err != nil || got.Status != store.StatusQueued {
		t.Fatalf("blocked staging: %#v %v", got, err)
	}
}

// S2: with prepare_retry off a blocked job must not stop younger jobs from launching.
func TestBlockedStagingDoesNotShadowYoungerJob(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{Hosts: map[string]config.HostConfig{"linux": {OS: "linux"}}}
	st := openHostGateRuntimeStore(t, cfg)
	older, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "older", Title: "older", Host: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	younger, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "younger", Title: "younger", Host: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	worker := adapter.NewMock(adapter.MockOptions{})
	worker.SetJobBehavior(older.ID, adapter.MockBehavior{LaunchErr: fmt.Errorf("stage: %w: %w: old", adapter.ErrPreparationUnconfirmed, adapter.ErrStagingBlocked)})
	launched := NewLauncher(LauncherOptions{Store: st, Adapter: worker, MaxClaimed: 3, Logger: discardLogger()}).DrainOnce(ctx)
	if launched != 1 {
		t.Fatalf("launched = %d, want 1", launched)
	}
	o, _ := st.GetJob(ctx, older.ID)
	y, _ := st.GetJob(ctx, younger.ID)
	if o.Status != store.StatusQueued || y.Status == store.StatusQueued {
		t.Fatalf("older=%s younger=%s", o.Status, y.Status)
	}
}
