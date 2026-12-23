package runtime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type hostChecker struct {
	cfg           *config.Config
	store         *store.Store
	provider      adapter.HostFileAccessProvider
	wake          func()
	requests      chan string
	logger        *log.Logger
	notifier      Notifier
	probeInterval time.Duration
}

func (c *hostChecker) request(host string) {
	if h, ok := c.cfg.Hosts[host]; !ok || !h.HostGateProbes() {
		return
	}
	select {
	case c.requests <- host:
	default: // The scheduled sweep will still probe this host.
	}
}

type pendingHostReports struct {
	mu         sync.Mutex
	incidents  []Report
	queuedKeys map[string]struct{}
	checkPrep  bool
	notify     chan struct{}
}

func newPendingHostReports() *pendingHostReports {
	return &pendingHostReports{
		queuedKeys: make(map[string]struct{}),
		notify:     make(chan struct{}, 1),
	}
}

func (q *pendingHostReports) enqueue(incidents []Report, checkPrep bool) {
	q.mu.Lock()
	for _, rep := range incidents {
		if _, dup := q.queuedKeys[rep.DedupKey]; dup {
			continue
		}
		q.queuedKeys[rep.DedupKey] = struct{}{}
		q.incidents = append(q.incidents, rep)
	}
	if checkPrep {
		q.checkPrep = true
	}
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *pendingHostReports) drain() ([]Report, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	incidents := q.incidents
	q.incidents = nil
	if len(incidents) > 0 {
		clear(q.queuedKeys)
	}
	checkPrep := q.checkPrep
	q.checkPrep = false
	return incidents, checkPrep
}

func (c *hostChecker) run(ctx context.Context) error {
	interval := c.probeInterval
	if interval <= 0 {
		interval = config.HostGateProbeInterval
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	// Snapshot incident candidates per sweep so later recoveries cannot drop them
	// while delivery is busy.
	reports := newPendingHostReports()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-reports.notify:
				for {
					if ctx.Err() != nil {
						return
					}
					incidents, checkPrep := reports.drain()
					if len(incidents) == 0 && !checkPrep {
						break
					}
					for _, rep := range incidents {
						if ctx.Err() != nil {
							return
						}
						c.deliverIncident(ctx, rep)
					}
					if checkPrep && ctx.Err() == nil {
						c.reportPreparationLimits(ctx)
					}
				}
			}
		}
	}()
	defer func() { <-done }()

	sweep := func(only string) {
		ok, probed := c.sweep(ctx, only)
		if ctx.Err() != nil {
			return
		}
		var incidents []Report
		if ok && (only == "" || probed) {
			incidents = c.collectIncidents(ctx)
		}
		if len(incidents) > 0 || only == "" {
			reports.enqueue(incidents, only == "")
		}
	}
	sweep("")
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			sweep("")
		case host := <-c.requests:
			sweep(host)
		}
	}
}

func (c *hostChecker) sweep(ctx context.Context, only string) (bool, bool) {
	states, err := c.store.HostGateStates(ctx)
	if err != nil {
		c.logger.Printf("host gate load state: %v", err)
		return false, false
	}
	ok := true
	probed := false
	var wg sync.WaitGroup
	failures := make(chan error, len(states))
	for host, h := range states {
		if !h.Probed || h.PausedAt != 0 || (only != "" && (only != host || time.Since(time.Unix(h.ObservedAt, 0)) < config.HostGateProbeTimeout)) {
			continue
		}
		probed = true
		wg.Add(1)
		go func(h store.HostGateState) {
			defer wg.Done()
			if err := c.probe(ctx, h); err != nil {
				failures <- err
			}
		}(h)
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		ok = false
		if ctx.Err() == nil {
			c.logger.Printf("host gate record result: %v", err)
		}
	}
	if ctx.Err() != nil {
		return false, probed
	}
	if only == "" && ok {
		if err := c.store.SetMeta(ctx, store.MetaKeyHostGateHeartbeat, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			c.logger.Printf("host gate persist heartbeat: %v", err)
		}
	}
	c.wake()
	return ok, probed
}

func (c *hostChecker) probe(ctx context.Context, h store.HostGateState) error {
	checkCtx, cancel := context.WithTimeout(ctx, config.HostGateProbeTimeout)
	defer cancel()
	fa, err := c.provider.FileAccessForHost(h.Host)
	var res adapter.ExecResult
	if err == nil {
		res, err = fa.RunCommand(checkCtx, "true")
	}
	if err == nil {
		err = checkCtx.Err()
	}
	var diagnostic string
	if err != nil {
		diagnostic = err.Error()
	} else if res.ExitCode != 0 {
		diagnostic = fmt.Sprintf("exit %d: %s", res.ExitCode, res.Stderr)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return c.store.ObserveHost(ctx, h.Host, h.Generation, time.Now().UTC(), err == nil && res.ExitCode == 0, c.maskDiagnostic(h.Host, diagnostic))
}

var diagnosticCredentials = regexp.MustCompile(`(?i)(authorization|proxy-authorization|password|passwd|token|secret|api[-_]?key)[=:][^\r\n]*|\b(?:gh[pousr]_|github_pat_|sk-)[A-Za-z0-9_-]+|://[^/[:space:]@]+@`)

func (c *hostChecker) maskDiagnostic(host, raw string) string {
	h := c.cfg.Hosts[host]
	secrets := []string{c.cfg.API.Token, c.cfg.Notifier.WebhookURL, c.cfg.Evaluator.ResolveAPIKey(os.Getenv)}
	if h.ProxyCommand != nil {
		secrets = append(secrets, *h.ProxyCommand)
	}
	for _, token := range c.cfg.API.Tokens {
		secrets = append(secrets, token.Token)
	}
	for _, agent := range h.Agents {
		for _, value := range agent.Env {
			secrets = append(secrets, value)
		}
	}
	for _, value := range secrets {
		if value != "" {
			raw = strings.ReplaceAll(raw, value, "[redacted]")
		}
	}
	raw = diagnosticCredentials.ReplaceAllString(raw, "[redacted]")
	raw = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, raw)
	if len(raw) > 512 {
		raw = strings.ToValidUTF8(raw[:512], "")
	}
	return raw
}

func (c *hostChecker) reportIncidents(ctx context.Context) {
	for _, rep := range c.collectIncidents(ctx) {
		c.deliverIncident(ctx, rep)
	}
}

func (c *hostChecker) collectIncidents(ctx context.Context) []Report {
	states, err := c.store.HostGateStates(ctx)
	if err != nil {
		c.logger.Printf("host gate read incidents: %v", err)
		return nil
	}
	now := time.Now().UTC()
	mode := c.cfg.HostGate.EffectiveMode()
	var reports []Report
	add := func(h store.HostGateState, kind, message string) {
		reports = append(reports, Report{
			DedupKey:  fmt.Sprintf("host-gate:%s:%d:%s", h.Host, h.IncidentAt, kind),
			Kind:      kind,
			Message:   mode + ": " + message,
			Timestamp: now,
		})
	}
	for host, h := range states {
		if h.IncidentAt == 0 {
			continue
		}
		if !h.Responded && h.ObservedAt != 0 {
			add(h, "host_unreachable", fmt.Sprintf("host %s did not respond", host))
		}
		if h.Claimed != 0 && (h.Unknown || !h.Responded || h.Isolated) {
			add(h, "host_execution_unknown", fmt.Sprintf("host %s has claimed jobs requiring reconciliation", host))
		}
		if now.Sub(time.Unix(h.IncidentAt, 0)) >= config.HostGateLongHold {
			held, unresolved, err := c.store.HostIncidentJobs(ctx, h, now)
			if err != nil {
				c.logger.Printf("host gate list incident jobs: %v", err)
				continue
			}
			add(h, "host_hold_24h", fmt.Sprintf("host %s held=%v unreconciled=%v", host, held, unresolved))
		}
	}
	return reports
}

func (c *hostChecker) reportPreparationLimits(ctx context.Context) {
	pending, err := c.store.PendingPreparationLimitReports(ctx)
	if err != nil {
		c.logger.Printf("host gate list preparation limits: %v", err)
		return
	}
	for host, reports := range pending {
		ids := make([]int64, 0, len(reports))
		keys := make([]string, 0, len(reports))
		for _, report := range reports {
			ids = append(ids, report.JobID)
			keys = append(keys, report.Key)
		}
		key := fmt.Sprintf("host-gate:prepare-limit:%x", sha256.Sum256([]byte(strings.Join(keys, "\n"))))
		if err := reportChecked(ctx, c.notifier, Report{
			DedupKey: key, EventID: key, Kind: "host_hold_expired", Timestamp: time.Now().UTC(),
			Message: fmt.Sprintf("host %s jobs %v reached the preparation failure limit. Inspect preparation, then resume-preparation or cancel.", host, ids),
		}); err != nil {
			c.logger.Printf("host gate report %q: %v", key, err)
			continue
		}
		if err := c.store.MarkPreparationLimitsReported(ctx, reports); err != nil {
			c.logger.Printf("host gate record report %q: %v", key, err)
		}
	}
}

func (c *hostChecker) deliverIncident(ctx context.Context, rep Report) {
	isNew, err := c.store.RecordReconcilerDedup(ctx, rep.DedupKey)
	if err == nil && isNew {
		err = c.notifier.Report(ctx, rep)
	}
	if err != nil {
		c.logger.Printf("host gate report %q: %v", rep.DedupKey, err)
	}
}

// inspectHostJob captures the claim and recovery epoch before the remote Status call.
func inspectHostJob(ctx context.Context, st *store.Store, a adapter.Adapter, job *store.Job, probePreparing bool) (adapter.RunState, int64, string, error) {
	epoch, phase, err := st.HostStatusTarget(ctx, job, time.Now())
	// A held attempt has no launch artifacts until it records intent. A checking claim
	// has none either, and what an earlier attempt left must not be read as its result.
	if err != nil || phase == "checking" || (phase == "preparing" && (!probePreparing || job.WorkspaceHoldID != "")) {
		return adapter.RunState{}, epoch, phase, err
	}
	if phase == "preparing" {
		pre, err := st.GetJobPreconditions(ctx, job.ID)
		if err != nil || pre != nil {
			// The CLI of this claim was never started: missing, without asking the worker.
			return adapter.RunState{State: adapter.StateMissing}, epoch, phase, err
		}
	}
	state, err := a.Status(ctx, job)
	return state, epoch, phase, err
}

func recordHostStatus(ctx context.Context, st *store.Store, job *store.Job, epoch int64, running, unknown bool, logger *log.Logger) {
	if err := st.RecordHostStatus(ctx, job, epoch, running, unknown); err != nil && ctx.Err() == nil &&
		!errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrTokenMismatch) {
		logger.Printf("record host status for job #%d: %v", job.ID, err)
	}
}

func noteHostStatusError(ctx context.Context, st *store.Store, job *store.Job, probe func(string), logger *log.Logger) {
	recordHostStatus(ctx, st, job, 0, false, true, logger)
	if probe != nil {
		probe(job.Host)
	}
}

func (r *Reconciler) checkHostHeartbeat(ctx context.Context) {
	if r.hostHeartbeat.IsZero() {
		return
	}
	now := time.Now().UTC()
	last, err := r.store.GetMeta(ctx, store.MetaKeyHostGateHeartbeat)
	if errors.Is(err, store.ErrNotFound) {
		last = "never"
		if now.Sub(r.hostHeartbeat) <= config.HostGateTTL {
			return
		}
	} else if err != nil {
		r.logger.Printf("host gate read heartbeat: %v", err)
		return
	} else if at, err := time.Parse(time.RFC3339Nano, last); err == nil && now.Sub(at) <= config.HostGateTTL {
		return
	}
	r.reportOnce(ctx, Report{
		DedupKey: "host-gate-heartbeat:" + last, Kind: "host_checker_stale",
		Message: fmt.Sprintf("host checker has no fresh sweep heartbeat (last %s)", last), Timestamp: now,
	})
}
