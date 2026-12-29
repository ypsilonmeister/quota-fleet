package simulate

import (
	"container/heap"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type eventKind int

const (
	evSnapshotChange eventKind = 1
	evCooldown       eventKind = 2
	evJobComplete    eventKind = 3
	evGateSweep      eventKind = 4
	evRegistration   eventKind = 5
)

type simEvent struct {
	At         time.Time
	Kind       eventKind
	Seq        int64
	RegIdx     int
	CDIdx      int
	ActiveJob  *simActiveJob
	ExpiryPool string
}

type eventHeap []simEvent

func (h eventHeap) Len() int { return len(h) }
func (h eventHeap) Less(i, j int) bool {
	if !h[i].At.Equal(h[j].At) {
		return h[i].At.Before(h[j].At)
	}
	if h[i].Kind != h[j].Kind {
		return h[i].Kind < h[j].Kind
	}
	return h[i].Seq < h[j].Seq
}
func (h eventHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *eventHeap) Push(x any)   { *h = append(*h, x.(simEvent)) }
func (h *eventHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

type durationKey struct {
	agent, model, pool, effort string
}

type agentPoolKey struct {
	agent, pool string
}

type usageMedians struct {
	weekly *float64
	short  *float64
}

type referenceTables struct {
	durExact   map[durationKey]float64
	durAgPool  map[agentPoolKey]float64
	durOverall *float64
	usageExact map[durationKey]usageMedians
}

const minMedianSamples = 3

func buildReferenceTables(doneJobs []store.SimJobRecord, resolvePool func(pool, agent, model string) string) referenceTables {
	rt := referenceTables{
		durExact:   make(map[durationKey]float64),
		durAgPool:  make(map[agentPoolKey]float64),
		usageExact: make(map[durationKey]usageMedians),
	}

	exactDur := make(map[durationKey][]float64)
	agPoolDur := make(map[agentPoolKey][]float64)
	var allDur []float64

	type usageAccum struct {
		weekly []float64
		short  []float64
	}
	exactUsage := make(map[durationKey]*usageAccum)

	for i := range doneJobs {
		j := &doneJobs[i]
		pool := resolvePool(j.Pool, j.Agent, j.Model)
		k := durationKey{agent: j.Agent, model: j.Model, pool: pool, effort: j.Effort}
		ak := agentPoolKey{agent: j.Agent, pool: pool}

		// Duration samples: single-attempt non-requeued done jobs (matching internal/store/plan.go).
		if !j.Requeued && j.Attempts == 1 && j.ClaimedAt != nil && !j.ClaimedAt.IsZero() {
			claimedAt := j.ClaimedAt.UTC()
			var endAt time.Time
			switch {
			case j.CompletedAt != nil && !j.CompletedAt.IsZero():
				endAt = j.CompletedAt.UTC()
			case j.UsageEnd != nil && j.UsageEnd.Status == "ok" && !j.UsageEnd.MeasuredAt.IsZero() &&
				(j.UsageEnd.ClaimNonce == "" || j.UsageEnd.ClaimNonce == j.ClaimNonce):
				endAt = j.UsageEnd.MeasuredAt.UTC()
			}
			if !endAt.IsZero() && !endAt.Before(claimedAt) {
				secs := endAt.Sub(claimedAt).Seconds()
				exactDur[k] = append(exactDur[k], secs)
				agPoolDur[ak] = append(agPoolDur[ak], secs)
				allDur = append(allDur, secs)
			}
		}

		// #108 consumption samples: comparable, non-retried, non-overlapped, non-unchanged.
		if j.UsageExcluded == "" && j.UsageDelta != nil {
			uPool := pool
			if j.UsageStart != nil && j.UsageStart.Pool != "" {
				uPool = j.UsageStart.Pool
			}
			uk := durationKey{agent: j.Agent, model: j.Model, pool: uPool, effort: j.Effort}
			acc := exactUsage[uk]
			if acc == nil {
				acc = &usageAccum{}
				exactUsage[uk] = acc
			}
			if !j.UsageDelta.WeeklyUnchanged && j.UsageDelta.WeeklySkipReason == "" && j.UsageDelta.WeeklyUsedPct != nil {
				acc.weekly = append(acc.weekly, *j.UsageDelta.WeeklyUsedPct)
			}
			if !j.UsageDelta.ShortUnchanged && j.UsageDelta.ShortSkipReason == "" && j.UsageDelta.ShortUsedPct != nil {
				acc.short = append(acc.short, *j.UsageDelta.ShortUsedPct)
			}
		}
	}

	for k, vals := range exactDur {
		if len(vals) >= minMedianSamples {
			rt.durExact[k] = medianFloat(vals)
		}
	}
	for k, vals := range agPoolDur {
		if len(vals) >= minMedianSamples {
			rt.durAgPool[k] = medianFloat(vals)
		}
	}
	if len(allDur) >= minMedianSamples {
		m := medianFloat(allDur)
		rt.durOverall = &m
	}
	for k, acc := range exactUsage {
		var um usageMedians
		if len(acc.weekly) >= minMedianSamples {
			m := medianFloat(acc.weekly)
			um.weekly = &m
		}
		if len(acc.short) >= minMedianSamples {
			m := medianFloat(acc.short)
			um.short = &m
		}
		if um.weekly != nil || um.short != nil {
			rt.usageExact[k] = um
		}
	}
	return rt
}

type simCooldownEntry struct {
	state            quota.CooldownState
	alteredEstimated bool
	probeJobKey      string // non-empty when an in-flight probe holds the post-expiry probe slot
}

type simHeldEntry struct {
	seq                  int64
	regIdx               int // -1 for initial held backlog
	isBacklog            bool
	heldAt               time.Time
	pool                 string
	altPools             []string
	params               store.CreateJobParams
	priority             string
	project              string
	parentID             *int64
	recJob               *store.SimJobRecord
	spannedUnobservedGap bool
	estReasons           []string
	crossFormat          bool
}

type simActiveJob struct {
	key        string
	regIdx     int // -1 for initial active / backlog jobs
	jobID      int64
	pool       string
	agent      string
	model      string
	effort     string
	priority   string
	readyAt    time.Time
	createdAt  time.Time
	parentID   *int64
	execDur    time.Duration
	execSource string // recorded_completed_at | recorded_usage_end | recorded_terminal_non_done | estimated_group_median | unmeasurable
	execEst    bool
	probePool  string
	claimedAt  *time.Time
	endAt      *time.Time
	recJob     *store.SimJobRecord
}

// regOutcome captures the simulated (or recorded) result of one in-window registration.
type regOutcome struct {
	RegIdx             int
	RegistrationID     string
	RegisteredAt       time.Time
	SnapshotFormat     string
	Skipped            bool
	SkipReason         string // no_admission_request | unobserved_snapshot | format_mismatch
	Held               bool
	StillHeld          bool
	CancelledWhileHeld bool
	Rejected           bool
	ReleasedAt         *time.Time
	Pool               string
	Agent              string
	Model              string
	Effort             string
	HoldWaitSeconds    *float64
	QueueWaitSeconds   *float64
	TotalWaitSeconds   *float64
	Reason             string
	ManualNotes        []string
	Estimated          bool
	HoldEstimated      bool
	EstimationReasons  []string
	ExecSource         string
	ExecEstimated      bool
	WeeklyUsed         *float64
	WeeklySource       string // recorded | estimated_group_median | unmeasurable
	ShortUsed          *float64
	ShortSource        string // recorded | estimated_group_median | unmeasurable
	CrossFormat        bool
	CarriedForward     bool
	ErrorFallback      bool
}

type runConfig struct {
	BaseCfg          *config.Config
	Cfg              *config.Config
	PaceApply        bool
	SelectorTable    map[string]map[string][]selector.Candidate
	AltPoolOverrides map[string][]string
	IgnoreCooldown   bool
	MissingMode      string
	FormatMode       string
}

type simRunResult struct {
	Outcomes                []regOutcome
	GapAffected             []int
	SpanRegistrations       []int
	FormatMismatchSpans     []FormatSpan
	CarriedForwardDecisions int
	ErrorFallbackDecisions  int
	CrossFormatDecisions    int
	SkippedNoAdmission      int
	SkippedUnobserved       int
	SkippedFormatMismatch   int
	UsedCrossFormatL2V1     bool
	UsedCrossFormatV1ToL    bool
	UsedAlteredCooldown     bool
	UsedInheritedProject    bool
}

func runSimulation(ds *store.SimDataset, tl *SnapshotTimeline, rc runConfig, ref referenceTables) *simRunResult {
	from, to := ds.WindowFrom, ds.WindowTo
	interval := rc.Cfg.Quota.EffectiveGateCheckInterval()
	if interval <= 0 {
		interval = config.DefaultQuotaGateCheckInterval
	}
	maxClaimed := rc.Cfg.Limits.EffectiveMaxClaimed()
	if maxClaimed <= 0 {
		maxClaimed = config.DefaultMaxClaimed
	}
	policyFmt := normFormat(rc.Cfg.Quota.EffectiveUsageFormat())
	resolvePool := func(pool, agent, model string) string {
		pool = strings.TrimSpace(pool)
		if pool != "" {
			return pool
		}
		return quota.ResolvePoolByAppliesTo(rc.Cfg.Pools, agent, model)
	}
	checkModelLaunch := func(j *store.Job) error {
		return adapter.CheckModelLaunch(rc.Cfg, j)
	}

	res := &simRunResult{
		Outcomes:          make([]regOutcome, len(ds.Registrations)),
		GapAffected:       make([]int, len(tl.Gaps())),
		SpanRegistrations: make([]int, len(tl.Spans())),
	}
	for i, reg := range ds.Registrations {
		res.Outcomes[i] = regOutcome{
			RegIdx:         i,
			RegistrationID: reg.RegistrationID,
			RegisteredAt:   reg.RegisteredAt,
			ManualNotes:    slices.Clone(reg.ManualNotes),
		}
	}

	// Track simulated state.
	simActiveLoad := make(map[string]int)
	cooldowns := make(map[string]*simCooldownEntry)
	if !rc.IgnoreCooldown && rc.Cfg.HasCooldown() && rc.Cfg.Quota.EffectiveGateMode() != config.GateModeOff {
		for pool, cd := range ds.InitialCooldowns {
			if rc.Cfg.CooldownFor(pool).Enabled {
				c := cd
				cooldowns[pool] = &simCooldownEntry{state: c}
			}
		}
	}

	// Track completed jobs by DB job ID for parent_id dependencies.
	completedJobIDs := make(map[int64]bool)
	for id, rj := range ds.ReferencedJobs {
		if rj.Status == store.StatusDone && (rj.CompletedAt == nil || rj.CompletedAt.Before(from)) {
			completedJobIDs[id] = true
		}
	}

	var (
		heldQueue     []*simHeldEntry
		claimQueue    []*simActiveJob
		waitingParent []*simActiveJob
		claimedCount  int
		nextSeq       int64 = 1
		sweepPending        = make(map[int64]bool)
	)

	pq := &eventHeap{}
	heap.Init(pq)
	pushEvent := func(ev simEvent) {
		ev.Seq = nextSeq
		nextSeq++
		heap.Push(pq, ev)
	}
	scheduleSweep := func(t time.Time) {
		if !t.Before(to) {
			return
		}
		ns := t.UnixNano()
		if sweepPending[ns] {
			return
		}
		sweepPending[ns] = true
		pushEvent(simEvent{At: t, Kind: evGateSweep})
	}
	scheduleCooldownExpiry := func(pool string, until time.Time) {
		if until.After(from) && until.Before(to) {
			pushEvent(simEvent{At: until, Kind: evCooldown, CDIdx: -1, ExpiryPool: pool})
		}
	}

	for pool, cd := range cooldowns {
		scheduleCooldownExpiry(pool, cd.state.ActiveUntil)
	}

	// Helper: build active cooldown map for quota/admission evaluation.
	currentCooldownMap := func() map[string]quota.CooldownState {
		if rc.IgnoreCooldown || !rc.Cfg.HasCooldown() || rc.Cfg.Quota.EffectiveGateMode() == config.GateModeOff {
			return nil
		}
		out := make(map[string]quota.CooldownState, len(cooldowns))
		for pool, entry := range cooldowns {
			out[pool] = entry.state
		}
		return out
	}

	// Helper: compute reached project budgets at time t from historical usage_intervals.
	computeBudgetsAt := func(t time.Time, project string) map[string]quota.BudgetState {
		if project == "" || rc.Cfg.Quota.ProjectBudget.EffectiveMode() == config.ProjectBudgetOff {
			return nil
		}
		projCfg, ok := rc.Cfg.Projects[project]
		if !ok || len(projCfg.Budgets) == 0 {
			return nil
		}
		var out map[string]quota.BudgetState
		for pool, budget := range projCfg.Budgets {
			allAttempts := ds.UsageAttempts[pool]
			if len(allAttempts) == 0 {
				continue
			}
			filtered := make([]quota.UsageAttempt, 0, len(allAttempts))
			for _, a := range allAttempts {
				if a.StartedAt.After(t) {
					continue
				}
				cp := a
				if !cp.EndedAt.IsZero() && cp.EndedAt.After(t) {
					cp.EndedAt = time.Time{}
				}
				if cp.End != nil && cp.End.MeasuredAt.After(t) {
					cp.End = nil
				}
				filtered = append(filtered, cp)
			}
			usage := quota.ComputePoolUsage(filtered, t)
			u, ok := usage.Projects[project]
			if usage.Status == quota.UsageNoData || !ok || !quota.BudgetReached(u.Used, budget.WeeklyPercent) {
				continue
			}
			if out == nil {
				out = make(map[string]quota.BudgetState)
			}
			out[pool] = quota.BudgetState{
				Project: project,
				Pool:    pool,
				Cap:     budget.WeeklyPercent,
				Used:    u.Used,
				ResetAt: u.ResetAt,
			}
		}
		return out
	}

	// Helper: check whether pool is blocked by cooldown or an occupied post-expiry probe slot.
	isPoolCooldownBlocked := func(pool string, t time.Time) bool {
		if rc.IgnoreCooldown || rc.Cfg.Quota.EffectiveGateMode() != config.GateModeEnforce {
			return false
		}
		entry, ok := cooldowns[pool]
		if !ok {
			return false
		}
		if entry.state.Active(t) {
			return true
		}
		if entry.state.ConsecutiveHits > 0 && entry.probeJobKey != "" {
			return true
		}
		return false
	}

	// Helper: resolve execution duration for a simulated job.
	resolveDuration := func(agent, model, pool, effort string, recJob *store.SimJobRecord) (time.Duration, string, bool) {
		if recJob != nil && recJob.ClaimedAt != nil && !recJob.ClaimedAt.IsZero() {
			claimedAt := recJob.ClaimedAt.UTC()
			if recJob.Status == store.StatusDone && !recJob.Requeued && recJob.Attempts == 1 {
				if recJob.CompletedAt != nil && !recJob.CompletedAt.IsZero() && !recJob.CompletedAt.Before(claimedAt) {
					return recJob.CompletedAt.UTC().Sub(claimedAt), "recorded_completed_at", false
				}
				if recJob.UsageEnd != nil && recJob.UsageEnd.Status == "ok" && !recJob.UsageEnd.MeasuredAt.IsZero() &&
					(recJob.UsageEnd.ClaimNonce == "" || recJob.UsageEnd.ClaimNonce == recJob.ClaimNonce) &&
					!recJob.UsageEnd.MeasuredAt.Before(claimedAt) {
					return recJob.UsageEnd.MeasuredAt.UTC().Sub(claimedAt), "recorded_usage_end", false
				}
			}
			if (recJob.Status == store.StatusFailed || recJob.Status == store.StatusCancelled) && !recJob.UpdatedAt.Before(claimedAt) {
				return recJob.UpdatedAt.UTC().Sub(claimedAt), "recorded_terminal_non_done", true
			}
		}
		if secs, ok := ref.durExact[durationKey{agent: agent, model: model, pool: pool, effort: effort}]; ok {
			return time.Duration(secs * float64(time.Second)), "estimated_group_median", true
		}
		if secs, ok := ref.durAgPool[agentPoolKey{agent: agent, pool: pool}]; ok {
			return time.Duration(secs * float64(time.Second)), "estimated_group_median", true
		}
		if ref.durOverall != nil {
			return time.Duration(*ref.durOverall * float64(time.Second)), "estimated_group_median", true
		}
		return 0, "unmeasurable", true
	}

	// Helper: attribute #108 consumption for a simulated job on selectedPool.
	attributeConsumption := func(out *regOutcome, agent, model, selectedPool, effort string, recJob *store.SimJobRecord) {
		out.WeeklySource = "unmeasurable"
		out.ShortSource = "unmeasurable"
		if selectedPool == "" {
			return
		}
		recPool := ""
		if recJob != nil {
			recPool = resolvePool(recJob.Pool, recJob.Agent, recJob.Model)
			if recJob.UsageStart != nil && recJob.UsageStart.Pool != "" {
				recPool = recJob.UsageStart.Pool
			}
		}
		samePool := recJob != nil && recPool == selectedPool && recJob.UsageExcluded == "" && recJob.UsageDelta != nil
		if samePool {
			if !recJob.UsageDelta.WeeklyUnchanged && recJob.UsageDelta.WeeklySkipReason == "" && recJob.UsageDelta.WeeklyUsedPct != nil {
				v := *recJob.UsageDelta.WeeklyUsedPct
				out.WeeklyUsed = &v
				out.WeeklySource = "recorded"
			}
			if !recJob.UsageDelta.ShortUnchanged && recJob.UsageDelta.ShortSkipReason == "" && recJob.UsageDelta.ShortUsedPct != nil {
				v := *recJob.UsageDelta.ShortUsedPct
				out.ShortUsed = &v
				out.ShortSource = "recorded"
			}
		}
		med, hasMed := ref.usageExact[durationKey{agent: agent, model: model, pool: selectedPool, effort: effort}]
		if out.WeeklySource == "unmeasurable" && hasMed && med.weekly != nil {
			v := *med.weekly
			out.WeeklyUsed = &v
			out.WeeklySource = "estimated_group_median"
		}
		if out.ShortSource == "unmeasurable" && hasMed && med.short != nil {
			v := *med.short
			out.ShortUsed = &v
			out.ShortSource = "estimated_group_median"
		}
	}

	// Helper: dispatch eligible queued jobs up to limits.max_claimed.
	dispatchClaimQueue := func(t time.Time) {
		if len(claimQueue) == 0 || claimedCount >= maxClaimed {
			return
		}
		if rc.Cfg.PriorityMode() == config.SchedulingEnforce {
			aging := rc.Cfg.PriorityAging()
			slices.SortStableFunc(claimQueue, func(a, b *simActiveJob) int {
				pa := store.EffectivePriorityLevel(a.priority, a.createdAt, t, aging)
				pb := store.EffectivePriorityLevel(b.priority, b.createdAt, t, aging)
				if pa != pb {
					return pb - pa
				}
				if !a.readyAt.Equal(b.readyAt) {
					if a.readyAt.Before(b.readyAt) {
						return -1
					}
					return 1
				}
				return strings.Compare(a.key, b.key)
			})
		}

		remaining := claimQueue[:0]
		for _, job := range claimQueue {
			if claimedCount >= maxClaimed || isPoolCooldownBlocked(job.pool, t) {
				remaining = append(remaining, job)
				continue
			}
			claimedCount++
			ct := t
			job.claimedAt = &ct
			if entry, ok := cooldowns[job.pool]; ok && !entry.state.Active(t) && entry.state.ConsecutiveHits > 0 && entry.probeJobKey == "" {
				entry.probeJobKey = job.key
				job.probePool = job.pool
			}
			if job.regIdx >= 0 {
				o := &res.Outcomes[job.regIdx]
				qWait := t.Sub(job.readyAt).Seconds()
				if qWait < 0 {
					qWait = 0
				}
				o.QueueWaitSeconds = &qWait
				hw := 0.0
				if o.HoldWaitSeconds != nil {
					hw = *o.HoldWaitSeconds
				}
				tw := hw + qWait
				o.TotalWaitSeconds = &tw
			}
			endAt := t.Add(job.execDur)
			job.endAt = &endAt
			if !endAt.After(to) {
				pushEvent(simEvent{At: endAt, Kind: evJobComplete, ActiveJob: job})
			}
		}
		claimQueue = remaining
	}

	// Helper: stage a newly created or released job into waitingParent or claimQueue without dispatching.
	stageJob := func(job *simActiveJob, t time.Time) {
		if job.pool != "" {
			simActiveLoad[job.pool]++
		}
		if job.parentID != nil && *job.parentID > 0 && !completedJobIDs[*job.parentID] {
			// Check if parent exists in our known active/in-window set; if parent is already
			// terminal at t or unknown pre-window done, don't hang forever.
			if rj, ok := ds.ReferencedJobs[*job.parentID]; ok && ((rj.Status == store.StatusDone && (rj.CompletedAt == nil || rj.CompletedAt.Before(t))) ||
				((rj.Status == store.StatusFailed || rj.Status == store.StatusCancelled) && rj.UpdatedAt.Before(t))) {
				claimQueue = append(claimQueue, job)
			} else {
				waitingParent = append(waitingParent, job)
			}
		} else {
			claimQueue = append(claimQueue, job)
		}
	}

	// Helper: enqueue a newly created or released job and dispatch eligible claims.
	enqueueJob := func(job *simActiveJob, t time.Time) {
		stageJob(job, t)
		dispatchClaimQueue(t)
	}

	// Seed InitialActiveJobs at t = from in two passes (design.md §4.2.2):
	// Pass 1: already-claimed jobs (occupy max_claimed, active_load, and any post-expiry probe slot).
	for i := range ds.InitialActiveJobs {
		j := &ds.InitialActiveJobs[i]
		if j.ClaimedAt == nil || !j.ClaimedAt.Before(from) {
			continue
		}
		pool := resolvePool(j.Pool, j.Agent, j.Model)
		claimedCount++
		if pool != "" {
			simActiveLoad[pool]++
		}
		var endAt time.Time
		switch j.Status {
		case store.StatusDone:
			if j.CompletedAt != nil && !j.CompletedAt.IsZero() {
				endAt = j.CompletedAt.UTC()
			} else if j.UsageEnd != nil && !j.UsageEnd.MeasuredAt.IsZero() {
				endAt = j.UsageEnd.MeasuredAt.UTC()
			} else {
				endAt = j.UpdatedAt.UTC()
			}
		case store.StatusFailed, store.StatusCancelled:
			endAt = j.UpdatedAt.UTC()
		}
		aj := &simActiveJob{
			key:       "init:" + int64Str(j.ID),
			regIdx:    -1,
			jobID:     j.ID,
			pool:      pool,
			agent:     j.Agent,
			model:     j.Model,
			effort:    j.Effort,
			priority:  j.Priority,
			createdAt: j.CreatedAt,
			readyAt:   from,
			parentID:  j.ParentID,
			recJob:    j,
		}
		if entry, ok := cooldowns[pool]; ok && !entry.state.Active(from) && entry.state.ConsecutiveHits > 0 && entry.probeJobKey == "" {
			entry.probeJobKey = aj.key
			aj.probePool = pool
		}
		if !endAt.IsZero() && endAt.Before(to) {
			if endAt.Before(from) {
				endAt = from
			}
			pushEvent(simEvent{At: endAt, Kind: evJobComplete, ActiveJob: aj})
		}
	}
	// Pass 2: waiting/queued jobs at t = from (occupy active_load only, then dispatch once).
	for i := range ds.InitialActiveJobs {
		j := &ds.InitialActiveJobs[i]
		if j.ClaimedAt != nil && j.ClaimedAt.Before(from) {
			continue
		}
		pool := resolvePool(j.Pool, j.Agent, j.Model)
		dur, src, est := resolveDuration(j.Agent, j.Model, pool, j.Effort, j)
		aj := &simActiveJob{
			key:        "initq:" + int64Str(j.ID),
			regIdx:     -1,
			jobID:      j.ID,
			pool:       pool,
			agent:      j.Agent,
			model:      j.Model,
			effort:     j.Effort,
			priority:   j.Priority,
			createdAt:  j.CreatedAt,
			readyAt:    from,
			parentID:   j.ParentID,
			execDur:    dur,
			execSource: src,
			execEst:    est,
			recJob:     j,
		}
		stageJob(aj, from)
	}
	dispatchClaimQueue(from)

	// Seed InitialHeldBacklog at t = from.
	for i := range ds.InitialHeldBacklog {
		h := &ds.InitialHeldBacklog[i]
		pool := h.RequestedPool
		alts := slices.Clone(h.RequestedAltPools)
		if len(rc.AltPoolOverrides) > 0 {
			alts = ApplyAltPoolOverrides(rc.AltPoolOverrides, pool, alts)
		}
		heldQueue = append(heldQueue, &simHeldEntry{
			seq:       nextSeq,
			regIdx:    -1,
			isBacklog: true,
			heldAt:    h.RegisteredAt,
			pool:      pool,
			altPools:  alts,
			params: store.CreateJobParams{
				Agent:    h.RequestedAgent,
				Model:    h.RequestedModel,
				Pool:     pool,
				AltPools: alts,
				Effort:   h.RequestedEffort,
				ParentID: h.ParentID,
				Host:     h.Host,
				Project:  h.Project,
				Priority: h.Priority,
			},
			priority: h.Priority,
			project:  h.Project,
			parentID: h.ParentID,
			recJob:   h.Job,
		})
		nextSeq++
	}
	if len(heldQueue) > 0 {
		scheduleSweep(nextSweepAfter(from, from, interval))
	}

	// Push snapshot change events, cooldown events, and registration events.
	for _, ct := range tl.ChangeTimes() {
		pushEvent(simEvent{At: ct, Kind: evSnapshotChange})
	}
	for i, ce := range ds.CooldownEvents {
		pushEvent(simEvent{At: ce.At, Kind: evCooldown, CDIdx: i})
	}
	for i, reg := range ds.Registrations {
		pushEvent(simEvent{At: reg.RegisteredAt, Kind: evRegistration, RegIdx: i})
	}

	// Helper: apply in-memory snapshot recovery for active cooldowns.
	recoverCooldownsInMemory := func(t time.Time, snap *quota.Snapshot, snapErr error, effFmt string) {
		if snap == nil || snapErr != nil || len(cooldowns) == 0 {
			return
		}
		evalOpts := quota.EvalOptions{
			Now:        t.UTC(),
			StaleAfter: rc.Cfg.Quota.EffectiveStaleAfter(),
			Pools:      rc.Cfg.Pools,
			Format:     effFmt,
		}
		clearedAny := false
		for pool, entry := range cooldowns {
			if !entry.state.Active(t) {
				continue
			}
			if quota.SnapshotRecovered(quota.EvaluatePool(pool, snap, evalOpts), snap, entry.state) {
				delete(cooldowns, pool)
				clearedAny = true
			}
		}
		if clearedAny {
			dispatchClaimQueue(t)
		}
	}

	// Track format mismatch spans when --snapshot-format-mode=strict.
	if rc.FormatMode == FormatModeStrict {
		for _, sp := range tl.Spans() {
			if sp.Format != policyFmt {
				res.FormatMismatchSpans = append(res.FormatMismatchSpans, sp)
			}
		}
	}

	// Main discrete-event loop.
	for pq.Len() > 0 {
		ev := heap.Pop(pq).(simEvent)
		if !ev.At.Before(to) {
			break
		}
		t := ev.At

		switch ev.Kind {
		case evSnapshotChange:
			// Snapshot transitions update what subsequent events see at time t.
			// If a held queue exists and observations just resumed after a gap, make sure a sweep is scheduled.
			if len(heldQueue) > 0 {
				scheduleSweep(nextSweepAtOrAfter(from, t, interval))
			}

		case evCooldown:
			if ev.CDIdx < 0 {
				// Cooldown expiry wakeup: dispatch any queued jobs waiting on this pool.
				dispatchClaimQueue(t)
				continue
			}
			ce := ds.CooldownEvents[ev.CDIdx]
			if rc.IgnoreCooldown || rc.Cfg.Quota.EffectiveGateMode() == config.GateModeOff {
				continue
			}
			candP := rc.Cfg.CooldownFor(ce.Pool)
			if !candP.Enabled {
				continue
			}
			baseP := rc.BaseCfg.CooldownFor(ce.Pool)
			policyChanged := !cooldownPoliciesEqual(baseP, candP)

			switch ce.Event {
			case "triggered":
				if !policyChanged {
					cooldowns[ce.Pool] = &simCooldownEntry{
						state: quota.CooldownState{
							Pool:            ce.Pool,
							ActiveUntil:     ce.ActiveUntil,
							TriggeredAt:     ce.TriggeredAt,
							ConsecutiveHits: ce.ConsecutiveHits,
							LastJobID:       ce.JobID,
							UpdatedAt:       ce.At,
						},
					}
					scheduleCooldownExpiry(ce.Pool, ce.ActiveUntil)
				} else {
					hits := 1
					if prev, ok := cooldowns[ce.Pool]; ok && (candP.StreakResetAfter == 0 || ce.At.Sub(prev.state.ActiveUntil) < candP.StreakResetAfter) {
						hits = prev.state.ConsecutiveHits + 1
					}
					dur := computeCooldownBackoff(candP, hits)
					until := ce.At.Add(dur)
					cooldowns[ce.Pool] = &simCooldownEntry{
						state: quota.CooldownState{
							Pool:            ce.Pool,
							ActiveUntil:     until,
							TriggeredAt:     ce.At,
							ConsecutiveHits: hits,
							LastJobID:       ce.JobID,
							UpdatedAt:       ce.At,
						},
						alteredEstimated: true,
					}
					res.UsedAlteredCooldown = true
					scheduleCooldownExpiry(ce.Pool, until)
				}
			case "extended":
				if entry, ok := cooldowns[ce.Pool]; ok {
					if ce.ActiveUntil.After(entry.state.ActiveUntil) {
						entry.state.ActiveUntil = ce.ActiveUntil
						entry.state.UpdatedAt = ce.At
						if policyChanged {
							entry.alteredEstimated = true
							res.UsedAlteredCooldown = true
						}
						scheduleCooldownExpiry(ce.Pool, entry.state.ActiveUntil)
					}
				}
			case "cleared":
				if ce.ReasonCode == "snapshot_recovered" {
					// Prefer simulated SnapshotRecovered when observations exist; fall back to recorded clear only in a gap.
					lk := tl.At(t, policyFmt, rc.MissingMode, rc.FormatMode)
					if lk.InGap && rc.MissingMode == MissingSnapshotSkip {
						delete(cooldowns, ce.Pool)
						dispatchClaimQueue(t)
					}
				} else {
					delete(cooldowns, ce.Pool)
					dispatchClaimQueue(t)
				}
			case "observed":
				if ce.ConsecutiveHits <= 0 {
					delete(cooldowns, ce.Pool)
					dispatchClaimQueue(t)
				} else {
					cooldowns[ce.Pool] = &simCooldownEntry{
						state: quota.CooldownState{
							Pool:            ce.Pool,
							ActiveUntil:     ce.ActiveUntil,
							TriggeredAt:     ce.TriggeredAt,
							ConsecutiveHits: ce.ConsecutiveHits,
							LastJobID:       ce.JobID,
							UpdatedAt:       ce.At,
						},
					}
					scheduleCooldownExpiry(ce.Pool, ce.ActiveUntil)
				}
			}

		case evJobComplete:
			job := ev.ActiveJob
			if claimedCount > 0 {
				claimedCount--
			}
			if job.pool != "" && simActiveLoad[job.pool] > 0 {
				simActiveLoad[job.pool]--
			}
			if job.probePool != "" {
				if entry, ok := cooldowns[job.probePool]; ok && entry.probeJobKey == job.key {
					entry.probeJobKey = ""
				}
			}
			if job.jobID > 0 {
				completedJobIDs[job.jobID] = true
				// Promote waiting children whose parent just completed.
				remWait := waitingParent[:0]
				for _, child := range waitingParent {
					if child.parentID != nil && *child.parentID == job.jobID {
						child.readyAt = t
						claimQueue = append(claimQueue, child)
					} else {
						remWait = append(remWait, child)
					}
				}
				waitingParent = remWait
			}
			dispatchClaimQueue(t)

		case evGateSweep:
			delete(sweepPending, t.UnixNano())
			if len(heldQueue) == 0 {
				continue
			}
			lk := tl.At(t, policyFmt, rc.MissingMode, rc.FormatMode)
			if lk.InGap && rc.MissingMode == MissingSnapshotSkip {
				// Pause GateChecker during unobserved gaps, matching serve downtime (design.md §2).
				for _, h := range heldQueue {
					h.spannedUnobservedGap = true
					h.estReasons = appendUniqueStr(h.estReasons, "spanned_unobserved_gap")
				}
				if lk.GapEnd.Before(to) {
					scheduleSweep(nextSweepAtOrAfter(from, lk.GapEnd, interval))
				}
				continue
			}
			if lk.FormatMismatch {
				scheduleSweep(t.Add(interval))
				continue
			}

			// Cooldown snapshot recovery before evaluating held queue (matches GateChecker.CheckOnce).
			recoverCooldownsInMemory(t, lk.Snap, lk.SnapErr, lk.EffectiveFormat)

			if rc.Cfg.PriorityMode() == config.SchedulingEnforce {
				aging := rc.Cfg.PriorityAging()
				slices.SortStableFunc(heldQueue, func(a, b *simHeldEntry) int {
					pa := store.EffectivePriorityLevel(a.priority, a.heldAt, t, aging)
					pb := store.EffectivePriorityLevel(b.priority, b.heldAt, t, aging)
					if pa != pb {
						return pb - pa
					}
					if !a.heldAt.Equal(b.heldAt) {
						if a.heldAt.Before(b.heldAt) {
							return -1
						}
						return 1
					}
					if a.seq < b.seq {
						return -1
					}
					return 1
				})
			}

			paceActive := rc.Cfg.Quota.Pace.ShadowEnabled() || rc.PaceApply
			var paceLoad map[string]int
			if paceActive {
				paceLoad = make(map[string]int, len(simActiveLoad))
				for k, v := range simActiveLoad {
					paceLoad[k] = v
				}
			}

			cdMap := currentCooldownMap()
			stillHeld := heldQueue[:0]
			for _, h := range heldQueue {
				opts := (quota.EvalOptions{
					Now:        t.UTC(),
					StaleAfter: rc.Cfg.Quota.EffectiveStaleAfter(),
					Pools:      rc.Cfg.Pools,
					Format:     lk.EffectiveFormat,
					Cooldowns:  cdMap,
				}).ForGate(true)

				snap := lk.Snap
				if lk.SnapErr != nil {
					snap = nil
				}
				reached := computeBudgetsAt(t, h.project)
				eval := quota.EvaluateWithBudgets(rc.Cfg.Quota.ProjectBudget.EffectiveMode(), reached, opts, func(o quota.EvalOptions) quota.GateEvaluation {
					return quota.EvaluateGate(h.pool, h.altPools, snap, o)
				})
				if rc.Cfg.Quota.ProjectBudget.EffectiveMode() == config.ProjectBudgetEnforce {
					opts.Budgets = reached
				}
				if lk.SnapErr != nil && !eval.LocallyBlocked() && !eval.Bypassed {
					if lk.EffectiveFormat == config.UsageFormatV1 {
						if eval.Reason != quota.ReasonPoolNotConfigured && eval.Reason != quota.ReasonNoCandidatePools {
							eval.Decision = quota.DecisionUnknown
							eval.Reason = quota.ReasonSnapshotError
							eval.Detail = lk.SnapErr.Error()
						}
					} else {
						eval.Decision = quota.DecisionUnknown
						eval.Reason = quota.ReasonSnapshotError + ": " + lk.SnapErr.Error()
					}
				}

				if !eval.CanRelease() {
					stillHeld = append(stillHeld, h)
					continue
				}

				selectedPool := eval.SelectedPool
				shadowPool := ""
				if paceActive && !eval.Bypassed && snap != nil && lk.SnapErr == nil {
					ranking := quota.RankHealthy(eval.Pools, opts, rc.Cfg.Quota.Pace, paceLoad)
					if ranking.Index >= 0 {
						shadowPool = eval.Pools[ranking.Index].Pool
						if rc.PaceApply {
							selectedPool = shadowPool
						}
					}
				}

				// Post-expiry cooldown single-probe constraint (blockedCooldownPools).
				if isPoolCooldownBlocked(selectedPool, t) {
					stillHeld = append(stillHeld, h)
					continue
				}

				// Release h at t!
				if paceLoad != nil && shadowPool != "" {
					paceLoad[shadowPool]++
				}
				if lk.CarriedForward {
					res.CarriedForwardDecisions++
				}
				if lk.ErrorFallback {
					res.ErrorFallbackDecisions++
				}
				if lk.CrossFormat {
					res.CrossFormatDecisions++
					if lk.EstimationReason == "cross_format_legacy_to_v1" {
						res.UsedCrossFormatL2V1 = true
					} else {
						res.UsedCrossFormatV1ToL = true
					}
				}

				dur, durSrc, durEst := resolveDuration(h.params.Agent, h.params.Model, selectedPool, h.params.Effort, h.recJob)
				var jobID int64
				if h.recJob != nil {
					jobID = h.recJob.ID
				}
				aj := &simActiveJob{
					key:        "rel:" + int64Str(h.seq),
					regIdx:     h.regIdx,
					jobID:      jobID,
					pool:       selectedPool,
					agent:      h.params.Agent,
					model:      h.params.Model,
					effort:     h.params.Effort,
					priority:   h.priority,
					createdAt:  h.heldAt,
					readyAt:    t,
					parentID:   h.parentID,
					execDur:    dur,
					execSource: durSrc,
					execEst:    durEst,
					recJob:     h.recJob,
				}
				if h.regIdx >= 0 {
					o := &res.Outcomes[h.regIdx]
					rt := t
					o.ReleasedAt = &rt
					o.StillHeld = false
					o.Pool = selectedPool
					o.Agent = h.params.Agent
					o.Model = h.params.Model
					o.Effort = h.params.Effort
					hw := t.Sub(h.heldAt).Seconds()
					if hw < 0 {
						hw = 0
					}
					o.HoldWaitSeconds = &hw
					o.ExecSource = durSrc
					o.ExecEstimated = durEst
					for _, er := range h.estReasons {
						o.EstimationReasons = appendUniqueStr(o.EstimationReasons, er)
					}
					if lk.EstimationReason != "" {
						o.EstimationReasons = appendUniqueStr(o.EstimationReasons, lk.EstimationReason)
					}
					if entry, ok := cooldowns[selectedPool]; ok && entry.alteredEstimated {
						o.EstimationReasons = appendUniqueStr(o.EstimationReasons, "cooldown_retry_after_unknown")
					}
					if len(o.EstimationReasons) > 0 {
						o.Estimated = true
						o.HoldEstimated = true
					}
					if lk.CrossFormat || h.crossFormat {
						o.CrossFormat = true
					}
					attributeConsumption(o, h.params.Agent, h.params.Model, selectedPool, h.params.Effort, h.recJob)
				}
				enqueueJob(aj, t)
			}
			heldQueue = stillHeld
			if len(heldQueue) > 0 {
				scheduleSweep(t.Add(interval))
			}

		case evRegistration:
			idx := ev.RegIdx
			reg := &ds.Registrations[idx]
			o := &res.Outcomes[idx]

			// Count registration against observed format span if any.
			for si, sp := range tl.Spans() {
				if !t.Before(sp.Start) && t.Before(sp.End) {
					res.SpanRegistrations[si]++
					break
				}
			}

			if reg.AdmissionRequest == nil {
				o.Skipped = true
				o.SkipReason = "no_admission_request"
				res.SkippedNoAdmission++
				continue
			}

			lk := tl.At(t, policyFmt, rc.MissingMode, rc.FormatMode)
			o.SnapshotFormat = lk.RecordedFormat

			if lk.FormatMismatch {
				o.Skipped = true
				o.SkipReason = "format_mismatch"
				res.SkippedFormatMismatch++
				for si := range res.FormatMismatchSpans {
					sp := &res.FormatMismatchSpans[si]
					if !t.Before(sp.Start) && t.Before(sp.End) {
						sp.Registrations++
						break
					}
				}
				continue
			}

			needsSnap := registrationRequiresSnapshot(reg, rc.Cfg, rc.AltPoolOverrides)
			if lk.InGap && needsSnap {
				if lk.GapIndex >= 0 && lk.GapIndex < len(res.GapAffected) {
					res.GapAffected[lk.GapIndex]++
				}
				if rc.MissingMode == MissingSnapshotSkip {
					o.Skipped = true
					o.SkipReason = "unobserved_snapshot"
					res.SkippedUnobserved++
					continue
				}
			}

			if lk.CarriedForward && needsSnap {
				res.CarriedForwardDecisions++
				o.CarriedForward = true
			}
			if lk.ErrorFallback && needsSnap {
				res.ErrorFallbackDecisions++
				o.ErrorFallback = true
			}
			if lk.CrossFormat && needsSnap {
				res.CrossFormatDecisions++
				o.CrossFormat = true
				if lk.EstimationReason == "cross_format_legacy_to_v1" {
					res.UsedCrossFormatL2V1 = true
				} else {
					res.UsedCrossFormatV1ToL = true
				}
			}

			// Handle invalid_hint recorded when Selector was off (design.md §5.2).
			if reg.AdmissionRequest.InvalidHint && rc.Cfg.Selector.EffectiveMode() != config.SelectorModeOff {
				o.Rejected = true
				o.Reason = "invalid_hint: unsupported role or weight"
				continue
			}

			var parent, reviewOf *store.Job
			if reg.ParentID != nil && *reg.ParentID > 0 {
				parent = ds.ReferencedJobs[*reg.ParentID]
			}
			if reg.AdmissionRequest.ReviewOfJobID > 0 {
				reviewOf = ds.ReferencedJobs[reg.AdmissionRequest.ReviewOfJobID]
			}

			// Reconstruct CreateJobParams from AdmissionRequest + non-mutated metadata.
			params := store.CreateJobParams{
				Agent:         reg.AdmissionRequest.Agent,
				Model:         reg.AdmissionRequest.Model,
				Pool:          reg.AdmissionRequest.Pool,
				AltPools:      slices.Clone(reg.AdmissionRequest.AltPools),
				Effort:        reg.AdmissionRequest.Effort,
				ParentID:      reg.ParentID,
				Host:          reg.Host,
				Project:       reg.Project,
				Priority:      reg.Priority,
				SessionSource: reg.SessionSource,
			}
			// Infer ProjectInherited (design-review.md finding 2): clear params.Project so
			// DecidePure re-inherits in.Parent.Project without triggering ProjectAllowed.
			if reg.Project != "" && parent != nil && reg.Project == parent.Project {
				params.Project = ""
				res.UsedInheritedProject = true
			}

			policy := admission.Policy{
				GateMode:          rc.Cfg.Quota.EffectiveGateMode(),
				SelectorMode:      rc.Cfg.Selector.EffectiveMode(),
				UsageFormat:       lk.EffectiveFormat,
				StaleAfter:        rc.Cfg.Quota.EffectiveStaleAfter(),
				Pace:              rc.Cfg.Quota.Pace,
				Pools:             rc.Cfg.Pools,
				ProjectBudgetMode: rc.Cfg.Quota.ProjectBudget.EffectiveMode(),
				Projects:          rc.Cfg.Projects,
				ProjectLimits:     rc.Cfg.Scheduling.ProjectLimits,
				SelectorTable:     rc.SelectorTable,
				PaceApply:         rc.PaceApply,
			}

			// Non-nil load map contract (design-review.md finding 6).
			paceActive := policy.Pace.ShadowEnabled() || policy.PaceApply
			var selLoad, gateLoad map[string]int
			if paceActive {
				selLoad = make(map[string]int, len(simActiveLoad))
				gateLoad = make(map[string]int, len(simActiveLoad))
				for k, v := range simActiveLoad {
					selLoad[k] = v
					gateLoad[k] = v
				}
			}

			var resolveAlt func(string, []string) []string
			if len(rc.AltPoolOverrides) > 0 {
				resolveAlt = func(primary string, existing []string) []string {
					return ApplyAltPoolOverrides(rc.AltPoolOverrides, primary, existing)
				}
			}

			in := admission.DecideInput{
				Policy:           policy,
				Now:              t.UTC(),
				Request:          admission.Request{Params: params, Role: reg.AdmissionRequest.Role, Weight: reg.AdmissionRequest.Weight, HasSession: reg.AdmissionRequest.HasSession, ReviewOf: reviewOf},
				Parent:           parent,
				Snapshot:         lk.Snap,
				SnapshotErr:      lk.SnapErr,
				Cooldowns:        currentCooldownMap(),
				Budgets:          computeBudgetsAt(t, reg.Project),
				SelectorPaceLoad: selLoad,
				GatePaceLoad:     gateLoad,
				CheckModelLaunch: checkModelLaunch,
				ResolveAltPools:  resolveAlt,
			}

			out := admission.DecidePure(in)

			// Apply in-memory recovered cooldown pools (matching live RecoverCooldowns).
			if len(out.RecoveredCooldownPools) > 0 {
				for _, rp := range out.RecoveredCooldownPools {
					delete(cooldowns, rp)
				}
				dispatchClaimQueue(t)
			}

			if needsSnap && lk.EstimationReason != "" {
				o.Estimated = true
				o.HoldEstimated = true
				o.EstimationReasons = appendUniqueStr(o.EstimationReasons, lk.EstimationReason)
			}
			// Check if any altered cooldown affected evaluated pools.
			if out.GateEval != nil {
				for _, pe := range out.GateEval.Pools {
					if entry, ok := cooldowns[pe.Pool]; ok && entry.alteredEstimated {
						o.Estimated = true
						o.HoldEstimated = true
						o.EstimationReasons = appendUniqueStr(o.EstimationReasons, "cooldown_retry_after_unknown")
					}
				}
			}

			switch out.Decision.Kind {
			case admission.KindReject:
				o.Rejected = true
				if out.Decision.Reject != nil {
					o.Reason = out.Decision.Reject.Error()
				}
			case admission.KindHold:
				o.Held = true
				o.StillHeld = true
				o.Pool = out.Decision.HoldPool
				o.Agent = out.Decision.Params.Agent
				o.Model = out.Decision.Params.Model
				o.Effort = out.Decision.Params.Effort
				o.Reason = out.Decision.HoldReason
				heldQueue = append(heldQueue, &simHeldEntry{
					seq:         nextSeq,
					regIdx:      idx,
					heldAt:      t,
					pool:        out.Decision.HoldPool,
					altPools:    slices.Clone(out.Decision.HoldAltPools),
					params:      out.Decision.Params,
					priority:    reg.Priority,
					project:     out.Decision.Params.Project,
					parentID:    reg.ParentID,
					recJob:      reg.Job,
					estReasons:  slices.Clone(o.EstimationReasons),
					crossFormat: o.CrossFormat,
				})
				nextSeq++
				scheduleSweep(nextSweepAfter(from, t, interval))
			case admission.KindCreate:
				selPool := resolvePool(out.Decision.Params.Pool, out.Decision.Params.Agent, out.Decision.Params.Model)
				o.Held = false
				o.Pool = selPool
				o.Agent = out.Decision.Params.Agent
				o.Model = out.Decision.Params.Model
				o.Effort = out.Decision.Params.Effort
				hw := 0.0
				o.HoldWaitSeconds = &hw
				if out.Decision.Gate != nil {
					o.Reason = out.Decision.Gate.Reason
				}
				dur, durSrc, durEst := resolveDuration(o.Agent, o.Model, selPool, o.Effort, reg.Job)
				o.ExecSource = durSrc
				o.ExecEstimated = durEst
				attributeConsumption(o, o.Agent, o.Model, selPool, o.Effort, reg.Job)
				var jobID int64
				if reg.Job != nil {
					jobID = reg.Job.ID
				}
				aj := &simActiveJob{
					key:        "reg:" + int64Str(int64(idx)),
					regIdx:     idx,
					jobID:      jobID,
					pool:       selPool,
					agent:      o.Agent,
					model:      o.Model,
					effort:     o.Effort,
					priority:   reg.Priority,
					createdAt:  t,
					readyAt:    t,
					parentID:   reg.ParentID,
					execDur:    dur,
					execSource: durSrc,
					execEst:    durEst,
					recJob:     reg.Job,
				}
				enqueueJob(aj, t)
			}
		}
	}

	// Finalize any entries still held at t = to (mark hold_wait as nil / censored).
	for _, h := range heldQueue {
		if h.regIdx >= 0 {
			o := &res.Outcomes[h.regIdx]
			o.StillHeld = true
			for _, er := range h.estReasons {
				o.EstimationReasons = appendUniqueStr(o.EstimationReasons, er)
			}
			if len(o.EstimationReasons) > 0 {
				o.Estimated = true
				o.HoldEstimated = true
			}
		}
	}
	return res
}

func registrationRequiresSnapshot(reg *store.SimRegistration, cfg *config.Config, altOverrides map[string][]string) bool {
	gateMode := cfg.Quota.EffectiveGateMode()
	selMode := cfg.Selector.EffectiveMode()
	if gateMode == config.GateModeOff && selMode == config.SelectorModeOff {
		return false
	}
	ar := reg.AdmissionRequest
	if ar == nil {
		return false
	}
	// If Selector will run (mode != off and not both agent & model explicit), Selector reads snapshot
	// unless all table candidates are unmeasured — conservatively treat as needing snapshot when selector runs.
	if selMode != config.SelectorModeOff && (strings.TrimSpace(ar.Agent) == "" || strings.TrimSpace(ar.Model) == "") {
		return true
	}
	if gateMode == config.GateModeOff {
		return false
	}
	primary := strings.TrimSpace(ar.Pool)
	if primary == "" {
		primary = quota.ResolvePoolByAppliesTo(cfg.Pools, ar.Agent, ar.Model)
	}
	alts := ar.AltPools
	if len(altOverrides) > 0 {
		alts = ApplyAltPoolOverrides(altOverrides, primary, alts)
	}
	if primary == "" && len(alts) == 0 {
		return false
	}
	if cfgPool, ok := cfg.Pools[primary]; ok && cfgPool.Unmeasured {
		return false
	}
	if quota.AllCandidatesUnmeasured(primary, alts, cfg.Pools) {
		return false
	}
	return true
}

func nextSweepAfter(from, after time.Time, interval time.Duration) time.Time {
	if after.Before(from) {
		return from.Add(interval)
	}
	elapsed := after.Sub(from)
	k := elapsed/interval + 1
	return from.Add(k * interval)
}

func nextSweepAtOrAfter(from, target time.Time, interval time.Duration) time.Time {
	if !target.After(from) {
		return from.Add(interval)
	}
	elapsed := target.Sub(from)
	k := (elapsed + interval - 1) / interval
	if k < 1 {
		k = 1
	}
	return from.Add(k * interval)
}

func cooldownPoliciesEqual(a, b config.CooldownPolicy) bool {
	return a.Enabled == b.Enabled &&
		a.Initial == b.Initial &&
		a.Max == b.Max &&
		a.Multiplier == b.Multiplier &&
		a.StreakResetAfter == b.StreakResetAfter
}

func computeCooldownBackoff(p config.CooldownPolicy, hits int) time.Duration {
	if hits <= 1 {
		return p.Initial
	}
	backoff := float64(p.Initial) * math.Pow(p.Multiplier, float64(hits-1))
	if backoff >= float64(p.Max) {
		return p.Max
	}
	return time.Duration(backoff)
}

func appendUniqueStr(s []string, v string) []string {
	if v == "" || slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

func int64Str(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func medianFloat(vals []float64) float64 {
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	return percentile(sorted, 0.50)
}
