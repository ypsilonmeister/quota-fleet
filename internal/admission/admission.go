// Package admission is the write-free admission decision shared by POST /jobs and the
// Chain Driver (docs/22 §4.4): Selector (docs/19) then Quota Gate (docs/03, docs/23). Callers
// write the result themselves — POST /jobs through CreateJob/HoldJob, the Chain Driver
// inside AdvanceChain — so there is one decision path and no "CreateJob directly" bypass.
package admission

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Options configures an Admission.
type Options struct {
	// CheckModelLaunch validates that a lineage participant can launch its assigned model.
	CheckModelLaunch func(*store.Job) error

	Store        *store.Store
	GateMode     string
	SelectorMode string
	Pace         config.PaceConfig
	Pools        map[string]config.PoolConfig
	StaleAfter   time.Duration
	// UsageFile is read when LoadSnapshot is nil.
	UsageFile string
	// UsageFormat selects "legacy" (default) or "v1" parsing and gate rules.
	UsageFormat  string
	Now          func() time.Time
	LoadSnapshot func() (*quota.Snapshot, error)
	// GetJob looks up a parent for the fix-follows-parent rule (docs/10 §4).
	GetJob func(ctx context.Context, id int64) (*store.Job, error)
	Logger *log.Logger
}

// Admission evaluates job requests against the Selector and the Gate.
type Admission struct {
	withhold         bool
	checkModelLaunch func(*store.Job) error

	store        *store.Store
	gateMode     string
	selectorMode string
	pace         config.PaceConfig
	pools        map[string]config.PoolConfig
	staleAfter   time.Duration
	usageFile    string
	usageFormat  string
	now          func() time.Time
	loadSnapshot func() (*quota.Snapshot, error)
	getJob       func(ctx context.Context, id int64) (*store.Job, error)
	logger       *log.Logger
}

// New constructs an Admission with the same defaults as the API server.
func New(opts Options) *Admission {
	a := &Admission{
		checkModelLaunch: opts.CheckModelLaunch,

		store:        opts.Store,
		gateMode:     strings.TrimSpace(opts.GateMode),
		selectorMode: strings.TrimSpace(opts.SelectorMode),
		pace:         opts.Pace,
		pools:        opts.Pools,
		staleAfter:   opts.StaleAfter,
		usageFile:    strings.TrimSpace(opts.UsageFile),
		usageFormat:  strings.TrimSpace(opts.UsageFormat),
		now:          opts.Now,
		loadSnapshot: opts.LoadSnapshot,
		getJob:       opts.GetJob,
		logger:       opts.Logger,
	}
	if a.gateMode == "" {
		a.gateMode = config.GateModeOff
	}
	if a.selectorMode == "" {
		a.selectorMode = config.SelectorModeOff
	}
	if a.usageFormat == "" {
		a.usageFormat = config.UsageFormatLegacy
	}
	if a.staleAfter <= 0 {
		a.staleAfter = config.DefaultQuotaStaleAfter
	}
	if a.now == nil {
		a.now = time.Now
	}
	return a
}

// GateMode returns the configured gate mode.
func (a *Admission) GateMode() string { return a.gateMode }

// SelectorMode returns the configured selector mode.
func (a *Admission) SelectorMode() string { return a.selectorMode }

// UsageFormat returns the configured usage snapshot format ("legacy" or "v1").
func (a *Admission) UsageFormat() string { return a.usageFormat }

// Withholding returns an Admission whose log lines leave out request input, for a request
// in which a secret was found or was not looked for (docs/28).
func (a *Admission) Withholding() *Admission {
	quiet := *a
	quiet.withhold = true
	return &quiet
}

// shown is v, or a placeholder when request input is withheld from the log.
func (a *Admission) shown(v any) any {
	if a.withhold {
		return "[withheld]"
	}
	return v
}

// Request is a job request as the client sent it.
type Request struct {
	// Params carries the client's values. Pool is the raw requested pool.
	Params store.CreateJobParams
	Role   string
	Weight string
	// HasSession records that the original request carried a session_id without needing
	// to supply a raw or synthetic SessionID (used by simulate replay).
	HasSession bool
	// ReviewOf supplies the preceding job from the Chain Driver snapshot.
	ReviewOf *store.Job
}

// Usage loads the usage snapshot at most once per request so the Selector and the Gate
// judge the same data.
type Usage struct {
	paceExcludedJobID int64
	ctx               context.Context
	load              func() (*quota.Snapshot, error)
	done              bool
	project           string
	snap              *quota.Snapshot
	err               error
}

// NewUsage returns a lazily loaded snapshot holder for one request.
func (a *Admission) NewUsage() *Usage { return &Usage{load: a.LoadSnapshot, ctx: context.Background()} }

// SetProject names the project whose budgets the evaluation applies.
func (u *Usage) SetProject(project string) { u.project = project }

// ExcludeJobFromGatePaceLoad omits a job already inserted before its dry-run Gate evaluation.
func (u *Usage) ExcludeJobFromGatePaceLoad(jobID int64) {
	u.paceExcludedJobID = jobID
}

// Get returns the snapshot, loading it on the first call.
func (u *Usage) Get() (*quota.Snapshot, error) {
	if !u.done {
		u.snap, u.err = u.load()
		u.done = true
	}
	return u.snap, u.err
}

// LoadSnapshot reads the usage snapshot through the same path as the Gate.
func (a *Admission) LoadSnapshot() (*quota.Snapshot, error) {
	if a.loadSnapshot != nil {
		return a.loadSnapshot()
	}
	if a.usageFile == "" {
		return nil, errors.New("quota.usage_file is not configured")
	}
	return quota.LoadUsageFileWithFormat(a.usageFile, a.usageFormat)
}

// budgetMode is quota.project_budget.mode.
func (a *Admission) budgetMode() string {
	if a.store == nil {
		return config.ProjectBudgetOff
	}
	return a.store.ProjectBudgetMode()
}

// reachedBudgets returns the pools in which project reached its cap.
func (a *Admission) reachedBudgets(ctx context.Context, project string) (map[string]quota.BudgetState, error) {
	if a.store == nil || project == "" || a.budgetMode() == config.ProjectBudgetOff {
		return nil, nil
	}
	budgets, err := a.store.ProjectBudgets(ctx, a.now())
	return budgets.Reached(project), err
}

// Policy returns the immutable admission policy snapshot.
func (a *Admission) Policy() Policy {
	return Policy{
		GateMode:     a.gateMode,
		SelectorMode: a.selectorMode,
		UsageFormat:  a.usageFormat,
		StaleAfter:   a.staleAfter,
		Pace:         a.pace,
		Pools:        a.pools,

		ProjectBudgetMode: a.budgetMode(),
		Projects:          a.projects(),
		ProjectLimits:     a.projectLimits(),
	}
}

func (a *Admission) projects() map[string]config.ProjectConfig {
	if a.store == nil {
		return nil
	}
	return a.store.Projects()
}

func (a *Admission) projectLimits() config.ProjectLimitsConfig {
	if a.store == nil {
		return config.ProjectLimitsConfig{}
	}
	return a.store.ProjectLimits()
}

// ResolvePool returns the explicit pool or the pool whose applies_to matches agent/model.
func (a *Admission) ResolvePool(agent, model, pool string) string {
	return a.Policy().resolvePool(agent, model, pool)
}

// ValidateRequest checks role and weight when the Selector is on.
func (a *Admission) ValidateRequest(req Request) error {
	return a.Policy().validateRequest(req)
}

// ValidateExplicitPools verifies that explicitly specified pool and alt_pools are defined in
// fleet.yaml before the Selector runs when usage_format=v1 and gate_mode=enforce (§4.2.A.1).
// In dry-run, off, or legacy mode, it returns nil.
func (a *Admission) ValidateExplicitPools(pool string, altPools []string) error {
	return a.Policy().validateExplicitPools(pool, altPools)
}

func (a *Admission) findUndefinedPools(primary string, altPools []string) []string {
	return a.Policy().findUndefinedPools(primary, altPools)
}

func reviewCandidate(parent *store.Job) (*selector.Candidate, error) {
	var reviewOf *selector.Candidate
	var parentLaunchErr error
	if parent != nil {
		parentModel := parent.Model
		if parent.Status == store.StatusDone || parent.Status == store.StatusClaimed {
			parentModel = strings.TrimSpace(parent.LaunchedModel)
			if parentModel == "" {
				parentLaunchErr = fmt.Errorf("%w: review lineage unknown: preceding job: %s/%s has no recorded launch-time model binding", store.ErrInvalidInput, parent.Agent, parent.Model)
			}
		}
		reviewOf = &selector.Candidate{Agent: parent.Agent, Model: parentModel}
	}
	return reviewOf, parentLaunchErr
}

// ValidateReview checks the launch binding of a review and its preceding job without selecting a target.
func (a *Admission) ValidateReview(params *store.CreateJobParams, parent *store.Job) error {
	reviewOf, err := reviewCandidate(parent)
	if err != nil {
		return err
	}
	return a.checkReview(params, parent, reviewOf)
}

func (a *Admission) checkReview(params *store.CreateJobParams, parent *store.Job, reviewOf *selector.Candidate) error {
	return checkReviewWith(a.checkModelLaunch, params, parent, reviewOf)
}

// Select runs the Selector in front of the Gate (docs/19). Explicit agent/model/pool
// values are never overwritten; only empty fields are filled, and only in apply mode with
// the selection (record mode fills them with the documented defaults instead).
// params.Pool must already hold ResolvePool's result.
func (a *Admission) Select(ctx context.Context, params *store.CreateJobParams, req Request, usage *Usage) error {
	policy := a.Policy()
	parent := req.ReviewOf
	if parent == nil && a.selectorMode == config.SelectorModeApply && strings.TrimSpace(req.Role) == selector.RoleReview && req.Params.ParentID != nil && a.getJob != nil {
		var err error
		parent, err = a.getJob(ctx, *req.Params.ParentID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	agent := strings.TrimSpace(req.Params.Agent)
	model := strings.TrimSpace(req.Params.Model)
	in := DecideInput{
		Policy:           policy,
		Now:              a.now(),
		Request:          req,
		Parent:           parent,
		CheckModelLaunch: a.checkModelLaunch,
	}

	if a.selectorMode == config.SelectorModeOff || (agent != "" && model != "") {
		_, _, err := SelectPure(in, params)
		return err
	}

	if parent == nil && strings.TrimSpace(req.Role) == selector.RoleFix && req.Params.ParentID != nil && agent == "" && model == "" && a.getJob != nil {
		// docs/10 §4: fix runs on the same implementer as the parent job.
		if p, err := a.getJob(ctx, *req.Params.ParentID); err == nil && p.Agent != "" {
			in.Parent = p
		}
	}

	snap, snapErr := usage.Get()
	in.Snapshot = snap
	in.SnapshotErr = snapErr
	evalOpts := quota.EvalOptions{
		Now:        in.Now,
		StaleAfter: a.staleAfter,
		Pools:      a.pools,
		Format:     a.usageFormat,
	}
	if a.store != nil && a.gateMode == config.GateModeEnforce {
		cooldownSnapshot := snap
		if snapErr != nil {
			cooldownSnapshot = nil
		}
		if err := a.store.LoadCooldowns(ctx, cooldownSnapshot, &evalOpts); err != nil && a.logger != nil {
			a.logger.Printf("selector cooldown state: %v", err)
		}
		in.Cooldowns = evalOpts.Cooldowns
		budgets, err := a.reachedBudgets(ctx, params.Project)
		if err != nil && a.logger != nil {
			a.logger.Printf("selector project budget state: %v", err)
		}
		in.Budgets = budgets
	}

	parentFollowed := strings.TrimSpace(req.Role) == selector.RoleFix && req.Params.ParentID != nil && agent == "" && model == "" && in.Parent != nil && in.Parent.Agent != ""
	if a.pace.ShadowEnabled() && !parentFollowed && req.Params.SessionID == "" && snap != nil && snapErr == nil && a.store != nil {
		var err error
		in.SelectorPaceLoad, err = a.store.ActivePoolLoads(ctx)
		if err != nil && a.logger != nil {
			a.logger.Printf("selector pace shadow load: %v", err)
		}
	}

	res, _, err := SelectPure(in, params)
	if res != nil && res.PaceDiff != "" && a.logger != nil {
		role, weight := strings.TrimSpace(req.Role), strings.TrimSpace(req.Weight)
		a.logger.Printf("INFO: selector request_id=%s role=%s weight=%s selector_mode=%s %s",
			a.shown(params.RequestID), a.shown(cmp.Or(role, selector.RoleImplement)), a.shown(cmp.Or(weight, selector.WeightStandard)), a.selectorMode, a.shown(res.PaceDiff))
	}
	return err
}

func executedField(name, executed, requested string) string {
	switch {
	case requested != "":
		return fmt.Sprintf("%s=%s(explicit)", name, executed)
	case executed != "":
		return fmt.Sprintf("%s=%s(default)", name, executed)
	}
	return name + "=(unset)"
}

// EvaluateGate evaluates the Gate for the pool the job will run on. A snapshot read error
// turns a measured evaluation into unknown and is returned alongside.
func (a *Admission) EvaluateGate(primaryPool string, altPools []string, usage *Usage) (quota.GateEvaluation, error) {
	return a.evaluateGate(primaryPool, altPools, usage, false, false)
}

// EvaluateAgentChange re-evaluates the new target and excludes the queued job from pace load.
func (a *Admission) EvaluateAgentChange(ctx context.Context, primary string, alts []string, held bool, jobID int64, project string) (quota.GateEvaluation, error) {
	usage := &Usage{load: a.LoadSnapshot, ctx: ctx, paceExcludedJobID: jobID, project: project}
	return a.evaluateGate(primary, alts, usage, held, true)
}

func (a *Admission) evaluateGate(primaryPool string, altPools []string, usage *Usage, held, reassign bool) (quota.GateEvaluation, error) {
	now := a.now()
	opts := (quota.EvalOptions{
		Now:        now,
		StaleAfter: a.staleAfter,
		Pools:      a.pools,
		Format:     a.usageFormat,
	}).ForGate(held)
	primaryPool = strings.TrimSpace(primaryPool)
	stateUnavailable := quota.GateEvaluation{Format: a.usageFormat, RequestedPool: primaryPool, AltPools: altPools,
		Decision: quota.DecisionWouldHold, Reason: "cooldown_state_unavailable", DecidedAt: opts.Now}
	if a.store != nil {
		if err := a.store.ReadCooldowns(usage.ctx, &opts); err != nil {
			return stateUnavailable, err
		}
	}
	recoverCooldowns := func(snap *quota.Snapshot) error {
		if a.store == nil {
			return nil
		}
		return a.store.RecoverCooldowns(usage.ctx, snap, &opts)
	}

	in := DecideInput{
		Policy:    a.Policy(),
		Now:       now,
		Cooldowns: opts.Cooldowns,
		Held:      held,
		Reassign:  reassign,
	}

	budgets, err := a.reachedBudgets(usage.ctx, usage.project)
	if err != nil {
		if a.budgetMode() == config.ProjectBudgetEnforce {
			stateUnavailable.Reason = "project_budget_state_unavailable"
			return stateUnavailable, err
		}
		if a.logger != nil {
			a.logger.Printf("gate project budget shadow: %v", err)
		}
	}
	in.Budgets = budgets

	if !held && a.usageFormat == config.UsageFormatV1 && len(a.findUndefinedPools(primaryPool, altPools)) > 0 {
		eval, _ := EvaluateGatePure(in, primaryPool, altPools)
		return eval, nil
	}
	if primaryPool == "" && len(altPools) == 0 {
		eval, _ := EvaluateGatePure(in, primaryPool, altPools)
		return eval, nil
	}
	// During reassignment a blocked unmeasured primary can fall back to a measured pool.
	// Only enforce leaves the shortcuts: shadow must not change which inputs are read.
	_, overBudget := budgets[primaryPool]
	overBudget = overBudget && a.budgetMode() == config.ProjectBudgetEnforce
	if cfg := a.pools[primaryPool]; primaryPool != "" && cfg.Unmeasured && !overBudget &&
		(!reassign || opts.Cooldowns[primaryPool].Pool == "") &&
		quota.EvaluatePool(primaryPool, nil, opts).Status == quota.PoolUnmeasured {
		eval, _ := EvaluateGatePure(in, primaryPool, altPools)
		return eval, nil
	}
	if quota.AllCandidatesUnmeasured(primaryPool, altPools, a.pools) {
		eval, _ := EvaluateGatePure(in, primaryPool, altPools)
		return eval, nil
	}

	snap, err := usage.Get()
	in.Snapshot = snap
	in.SnapshotErr = err
	if err != nil {
		eval, _ := EvaluateGatePure(in, primaryPool, altPools)
		return eval, err
	}
	if err := recoverCooldowns(snap); err != nil {
		return stateUnavailable, err
	}
	in.Cooldowns = opts.Cooldowns

	if a.pace.ShadowEnabled() && snap != nil && a.store != nil {
		load, loadErr := a.store.ActivePoolLoadsExcluding(usage.ctx, usage.paceExcludedJobID)
		if loadErr != nil {
			if a.logger != nil {
				a.logger.Printf("gate admission pace shadow load: %v", loadErr)
			}
		} else {
			in.GatePaceLoad = load
		}
	}
	eval, ranking := EvaluateGatePure(in, primaryPool, altPools)
	if a.usageFormat != config.UsageFormatV1 && a.logger != nil {
		if diffs := quota.CompareLegacyWithV1(primaryPool, altPools, snap, opts, eval); len(diffs) > 0 {
			a.logger.Printf("INFO: legacy_compat_diff pool=%s alt=%v: %s", a.shown(primaryPool), a.shown(altPools), a.shown(strings.Join(diffs, "; ")))
		}
	}
	if ranking != nil && ranking.Index >= 0 && a.logger != nil {
		shadowPool := eval.Pools[ranking.Index].Pool
		if shadowPool != eval.SelectedPool {
			comparison := ranking.Describe(eval.SelectedPool, shadowPool)
			a.logger.Printf("INFO: gate admission pool=%s alt=%v: %s", a.shown(eval.RequestedPool), a.shown(eval.AltPools), a.shown(comparison))
		}
	}
	return eval, nil
}

// Kind is the outcome of Decide.
type Kind string

const (
	KindCreate Kind = "create"
	KindHold   Kind = "hold"
	KindReject Kind = "reject"
)

// Decision is the write-free admission result.
type Decision struct {
	Kind Kind
	// Params is the job payload to write (pool already set to the Gate's selection when
	// it passed in enforce mode).
	Params store.CreateJobParams
	// Hold fields are set when Kind is hold.
	HoldPool     string
	HoldAltPools []string
	HoldReason   string
	HoldSummary  string
	// Gate is the gate_decisions row to record with the written job or hold (nil when the
	// Gate is off or there is no pool to judge).
	Gate *store.GateDecision
	// Reject is set when Kind is reject: the request itself is wrong.
	Reject error
	// SnapshotErr reports a usage snapshot read failure.
	SnapshotErr error
}

// GateRecord converts an evaluation to its audit record.
func GateRecord(mode string, eval quota.GateEvaluation) *store.GateDecision {
	return &store.GateDecision{
		Mode:          mode,
		RequestedPool: eval.RequestedPool,
		AltPools:      eval.AltPools,
		Decision:      string(eval.Decision),
		BlockedBy:     eval.BlockedBy,
		SelectedPool:  eval.SelectedPool,
		Bypassed:      eval.Bypassed,
		Reason:        quota.FormatDecisionReason(eval),
		MeasuredAt:    eval.MeasuredAt,
		DecidedAt:     eval.DecidedAt,
	}
}

// Prepare validates the request, checks explicit pools in v1 enforce, resolves the pool,
// runs the Selector, and checks the effort against the agent the job will run on.
func (a *Admission) Prepare(ctx context.Context, req Request, usage *Usage) (store.CreateJobParams, error) {
	usage.ctx = ctx
	if err := a.ValidateRequest(req); err != nil {
		return store.CreateJobParams{}, err
	}
	if err := a.ValidateExplicitPools(req.Params.Pool, req.Params.AltPools); err != nil {
		return store.CreateJobParams{}, err
	}
	params := req.Params
	params.Pool = a.ResolvePool(req.Params.Agent, req.Params.Model, req.Params.Pool)
	params.Effort = strings.TrimSpace(params.Effort)
	if err := a.Select(ctx, &params, req, usage); err != nil {
		return store.CreateJobParams{}, err
	}
	if err := store.ValidateEffort(params.Agent, params.Effort); err != nil {
		return store.CreateJobParams{}, err
	}
	return params, nil
}

// Gate applies the Quota Gate to prepared params (docs/03, docs/23): off → create; dry-run →
// create with a would-* record; enforce → reject undefined pools (v1), hold when
// ShouldHoldOnEnforce, otherwise create on the selected pool.
func (a *Admission) Gate(params store.CreateJobParams, altPools []string, usage *Usage) Decision {
	usage.SetProject(params.Project)
	d := Decision{Kind: KindCreate, Params: params}
	reqPool := strings.TrimSpace(params.Pool)
	hasAlt := false
	for _, p := range altPools {
		if strings.TrimSpace(p) != "" {
			hasAlt = true
			break
		}
	}
	if reqPool == "" && !hasAlt {
		if a.gateMode != config.GateModeOff && a.logger != nil {
			a.logger.Printf("INFO: gate skipped: no matching pool for agent=%q model=%q", a.shown(params.Agent), a.shown(params.Model))
		}
		return d
	}

	switch a.gateMode {
	case config.GateModeDryRun:
		eval, err := a.EvaluateGate(reqPool, altPools, usage)
		d.SnapshotErr = err
		d.Gate = GateRecord(config.GateModeDryRun, eval)
		a.logEvaluationWarning("dry-run", eval, err)
	case config.GateModeEnforce:
		eval, err := a.EvaluateGate(reqPool, altPools, usage)
		d.SnapshotErr = err
		if a.usageFormat == config.UsageFormatV1 && eval.Reason == quota.ReasonPoolNotConfigured {
			rejErr := fmt.Errorf("%w: unknown_pool (defined: %s)", store.ErrInvalidInput, a.Policy().definedPools())
			if a.logger != nil {
				a.logger.Printf("WARNING: quota gate enforce rejected request (format=v1): %v", rejErr)
			}
			return Decision{Kind: KindReject, Reject: rejErr}
		}
		if quota.ShouldHoldOnEnforce(eval) {
			a.logEvaluationWarning("enforce-hold", eval, err)
			d.Kind = KindHold
			d.HoldPool = reqPool
			d.HoldAltPools = eval.AltPools
			d.HoldReason = quota.FormatHoldReason(eval)
			d.HoldSummary = quota.SummarizeEvaluation(eval)
			g := GateRecord(config.GateModeEnforce, eval)
			g.Held = true
			d.Gate = g
			return d
		}
		if eval.Decision == quota.DecisionUnknown {
			a.logEvaluationWarning("enforce-pass", eval, err)
		}
		if eval.Decision == quota.DecisionWouldPass && eval.SelectedPool != "" {
			d.Params.Pool = eval.SelectedPool
		}
		d.Gate = GateRecord(config.GateModeEnforce, eval)
	}
	return d
}

func (a *Admission) logEvaluationWarning(phase string, eval quota.GateEvaluation, snapErr error) {
	if a.withhold {
		eval.RequestedPool, eval.AltPools, eval.Detail, eval.PoolError = "[withheld]", nil, "", ""
	}
	if a.logger == nil {
		return
	}
	if eval.Decision != quota.DecisionUnknown && snapErr == nil {
		return
	}
	var parts []string
	parts = append(parts, fmt.Sprintf("format=%s", eval.Format))
	if eval.RequestedPool != "" {
		parts = append(parts, "pool="+eval.RequestedPool)
	}
	if len(eval.AltPools) > 0 {
		parts = append(parts, "alt="+strings.Join(eval.AltPools, ","))
	}
	if eval.Reason != "" {
		parts = append(parts, "reason="+eval.Reason)
	}
	poolErr := quota.SanitizeCollectorError(eval.PoolError)
	detail := eval.Detail
	if eval.Reason == quota.ReasonCollectorError && detail != "" {
		detail = quota.SanitizeCollectorError(detail)
	}
	if eval.Reason == quota.ReasonStale && eval.AgeSeconds != nil {
		parts = append(parts, quota.FormatStaleUnarrivedMessage(time.Duration(*eval.AgeSeconds)*time.Second, a.staleAfter))
	} else if detail != "" && detail != poolErr {
		parts = append(parts, "detail="+detail)
	}
	if poolErr != "" {
		parts = append(parts, "pool_error="+poolErr)
	}
	if snapErr != nil && !strings.Contains(eval.Detail, snapErr.Error()) && !strings.Contains(eval.Reason, snapErr.Error()) {
		parts = append(parts, "snapshot_err="+snapErr.Error())
	}
	a.logger.Printf("WARNING: quota gate %s (%s)", phase, strings.Join(parts, " "))
}

// Decide is Prepare followed by Gate. The Chain Driver uses it; POST /jobs calls the two
// halves itself because it probes the host's effort support in between (docs/21 §3).
func (a *Admission) Decide(ctx context.Context, req Request) Decision {
	usage := a.NewUsage()
	params, err := a.Prepare(ctx, req, usage)
	if err != nil {
		return Decision{Kind: KindReject, Reject: err}
	}
	return a.Gate(params, req.Params.AltPools, usage)
}
