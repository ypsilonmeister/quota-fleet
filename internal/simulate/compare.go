package simulate

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Run executes the simulation against ds and returns a versioned comparison Report.
func Run(ds *store.SimDataset, opts Options) (*Report, error) {
	if ds == nil {
		return nil, fmt.Errorf("simulate: dataset is nil")
	}
	if opts.BaseConfig == nil {
		return nil, fmt.Errorf("simulate: base config is nil")
	}
	candCfg := opts.CandidateConfig
	if candCfg == nil {
		candCfg = opts.BaseConfig
	}
	baseMode := opts.BaselineMode
	if baseMode == "" {
		baseMode = BaselineRecorded
	}
	missingMode := opts.MissingSnapshotMode
	if missingMode == "" {
		missingMode = MissingSnapshotSkip
	}
	formatMode := opts.SnapshotFormatMode
	if formatMode == "" {
		formatMode = FormatModeRecorded
	}

	tl := BuildSnapshotTimeline(ds.WindowFrom, ds.WindowTo, ds.Snapshots)

	resolveCandPool := func(pool, agent, model string) string {
		pool = strings.TrimSpace(pool)
		if pool != "" {
			return pool
		}
		return quota.ResolvePoolByAppliesTo(candCfg.Pools, agent, model)
	}
	resolveBasePool := func(pool, agent, model string) string {
		pool = strings.TrimSpace(pool)
		if pool != "" {
			return pool
		}
		return quota.ResolvePoolByAppliesTo(opts.BaseConfig.Pools, agent, model)
	}

	refCand := buildReferenceTables(ds.HistoricalDoneJobs, resolveCandPool)
	candRun := runSimulation(ds, tl, runConfig{
		BaseCfg:          opts.BaseConfig,
		Cfg:              candCfg,
		PaceApply:        opts.CandidatePaceApply,
		SelectorTable:    opts.SelectorTable,
		AltPoolOverrides: opts.AltPoolOverrides,
		IgnoreCooldown:   opts.IgnoreCooldown,
		MissingMode:      missingMode,
		FormatMode:       formatMode,
	}, refCand)

	var baseRun *simRunResult
	if baseMode == BaselineConfig {
		refBase := buildReferenceTables(ds.HistoricalDoneJobs, resolveBasePool)
		baseRun = runSimulation(ds, tl, runConfig{
			BaseCfg:     opts.BaseConfig,
			Cfg:         opts.BaseConfig,
			MissingMode: missingMode,
			FormatMode:  formatMode,
		}, refBase)
	} else {
		baseRun = buildRecordedBaseline(ds, resolveBasePool, refCand)
	}

	// Build aligned list of replayed registration pairs.
	type pair struct {
		base regOutcome
		cand regOutcome
	}
	var pairs []pair
	for i := range candRun.Outcomes {
		co := candRun.Outcomes[i]
		bo := baseRun.Outcomes[i]
		if co.Skipped || bo.Skipped {
			continue
		}
		pairs = append(pairs, pair{base: bo, cand: co})
	}

	gaps := tl.Gaps()
	gapReports := make([]GapReport, 0, len(gaps))
	for i, g := range gaps {
		aff := 0
		if i < len(candRun.GapAffected) {
			aff = candRun.GapAffected[i]
		}
		gapReports = append(gapReports, GapReport{
			Start:                 g.Start,
			End:                   g.End,
			DurationSeconds:       round3(g.End.Sub(g.Start).Seconds()),
			AffectedRegistrations: aff,
		})
	}

	spans := tl.Spans()
	for i := range spans {
		if i < len(candRun.SpanRegistrations) {
			spans[i].Registrations = candRun.SpanRegistrations[i]
		}
	}
	formatsSeen := tl.FormatsSeen()
	mixedPeriod := len(formatsSeen) > 1

	baseOutcomes := make([]regOutcome, len(pairs))
	candOutcomes := make([]regOutcome, len(pairs))
	for i, p := range pairs {
		baseOutcomes[i] = p.base
		candOutcomes[i] = p.cand
	}

	holdDiff, poolDiff, waitDiff := computeThreeAxes(baseOutcomes, candOutcomes, baseMode)
	execCons := computeExecAndConsumption(baseOutcomes, candOutcomes)

	report := &Report{
		SchemaVersion:       SchemaVersion,
		Window:              WindowInfo{From: ds.WindowFrom, To: ds.WindowTo},
		BaselineMode:        baseMode,
		MissingSnapshotMode: missingMode,
		SnapshotFormatMode:  formatMode,
		PolicySummary: PolicySummaryDiff{
			Baseline:  summarizePolicy(opts.BaseConfig, false, false, false, nil),
			Candidate: summarizePolicy(candCfg, opts.CandidatePaceApply, opts.IgnoreCooldown, opts.SelectorTable != nil, opts.AltPoolOverrides),
		},
		Coverage: CoverageReport{
			TotalRegistrations:        len(ds.Registrations),
			ReplayedRegistrations:     len(pairs),
			SkippedNoAdmissionRequest: candRun.SkippedNoAdmission,
			SkippedUnobservedSnapshot: candRun.SkippedUnobserved,
			SkippedFormatMismatch:     candRun.SkippedFormatMismatch,
			CarriedForwardDecisions:   candRun.CarriedForwardDecisions,
			ErrorFallbackDecisions:    candRun.ErrorFallbackDecisions,
			InitialHeldBacklog:        len(ds.InitialHeldBacklog),
			CoverageRatio:             round3(tl.CoverageRatio()),
			MissingSnapshotGaps:       gapReports,
			FormatMismatchSpans:       candRun.FormatMismatchSpans,
		},
		FormatSummary: FormatSummaryReport{
			MixedPeriod:          mixedPeriod,
			FormatsSeen:          formatsSeen,
			Spans:                spans,
			CrossFormatDecisions: candRun.CrossFormatDecisions,
		},
		HoldRelease:             holdDiff,
		SelectedPool:            poolDiff,
		WaitTime:                waitDiff,
		ExecutionAndConsumption: execCons,
		Assumptions: []string{
			"usage_snapshot_history is treated as exogenous (pool redirections do not synthetically alter recorded remaining percentages)",
			"historical cooldown_events are treated as exogenous pool events",
			"usage_snapshot_history is polled every gate_check_interval (sub-poll lag <= poll_seconds vs synchronous POST /jobs)",
		},
		Uncertainties: []string{},
		Warnings:      []string{},
	}

	if mixedPeriod {
		report.ByFormat = make(map[string]FormatBreakdown, len(formatsSeen))
		for _, f := range formatsSeen {
			var bSub, cSub []regOutcome
			for _, p := range pairs {
				if p.cand.SnapshotFormat == f {
					bSub = append(bSub, p.base)
					cSub = append(cSub, p.cand)
				}
			}
			hd, pd, wd := computeThreeAxes(bSub, cSub, baseMode)
			report.ByFormat[f] = FormatBreakdown{
				HoldRelease:  hd,
				SelectedPool: pd,
				WaitTime:     wd,
			}
		}
	}

	if opts.IncludeDetails {
		var diffs []RegistrationDiff
		for _, p := range pairs {
			d := RegistrationDiff{
				RegistrationID:    p.cand.RegistrationID,
				RegisteredAt:      p.cand.RegisteredAt,
				SnapshotFormat:    p.cand.SnapshotFormat,
				Baseline:          toSideOutcome(p.base),
				Candidate:         toSideOutcome(p.cand),
				Estimated:         p.cand.Estimated,
				EstimationReasons: p.cand.EstimationReasons,
			}
			if d.EstimationReasons == nil {
				d.EstimationReasons = []string{}
			}
			diffs = append(diffs, d)
		}
		if opts.MaxDiffs > 0 && len(diffs) > opts.MaxDiffs {
			diffs = diffs[:opts.MaxDiffs]
		}
		report.Diffs = diffs
	}

	// Populate uncertainties and warnings cleanly.
	if candRun.UsedCrossFormatL2V1 {
		report.Uncertainties = append(report.Uncertainties,
			"cross_format_legacy_to_v1: Legacy rows lack per-pool collector error, independent per-pool measured_at, reset_at_approx, and short.applicable=false; missing 5h text triggers v1 short_window_missing fail-closed holds")
	}
	if candRun.UsedCrossFormatV1ToL {
		report.Uncertainties = append(report.Uncertainties,
			"cross_format_v1_to_legacy: Schema v1 rows projected to Legacy (collector error with weekly=null omitted as pool_not_found rather than 0% exhausted)")
	}
	if candRun.UsedAlteredCooldown {
		report.Uncertainties = append(report.Uncertainties,
			"cooldown_retry_after_unknown: cooldown_events does not distinguish provider retry_after from configured backoff; altered cooldown policy recomputes backoff")
	}
	if candRun.UsedInheritedProject {
		report.Uncertainties = append(report.Uncertainties,
			"project_inherited_inferred: jobs.admission_request does not store project_inherited; child jobs matching parent.project were treated as inherited")
	}
	for _, u := range ds.Unsupported {
		report.Warnings = append(report.Warnings, fmt.Sprintf("database lacks %s (older schema); affected features degraded", u))
	}
	if len(gapReports) > 0 && candRun.SkippedUnobserved > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d registration(s) skipped due to unobserved snapshot gap(s) (mode=%s)", candRun.SkippedUnobserved, missingMode))
	}
	if candRun.SkippedNoAdmission > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d registration(s) skipped due to missing admission_request (direct or pre-PR #227)", candRun.SkippedNoAdmission))
	}
	if candRun.SkippedFormatMismatch > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d registration(s) skipped due to snapshot format mismatch (mode=strict)", candRun.SkippedFormatMismatch))
	}

	return report, nil
}

func summarizePolicy(cfg *config.Config, paceApply, ignoreCooldown, customTable bool, altOverrides map[string][]string) PolicySummary {
	paceMode := strings.TrimSpace(cfg.Quota.Pace.Mode)
	if paceMode == "" {
		paceMode = "off"
	}
	if paceApply {
		paceMode = "apply"
	}
	var altsCopy map[string][]string
	if len(altOverrides) > 0 {
		altsCopy = make(map[string][]string, len(altOverrides))
		for k, v := range altOverrides {
			altsCopy[k] = slices.Clone(v)
		}
	}
	return PolicySummary{
		GateMode:                 cfg.Quota.EffectiveGateMode(),
		SelectorMode:             cfg.Selector.EffectiveMode(),
		UsageFormat:              cfg.Quota.EffectiveUsageFormat(),
		StaleAfterSeconds:        int64(cfg.Quota.EffectiveStaleAfter().Seconds()),
		GateCheckIntervalSeconds: int64(cfg.Quota.EffectiveGateCheckInterval().Seconds()),
		PaceMode:                 paceMode,
		PaceUrgent:               cfg.Quota.Pace.EffectiveUrgentPace(),
		PaceTie:                  cfg.Quota.Pace.EffectiveTie(),
		ProjectBudgetMode:        cfg.Quota.ProjectBudget.EffectiveMode(),
		CooldownIgnored:          ignoreCooldown,
		CustomSelectorTable:      customTable,
		AltPoolOverrides:         altsCopy,
	}
}

func buildRecordedBaseline(ds *store.SimDataset, resolvePool func(pool, agent, model string) string, ref referenceTables) *simRunResult {
	out := &simRunResult{
		Outcomes: make([]regOutcome, len(ds.Registrations)),
	}
	for i, reg := range ds.Registrations {
		o := regOutcome{
			RegIdx:         i,
			RegistrationID: reg.RegistrationID,
			RegisteredAt:   reg.RegisteredAt,
			ManualNotes:    slices.Clone(reg.ManualNotes),
			WeeklySource:   "unmeasurable",
			ShortSource:    "unmeasurable",
		}
		if reg.RecordedHeld {
			o.Held = true
			switch reg.RecordedHeldStatus {
			case store.HeldStatusReleased:
				o.ReleasedAt = reg.RecordedReleasedAt
				if reg.RecordedReleasedAt != nil {
					hw := reg.RecordedReleasedAt.Sub(reg.RegisteredAt).Seconds()
					if hw < 0 {
						hw = 0
					}
					o.HoldWaitSeconds = &hw
				}
				o.Pool = reg.RecordedReleasedPool
				if o.Pool == "" && reg.Job != nil {
					o.Pool = resolvePool(reg.Job.Pool, reg.Job.Agent, reg.Job.Model)
				}
			case store.HeldStatusCancelled:
				o.CancelledWhileHeld = true
				o.Pool = reg.RequestedPool
			default:
				o.StillHeld = true
				o.Pool = reg.RequestedPool
			}
		} else {
			o.Held = false
			hw := 0.0
			o.HoldWaitSeconds = &hw
			if reg.Job != nil {
				o.Pool = resolvePool(reg.Job.Pool, reg.Job.Agent, reg.Job.Model)
			} else {
				o.Pool = resolvePool(reg.RequestedPool, reg.RequestedAgent, reg.RequestedModel)
			}
		}

		if reg.Job != nil {
			o.Agent = reg.Job.Agent
			o.Model = reg.Job.Model
			o.Effort = reg.Job.Effort
			if reg.Job.ClaimedAt != nil && !reg.Job.ClaimedAt.IsZero() {
				tw := reg.Job.ClaimedAt.Sub(reg.RegisteredAt).Seconds()
				if tw < 0 {
					tw = 0
				}
				o.TotalWaitSeconds = &tw
				if o.HoldWaitSeconds != nil {
					qw := tw - *o.HoldWaitSeconds
					if qw < 0 {
						qw = 0
					}
					o.QueueWaitSeconds = &qw
				}
			}
			// Recorded #108 consumption (fall back to group median if unrecorded, matching candidate).
			if o.Pool != "" {
				if reg.Job.UsageExcluded == "" && reg.Job.UsageDelta != nil {
					if !reg.Job.UsageDelta.WeeklyUnchanged && reg.Job.UsageDelta.WeeklySkipReason == "" && reg.Job.UsageDelta.WeeklyUsedPct != nil {
						v := *reg.Job.UsageDelta.WeeklyUsedPct
						o.WeeklyUsed = &v
						o.WeeklySource = "recorded"
					}
					if !reg.Job.UsageDelta.ShortUnchanged && reg.Job.UsageDelta.ShortSkipReason == "" && reg.Job.UsageDelta.ShortUsedPct != nil {
						v := *reg.Job.UsageDelta.ShortUsedPct
						o.ShortUsed = &v
						o.ShortSource = "recorded"
					}
				}
				if med, ok := ref.usageExact[durationKey{agent: o.Agent, model: o.Model, pool: o.Pool, effort: o.Effort}]; ok {
					if o.WeeklySource == "unmeasurable" && med.weekly != nil {
						v := *med.weekly
						o.WeeklyUsed = &v
						o.WeeklySource = "estimated_group_median"
					}
					if o.ShortSource == "unmeasurable" && med.short != nil {
						v := *med.short
						o.ShortUsed = &v
						o.ShortSource = "estimated_group_median"
					}
				}
			}
		} else {
			o.Agent = reg.RequestedAgent
			o.Model = reg.RequestedModel
			o.Effort = reg.RequestedEffort
		}
		out.Outcomes[i] = o
	}
	return out
}

func computeThreeAxes(base, cand []regOutcome, baseMode string) (HoldReleaseDiff, SelectedPoolDiff, WaitTimeDiff) {
	var (
		bCounts, cCounts HoldCounts
		trans            HoldTransitions
		relDiffs         []float64
		relEarlier       int
		relLater         int
		relUnchanged     int
		relEst           int

		changedPool   int
		unchangedPool int
		byPool        = make(map[string]PoolCountDiff)
		transMap      = make(map[[2]string]int)

		bHoldAll, cHoldAll   []float64
		bHoldOnly, cHoldOnly []float64
		holdEstCount         int
		bTotalAll, cTotalAll []float64
	)

	for i := range cand {
		b := base[i]
		c := cand[i]

		// Hold/Release counts
		if b.Rejected {
			bCounts.Rejected++
		} else if b.Held {
			bCounts.Held++
			if b.ReleasedAt != nil {
				bCounts.Released++
			} else if b.CancelledWhileHeld {
				bCounts.CancelledWhileHeld++
			} else if b.StillHeld {
				bCounts.StillHeld++
			}
		}
		if c.Rejected {
			cCounts.Rejected++
		} else if c.Held {
			cCounts.Held++
			if c.ReleasedAt != nil {
				cCounts.Released++
			} else if c.CancelledWhileHeld {
				cCounts.CancelledWhileHeld++
			} else if c.StillHeld {
				cCounts.StillHeld++
			}
		}

		// Transitions (non-rejected)
		if !b.Rejected && !c.Rejected {
			switch {
			case b.Held && !c.Held:
				trans.HeldToPass++
			case !b.Held && c.Held:
				trans.PassToHeld++
			case b.Held && c.Held:
				trans.HeldInBoth++
			default:
				trans.PassInBoth++
			}
		}

		// Release-time diff (when held & released in both)
		if b.Held && c.Held && b.ReleasedAt != nil && c.ReleasedAt != nil {
			diffSec := round3(c.ReleasedAt.Sub(*b.ReleasedAt).Seconds())
			relDiffs = append(relDiffs, diffSec)
			switch {
			case diffSec < 0:
				relEarlier++
			case diffSec > 0:
				relLater++
			default:
				relUnchanged++
			}
			if c.HoldEstimated {
				relEst++
			}
		}

		// Selected pool diff (for non-rejected registrations with an assigned pool)
		bp, cp := b.Pool, c.Pool
		if !b.Rejected && bp != "" {
			e := byPool[bp]
			e.Baseline++
			byPool[bp] = e
		}
		if !c.Rejected && cp != "" {
			e := byPool[cp]
			e.Candidate++
			byPool[cp] = e
		}
		if !b.Rejected && !c.Rejected && (bp != "" || cp != "") {
			if bp != cp {
				changedPool++
				transMap[[2]string{bp, cp}]++
			} else {
				unchangedPool++
			}
		}

		// Wait-time distributions
		if !b.Rejected && b.HoldWaitSeconds != nil {
			bHoldAll = append(bHoldAll, *b.HoldWaitSeconds)
			if b.Held {
				bHoldOnly = append(bHoldOnly, *b.HoldWaitSeconds)
			}
		}
		if !c.Rejected && c.HoldWaitSeconds != nil {
			cHoldAll = append(cHoldAll, *c.HoldWaitSeconds)
			if c.Held {
				cHoldOnly = append(cHoldOnly, *c.HoldWaitSeconds)
			}
			if c.HoldEstimated {
				holdEstCount++
			}
		}
		if !b.Rejected && b.TotalWaitSeconds != nil {
			bTotalAll = append(bTotalAll, *b.TotalWaitSeconds)
		}
		if !c.Rejected && c.TotalWaitSeconds != nil {
			cTotalAll = append(cTotalAll, *c.TotalWaitSeconds)
		}
	}

	for pool, d := range byPool {
		d.Delta = d.Candidate - d.Baseline
		byPool[pool] = d
	}
	poolTrans := make([]PoolTransition, 0, len(transMap))
	for k, cnt := range transMap {
		poolTrans = append(poolTrans, PoolTransition{From: k[0], To: k[1], Count: cnt})
	}
	sort.Slice(poolTrans, func(i, j int) bool {
		if poolTrans[i].Count != poolTrans[j].Count {
			return poolTrans[i].Count > poolTrans[j].Count
		}
		if poolTrans[i].From != poolTrans[j].From {
			return poolTrans[i].From < poolTrans[j].From
		}
		return poolTrans[i].To < poolTrans[j].To
	})

	holdDiff := HoldReleaseDiff{
		Baseline:  bCounts,
		Candidate: cCounts,
		Delta: HoldDelta{
			Held:      cCounts.Held - bCounts.Held,
			Released:  cCounts.Released - bCounts.Released,
			StillHeld: cCounts.StillHeld - bCounts.StillHeld,
			Rejected:  cCounts.Rejected - bCounts.Rejected,
		},
		Transitions: trans,
		ReleaseTimeDiffSeconds: ReleaseTimeDiff{
			ComparedCount:  len(relDiffs),
			EarlierCount:   relEarlier,
			LaterCount:     relLater,
			UnchangedCount: relUnchanged,
			EstimatedCount: relEst,
			Distribution:   computeDistribution(relDiffs),
		},
	}

	poolDiff := SelectedPoolDiff{
		ChangedCount:   changedPool,
		UnchangedCount: unchangedPool,
		ByPool:         byPool,
		Transitions:    poolTrans,
	}

	bHoldStats := computeDistribution(bHoldAll)
	cHoldStats := computeDistribution(cHoldAll)
	bTotalStats := computeDistribution(bTotalAll)
	cTotalStats := computeDistribution(cTotalAll)

	waitNote := "includes simulated limits.max_claimed queue wait"
	if baseMode == BaselineRecorded {
		waitNote = "candidate includes simulated limits.max_claimed queue wait; baseline uses recorded claimed_at when available"
	}

	waitDiff := WaitTimeDiff{
		HoldWaitSeconds: HoldWaitSection{
			Baseline:     bHoldStats,
			Candidate:    cHoldStats,
			DeltaSeconds: diffWaitStats(bHoldStats, cHoldStats),
			HeldOnly: HeldOnlyWait{
				Baseline:  computeDistribution(bHoldOnly),
				Candidate: computeDistribution(cHoldOnly),
			},
			EstimatedCount: holdEstCount,
		},
		TotalWaitSeconds: TotalWaitSection{
			Estimated:      true,
			EstimationNote: waitNote,
			Baseline:       bTotalStats,
			Candidate:      cTotalStats,
			DeltaSeconds:   diffWaitStats(bTotalStats, cTotalStats),
		},
	}
	return holdDiff, poolDiff, waitDiff
}

func computeExecAndConsumption(base, cand []regOutcome) ExecutionConsumptionReport {
	var durSummary ExecutionDurationSummary
	type poolAcc struct {
		wSum             float64
		wAny             bool
		sSum             float64
		sAny             bool
		recordedJobs     int
		estimatedJobs    int
		unmeasurableJobs int
	}
	bPools := make(map[string]*poolAcc)
	cPools := make(map[string]*poolAcc)
	poolSet := make(map[string]struct{})

	addSide := func(m map[string]*poolAcc, o regOutcome) {
		if o.Rejected || o.StillHeld || o.CancelledWhileHeld || o.Pool == "" {
			return
		}
		poolSet[o.Pool] = struct{}{}
		acc := m[o.Pool]
		if acc == nil {
			acc = &poolAcc{}
			m[o.Pool] = acc
		}
		if o.WeeklyUsed != nil {
			acc.wSum += *o.WeeklyUsed
			acc.wAny = true
		}
		if o.ShortUsed != nil {
			acc.sSum += *o.ShortUsed
			acc.sAny = true
		}
		switch {
		case o.WeeklySource == "recorded" || o.ShortSource == "recorded":
			if o.WeeklySource == "estimated_group_median" || o.ShortSource == "estimated_group_median" {
				acc.estimatedJobs++
			} else {
				acc.recordedJobs++
			}
		case o.WeeklySource == "estimated_group_median" || o.ShortSource == "estimated_group_median":
			acc.estimatedJobs++
		default:
			acc.unmeasurableJobs++
		}
	}

	for i := range cand {
		co := cand[i]
		bo := base[i]
		if !co.Rejected && !co.StillHeld {
			switch co.ExecSource {
			case "recorded_completed_at", "recorded_usage_end":
				durSummary.RecordedCount++
			case "recorded_terminal_non_done", "estimated_group_median":
				durSummary.EstimatedCount++
			case "unmeasurable":
				durSummary.UnmeasurableCount++
			}
		}
		addSide(bPools, bo)
		addSide(cPools, co)
	}

	toSummary := func(acc *poolAcc) PoolConsumptionSummary {
		if acc == nil {
			return PoolConsumptionSummary{Status: "unmeasurable"}
		}
		s := PoolConsumptionSummary{
			Status:           "unmeasurable",
			RecordedJobs:     acc.recordedJobs,
			EstimatedJobs:    acc.estimatedJobs,
			UnmeasurableJobs: acc.unmeasurableJobs,
			Estimated:        acc.estimatedJobs > 0 || acc.unmeasurableJobs > 0,
		}
		if acc.wAny || acc.sAny {
			s.Status = "ok"
			if acc.wAny {
				v := round3(acc.wSum)
				s.WeeklyPctSum = &v
			}
			if acc.sAny {
				v := round3(acc.sSum)
				s.ShortPctSum = &v
			}
		}
		return s
	}

	consByPool := make(map[string]PoolConsumptionPair, len(poolSet))
	for pool := range poolSet {
		consByPool[pool] = PoolConsumptionPair{
			Baseline:  toSummary(bPools[pool]),
			Candidate: toSummary(cPools[pool]),
		}
	}

	return ExecutionConsumptionReport{
		ExecutionDuration: durSummary,
		ConsumptionByPool: consByPool,
	}
}

func toSideOutcome(o regOutcome) SideOutcome {
	return SideOutcome{
		Held:               o.Held,
		StillHeld:          o.StillHeld,
		CancelledWhileHeld: o.CancelledWhileHeld,
		Rejected:           o.Rejected,
		ReleasedAt:         o.ReleasedAt,
		Pool:               o.Pool,
		Agent:              o.Agent,
		Model:              o.Model,
		HoldWaitSeconds:    o.HoldWaitSeconds,
		TotalWaitSeconds:   o.TotalWaitSeconds,
		Reason:             o.Reason,
		ManualNotes:        o.ManualNotes,
	}
}

func computeDistribution(vals []float64) DistributionStats {
	n := len(vals)
	if n == 0 {
		return DistributionStats{Status: "unmeasurable", SampleCount: 0}
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	minV := round3(sorted[0])
	p25 := round3(percentile(sorted, 0.25))
	med := round3(percentile(sorted, 0.50))
	p75 := round3(percentile(sorted, 0.75))
	p90 := round3(percentile(sorted, 0.90))
	maxV := round3(sorted[n-1])
	return DistributionStats{
		Status:      "ok",
		SampleCount: n,
		Min:         &minV,
		P25:         &p25,
		Median:      &med,
		P75:         &p75,
		P90:         &p90,
		Max:         &maxV,
	}
}

func diffWaitStats(b, c DistributionStats) WaitDeltaSeconds {
	var out WaitDeltaSeconds
	if b.Median != nil && c.Median != nil {
		v := round3(*c.Median - *b.Median)
		out.Median = &v
	}
	if b.P90 != nil && c.P90 != nil {
		v := round3(*c.P90 - *b.P90)
		out.P90 = &v
	}
	if b.Max != nil && c.Max != nil {
		v := round3(*c.Max - *b.Max)
		out.Max = &v
	}
	return out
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
