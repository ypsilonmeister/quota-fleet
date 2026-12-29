package admission

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Policy holds immutable admission configuration shared by live admission,
// plan --dry-run (#122), and replay (#112).
type Policy struct {
	GateMode     string
	SelectorMode string
	UsageFormat  string
	StaleAfter   time.Duration
	Pace         config.PaceConfig
	Pools        map[string]config.PoolConfig
	// ProjectBudgetMode is quota.project_budget.mode; Projects are the declared names.
	ProjectBudgetMode string
	Projects          map[string]config.ProjectConfig
	// ProjectLimits is scheduling.project_limits; its names are accepted projects too.
	ProjectLimits config.ProjectLimitsConfig
	// SelectorTable optionally overrides the built-in Selector candidate table (simulate only).
	SelectorTable map[string]map[string][]selector.Candidate
	// PaceApply promotes pace ranking winners to active selection in Selector and Gate (simulate only).
	PaceApply bool
}

func (p Policy) normalized() Policy {
	p.GateMode = strings.TrimSpace(p.GateMode)
	p.SelectorMode = strings.TrimSpace(p.SelectorMode)
	p.UsageFormat = strings.TrimSpace(p.UsageFormat)
	if p.GateMode == "" {
		p.GateMode = config.GateModeOff
	}
	if p.SelectorMode == "" {
		p.SelectorMode = config.SelectorModeOff
	}
	if p.UsageFormat == "" {
		p.UsageFormat = config.UsageFormatLegacy
	}
	if p.StaleAfter <= 0 {
		p.StaleAfter = config.DefaultQuotaStaleAfter
	}
	return p
}

func (p Policy) resolvePool(agent, model, pool string) string {
	reqPool := strings.TrimSpace(pool)
	if reqPool == "" {
		reqPool = quota.ResolvePoolByAppliesTo(p.Pools, agent, model)
	}
	return reqPool
}

func (p Policy) findUndefinedPools(primary string, altPools []string) []string {
	seen := make(map[string]struct{})
	var missing []string
	check := func(pool string) {
		pool = strings.TrimSpace(pool)
		if pool == "" {
			return
		}
		if _, ok := seen[pool]; ok {
			return
		}
		seen[pool] = struct{}{}
		if _, defined := p.Pools[pool]; !defined {
			missing = append(missing, pool)
		}
	}
	check(primary)
	for _, alt := range altPools {
		check(alt)
	}
	return missing
}

func (p Policy) definedPools() string {
	return strings.Join(slices.Sorted(maps.Keys(p.Pools)), ", ")
}

func (p Policy) validateRequest(req Request) error {
	if p.SelectorMode != config.SelectorModeOff && !selector.ValidRole(strings.TrimSpace(req.Role)) {
		return fmt.Errorf("%w: role is not supported (implement|review|judge|fix|publish|misc)", store.ErrInvalidInput)
	}
	if p.SelectorMode != config.SelectorModeOff && !selector.ValidWeight(strings.TrimSpace(req.Weight)) {
		return fmt.Errorf("%w: weight is not supported (light|standard|heavy)", store.ErrInvalidInput)
	}
	return nil
}

func (p Policy) validateExplicitPools(pool string, altPools []string) error {
	if p.UsageFormat != config.UsageFormatV1 || p.GateMode != config.GateModeEnforce {
		return nil
	}
	missing := p.findUndefinedPools(pool, altPools)
	if len(missing) > 0 {
		return fmt.Errorf("%w: unknown_pool (defined: %s)", store.ErrInvalidInput, p.definedPools())
	}
	return nil
}

// DecideInput supplies all pre-loaded observations needed for a deterministic, side-effect-free decision.
// No DB, file, clock, or network I/O is performed inside DecidePure / SelectPure / EvaluateGatePure.
type DecideInput struct {
	Policy      Policy
	Now         time.Time // UTC evaluation timestamp
	Request     Request
	Parent      *store.Job // pre-loaded parent when Request.Params.ParentID != nil (or ReviewOf)
	Snapshot    *quota.Snapshot
	SnapshotErr error
	Cooldowns   map[string]quota.CooldownState
	// PreserveCooldown keeps stored cooldowns active even when SnapshotRecovered is true.
	// Live admission and plan candidate evaluation both leave this false so Quota's in-memory
	// SnapshotRecovered check matches POST /jobs without writing to DB.
	PreserveCooldown bool
	// Budgets are the pools in which the request's project reached its cap.
	Budgets map[string]quota.BudgetState
	// SelectorPaceLoad and GatePaceLoad are split because live admission (EvaluateAgentChange)
	// and #112 replay may exclude a reassigned job from gate load while keeping full selector load.
	// Callers pass active pool load whenever pace.ShadowEnabled() and Snapshot is valid;
	// SelectPure applies the selector-only suppression (!parentFollowed && session_id == "") internally,
	// while EvaluateGatePure always applies GatePaceLoad when the gate passes.
	SelectorPaceLoad map[string]int
	GatePaceLoad     map[string]int
	Held             bool
	Reassign         bool
	// CheckModelLaunch is the static config-only lineage check (adapter.CheckModelLaunch(cfg, job)).
	// It performs no I/O or host probe; plan passes the same function as POST /jobs.
	CheckModelLaunch func(*store.Job) error
	// ResolveAltPools optionally transforms alt_pools after SelectPure resolves primaryPool
	// and before v1 enforce pool validation and EvaluateGatePure (simulate --alt-pools only;
	// nil in live serve and plan --dry-run).
	ResolveAltPools func(primaryPool string, existing []string) []string
}

// PureOutput exposes both the exact Admission Decision and structured diagnostics for plan (#122) and replay (#112).
type PureOutput struct {
	Decision               Decision
	SelectResult           *selector.Result      // nil when selector_mode=off or explicit agent+model bypassed selector
	GateEval               *quota.GateEvaluation // nil when gate_mode=off or no pool/alt_pools applied
	PaceRanking            *quota.PaceRanking    // non-nil when pace shadow ranking ran at gate evaluation
	ParentUsed             bool                  // true when fix/review consulted Parent
	RecoveredCooldownPools []string              // stored active cooldown pools treated as recovered in-memory
}

// RecoveredCooldownPools returns the sorted list of stored cooldown pools that are
// active at now and satisfy quota.SnapshotRecovered against snap without mutating state.
func RecoveredCooldownPools(policy Policy, now time.Time, snap *quota.Snapshot, snapErr error, cooldowns map[string]quota.CooldownState) []string {
	if snap == nil || snapErr != nil || len(cooldowns) == 0 {
		return nil
	}
	p := policy.normalized()
	nowUTC := now.UTC()
	evalOpts := quota.EvalOptions{
		Now:        nowUTC,
		StaleAfter: p.StaleAfter,
		Pools:      p.Pools,
		Format:     p.UsageFormat,
	}
	var recovered []string
	for pool, c := range cooldowns {
		if !c.Active(nowUTC) {
			continue
		}
		if quota.SnapshotRecovered(quota.EvaluatePool(c.Pool, snap, evalOpts), snap, c) {
			recovered = append(recovered, pool)
		}
	}
	sort.Strings(recovered)
	return recovered
}

func appendUniquePool(pools []string, pool string) []string {
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return pools
	}
	for _, existing := range pools {
		if existing == pool {
			return pools
		}
	}
	return append(pools, pool)
}

func checkReviewWith(checkModelLaunch func(*store.Job) error, params *store.CreateJobParams, parent *store.Job, reviewOf *selector.Candidate) error {
	if reviewOf == nil {
		return nil
	}
	if checkModelLaunch != nil {
		if parent.Status != store.StatusDone && parent.Status != store.StatusClaimed {
			if err := checkModelLaunch(parent); err != nil {
				return fmt.Errorf("%w: review lineage unknown: preceding job: %v", store.ErrInvalidInput, err)
			}
		}
		reviewJob := &store.Job{Agent: params.Agent, Model: params.Model, Host: params.Host, SessionID: params.SessionID}
		if err := checkModelLaunch(reviewJob); err != nil {
			return fmt.Errorf("%w: review lineage unknown: review: %v", store.ErrInvalidInput, err)
		}
	}
	return nil
}

// admissionRequest copies the client's values from req. An unsupported role or weight is
// accepted when the Selector is off; it is free text, so it is not stored.
func admissionRequest(req Request) *store.AdmissionRequest {
	p := req.Params
	out := &store.AdmissionRequest{
		Role:       strings.TrimSpace(req.Role),
		Weight:     strings.TrimSpace(req.Weight),
		Agent:      strings.TrimSpace(p.Agent),
		Model:      strings.TrimSpace(p.Model),
		Pool:       strings.TrimSpace(p.Pool),
		AltPools:   slices.Clone(p.AltPools),
		Effort:     strings.TrimSpace(p.Effort),
		HasSession: p.SessionID != "" || req.HasSession,
	}
	if !selector.ValidRole(out.Role) {
		out.Role, out.InvalidHint = "", true
	}
	if !selector.ValidWeight(out.Weight) {
		out.Weight, out.InvalidHint = "", true
	}
	if req.ReviewOf != nil {
		out.ReviewOfJobID = req.ReviewOf.ID
	}
	return out
}

// SelectPure runs the pure Selector decision logic on pre-loaded inputs.
// params.Pool must already hold Policy.resolvePool's result.
// It returns (selectResult, parentUsed, err).
func SelectPure(in DecideInput, params *store.CreateJobParams) (*selector.Result, bool, error) {
	p := in.Policy.normalized()
	now := in.Now.UTC()
	parentUsed := false
	// Recorded before anything below fills or replaces params (docs/29). Every
	// registration path goes through here.
	params.AdmissionRequest = admissionRequest(in.Request)

	parent := in.Request.ReviewOf
	if parent != nil {
		parentUsed = true
	} else if p.SelectorMode == config.SelectorModeApply && strings.TrimSpace(in.Request.Role) == selector.RoleReview && in.Request.Params.ParentID != nil && in.Parent != nil {
		parent = in.Parent
		parentUsed = true
	}
	reviewOf, parentLaunchErr := reviewCandidate(parent)
	checkReview := func() error { return checkReviewWith(in.CheckModelLaunch, params, parent, reviewOf) }
	if parentLaunchErr != nil {
		return nil, parentUsed, parentLaunchErr
	}
	if p.SelectorMode == config.SelectorModeOff {
		return nil, parentUsed, checkReview()
	}

	agent := strings.TrimSpace(in.Request.Params.Agent)
	model := strings.TrimSpace(in.Request.Params.Model)
	explicitPool := strings.TrimSpace(in.Request.Params.Pool)
	resolve := func(ag, m string) string { return quota.ResolvePoolByAppliesTo(p.Pools, ag, m) }

	if agent != "" && model != "" {
		if params.Pool == "" {
			if pool := selector.PoolForWithTable(p.SelectorTable, agent, model); pool != "" && p.SelectorMode == config.SelectorModeApply {
				params.Pool = pool
			}
		}
		params.SelectedAgent, params.SelectedModel, params.SelectedPool = agent, model, params.Pool
		params.SelectionMode = selector.ModeExplicit
		params.SelectionReason = "agent and model explicitly specified; selector not consulted"
		return nil, parentUsed, checkReview()
	}

	reqAgent, reqModel := agent, model
	var parentNote string
	var parentJob selector.Candidate
	parentFollowed := false
	if strings.TrimSpace(in.Request.Role) == selector.RoleFix && in.Request.Params.ParentID != nil && agent == "" && model == "" && in.Parent != nil && in.Parent.Agent != "" {
		fixParent := in.Parent
		agent, model = fixParent.Agent, fixParent.Model
		parentNote = fmt.Sprintf("fix follows parent job #%d (%s/%s); ", fixParent.ID, agent, model)
		parentFollowed = true
		parentUsed = true
		parentJob = selector.Candidate{Agent: fixParent.Agent, Model: fixParent.Model, Pool: fixParent.Pool}
		if parentJob.Pool == "" {
			parentJob.Pool = resolve(fixParent.Agent, fixParent.Model)
		}
		if parentJob.Pool == "" {
			parentJob.Pool = selector.PoolForWithTable(p.SelectorTable, fixParent.Agent, fixParent.Model)
		}
	}

	snap, snapErr := in.Snapshot, in.SnapshotErr
	evalOpts := quota.EvalOptions{
		Now:              now,
		StaleAfter:       p.StaleAfter,
		Pools:            p.Pools,
		Format:           p.UsageFormat,
		PreserveCooldown: in.PreserveCooldown,
	}
	if p.GateMode == config.GateModeEnforce {
		evalOpts.Cooldowns = in.Cooldowns
		if p.ProjectBudgetMode == config.ProjectBudgetEnforce {
			evalOpts.Budgets = in.Budgets
		}
	}

	var paceLoad map[string]int
	hasSession := in.Request.HasSession || in.Request.Params.SessionID != ""
	if (p.Pace.ShadowEnabled() || p.PaceApply) && !parentFollowed && !hasSession && snap != nil && snapErr == nil {
		paceLoad = in.SelectorPaceLoad
	}
	role, weight := strings.TrimSpace(in.Request.Role), strings.TrimSpace(in.Request.Weight)
	var reviewFilter *selector.Candidate
	if p.SelectorMode == config.SelectorModeApply {
		reviewFilter = reviewOf
	}
	res := selector.Select(selector.Input{
		ReviewOf:    reviewFilter,
		Pace:        p.Pace,
		PaceLoad:    paceLoad,
		Table:       p.SelectorTable,
		ApplyPace:   p.PaceApply,
		Role:        role,
		Weight:      weight,
		Agent:       agent,
		Model:       model,
		Pool:        explicitPool,
		Usage:       snap,
		UsageErr:    snapErr,
		Eval:        evalOpts,
		ResolvePool: resolve,
	})
	if res.ReviewBlocked {
		return &res, parentUsed, fmt.Errorf("%w: %s", store.ErrInvalidInput, res.Reason)
	}
	if parentFollowed && !res.Abstain && snap != nil && snapErr == nil {
		res.EvaluatedPools = appendUniquePool(res.EvaluatedPools, parentJob.Pool)
		if ev := quota.EvaluatePool(parentJob.Pool, snap, evalOpts); ev.Status == quota.PoolExhausted || ev.Status == quota.PoolBudget {
			if alt, ok := selector.SwitchTargetWithTable(p.SelectorTable, selector.RoleFix, strings.TrimSpace(in.Request.Weight), parentJob, snap, evalOpts); ok {
				res.EvaluatedPools = appendUniquePool(res.EvaluatedPools, alt.Pool)
				why := "is exhausted"
				if ev.Status == quota.PoolBudget {
					why = "reached the project budget"
				}
				parentNote += fmt.Sprintf("parent pool %s %s and pool %s is healthy: proposing a switch to another line %s/%s (docs/10 §4); ", parentJob.Pool, why, alt.Pool, alt.Agent, alt.Model)
			}
		}
	}
	if parentFollowed && res.Abstain {
		parentNote = fmt.Sprintf("parent job target %s/%s not followed; ", agent, model)
	}
	params.SelectedAgent, params.SelectedModel, params.SelectedPool = res.Agent, res.Model, res.Pool
	params.SelectionReason = parentNote + res.Reason
	if p.SelectorMode == config.SelectorModeRecord && res.Shadow != nil {
		params.SelectedAgent, params.SelectedModel, params.SelectedPool = res.Shadow.Agent, res.Shadow.Model, res.Shadow.Pool
	}

	if p.SelectorMode == config.SelectorModeApply && !res.Abstain {
		params.SelectionMode = selector.ModeApplied
		if reqAgent == "" {
			params.Agent = res.Agent
		}
		if reqModel == "" {
			params.Model = res.Model
		}
		if explicitPool == "" && res.Pool != "" {
			params.Pool = res.Pool
		}
		return &res, parentUsed, checkReview()
	}

	def := selector.Defaults(reqAgent, reqModel, explicitPool, resolve)
	if reqAgent == "" {
		params.Agent = def.Agent
	}
	if reqModel == "" {
		params.Model = def.Model
	}
	if explicitPool == "" {
		params.Pool = def.Pool
	}
	if res.Abstain {
		params.SelectionMode = selector.ModeAbstained
		params.SelectionReason += fmt.Sprintf("; registered with %s %s %s",
			executedField("agent", params.Agent, reqAgent),
			executedField("model", params.Model, reqModel),
			executedField("pool", params.Pool, explicitPool))
		return &res, parentUsed, checkReview()
	}
	params.SelectionMode = selector.ModeRecorded
	params.SelectionReason += fmt.Sprintf("; record mode executes with defaults %s/%s on pool %s", params.Agent, params.Model, params.Pool)
	return &res, parentUsed, checkReview()
}

// EvaluateGatePure runs the pure Quota Gate evaluation on pre-loaded inputs, applying the
// project budgets according to the policy mode.
func EvaluateGatePure(in DecideInput, primaryPool string, altPools []string) (quota.GateEvaluation, *quota.PaceRanking) {
	p := in.Policy.normalized()
	var rankings []*quota.PaceRanking
	eval := quota.EvaluateWithBudgets(p.ProjectBudgetMode, in.Budgets, quota.EvalOptions{}, func(o quota.EvalOptions) quota.GateEvaluation {
		ev, ranking := evaluateGatePure(in, primaryPool, altPools, o.Budgets)
		rankings = append(rankings, ranking)
		return ev
	})
	return eval, rankings[0]
}

func evaluateGatePure(in DecideInput, primaryPool string, altPools []string, budgets map[string]quota.BudgetState) (quota.GateEvaluation, *quota.PaceRanking) {
	p := in.Policy.normalized()
	now := in.Now.UTC()
	opts := (quota.EvalOptions{
		Now:              now,
		StaleAfter:       p.StaleAfter,
		Pools:            p.Pools,
		Format:           p.UsageFormat,
		Cooldowns:        in.Cooldowns,
		PreserveCooldown: in.PreserveCooldown,
		Budgets:          budgets,
	}).ForGate(in.Held)

	primaryPool = strings.TrimSpace(primaryPool)
	if !in.Held && p.UsageFormat == config.UsageFormatV1 && len(p.findUndefinedPools(primaryPool, altPools)) > 0 {
		return quota.EvaluateGate(primaryPool, altPools, nil, opts), nil
	}
	if primaryPool == "" && len(altPools) == 0 {
		return quota.EvaluateGate(primaryPool, altPools, nil, opts), nil
	}
	// During reassignment a blocked unmeasured primary can fall back to a measured pool.
	if cfg := p.Pools[primaryPool]; primaryPool != "" && cfg.Unmeasured &&
		(!in.Reassign || opts.Cooldowns[primaryPool].Pool == "") &&
		quota.EvaluatePool(primaryPool, nil, opts).Status == quota.PoolUnmeasured {
		return quota.EvaluateGate(primaryPool, altPools, nil, opts), nil
	}
	if quota.AllCandidatesUnmeasured(primaryPool, altPools, p.Pools) {
		return quota.EvaluateGate(primaryPool, altPools, nil, opts), nil
	}

	if in.SnapshotErr != nil {
		eval := quota.EvaluateGate(primaryPool, altPools, nil, opts)
		if p.UsageFormat == config.UsageFormatV1 {
			if eval.Decision == quota.DecisionUnknown {
				eval.Reason = quota.ReasonSnapshotError
				eval.Detail = in.SnapshotErr.Error()
			}
		} else if !eval.Bypassed && !eval.LocallyBlocked() {
			eval.Decision = quota.DecisionUnknown
			eval.Reason = fmt.Sprintf("%s: %v", quota.ReasonSnapshotError, in.SnapshotErr)
		}
		return eval, nil
	}

	eval := quota.EvaluateGate(primaryPool, altPools, in.Snapshot, opts)
	var rankingPtr *quota.PaceRanking
	if eval.Decision == quota.DecisionWouldPass && !eval.Bypassed && (p.Pace.ShadowEnabled() || p.PaceApply) && in.Snapshot != nil && in.GatePaceLoad != nil {
		ranking := quota.RankHealthy(eval.Pools, opts, p.Pace, in.GatePaceLoad)
		rankingPtr = &ranking
		if ranking.Index >= 0 {
			shadowPool := eval.Pools[ranking.Index].Pool
			comparison := ranking.Describe(eval.SelectedPool, shadowPool)
			if p.PaceApply {
				eval.SelectedPool = shadowPool
			}
			if eval.Reason == "" {
				eval.Reason = comparison
			} else {
				eval.Reason = quota.FormatDecisionReason(eval) + "; " + comparison
				eval.Detail = ""
			}
		}
	}
	return eval, rankingPtr
}

func hasNonEmptyAltPool(altPools []string) bool {
	for _, p := range altPools {
		if strings.TrimSpace(p) != "" {
			return true
		}
	}
	return false
}

// DecidePure executes ValidateRequest -> ValidateExplicitPools -> ResolvePool -> SelectPure -> ValidateEffort -> EvaluateGatePure
// with zero DB, file, clock, or network I/O.
func DecidePure(in DecideInput) PureOutput {
	p := in.Policy.normalized()
	in.Policy = p
	in.Now = in.Now.UTC()

	var out PureOutput
	usedPools := make(map[string]struct{})
	addUsedPool := func(pool string) {
		pool = strings.TrimSpace(pool)
		if pool != "" {
			usedPools[pool] = struct{}{}
		}
	}
	finalizeRecovered := func() {
		if in.PreserveCooldown || len(usedPools) == 0 {
			return
		}
		all := RecoveredCooldownPools(p, in.Now, in.Snapshot, in.SnapshotErr, in.Cooldowns)
		var scoped []string
		for _, pool := range all {
			if _, ok := usedPools[pool]; ok {
				scoped = append(scoped, pool)
			}
		}
		out.RecoveredCooldownPools = scoped
	}

	if err := p.validateRequest(in.Request); err != nil {
		out.Decision = Decision{Kind: KindReject, Reject: err}
		return out
	}
	if in.ResolveAltPools == nil {
		if err := p.validateExplicitPools(in.Request.Params.Pool, in.Request.Params.AltPools); err != nil {
			out.Decision = Decision{Kind: KindReject, Reject: err}
			return out
		}
	}
	params := in.Request.Params
	// An explicit project must be declared; an inherited one is not checked (docs/29).
	if params.Project != "" {
		if !config.ProjectAllowed(params.Project, p.ProjectBudgetMode, p.Projects, p.ProjectLimits) {
			out.Decision = Decision{Kind: KindReject, Reject: fmt.Errorf("%w: unknown project %q", store.ErrInvalidInput, params.Project)}
			return out
		}
	} else if params.ParentID != nil && in.Parent != nil {
		params.Project, params.ProjectInherited = in.Parent.Project, true
	}
	params.Pool = p.resolvePool(in.Request.Params.Agent, in.Request.Params.Model, in.Request.Params.Pool)
	params.Effort = strings.TrimSpace(params.Effort)

	selRes, parentUsed, err := SelectPure(in, &params)
	out.SelectResult = selRes
	out.ParentUsed = parentUsed
	if selRes != nil && p.GateMode == config.GateModeEnforce {
		for _, pool := range selRes.EvaluatedPools {
			addUsedPool(pool)
		}
	}
	if err != nil {
		out.Decision = Decision{Kind: KindReject, Reject: err}
		finalizeRecovered()
		return out
	}
	if err := store.ValidateEffort(params.Agent, params.Effort); err != nil {
		out.Decision = Decision{Kind: KindReject, Reject: err}
		finalizeRecovered()
		return out
	}

	altPools := in.Request.Params.AltPools
	if in.ResolveAltPools != nil {
		altPools = in.ResolveAltPools(strings.TrimSpace(params.Pool), altPools)
		params.AltPools = slices.Clone(altPools)
		if err := p.validateExplicitPools(params.Pool, altPools); err != nil {
			out.Decision = Decision{Kind: KindReject, Reject: err}
			finalizeRecovered()
			return out
		}
	}

	d := Decision{Kind: KindCreate, Params: params}
	reqPool := strings.TrimSpace(params.Pool)
	if reqPool == "" && !hasNonEmptyAltPool(altPools) {
		out.Decision = d
		finalizeRecovered()
		return out
	}

	switch p.GateMode {
	case config.GateModeDryRun:
		eval, ranking := EvaluateGatePure(in, reqPool, altPools)
		out.GateEval = &eval
		out.PaceRanking = ranking
		for _, ev := range eval.Pools {
			addUsedPool(ev.Pool)
		}
		d.SnapshotErr = in.SnapshotErr
		d.Gate = GateRecord(config.GateModeDryRun, eval)
	case config.GateModeEnforce:
		eval, ranking := EvaluateGatePure(in, reqPool, altPools)
		out.GateEval = &eval
		out.PaceRanking = ranking
		for _, ev := range eval.Pools {
			addUsedPool(ev.Pool)
		}
		d.SnapshotErr = in.SnapshotErr
		if p.UsageFormat == config.UsageFormatV1 && eval.Reason == quota.ReasonPoolNotConfigured {
			rejErr := fmt.Errorf("%w: unknown_pool (defined: %s)", store.ErrInvalidInput, p.definedPools())
			out.Decision = Decision{Kind: KindReject, Reject: rejErr}
			finalizeRecovered()
			return out
		}
		if quota.ShouldHoldOnEnforce(eval) {
			d.Kind = KindHold
			d.HoldPool = reqPool
			d.HoldAltPools = eval.AltPools
			d.HoldReason = quota.FormatHoldReason(eval)
			d.HoldSummary = quota.SummarizeEvaluation(eval)
			g := GateRecord(config.GateModeEnforce, eval)
			g.Held = true
			d.Gate = g
			out.Decision = d
			finalizeRecovered()
			return out
		}
		if eval.Decision == quota.DecisionWouldPass && eval.SelectedPool != "" {
			d.Params.Pool = eval.SelectedPool
		}
		d.Gate = GateRecord(config.GateModeEnforce, eval)
	}
	out.Decision = d
	finalizeRecovered()
	return out
}
