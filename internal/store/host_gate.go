package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

var ErrHostGateBlocked = errors.New("host gate blocked")
var ErrLaunchUnconfirmed = errors.New("launch outcome requires reconciliation")

const MetaKeyHostGateHeartbeat = "host_gate_last_sweep"

type HostGateState struct {
	Host           string `json:"host"`
	Generation     int64  `json:"-"`
	PausedAt       int64  `json:"paused_at,omitempty"`
	ObservedAt     int64  `json:"observed_at,omitempty"`
	Responded      bool   `json:"responded"`
	Diagnostic     string `json:"diagnostic,omitempty"`
	Successes      int    `json:"consecutive_successes"`
	Failures       int    `json:"consecutive_failures"`
	IncidentAt     int64  `json:"incident_at,omitempty"`
	Unknown        bool   `json:"execution_unknown"`
	Isolated       bool   `json:"isolated"`
	IsolationEpoch int64  `json:"-"`
	BackoffAt      int64  `json:"backoff_at,omitempty"`
	BackoffUntil   int64  `json:"backoff_until,omitempty"`
	Claimed        int    `json:"claimed"`
	Limit          int    `json:"max_claimed"`
	Probed         bool   `json:"probed"`
}

type HostGateJob struct {
	Mode         string `json:"mode"`
	Applied      bool   `json:"applied"`
	Reason       string `json:"reason,omitempty"`
	ObservedAt   int64  `json:"observed_at,omitempty"`
	HeldSince    int64  `json:"held_since,omitempty"`
	NextCheckAt  int64  `json:"next_check_at,omitempty"`
	Isolated     bool   `json:"isolated,omitempty"`
	Unreconciled bool   `json:"unreconciled,omitempty"`
}

func (s *Store) HostGateMode() string {
	if s.config == nil {
		return ""
	}
	return s.config.HostGate.EffectiveMode()
}

func (s *Store) PrepareRetryEnabled() bool {
	return s.config != nil && s.config.HostGate.PrepareRetry
}

func (s *Store) protectLaunch() bool {
	return s.HostGateMode() == "enforce" || s.PrepareRetryEnabled()
}

func (s *Store) initHostGate(ctx context.Context) error {
	if s.config == nil || len(s.config.Hosts) == 0 {
		return nil
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for name, host := range s.config.Hosts {
			data, err := json.Marshal([]any{host.Transport, host.OS, host.SSH, host.ProxyCommand,
				host.KeyFile, host.KnownHostsFile, host.StrictHostKeyChecking})
			if err != nil {
				return err
			}
			connection := fmt.Sprintf("%x", sha256.Sum256(data))
			if _, err := conn.ExecContext(ctx, `INSERT INTO host_gate(host, connection) VALUES (?, ?)
				ON CONFLICT(host) DO UPDATE SET connection=excluded.connection, generation=generation+1,
				observed_at=0, responded=0, successes=0, failures=0, diagnostic='',
				isolation_epoch=isolation_epoch+1 WHERE connection<>excluded.connection`, name, connection); err != nil {
				return err
			}
		}
		return nil
	})
}

type hostGateReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (s *Store) hostGateStates(ctx context.Context, db hostGateReader) (map[string]HostGateState, error) {
	out := make(map[string]HostGateState)
	if s.config == nil || len(s.config.Hosts) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT host, generation, paused_at, observed_at, responded, diagnostic,
		successes, failures, incident_at, unknown, isolated, isolation_epoch, backoff_at, backoff_until,
		(SELECT COUNT(*) FROM jobs WHERE jobs.host=host_gate.host AND status='claimed') FROM host_gate`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h HostGateState
		if err := rows.Scan(&h.Host, &h.Generation, &h.PausedAt, &h.ObservedAt, &h.Responded, &h.Diagnostic,
			&h.Successes, &h.Failures, &h.IncidentAt, &h.Unknown, &h.Isolated, &h.IsolationEpoch,
			&h.BackoffAt, &h.BackoffUntil, &h.Claimed); err != nil {
			return nil, err
		}
		if host, ok := s.config.Hosts[h.Host]; ok {
			h.Limit = s.config.HostClaimLimit(h.Host)
			h.Probed = host.HostGateProbes()
			out[h.Host] = h
		}
	}
	return out, rows.Err()
}

func (s *Store) HostGateStates(ctx context.Context) (map[string]HostGateState, error) {
	return s.hostGateStates(ctx, s.readDB)
}

func (h HostGateState) fresh(now time.Time) bool {
	return h.ObservedAt != 0 && now.Unix()-h.ObservedAt <= int64(config.HostGateTTL/time.Second)
}

func (h HostGateState) recovered(now time.Time) bool {
	return h.fresh(now) && h.Responded && h.Successes >= config.HostGateRecoveryThreshold && now.Unix() >= h.BackoffUntil
}

// prepState is the preparation record of one queued job. A managed worktree job
// (docs/28) is retried, limited and reported whatever host_gate.prepare_retry says.
type prepState struct {
	failures int
	repair   bool
	retryAt  int64
	managed  bool
}

func (s *Store) hostGateReason(h HostGateState, prep prepState, now time.Time, report bool) (string, int64) {
	return hostGateReasonWith(h, prep, now, report, s.HostGateMode(), s.PrepareRetryEnabled())
}

func hostGateReasonWith(h HostGateState, prep prepState, now time.Time, report bool, hostGateMode string, prepareRetry bool) (string, int64) {
	if reason, at := prepareGateReasonWith(h, prep, now, prepareRetry); reason != "" {
		return reason, at
	}
	if h.Host == "" || (!report && hostGateMode != "enforce") {
		return "", 0
	}
	switch {
	case h.PausedAt != 0:
		return "paused", h.PausedAt
	}
	if reason, at := hostReachabilityReason(h, now); reason != "" {
		return reason, at
	}
	if h.Claimed >= h.Limit {
		return "host_capacity", 0
	}
	return "", 0
}

func prepareGateReasonWith(h HostGateState, prep prepState, now time.Time, prepareRetry bool) (string, int64) {
	if prepareRetry || prep.managed {
		switch {
		case prep.repair || prep.failures >= config.HostGatePrepareLimit:
			return "prepare_review", 0
		case prepareRetry && h.BackoffUntil > now.Unix():
			return "prepare_backoff", h.BackoffAt
		case prep.managed && prep.retryAt > now.Unix():
			return "prepare_backoff", 0
		}
	}
	return "", 0
}

func hostReachabilityReason(h HostGateState, now time.Time) (string, int64) {
	switch {
	case h.Probed && !h.fresh(now):
		if h.ObservedAt == 0 {
			return "observation_stale", 0
		}
		return "observation_stale", h.ObservedAt + int64(config.HostGateTTL/time.Second)
	case h.Probed && !h.Responded:
		return "unreachable", h.IncidentAt
	case h.Isolated && h.recovered(now):
		return "reconciling", h.IncidentAt
	case h.Probed && !h.recovered(now):
		return "recovering", h.IncidentAt
	case h.Isolated:
		return "reconciling", h.IncidentAt
	default:
		return "", 0
	}
}

// ObserveHost applies one probe result if its pause/connection generation is current.
// At most one probe per host is in flight in the checker.
func (s *Store) ObserveHost(ctx context.Context, host string, generation int64, now time.Time, responded bool, diagnostic string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		at := now.Unix()
		_, err := conn.ExecContext(ctx, `UPDATE host_gate SET observed_at=?, responded=?, diagnostic=?,
			successes=CASE WHEN ? AND ? >= backoff_until AND observed_at >= ? THEN min(successes+1, ?)
				WHEN ? AND ? >= backoff_until THEN 1 ELSE 0 END,
			failures=CASE WHEN ? THEN 0 WHEN observed_at < ? THEN 1 ELSE min(failures+1, ?) END,
			incident_at=CASE WHEN NOT ? AND incident_at=0 THEN ? ELSE incident_at END,
			isolation_epoch=isolation_epoch+CASE WHEN NOT ? AND (isolated OR (observed_at>=? AND failures+1>=?)) THEN 1 ELSE 0 END,
			isolated=isolated OR (NOT ? AND observed_at>=? AND failures+1>=?)
			WHERE host=? AND generation=? AND paused_at=0`,
			at, responded, diagnostic, responded, at, at-int64(config.HostGateTTL/time.Second),
			config.HostGateRecoveryThreshold, responded, at, responded, now.Add(-config.HostGateTTL).Unix(), config.HostGateFailureThreshold,
			responded, at, responded, now.Add(-config.HostGateTTL).Unix(), config.HostGateFailureThreshold,
			responded, now.Add(-config.HostGateTTL).Unix(), config.HostGateFailureThreshold,
			host, generation)
		if err != nil {
			return err
		}
		return s.releaseHostIsolation(ctx, conn, host, now)
	})
}

func (s *Store) releaseHostIsolation(ctx context.Context, conn *sql.Conn, host string, now time.Time) error {
	_, err := conn.ExecContext(ctx, `UPDATE host_gate SET isolated=0, incident_at=0, unknown=0
		WHERE host=? AND paused_at=0 AND responded AND successes>=? AND observed_at>=? AND backoff_until<=?
		AND NOT EXISTS (
			SELECT 1 FROM jobs j LEFT JOIN host_gate_attempts a ON a.job_id=j.id AND a.token=j.claimed_by
			WHERE j.host=host_gate.host AND j.status='claimed'
			AND (coalesce(a.unknown,0) OR (host_gate.isolated AND coalesce(a.reconciled_epoch,0)<>host_gate.isolation_epoch))
		)`, host, config.HostGateRecoveryThreshold, now.Add(-config.HostGateTTL).Unix(), now.Unix())
	return err
}

func (s *Store) PauseHost(ctx context.Context, host string, pause bool) error {
	if s.config == nil {
		return ErrNotFound
	}
	if _, ok := s.config.Hosts[host]; !ok {
		return ErrNotFound
	}
	var at int64
	if pause {
		at = time.Now().Unix()
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE host_gate SET paused_at=?, generation=generation+1,
			observed_at=0, responded=0, successes=0, failures=0, diagnostic=''
			WHERE host=? AND (paused_at<>0)<>?`, at, host, pause)
		return err
	})
}

func (s *Store) hostGateClaimed(ctx context.Context, conn queryRower, hosts map[string]HostGateState) (int, error) {
	var n int
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE status='claimed'`).Scan(&n)
	if err == nil && s.HostGateMode() == "enforce" {
		for _, host := range hosts {
			if host.Probed && host.Isolated {
				n -= host.Claimed
			}
		}
	}
	return n, err
}

// DescribeHostGate annotates jobs with current host state, including the projected
// decision in report-only mode. Waiting children have no host hold.
func (s *Store) DescribeHostGate(ctx context.Context, jobs []*Job) (map[int64]*HostGateJob, error) {
	return s.describeHostGate(ctx, s.readDB, jobs)
}

func (s *Store) describeHostGate(ctx context.Context, db hostGateReader, jobs []*Job) (map[int64]*HostGateJob, error) {
	out := make(map[int64]*HostGateJob)
	if len(jobs) == 0 {
		return out, nil
	}
	hosts, err := s.hostGateStates(ctx, db)
	if err != nil || len(hosts) == 0 {
		return out, err
	}
	var keys []any
	for _, job := range jobs {
		if _, ok := hosts[job.Host]; ok && (job.Status == StatusQueued || job.Status == StatusClaimed) {
			keys = append(keys, job.ID, job.ClaimedBy)
		}
	}
	if len(keys) == 0 {
		return out, nil
	}
	type observation struct {
		prep    prepState
		unknown bool
		epoch   int64
	}
	observed := make(map[int64]observation, len(keys)/2)
	rows, err := db.QueryContext(ctx, `
		WITH selected(job_id, token) AS (VALUES `+strings.Repeat("(?,?),", len(keys)/2-1)+`(?,?))
		SELECT j.job_id, coalesce(p.failures,0), coalesce(p.repair,0), coalesce(p.retry_at,0),
			coalesce((SELECT worktree_allocation_id <> '' FROM jobs WHERE id=j.job_id),0),
			coalesce(a.unknown,0), coalesce(a.reconciled_epoch,0)
		FROM selected j LEFT JOIN host_gate_preparations p ON p.job_id=j.job_id
		LEFT JOIN host_gate_attempts a ON a.job_id=j.job_id AND a.token=j.token`, keys...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var state observation
		if err := rows.Scan(&id, &state.prep.failures, &state.prep.repair, &state.prep.retryAt, &state.prep.managed, &state.unknown, &state.epoch); err != nil {
			return nil, err
		}
		observed[id] = state
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	for _, job := range jobs {
		h, ok := hosts[job.Host]
		if !ok || (job.Status != StatusQueued && job.Status != StatusClaimed) {
			continue
		}
		info := &HostGateJob{Mode: s.HostGateMode(), ObservedAt: h.ObservedAt, Isolated: h.Probed && h.Isolated}
		if h.Probed && h.PausedAt == 0 && h.ObservedAt != 0 {
			info.NextCheckAt = max(now.Unix(), h.ObservedAt+int64(config.HostGateProbeInterval/time.Second))
		}
		switch job.Status {
		case StatusQueued:
			state := observed[job.ID]
			info.Reason, info.HeldSince = s.hostGateReason(h, state.prep, now, true)
			applied, _ := s.hostGateReason(h, state.prep, now, false)
			info.Applied = applied != ""
			if info.Reason != "" {
				if info.Reason == "prepare_backoff" {
					info.NextCheckAt = max(h.BackoffUntil, state.prep.retryAt)
				}
				if info.Reason == "prepare_review" || info.Reason == "paused" {
					info.NextCheckAt = 0
				}
				info.HeldSince = max(info.HeldSince, job.UpdatedAt.Unix())
			}
		case StatusClaimed:
			state := observed[job.ID]
			info.Unreconciled = h.unreconciled(state.unknown, state.epoch)
			if info.Unreconciled {
				info.Reason, info.HeldSince = "execution_unknown", h.IncidentAt
				info.Applied = info.Isolated && s.HostGateMode() == "enforce"
			}
		}
		out[job.ID] = info
	}
	return out, nil
}

func (s *Store) HostIncidentJobs(ctx context.Context, h HostGateState, now time.Time) (held, unresolved []int64, err error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT j.id, j.status, coalesce(p.failures,0), coalesce(p.repair,0), coalesce(p.retry_at,0),
			j.worktree_allocation_id <> '', coalesce(a.unknown,0), coalesce(a.reconciled_epoch,0)
		FROM jobs j LEFT JOIN host_gate_preparations p ON p.job_id=j.id
		LEFT JOIN host_gate_attempts a ON a.job_id=j.id AND a.token=j.claimed_by
		WHERE j.host=? AND j.status IN ('queued','claimed') ORDER BY j.id`, h.Host)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, epoch int64
		var status Status
		var prep prepState
		var unknown bool
		if err := rows.Scan(&id, &status, &prep.failures, &prep.repair, &prep.retryAt, &prep.managed, &unknown, &epoch); err != nil {
			return nil, nil, err
		}
		if status == StatusQueued {
			if reason, _ := s.hostGateReason(h, prep, now, true); reason != "" {
				held = append(held, id)
			}
		} else if h.unreconciled(unknown, epoch) {
			unresolved = append(unresolved, id)
		}
	}
	return held, unresolved, rows.Err()
}

// PendingPreparationLimitReports groups unreported preparation limits by host.
func (s *Store) PendingPreparationLimitReports(ctx context.Context) (map[string][]PreparationLimitReport, error) {
	pending := make(map[string][]PreparationLimitReport)
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT j.host, j.id, 'host-gate:prepare-limit:' || j.id || ':' || j.updated_at AS report_key
		FROM jobs j JOIN host_gate_preparations p ON p.job_id=j.id
		WHERE j.status='queued' AND ((? AND p.failures>=?)
			OR (j.worktree_allocation_id<>'' AND (p.failures>=? OR p.repair)))
		AND NOT EXISTS (SELECT 1 FROM reconciler_dedup d WHERE d.dedup_key=report_key)
		ORDER BY j.id`, s.PrepareRetryEnabled(), config.HostGatePrepareLimit, config.HostGatePrepareLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var host string
		var report PreparationLimitReport
		if err := rows.Scan(&host, &report.JobID, &report.Key); err != nil {
			return nil, err
		}
		pending[host] = append(pending[host], report)
	}
	return pending, rows.Err()
}

type PreparationLimitReport struct {
	JobID int64
	Key   string
}

func (h HostGateState) unreconciled(unknown bool, epoch int64) bool {
	return unknown || (h.Probed && ((!h.Responded && h.ObservedAt != 0) || (h.Isolated && epoch != h.IsolationEpoch)))
}

// MarkPreparationLimitsReported records successful delivery of the batch.
func (s *Store) MarkPreparationLimitsReported(ctx context.Context, reports []PreparationLimitReport) error {
	now := formatTime(time.Now().UTC())
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, report := range reports {
			if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO reconciler_dedup
				(dedup_key, first_seen_at, last_reported_at, count) VALUES (?, ?, ?, 1)`,
				report.Key, now, now); err != nil {
				return err
			}
		}
		return nil
	})
}
