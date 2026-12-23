package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

const (
	DefaultPlanHistoryLimit = 200
	MinPlanHistoryLimit     = 1
	MaxPlanHistoryLimit     = 1000
	MaxPlanCandidates       = 20
	MaxPlanAltPools         = 16
	minPlanSampleCount      = 3
)

// PlanResult is the versioned response schema for plan --dry-run (GET/POST /plan/dry-run, CLI, MCP).
type PlanResult struct {
	SchemaVersion int                   `json:"schema_version"`
	ObservedAt    time.Time             `json:"observed_at"`
	Mode          PlanMode              `json:"mode"`
	Assumptions   []string              `json:"assumptions"`
	Facts         PlanFacts             `json:"facts"`
	Reference     PlanReference         `json:"reference"`
	Candidates    []PlanCandidateResult `json:"candidates"`
	Uncertainties []string              `json:"uncertainties"`
}

// PlanMode captures the effective server mode fixed at the start of the request.
type PlanMode struct {
	GateMode          string `json:"gate_mode"`
	SelectorMode      string `json:"selector_mode"`
	PaceMode          string `json:"pace_mode"`
	HostGateMode      string `json:"host_gate_mode"`
	PrepareRetry      bool   `json:"prepare_retry"`
	UsageFormat       string `json:"usage_format"`
	StaleAfterSeconds int64  `json:"stale_after_seconds"`
	AutoRelease       string `json:"auto_release"`
	MaxClaimed        int    `json:"max_claimed"`
	// Set only while the feature is on (docs/29).
	ProjectLimitsMode string `json:"project_limits_mode,omitempty"`
	PriorityMode      string `json:"priority_mode,omitempty"`
}

// PlanFacts contains observed state and deterministic blockers from the single read snapshot.
type PlanFacts struct {
	Snapshot     PlanSnapshot     `json:"snapshot"`
	Counts       PlanCounts       `json:"counts"`
	Pools        []PlanPool       `json:"pools"`
	Items        []PlanItem       `json:"items"`
	Dependencies []PlanDependency `json:"dependencies"`
	ResetWindows []PlanResetWindow `json:"reset_windows"`
}

type PlanSnapshot struct {
	Status      string     `json:"status"`
	GeneratedAt *time.Time `json:"generated_at"`
	MeasuredAt  *time.Time `json:"measured_at"`
	AgeSeconds  *int64     `json:"age_seconds"`
	Stale       bool       `json:"stale"`
	ErrorCode   *string    `json:"error_code"`
}

type PlanCounts struct {
	Waiting int `json:"waiting"`
	Queued  int `json:"queued"`
	Claimed int `json:"claimed"`
	Held    int `json:"held"`
}

type PlanPool struct {
	Pool                string        `json:"pool"`
	Configured          bool          `json:"configured"`
	Unmeasured          bool          `json:"unmeasured"`
	Status              string        `json:"status"`
	Reason              string        `json:"reason"`
	BlockedBy           string        `json:"blocked_by"`
	MeasuredAt          *time.Time    `json:"measured_at"`
	AgeSeconds          *int64        `json:"age_seconds"`
	Stale               bool          `json:"stale"`
	WeeklyRemainingPct  *int          `json:"weekly_remaining_pct"`
	WeeklyResetAt       *time.Time    `json:"weekly_reset_at"`
	WeeklyResetAtApprox bool          `json:"weekly_reset_at_approx"`
	ShortRemainingPct   *int          `json:"short_remaining_pct"`
	ShortResetAt        *time.Time    `json:"short_reset_at"`
	ShortResetAtApprox  bool          `json:"short_reset_at_approx"`
	Cooldown            *PlanCooldown `json:"cooldown"`
	ActiveLoad          int           `json:"active_load"`
	RelatedJobs         PlanCounts    `json:"related_jobs"`
	Pace                *PlanPace     `json:"pace"`
}

type PlanCooldown struct {
	ActiveUntil     time.Time `json:"active_until"`
	TriggeredAt     time.Time `json:"triggered_at"`
	RecoveryPending bool      `json:"recovery_pending"`
}

type PlanPace struct {
	Value         float64 `json:"value"`
	Floored       bool    `json:"floored"`
	WeeklyFloored bool    `json:"weekly_floored"`
	ShortFloored  bool    `json:"short_floored"`
	InBand        bool    `json:"in_band"`
	RankingMode   string  `json:"ranking_mode"`
}

type PlanItem struct {
	Kind         string          `json:"kind"`
	ID           any             `json:"id"`
	State        string          `json:"state"`
	Stage        string          `json:"stage"`
	Pool         string          `json:"pool"`
	AltPools     []string        `json:"alt_pools"`
	ParentID     *int64          `json:"parent_id"`
	Host         string          `json:"host"`
	Blockers     []ExplainReason `json:"blockers"`
	Unknowns     []ExplainReason `json:"unknowns"`
	Observations []ExplainReason `json:"observations"`
}

type PlanDependency struct {
	ChildKind   string `json:"child_kind"`
	ChildID     any    `json:"child_id"`
	ParentID    int64  `json:"parent_id"`
	ParentState string `json:"parent_state"`
}

type PlanResetWindow struct {
	ResetAt          time.Time `json:"reset_at"`
	Approx           bool      `json:"approx"`
	Window           string    `json:"window"`
	Pools            []string  `json:"pools"`
	RelatedJobCount  int       `json:"related_job_count"`
	RelatedHeldCount int       `json:"related_held_count"`
}

type PlanReference struct {
	HistoryLimit     int                  `json:"history_limit"`
	ScannedDoneJobs  int                  `json:"scanned_done_jobs"`
	DurationHistory  []PlanDurationGroup  `json:"duration_history"`
	UsageConsumption PlanUsageConsumption `json:"usage_consumption"`
}

type PlanDurationGroupKey struct {
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Pool   string `json:"pool"`
	Effort string `json:"effort"`
}

type PlanDurationGroup struct {
	GroupKey         PlanDurationGroupKey `json:"group_key"`
	ExecutionSeconds PlanDurationStats    `json:"execution_seconds"`
	QueueWaitSeconds PlanDurationStats    `json:"queue_wait_seconds"`
	Excluded         PlanDurationExcluded `json:"excluded"`
	Note             string               `json:"note"`
}

type PlanDurationStats struct {
	Status      string   `json:"status"`
	SampleCount int      `json:"sample_count"`
	Median      *float64 `json:"median"`
	Min         *float64 `json:"min"`
	P25         *float64 `json:"p25"`
	P75         *float64 `json:"p75"`
	Max         *float64 `json:"max"`
	Sources     []string `json:"sources"`
}

type PlanDurationExcluded struct {
	Requeued         int `json:"requeued"`
	NoEndTimestamp   int `json:"no_end_timestamp"`
	NoQueueStart     int `json:"no_queue_start"`
	MissingClaimedAt int `json:"missing_claimed_at"`
	InvalidInterval  int `json:"invalid_interval"`
}

type PlanUsageConsumption struct {
	Status               string           `json:"status"`
	Reason               string           `json:"reason"`
	OverlapRule          string           `json:"overlap_rule"`
	OverlapExcludedCount int              `json:"overlap_excluded_count"`
	NonComparableCount   int              `json:"non_comparable_count"`
	Groups               []PlanUsageGroup `json:"groups"`
}

type PlanUsageGroup struct {
	GroupKey PlanDurationGroupKey `json:"group_key"`
	Weekly   PlanUsageWindowStats `json:"weekly"`
	Short    PlanUsageWindowStats `json:"short"`
}

type PlanUsageWindowStats struct {
	Status      string   `json:"status"`
	Reason      string   `json:"reason,omitempty"`
	SampleCount int      `json:"sample_count"`
	Median      *float64 `json:"median"`
	Min         *float64 `json:"min"`
	Max         *float64 `json:"max"`
}

type PlanCandidateInput struct {
	Role      string   `json:"role"`
	Weight    string   `json:"weight"`
	Agent     string   `json:"agent"`
	Model     string   `json:"model"`
	Pool      string   `json:"pool"`
	AltPools  []string `json:"alt_pools"`
	Effort    string   `json:"effort"`
	Host      string   `json:"host"`
	ParentID  *int64   `json:"parent_id"`
	SessionID string   `json:"session_id"`
}

type PlanCandidateResult struct {
	Index                        int                    `json:"index"`
	Input                        PlanCandidateInput     `json:"input"`
	Outcome                      string                 `json:"outcome"`
	RejectReason                 string                 `json:"reject_reason"`
	Resolved                     PlanCandidateResolved  `json:"resolved"`
	Selector                     *PlanCandidateSelector `json:"selector"`
	Gate                         *PlanCandidateGate     `json:"gate"`
	GuaranteesImmediateExecution bool                   `json:"guarantees_immediate_execution"`
	Uncertainties                []string               `json:"uncertainties"`
}

type PlanCandidateResolved struct {
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Pool   string `json:"pool"`
	Effort string `json:"effort"`
}

type PlanCandidateSelector struct {
	Mode          string `json:"mode"`
	SelectedAgent string `json:"selected_agent"`
	SelectedModel string `json:"selected_model"`
	SelectedPool  string `json:"selected_pool"`
	Fallback      bool   `json:"fallback"`
	Abstain       bool   `json:"abstain"`
	ShadowPool    string `json:"shadow_pool"`
	PaceDiff      string `json:"pace_diff"`
	Reason        string `json:"reason"`
}

type PlanCandidateGate struct {
	Mode         string                        `json:"mode"`
	Decision     string                        `json:"decision"`
	SelectedPool string                        `json:"selected_pool"`
	BlockedBy    string                        `json:"blocked_by"`
	Bypassed     bool                          `json:"bypassed"`
	MeasuredAt   *time.Time                    `json:"measured_at"`
	Pools        []PlanCandidatePoolEvaluation `json:"pools"`
}

// PlanCandidatePoolEvaluation is the JSON-safe projection of quota.PoolEvaluation for
// plan --dry-run candidates. Unlike raw quota.PoolSnapshot, WeeklyRemainingPercent is
// nullable so absent measurements (WeeklyAbsent) serialize as null rather than 0.
type PlanCandidatePoolEvaluation struct {
	Pool       string                     `json:"pool"`
	Status     string                     `json:"status"`
	BlockedBy  string                     `json:"blocked_by,omitempty"`
	Reason     string                     `json:"reason,omitempty"`
	Detail     string                     `json:"detail,omitempty"`
	PoolError  string                     `json:"pool_error,omitempty"`
	AgeSeconds *int64                     `json:"age_seconds,omitempty"`
	Unmeasured bool                       `json:"unmeasured,omitempty"`
	Cooldown   *PlanCooldown              `json:"cooldown,omitempty"`
	Snapshot   *PlanCandidatePoolSnapshot `json:"snapshot,omitempty"`
}

// PlanCandidatePoolSnapshot projects quota.PoolSnapshot with nullable remaining percentages.
type PlanCandidatePoolSnapshot struct {
	Status                 string     `json:"status,omitempty"`
	Error                  string     `json:"error,omitempty"`
	WeeklyRemainingPercent *int       `json:"weekly_remaining_percent"`
	WeeklyResetAt          *time.Time `json:"weekly_reset_at"`
	WeeklyResetAtApprox    bool       `json:"weekly_reset_at_approx,omitempty"`
	ShortApplicable        *bool      `json:"short_applicable,omitempty"`
	ShortRemainingPercent  *int       `json:"short_remaining_percent"`
	ShortResetAt           *time.Time `json:"short_reset_at"`
	ShortResetAtApprox     bool       `json:"short_reset_at_approx,omitempty"`
	ShortWindow            string     `json:"short_window,omitempty"`
	MeasuredAt             *time.Time `json:"measured_at,omitempty"`
	ServiceStale           bool       `json:"service_stale,omitempty"`
}

// ProjectCandidatePoolEvaluations converts quota.PoolEvaluation values into JSON-safe
// plan candidate pool evaluations where absent weekly values become null.
func ProjectCandidatePoolEvaluations(evals []quota.PoolEvaluation) []PlanCandidatePoolEvaluation {
	out := make([]PlanCandidatePoolEvaluation, 0, len(evals))
	for _, ev := range evals {
		pe := PlanCandidatePoolEvaluation{
			Pool:       ev.Pool,
			Status:     string(ev.Status),
			BlockedBy:  ev.BlockedBy,
			Reason:     ev.Reason,
			Detail:     ev.Detail,
			PoolError:  quota.SanitizeCollectorError(ev.PoolError),
			AgeSeconds: ev.AgeSeconds,
			Unmeasured: ev.Unmeasured,
		}
		if ev.Reason == quota.ReasonCollectorError && pe.Detail != "" {
			pe.Detail = quota.SanitizeCollectorError(pe.Detail)
		}
		if ev.Cooldown != nil {
			pe.Cooldown = &PlanCooldown{
				ActiveUntil: ev.Cooldown.ActiveUntil.UTC(),
				TriggeredAt: ev.Cooldown.TriggeredAt.UTC(),
			}
		}
		if ev.Snapshot != nil {
			ps := &PlanCandidatePoolSnapshot{
				Status:              ev.Snapshot.Status,
				Error:               quota.SanitizeCollectorError(ev.Snapshot.Error),
				WeeklyResetAtApprox: ev.Snapshot.WeeklyResetAtApprox,
				ShortApplicable:     ev.Snapshot.ShortApplicable,
				ShortResetAtApprox:  ev.Snapshot.ShortResetAtApprox,
				ShortWindow:         ev.Snapshot.ShortWindow,
				ServiceStale:        ev.Snapshot.ServiceStale,
			}
			if !ev.Snapshot.WeeklyAbsent {
				w := ev.Snapshot.WeeklyRemainingPercent
				ps.WeeklyRemainingPercent = &w
			}
			if ev.Snapshot.WeeklyResetAt != nil {
				t := ev.Snapshot.WeeklyResetAt.UTC()
				ps.WeeklyResetAt = &t
			}
			if ev.Snapshot.ShortRemainingPercent != nil {
				sh := *ev.Snapshot.ShortRemainingPercent
				ps.ShortRemainingPercent = &sh
			}
			if ev.Snapshot.ShortResetAt != nil {
				t := ev.Snapshot.ShortResetAt.UTC()
				ps.ShortResetAt = &t
			}
			if !ev.Snapshot.MeasuredAt.IsZero() {
				t := ev.Snapshot.MeasuredAt.UTC()
				ps.MeasuredAt = &t
			}
			pe.Snapshot = ps
		}
		out = append(out, pe)
	}
	return out
}

// PlanReadOptions configures a single read-only snapshot for plan --dry-run.
type PlanReadOptions struct {
	ObservedAt  time.Time
	Quota       quota.EvalOptions
	Snapshot    *quota.Snapshot
	SnapshotErr error
	GateMode    string
	AutoRelease string
	MaxClaimed  int
	Pace        config.PaceConfig
}

// PlanReader exposes read-only methods bound to a single SQLite read-only transaction (planTx).
// It never opens additional connections or transactions, and never writes to the database.
type PlanReader struct {
	store        *Store
	ctx          context.Context
	tx           *sql.Tx
	observedAt   time.Time
	hostGateMode string
	prepareRetry bool
	opts         PlanReadOptions
}

// WithPlanRead runs fn inside a single read-only transaction with fixed observedAt and host-gate modes.
func (s *Store) WithPlanRead(ctx context.Context, opts PlanReadOptions, fn func(r *PlanReader) error) error {
	observedAt := opts.ObservedAt.UTC()
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	opts.ObservedAt = observedAt
	opts.Quota.Now = observedAt

	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Pin the SQLite WAL read snapshot immediately so every query in fn observes the same state.
	var snapPin int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master LIMIT 1`).Scan(&snapPin); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	r := &PlanReader{
		store:        s,
		ctx:          ctx,
		tx:           tx,
		observedAt:   observedAt,
		hostGateMode: s.HostGateMode(),
		prepareRetry: s.PrepareRetryEnabled(),
		opts:         opts,
	}
	if err := fn(r); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *PlanReader) ObservedAt() time.Time   { return r.observedAt }
func (r *PlanReader) HostGateMode() string    { return r.hostGateMode }
func (r *PlanReader) PrepareRetryEnabled() bool { return r.prepareRetry }

// SchedulingModes returns the project limit and priority modes, "" for a feature that is off.
func (r *PlanReader) SchedulingModes() (limits, priority string) {
	on := func(mode string) string {
		if mode == config.SchedulingOff {
			return ""
		}
		return mode
	}
	return on(r.store.ProjectLimitsMode()), on(r.store.PriorityMode())
}

// Cooldowns reads persisted active cooldowns strictly from planTx without calling
// Store.ReadCooldowns, Store.LoadCooldowns, or Store.RecoverCooldowns.
func (r *PlanReader) Cooldowns(evalOpts *quota.EvalOptions) error {
	return r.store.readCooldowns(r.ctx, r.tx, evalOpts)
}

// ActivePoolLoads computes active pool loads strictly from planTx using the fixed observedAt and modes.
func (r *PlanReader) ActivePoolLoads(excludeJobID int64) (map[string]int, error) {
	return r.store.activePoolLoadsTx(r.ctx, r.tx, r.observedAt, r.hostGateMode, r.prepareRetry, excludeJobID)
}

// Parent reads a parent job by ID strictly from planTx. Missing parents return (nil, nil).
func (r *PlanReader) Parent(id int64) (*Job, error) {
	job, err := queryJobByID(r.ctx, r.tx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return job, err
}

func (r *PlanReader) explainReader() explainRead {
	eOpts := ExplainOptions{
		Quota:         r.opts.Quota,
		Snapshot:      r.opts.Snapshot,
		SnapshotError: r.opts.SnapshotErr,
		GateMode:      r.opts.GateMode,
		AutoRelease:   r.opts.AutoRelease,
		MaxClaimed:    r.opts.MaxClaimed,
	}
	eOpts.Quota.Now = r.observedAt
	eOpts.Quota.PreserveCooldown = true
	return explainRead{
		Store:        r.store,
		ctx:          r.ctx,
		tx:           r.tx,
		opts:         eOpts,
		now:          r.observedAt,
		hostGateMode: r.hostGateMode,
		prepareRetry: r.prepareRetry,
	}
}

func addUnique(dst []string, val string) []string {
	for _, existing := range dst {
		if existing == val {
			return dst
		}
	}
	return append(dst, val)
}

// BuildFacts builds facts and top-level uncertainties strictly from planTx.
func (r *PlanReader) BuildFacts(cooldowns map[string]quota.CooldownState, activeLoads map[string]int) (PlanFacts, []string, error) {
	uncertainties := []string{}
	facts := PlanFacts{
		Pools:        []PlanPool{},
		Items:        []PlanItem{},
		Dependencies: []PlanDependency{},
		ResetWindows: []PlanResetWindow{},
	}

	// 1. Snapshot summary
	snap := r.opts.Snapshot
	staleAfter := r.opts.Quota.StaleAfter
	if staleAfter <= 0 {
		staleAfter = config.DefaultQuotaStaleAfter
	}
	if r.opts.SnapshotErr != nil || snap == nil {
		code := quota.ParseErrorCode(r.opts.SnapshotErr)
		if code == "" {
			code = "snapshot_missing"
		}
		facts.Snapshot = PlanSnapshot{
			Status:    "error",
			Stale:     true,
			ErrorCode: &code,
		}
		uncertainties = addUnique(uncertainties, "snapshot_unavailable")
	} else {
		var genAt, measAt *time.Time
		var ageSec *int64
		stale := false
		if !snap.GeneratedAt.IsZero() {
			t := snap.GeneratedAt.UTC()
			genAt = &t
		}
		if !snap.MeasuredAt.IsZero() {
			t := snap.MeasuredAt.UTC()
			measAt = &t
			age := int64(r.observedAt.Sub(t).Seconds())
			if age < 0 {
				age = 0
			}
			ageSec = &age
			if r.observedAt.Sub(t) > staleAfter {
				stale = true
				uncertainties = addUnique(uncertainties, "snapshot_stale")
			}
		}
		facts.Snapshot = PlanSnapshot{
			Status:      "ok",
			GeneratedAt: genAt,
			MeasuredAt:  measAt,
			AgeSeconds:  ageSec,
			Stale:       stale,
			ErrorCode:   nil,
		}
	}

	// 2. Load held_jobs (status='held', id ASC) and jobs (waiting, queued, claimed; status order then id ASC)
	heldRows, err := r.tx.QueryContext(r.ctx, `SELECT `+heldJobColumns+` FROM held_jobs WHERE status = 'held' ORDER BY id ASC`)
	if err != nil {
		return facts, uncertainties, err
	}
	var heldJobs []*HeldJob
	for heldRows.Next() {
		h, err := scanHeldJob(heldRows)
		if err != nil {
			heldRows.Close()
			return facts, uncertainties, err
		}
		heldJobs = append(heldJobs, h)
	}
	if err := heldRows.Err(); err != nil {
		heldRows.Close()
		return facts, uncertainties, err
	}
	heldRows.Close()

	jobRows, err := r.tx.QueryContext(r.ctx, `SELECT `+jobColumns+` FROM jobs WHERE status IN ('waiting', 'queued', 'claimed') ORDER BY CASE status WHEN 'waiting' THEN 0 WHEN 'queued' THEN 1 WHEN 'claimed' THEN 2 ELSE 3 END, id ASC`)
	if err != nil {
		return facts, uncertainties, err
	}
	var activeJobs []*Job
	for jobRows.Next() {
		j, err := scanJob(jobRows)
		if err != nil {
			jobRows.Close()
			return facts, uncertainties, err
		}
		activeJobs = append(activeJobs, j)
	}
	if err := jobRows.Err(); err != nil {
		jobRows.Close()
		return facts, uncertainties, err
	}
	jobRows.Close()

	er := r.explainReader()

	poolSet := make(map[string]struct{})
	for name := range r.opts.Quota.Pools {
		if name != "" {
			poolSet[name] = struct{}{}
		}
	}
	if snap != nil {
		for name := range snap.Pools {
			if name != "" {
				poolSet[name] = struct{}{}
			}
		}
	}
	for name := range cooldowns {
		if name != "" {
			poolSet[name] = struct{}{}
		}
	}

	relatedByPool := make(map[string]*PlanCounts)
	getRelated := func(pool string) *PlanCounts {
		c, ok := relatedByPool[pool]
		if !ok {
			c = &PlanCounts{}
			relatedByPool[pool] = c
		}
		return c
	}

	parentStateCache := make(map[int64]string)
	lookupParentState := func(pid int64) (string, error) {
		if st, ok := parentStateCache[pid]; ok {
			return st, nil
		}
		var stStr string
		err := r.tx.QueryRowContext(r.ctx, `SELECT status FROM jobs WHERE id = ?`, pid).Scan(&stStr)
		if errors.Is(err, sql.ErrNoRows) {
			parentStateCache[pid] = "unknown"
			return "unknown", nil
		}
		if err != nil {
			return "", err
		}
		st := safeJobState(Status(stStr))
		parentStateCache[pid] = st
		return st, nil
	}

	type itemPools struct {
		isHeld bool
		pools  []string
	}
	var allItemPools []itemPools

	for _, h := range heldJobs {
		facts.Counts.Held++
		var subj ExplainSubject
		if err := er.heldNoHistory(&subj, h); err != nil {
			return facts, uncertainties, err
		}
		alts := h.AltPools
		if alts == nil {
			alts = []string{}
		}
		facts.Items = append(facts.Items, PlanItem{
			Kind:         "held",
			ID:           h.ID,
			State:        subj.Target.State,
			Stage:        subj.Target.Stage,
			Pool:         h.Pool,
			AltPools:     alts,
			ParentID:     h.Payload.ParentID,
			Host:         h.Payload.Host,
			Blockers:     subj.Blockers,
			Unknowns:     subj.Unknowns,
			Observations: subj.Observations,
		})
		if h.Payload.ParentID != nil {
			pst, err := lookupParentState(*h.Payload.ParentID)
			if err != nil {
				return facts, uncertainties, err
			}
			facts.Dependencies = append(facts.Dependencies, PlanDependency{
				ChildKind:   "held",
				ChildID:     h.ID,
				ParentID:    *h.Payload.ParentID,
				ParentState: pst,
			})
		}
		pUnion := unionNonEmpty(h.Pool, h.AltPools)
		for _, p := range pUnion {
			poolSet[p] = struct{}{}
			getRelated(p).Held++
		}
		if len(pUnion) > 0 {
			allItemPools = append(allItemPools, itemPools{isHeld: true, pools: pUnion})
		}
	}

	for _, j := range activeJobs {
		switch j.Status {
		case StatusWaiting:
			facts.Counts.Waiting++
		case StatusQueued:
			facts.Counts.Queued++
		case StatusClaimed:
			facts.Counts.Claimed++
		}
		var subj ExplainSubject
		if err := er.jobNoHistory(&subj, j); err != nil {
			return facts, uncertainties, err
		}
		resolvedPool := r.store.cooldownPool(j.Pool, j.Agent, j.Model)
		alts := j.AltPools
		if alts == nil {
			alts = []string{}
		}
		facts.Items = append(facts.Items, PlanItem{
			Kind:         "job",
			ID:           j.ID,
			State:        subj.Target.State,
			Stage:        subj.Target.Stage,
			Pool:         resolvedPool,
			AltPools:     alts,
			ParentID:     j.ParentID,
			Host:         j.Host,
			Blockers:     subj.Blockers,
			Unknowns:     subj.Unknowns,
			Observations: subj.Observations,
		})
		if j.ParentID != nil {
			pst, err := lookupParentState(*j.ParentID)
			if err != nil {
				return facts, uncertainties, err
			}
			facts.Dependencies = append(facts.Dependencies, PlanDependency{
				ChildKind:   "job",
				ChildID:     j.ID,
				ParentID:    *j.ParentID,
				ParentState: pst,
			})
		}
		pUnion := unionNonEmpty(resolvedPool, j.AltPools)
		for _, p := range pUnion {
			poolSet[p] = struct{}{}
			rc := getRelated(p)
			switch j.Status {
			case StatusWaiting:
				rc.Waiting++
			case StatusQueued:
				rc.Queued++
			case StatusClaimed:
				rc.Claimed++
			}
		}
		if len(pUnion) > 0 {
			allItemPools = append(allItemPools, itemPools{isHeld: false, pools: pUnion})
		}
	}

	// 3. Pools (PreserveCooldown: true for facts, with recovery_pending indicator)
	poolNames := make([]string, 0, len(poolSet))
	for name := range poolSet {
		poolNames = append(poolNames, name)
	}
	sort.Strings(poolNames)

	evalOptsFacts := r.opts.Quota
	evalOptsFacts.Now = r.observedAt
	evalOptsFacts.Cooldowns = cooldowns
	evalOptsFacts.PreserveCooldown = true

	evalOptsRec := evalOptsFacts
	evalOptsRec.Cooldowns = nil

	var poolEvals []quota.PoolEvaluation
	for _, name := range poolNames {
		ev := quota.EvaluatePool(name, snap, evalOptsFacts)
		poolEvals = append(poolEvals, ev)
		_, configured := r.opts.Quota.Pools[name]
		pp := PlanPool{
			Pool:       name,
			Configured: configured,
			Unmeasured: ev.Unmeasured,
			Status:     string(ev.Status),
			Reason:     ev.Reason,
			BlockedBy:  ev.BlockedBy,
			AgeSeconds: ev.AgeSeconds,
			ActiveLoad: activeLoads[name],
		}
		if rc, ok := relatedByPool[name]; ok {
			pp.RelatedJobs = *rc
		}
		if ev.Reason == quota.ReasonStale {
			pp.Stale = true
			uncertainties = addUnique(uncertainties, "pool_stale")
		}
		if ev.Snapshot != nil {
			if !ev.Snapshot.MeasuredAt.IsZero() {
				t := ev.Snapshot.MeasuredAt.UTC()
				pp.MeasuredAt = &t
			}
			if !ev.Snapshot.WeeklyAbsent {
				w := ev.Snapshot.WeeklyRemainingPercent
				pp.WeeklyRemainingPct = &w
			}
			if ev.Snapshot.WeeklyResetAt != nil {
				t := ev.Snapshot.WeeklyResetAt.UTC()
				pp.WeeklyResetAt = &t
			}
			pp.WeeklyResetAtApprox = ev.Snapshot.WeeklyResetAtApprox
			if ev.Snapshot.ShortRemainingPercent != nil {
				sh := *ev.Snapshot.ShortRemainingPercent
				pp.ShortRemainingPct = &sh
			}
			if ev.Snapshot.ShortResetAt != nil {
				t := ev.Snapshot.ShortResetAt.UTC()
				pp.ShortResetAt = &t
			}
			pp.ShortResetAtApprox = ev.Snapshot.ShortResetAtApprox
		}
		if c, ok := cooldowns[name]; ok && c.Active(r.observedAt) {
			recPending := false
			if snap != nil && r.opts.SnapshotErr == nil {
				recEv := quota.EvaluatePool(c.Pool, snap, evalOptsRec)
				if quota.SnapshotRecovered(recEv, snap, c) {
					recPending = true
					uncertainties = addUnique(uncertainties, "cooldown_recovery_pending")
				}
			}
			pp.Cooldown = &PlanCooldown{
				ActiveUntil:     c.ActiveUntil.UTC(),
				TriggeredAt:     c.TriggeredAt.UTC(),
				RecoveryPending: recPending,
			}
		}
		facts.Pools = append(facts.Pools, pp)
	}

	// Populate pace per pool when pace shadow is enabled and snapshot is valid
	if r.opts.Pace.ShadowEnabled() && snap != nil && r.opts.SnapshotErr == nil && len(poolEvals) > 0 {
		ranking := quota.RankHealthy(poolEvals, evalOptsFacts, r.opts.Pace, activeLoads)
		for i := range facts.Pools {
			for _, ps := range ranking.Candidates {
				if ps.Pool == facts.Pools[i].Pool {
					facts.Pools[i].Pace = &PlanPace{
						Value:         ps.Pace,
						Floored:       ps.Floored,
						WeeklyFloored: ps.WeeklyFloored,
						ShortFloored:  ps.ShortFloored,
						InBand:        ps.InBand,
						RankingMode:   ranking.Mode,
					}
					break
				}
			}
		}
	}

	// 4. Reset windows grouped by (reset_at, approx, window)
	type rwKey struct {
		resetAt time.Time
		approx  bool
		window  string
	}
	rwPools := make(map[rwKey]map[string]struct{})
	addRW := func(t *time.Time, approx bool, window, pool string) {
		if t == nil || t.IsZero() {
			return
		}
		k := rwKey{resetAt: t.UTC(), approx: approx, window: window}
		ps, ok := rwPools[k]
		if !ok {
			ps = make(map[string]struct{})
			rwPools[k] = ps
		}
		ps[pool] = struct{}{}
	}
	for _, pp := range facts.Pools {
		addRW(pp.WeeklyResetAt, pp.WeeklyResetAtApprox, "weekly", pp.Pool)
		addRW(pp.ShortResetAt, pp.ShortResetAtApprox, "short", pp.Pool)
	}

	rwKeys := make([]rwKey, 0, len(rwPools))
	for k := range rwPools {
		rwKeys = append(rwKeys, k)
	}
	sort.Slice(rwKeys, func(i, j int) bool {
		if !rwKeys[i].resetAt.Equal(rwKeys[j].resetAt) {
			return rwKeys[i].resetAt.Before(rwKeys[j].resetAt)
		}
		if rwKeys[i].approx != rwKeys[j].approx {
			return !rwKeys[i].approx && rwKeys[j].approx
		}
		return rwKeys[i].window < rwKeys[j].window
	})

	for _, k := range rwKeys {
		ps := rwPools[k]
		pList := make([]string, 0, len(ps))
		for p := range ps {
			pList = append(pList, p)
		}
		sort.Strings(pList)
		relJobs, relHeld := 0, 0
		for _, ip := range allItemPools {
			matched := false
			for _, p := range ip.pools {
				if _, ok := ps[p]; ok {
					matched = true
					break
				}
			}
			if matched {
				if ip.isHeld {
					relHeld++
				} else {
					relJobs++
				}
			}
		}
		facts.ResetWindows = append(facts.ResetWindows, PlanResetWindow{
			ResetAt:          k.resetAt,
			Approx:           k.approx,
			Window:           k.window,
			Pools:            pList,
			RelatedJobCount:  relJobs,
			RelatedHeldCount: relHeld,
		})
	}

	sort.Strings(uncertainties)
	return facts, uncertainties, nil
}

func unionNonEmpty(primary string, alts []string) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	add(primary)
	for _, a := range alts {
		add(a)
	}
	return out
}

// BuildReference computes historical execution/queue duration stats and #108 usage consumption
// strictly from planTx.
func (r *PlanReader) BuildReference(historyLimit int) (PlanReference, error) {
	if historyLimit <= 0 {
		historyLimit = DefaultPlanHistoryLimit
	}
	ref := PlanReference{
		HistoryLimit:    historyLimit,
		DurationHistory: []PlanDurationGroup{},
		UsageConsumption: PlanUsageConsumption{
			Status:      "unmeasurable",
			Reason:      "no_usage_measurements",
			OverlapRule: "conservative_wide_interval_same_pool",
			Groups:      []PlanUsageGroup{},
		},
	}

	rows, err := r.tx.QueryContext(r.ctx, `SELECT `+jobColumns+` FROM jobs WHERE status = 'done' ORDER BY id DESC LIMIT ?`, historyLimit)
	if err != nil {
		return ref, err
	}
	var doneJobs []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return ref, err
		}
		doneJobs = append(doneJobs, j)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ref, err
	}
	rows.Close()

	ref.ScannedDoneJobs = len(doneJobs)
	if len(doneJobs) == 0 {
		return ref, nil
	}

	// Load signal_outbox requeue flags and earliest queued timestamp per done job in one pass.
	requeued := make(map[int64]bool)
	type queueStart struct {
		at  time.Time
		src string
	}
	queueStarts := make(map[int64]queueStart)

	for _, j := range doneJobs {
		var hasRequeue int
		if err := r.tx.QueryRowContext(r.ctx,
			`SELECT EXISTS(SELECT 1 FROM signal_outbox WHERE job_id = ? AND src IN ('requeue', 'rate_limit_requeue', 'reset'))`,
			j.ID,
		).Scan(&hasRequeue); err != nil {
			return ref, err
		}
		if hasRequeue != 0 {
			requeued[j.ID] = true
		}

		var src, createdAt string
		err := r.tx.QueryRowContext(r.ctx,
			`SELECT src, created_at FROM signal_outbox WHERE job_id = ? AND event = 'queued' AND src IN ('create', 'promote') ORDER BY id ASC LIMIT 1`,
			j.ID,
		).Scan(&src, &createdAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ref, err
		}
		if err == nil {
			t, err := parseTime(createdAt)
			if err != nil {
				return ref, err
			}
			source := "signal_outbox_create"
			if src == "promote" {
				source = "signal_outbox_promote"
			}
			queueStarts[j.ID] = queueStart{at: t, src: source}
		}
	}

	type durAccum struct {
		key      PlanDurationGroupKey
		execVals []float64
		execSrc  map[string]struct{}
		waitVals []float64
		waitSrc  map[string]struct{}
		excluded PlanDurationExcluded
	}
	groups := make(map[PlanDurationGroupKey]*durAccum)
	getGroup := func(j *Job) *durAccum {
		k := PlanDurationGroupKey{
			Agent:  j.Agent,
			Model:  j.Model,
			Pool:   r.store.cooldownPool(j.Pool, j.Agent, j.Model),
			Effort: j.Effort,
		}
		g, ok := groups[k]
		if !ok {
			g = &durAccum{
				key:     k,
				execSrc: make(map[string]struct{}),
				waitSrc: make(map[string]struct{}),
			}
			groups[k] = g
		}
		return g
	}

	for _, j := range doneJobs {
		g := getGroup(j)
		if j.Attempts != 1 || requeued[j.ID] {
			g.excluded.Requeued++
			continue
		}
		if j.ClaimedAt == nil || j.ClaimedAt.IsZero() {
			g.excluded.MissingClaimedAt++
			continue
		}
		claimedAt := j.ClaimedAt.UTC()

		// Execution duration: completed_at first, else valid usage_end.MeasuredAt, never updated_at.
		var endAt time.Time
		var endSrc string
		switch {
		case j.CompletedAt != nil && !j.CompletedAt.IsZero():
			endAt = j.CompletedAt.UTC()
			endSrc = "completed_at"
		case j.UsageEnd != nil && j.UsageEnd.Status == "ok" && !j.UsageEnd.MeasuredAt.IsZero() &&
			(j.UsageEnd.ClaimNonce == "" || j.UsageEnd.ClaimNonce == ClaimNonce(j.ClaimedBy)):
			endAt = j.UsageEnd.MeasuredAt.UTC()
			endSrc = "usage_end"
		default:
			g.excluded.NoEndTimestamp++
		}
		if endSrc != "" {
			if endAt.Before(claimedAt) {
				g.excluded.InvalidInterval++
			} else {
				g.execVals = append(g.execVals, endAt.Sub(claimedAt).Seconds())
				g.execSrc[endSrc] = struct{}{}
			}
		}

		// Queue wait duration: earliest signal_outbox event='queued' AND src IN ('create','promote')
		qs, ok := queueStarts[j.ID]
		if !ok {
			g.excluded.NoQueueStart++
		} else if claimedAt.Before(qs.at.UTC()) {
			g.excluded.InvalidInterval++
		} else {
			g.waitVals = append(g.waitVals, claimedAt.Sub(qs.at.UTC()).Seconds())
			g.waitSrc[qs.src] = struct{}{}
		}
	}

	keys := make([]PlanDurationGroupKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Agent != keys[j].Agent {
			return keys[i].Agent < keys[j].Agent
		}
		if keys[i].Model != keys[j].Model {
			return keys[i].Model < keys[j].Model
		}
		if keys[i].Pool != keys[j].Pool {
			return keys[i].Pool < keys[j].Pool
		}
		return keys[i].Effort < keys[j].Effort
	})

	for _, k := range keys {
		g := groups[k]
		ref.DurationHistory = append(ref.DurationHistory, PlanDurationGroup{
			GroupKey:         k,
			ExecutionSeconds: computeDurationStats(g.execVals, g.execSrc),
			QueueWaitSeconds: computeDurationStats(g.waitVals, g.waitSrc),
			Excluded:         g.excluded,
			Note:             "historical reference only; not a completion time forecast",
		})
	}

	// #108 usage consumption reference with conservative wide-interval overlap check
	usage, err := r.buildUsageConsumption(doneJobs)
	if err != nil {
		return ref, err
	}
	ref.UsageConsumption = usage
	return ref, nil
}

func (r *PlanReader) buildUsageConsumption(doneJobs []*Job) (PlanUsageConsumption, error) {
	out := PlanUsageConsumption{
		Status:      "unmeasurable",
		Reason:      "no_usage_measurements",
		OverlapRule: "conservative_wide_interval_same_pool",
		Groups:      []PlanUsageGroup{},
	}

	type candidate struct {
		job   *Job
		pool  string
		start time.Time
		end   time.Time
		delta *UsageDelta
	}
	var withBoth []*Job
	for _, j := range doneJobs {
		if j.UsageStart != nil && j.UsageEnd != nil {
			withBoth = append(withBoth, j)
		}
	}
	if len(withBoth) == 0 {
		return out, nil
	}

	var candidates []candidate
	var minStart time.Time
	for _, j := range withBoth {
		delta := ComputeUsageDelta(j.UsageStart, j.UsageEnd)
		if delta == nil || delta.Reason != "" {
			out.NonComparableCount++
			continue
		}
		s := minNonZeroTime(j.ClaimedAt, ptrTime(j.UsageStart.MeasuredAt))
		var endSource *time.Time
		if j.CompletedAt != nil && !j.CompletedAt.IsZero() {
			endSource = j.CompletedAt
		} else if !j.UsageEnd.MeasuredAt.IsZero() {
			t := j.UsageEnd.MeasuredAt
			endSource = &t
		}
		e := maxNonZeroTime(endSource, ptrTime(j.UsageEnd.MeasuredAt))
		if s.IsZero() || e.IsZero() {
			out.NonComparableCount++
			continue
		}
		if minStart.IsZero() || s.Before(minStart) {
			minStart = s
		}
		candidates = append(candidates, candidate{
			job:   j,
			pool:  j.UsageStart.Pool,
			start: s,
			end:   e,
			delta: delta,
		})
	}
	if len(candidates) == 0 {
		out.Reason = "all_non_comparable"
		return out, nil
	}

	// Load potentially overlapping jobs on planTx that could overlap with [minStart, ...].
	type interval struct {
		id    int64
		pool  string
		start time.Time
		end   time.Time
	}
	var others []interval
	oRows, err := r.tx.QueryContext(r.ctx, `SELECT `+jobColumns+` FROM jobs WHERE claimed_at IS NOT NULL AND status IN ('done', 'failed', 'cancelled', 'claimed')`)
	if err != nil {
		return out, err
	}
	for oRows.Next() {
		k, err := scanJob(oRows)
		if err != nil {
			oRows.Close()
			return out, err
		}
		kPool := r.store.cooldownPool(k.Pool, k.Agent, k.Model)
		if k.UsageStart != nil && k.UsageStart.Pool != "" {
			kPool = k.UsageStart.Pool
		}
		var uStart, uEnd *time.Time
		if k.UsageStart != nil && !k.UsageStart.MeasuredAt.IsZero() {
			t := k.UsageStart.MeasuredAt
			uStart = &t
		}
		if k.UsageEnd != nil && !k.UsageEnd.MeasuredAt.IsZero() {
			t := k.UsageEnd.MeasuredAt
			uEnd = &t
		}
		ks := minNonZeroTime(k.ClaimedAt, uStart)
		var ke time.Time
		if k.Status == StatusClaimed {
			ke = r.observedAt
		} else {
			ke = maxNonZeroTime(k.CompletedAt, uEnd, &k.UpdatedAt)
		}
		if ks.IsZero() || ke.IsZero() || ke.Before(minStart) {
			continue
		}
		others = append(others, interval{id: k.ID, pool: kPool, start: ks, end: ke})
	}
	if err := oRows.Err(); err != nil {
		oRows.Close()
		return out, err
	}
	oRows.Close()

	type usageAccum struct {
		key    PlanDurationGroupKey
		weekly []float64
		short  []float64
	}
	uGroups := make(map[PlanDurationGroupKey]*usageAccum)
	nonOverlapping := 0
	for _, c := range candidates {
		overlaps := false
		for _, o := range others {
			if o.id == c.job.ID || o.pool != c.pool {
				continue
			}
			if !c.start.After(o.end) && !o.start.After(c.end) {
				overlaps = true
				break
			}
		}
		if overlaps {
			out.OverlapExcludedCount++
			continue
		}
		nonOverlapping++
		k := PlanDurationGroupKey{
			Agent:  c.job.Agent,
			Model:  c.job.Model,
			Pool:   c.pool,
			Effort: c.job.Effort,
		}
		ua, ok := uGroups[k]
		if !ok {
			ua = &usageAccum{key: k}
			uGroups[k] = ua
		}
		if c.delta.WeeklySkipReason == "" && c.delta.WeeklyUsedPct != nil {
			ua.weekly = append(ua.weekly, *c.delta.WeeklyUsedPct)
		}
		if c.delta.ShortSkipReason == "" && c.delta.ShortUsedPct != nil {
			ua.short = append(ua.short, *c.delta.ShortUsedPct)
		}
	}

	if nonOverlapping == 0 {
		out.Reason = "all_overlapping"
		return out, nil
	}

	uKeys := make([]PlanDurationGroupKey, 0, len(uGroups))
	for k := range uGroups {
		uKeys = append(uKeys, k)
	}
	sort.Slice(uKeys, func(i, j int) bool {
		if uKeys[i].Agent != uKeys[j].Agent {
			return uKeys[i].Agent < uKeys[j].Agent
		}
		if uKeys[i].Model != uKeys[j].Model {
			return uKeys[i].Model < uKeys[j].Model
		}
		if uKeys[i].Pool != uKeys[j].Pool {
			return uKeys[i].Pool < uKeys[j].Pool
		}
		return uKeys[i].Effort < uKeys[j].Effort
	})

	anyOK := false
	for _, k := range uKeys {
		ua := uGroups[k]
		wStats := computeUsageWindowStats(ua.weekly)
		sStats := computeUsageWindowStats(ua.short)
		if wStats.Status == "ok" || sStats.Status == "ok" {
			anyOK = true
		}
		out.Groups = append(out.Groups, PlanUsageGroup{
			GroupKey: k,
			Weekly:   wStats,
			Short:    sStats,
		})
	}
	if anyOK {
		out.Status = "ok"
		out.Reason = ""
	} else {
		out.Reason = "insufficient_samples"
	}
	return out, nil
}

func ptrTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func minNonZeroTime(ts ...*time.Time) time.Time {
	var min time.Time
	for _, p := range ts {
		if p == nil || p.IsZero() {
			continue
		}
		u := p.UTC()
		if min.IsZero() || u.Before(min) {
			min = u
		}
	}
	return min
}

func maxNonZeroTime(ts ...*time.Time) time.Time {
	var max time.Time
	for _, p := range ts {
		if p == nil || p.IsZero() {
			continue
		}
		u := p.UTC()
		if max.IsZero() || u.After(max) {
			max = u
		}
	}
	return max
}

func computeDurationStats(vals []float64, srcSet map[string]struct{}) PlanDurationStats {
	sources := make([]string, 0, len(srcSet))
	for s := range srcSet {
		sources = append(sources, s)
	}
	sort.Strings(sources)
	n := len(vals)
	if n == 0 {
		return PlanDurationStats{Status: "unmeasurable", SampleCount: 0, Sources: sources}
	}
	if n < minPlanSampleCount {
		return PlanDurationStats{Status: "insufficient_history", SampleCount: n, Sources: sources}
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	minV := round3(sorted[0])
	maxV := round3(sorted[n-1])
	p25 := round3(percentile(sorted, 0.25))
	med := round3(percentile(sorted, 0.50))
	p75 := round3(percentile(sorted, 0.75))
	return PlanDurationStats{
		Status:      "ok",
		SampleCount: n,
		Median:      &med,
		Min:         &minV,
		P25:         &p25,
		P75:         &p75,
		Max:         &maxV,
		Sources:     sources,
	}
}

func computeUsageWindowStats(vals []float64) PlanUsageWindowStats {
	n := len(vals)
	if n == 0 {
		return PlanUsageWindowStats{Status: "unmeasurable", Reason: "no_comparable_samples", SampleCount: 0}
	}
	if n < minPlanSampleCount {
		return PlanUsageWindowStats{Status: "unmeasurable", Reason: "insufficient_samples", SampleCount: n}
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	minV := round3(sorted[0])
	maxV := round3(sorted[n-1])
	med := round3(percentile(sorted, 0.50))
	return PlanUsageWindowStats{
		Status:      "ok",
		SampleCount: n,
		Median:      &med,
		Min:         &minV,
		Max:         &maxV,
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	idx := p * float64(len(sorted)-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	if lo == hi {
		return sorted[lo]
	}
	frac := idx - float64(lo)
	return sorted[lo] + frac*(sorted[hi]-sorted[lo])
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}
