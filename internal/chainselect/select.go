// Package chainselect decides, at chain registration, the model of every job step the
// definition leaves open (Issue #211, docs/28). It performs no I/O: the same input gives
// the same result.
package chainselect

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Reason codes (docs/28).
const (
	CodeDefault                      = "default"
	CodeDefaultInsufficient          = "default_insufficient_stats"
	CodeDefaultAlternativeShortStats = "default_alternative_insufficient_stats"
	CodeDefaultNoStats               = "default_no_stats"
	CodeDefaultUsageUnavailable      = "default_usage_unavailable"
	CodeDefaultAllBlocked            = "default_all_blocked"
	CodePaceSurplus                  = "pace_surplus"
	CodeDefaultUnavailable           = "default_unavailable"
	CodeNextHealthyInsufficient      = "next_healthy_insufficient_stats"
	CodeFamilySeparation             = "family_separation"
	CodeFollow                       = "follow"
	CodeFollowConflict               = "follow_conflict"
)

const shortFloor = 5

// ErrNoCandidate is returned when the definition leaves no candidate for a step.
var ErrNoCandidate = errors.New("no model candidate")

// Input is everything one registration reads.
type Input struct {
	Def    *chain.Definition
	Config config.ModelSelectionConfig
	Pools  map[string]config.PoolConfig
	Pace   config.PaceConfig
	Now    time.Time
	// Snapshot is nil when the usage file could not be read.
	Snapshot *quota.Snapshot
	Eval     quota.EvalOptions
	Stats    []store.UsageStat
	// Usable reports why the workspace host cannot run a candidate, or nil.
	Usable func(agent, model string) error
	// Pending is consumption the snapshot does not show yet.
	Pending []Work
}

type statKey struct{ pool, agent, model, effort, step string }

type selector struct {
	in        Input
	stats     map[statKey]store.UsageStat
	committed map[string]float64
	unknown   map[string]int
}

// option is one candidate of a step, evaluated against the current commitments.
type option struct {
	agent, model, effort, pool string

	status       quota.PoolHealthStatus
	cost         chain.CostEstimate
	state        chain.SelectionPool
	usable       bool
	shortBlocked bool
	blocked      string
}

func (o option) insufficient() bool { return o.cost.Basis == basisInsufficient }
func (o option) name() string       { return o.agent + "/" + o.model }
func (o option) family() string     { return quota.ModelFamily(o.model) }

// Select returns the decision of every job step. Steps the definition fully specifies
// are listed as explicit.
func Select(in Input) (*chain.ModelSelection, error) {
	s := &selector{in: in, stats: map[statKey]store.UsageStat{}, committed: map[string]float64{}, unknown: map[string]int{}}
	maxAge := 3 * in.Config.EffectiveRefreshInterval()
	for _, u := range in.Stats {
		if in.Now.Sub(u.ComputedAt) <= maxAge {
			s.stats[statKey{u.Pool, u.Agent, u.Model, u.Effort, u.StepKind}] = u
		}
	}
	for _, w := range in.Pending {
		s.commit(w.Pool, s.cost(w.Pool, w.Agent, w.Model, w.Effort, w.StepKind))
	}

	decided := map[string]chain.StepSelection{}
	present := in.Def.JobSteps()
	for _, name := range []string{store.ChainStepDesign, store.ChainStepDesignReview, store.ChainStepDesignFix} {
		if !slices.Contains(present, name) {
			continue
		}
		sel, err := s.step(name, decided, "")
		if err != nil {
			return nil, err
		}
		decided[name] = sel
		if name != store.ChainStepDesignFix {
			s.commitStep(sel)
		}
	}
	if err := s.implementAndReview(decided); err != nil {
		return nil, err
	}
	out := &chain.ModelSelection{}
	for _, name := range []string{store.ChainStepDesign, store.ChainStepDesignReview, store.ChainStepDesignFix,
		store.ChainStepImplement, store.ChainStepFix, store.ChainStepReview} {
		if sel, ok := decided[name]; ok {
			sel.Reason = describe(sel, s.in.Config.EffectiveMinSamples())
			out.Steps = append(out.Steps, sel)
		}
	}
	return out, nil
}

func (s *selector) commit(pool string, c chain.CostEstimate) {
	if c.Basis == basisInsufficient {
		s.unknown[pool]++
		return
	}
	s.committed[pool] += c.Weekly
}

// stepKind is the statistics key of a step's first execution.
func stepKind(name string) string { return name }

func (s *selector) commitStep(sel chain.StepSelection) {
	s.commit(sel.Pool, s.cost(sel.Pool, sel.Agent, sel.Model, sel.Effort, stepKind(sel.Step)))
}

func (s *selector) template(name string) *chain.StepTemplate { return s.in.Def.Step(name) }

func fullySpecified(t *chain.StepTemplate) bool { return t.Agent != "" && t.Model != "" }

func (s *selector) poolOf(t *chain.StepTemplate, agent, model string) string {
	if t.Pool != "" {
		return t.Pool
	}
	return quota.ResolvePoolByAppliesTo(s.in.Pools, agent, model)
}

func (s *selector) explicit(name string) chain.StepSelection {
	t := s.template(name)
	return chain.StepSelection{Step: name, Agent: t.Agent, Model: t.Model, Effort: t.Effort,
		Pool: s.poolOf(t, t.Agent, t.Model), Code: chain.SelectionExplicit}
}

// options lists the candidates of source that fit the explicit fields and weight of step
// name, in table order. The rest are returned with the reason.
func (s *selector) options(name, source, followEffort string) ([]option, []chain.ExcludedOption, error) {
	t := s.template(name)
	weight := t.Weight
	if weight == "" {
		weight = chain.WeightStandard
	}
	var (
		out      []option
		excluded []chain.ExcludedOption
	)
	for _, c := range s.in.Config.Steps[source].Candidates {
		drop := func(reason string) {
			excluded = append(excluded, chain.ExcludedOption{Agent: c.Agent, Model: c.Model, Reason: reason})
		}
		o := option{agent: c.Agent, model: c.Model, effort: c.Effort}
		if followEffort != "" && store.ValidateEffort(c.Agent, followEffort) == nil {
			o.effort = followEffort
		}
		if t.Effort != "" {
			o.effort = t.Effort
		}
		o.pool = quota.ResolvePoolByAppliesTo(s.in.Pools, c.Agent, c.Model)
		switch {
		case t.Agent != "" && t.Agent != c.Agent, t.Model != "" && t.Model != c.Model:
			drop("does not match the definition")
		case store.ValidateEffort(o.agent, o.effort) != nil:
			drop("effort is not supported")
		case t.Pool != "" && t.Pool != o.pool:
			drop("belongs to another pool")
		case len(c.Weights) > 0 && !slices.Contains(c.Weights, weight):
			drop("not used for weight " + weight)
		default:
			if s.in.Usable != nil {
				if err := s.in.Usable(c.Agent, c.Model); err != nil {
					drop(err.Error())
					continue
				}
			}
			out = append(out, o)
		}
	}
	if len(out) == 0 {
		var why []string
		for _, e := range excluded {
			why = append(why, e.Agent+"/"+e.Model+": "+e.Reason)
		}
		return nil, nil, fmt.Errorf("%w for steps.%s (%s)", ErrNoCandidate, name, strings.Join(why, "; "))
	}
	return out, excluded, nil
}

// evaluate fills the pool state and cost of each option under the current commitments.
func (s *selector) evaluate(name string, opts []option) []option {
	out := slices.Clone(opts)
	for i := range out {
		o := &out[i]
		o.cost = s.cost(o.pool, o.agent, o.model, o.effort, stepKind(name))
		ev := quota.EvaluatePool(o.pool, s.in.Snapshot, s.in.Eval)
		o.status = ev.Status
		o.state = chain.SelectionPool{Name: o.pool, Status: string(ev.Status),
			Committed: s.committed[o.pool], CommittedUnknown: s.unknown[o.pool]}
		var shortFloored bool
		if ps := ev.Snapshot; ps != nil {
			o.state.WeeklyRemaining, o.state.WeeklyResetAt = ps.WeeklyRemainingPercent, ps.WeeklyResetAt
			o.state.ShortRemaining = ps.ShortRemainingPercent
			if !ps.WeeklyAbsent {
				p := quota.PoolPace(o.pool, *ps, s.in.Pools[o.pool], s.in.Now, s.committed[o.pool])
				o.state.Headroom, o.state.Pace, shortFloored = p.Headroom, p.Pace, p.ShortFloored
			}
		}
		switch {
		case ev.Status != quota.PoolHealthy:
			o.blocked = "pool is " + string(ev.Status)
		case !ev.Snapshot.WeeklyAbsent && o.state.Headroom <= 0:
			o.blocked = "no weekly headroom"
		case !ev.Snapshot.WeeklyAbsent && !o.insufficient() && o.cost.Weekly > o.state.Headroom:
			o.blocked = fmt.Sprintf("estimated cost %.2f exceeds headroom %.1f", o.cost.Weekly, o.state.Headroom)
		default:
			o.usable = true
		}
		o.shortBlocked = shortFloored
		if o.usable && name == s.in.Def.Start && ev.Snapshot.ShortRemainingPercent != nil {
			if need, ok := s.shortCost(o.cost); ok && need > float64(*ev.Snapshot.ShortRemainingPercent-shortFloor) {
				o.shortBlocked = true
			}
		}
	}
	return out
}

// decide applies step 6 to evaluated options; the first one is the default.
func (s *selector) decide(opts []option) (int, string) {
	var usable, open []int
	unknown := 0
	for i, o := range opts {
		if o.status == quota.PoolUnknown {
			unknown++
		}
		if o.usable {
			usable = append(usable, i)
			if !o.shortBlocked {
				open = append(open, i)
			}
		}
	}
	if len(usable) == 0 {
		if s.in.Snapshot == nil || unknown == len(opts) {
			return 0, CodeDefaultUsageUnavailable
		}
		return 0, CodeDefaultAllBlocked
	}
	if len(open) == 0 {
		open = usable
	}
	if open[0] == 0 && opts[0].insufficient() {
		if len(s.stats) == 0 {
			return 0, CodeDefaultNoStats
		}
		return 0, CodeDefaultInsufficient
	}
	var known []int
	for _, i := range open {
		if i == 0 || !opts[i].insufficient() {
			known = append(known, i)
		}
	}
	if len(known) == 0 {
		return open[0], CodeNextHealthyInsufficient
	}
	chosen := s.pick(opts, known)
	switch {
	case chosen == 0 && len(known) < len(open) && s.pick(opts, open) != chosen:
		return chosen, CodeDefaultAlternativeShortStats
	case chosen == 0:
		return chosen, CodeDefault
	case open[0] == 0:
		return chosen, CodePaceSurplus
	}
	return chosen, CodeDefaultUnavailable
}

// pick returns the first option in table order within the urgent pace band.
func (s *selector) pick(opts []option, idx []int) int {
	best := opts[idx[0]].state.Pace
	for _, i := range idx[1:] {
		best = max(best, opts[i].state.Pace)
	}
	if best > s.in.Pace.EffectiveUrgentPace() {
		low := best * (1 - s.in.Pace.EffectiveTie())
		for _, i := range idx {
			if opts[i].state.Pace >= low {
				return i
			}
		}
	}
	return idx[0]
}

// selection turns a chosen option into a decision; extra lists options dropped earlier.
func (s *selector) selection(name string, opts []option, chosen int, code string, extra []chain.ExcludedOption) chain.StepSelection {
	o := opts[chosen]
	cost, state := o.cost, o.state
	sel := chain.StepSelection{Step: name, Agent: o.agent, Model: o.model, Effort: o.effort, Pool: o.pool,
		Code: code, Auto: true, Cost: &cost, PoolState: &state}
	for i, other := range opts {
		if i == chosen {
			continue
		}
		reason := other.blocked
		if reason == "" {
			reason = fmt.Sprintf("pace %.2f, not chosen", other.state.Pace)
			if other.shortBlocked {
				reason = "short window is low"
			}
			if other.insufficient() {
				reason += fmt.Sprintf(" (insufficient: solo n=%d, all n=%d)", other.cost.SoloWeekly.N, other.cost.AllWeekly.N)
			}
		}
		sel.Excluded = append(sel.Excluded, chain.ExcludedOption{Agent: other.agent, Model: other.model, Reason: reason})
	}
	sel.Excluded = append(sel.Excluded, extra...)
	return sel
}

// followable drops the candidates of source that would leave a step following it without
// any candidate. A follower that can be decided from the candidate table drops nothing.
func (s *selector) followable(source, banned string, opts []option, excluded []chain.ExcludedOption) ([]option, []chain.ExcludedOption, error) {
	present := s.in.Def.JobSteps()
	for _, name := range stepOrder {
		cfg := s.in.Config.Steps[name]
		if cfg.Follow != source || !slices.Contains(present, name) || fullySpecified(s.template(name)) {
			continue
		}
		ban := ""
		if name == store.ChainStepFix {
			ban = banned
		}
		fallback, _, err := s.options(name, source, cfg.Effort)
		if ban != "" {
			fallback, _ = withoutFamily(fallback, nil, ban, "")
		}
		if err == nil && len(fallback) > 0 {
			continue
		}
		var kept []option
		for _, o := range opts {
			sel, ok := s.follow(name, chain.StepSelection{Agent: o.agent, Model: o.model}, cfg.Effort)
			if ok && (ban == "" || quota.ModelFamily(sel.Model) != ban) {
				kept = append(kept, o)
				continue
			}
			excluded = append(excluded, chain.ExcludedOption{Agent: o.agent, Model: o.model,
				Reason: "leaves no candidate for steps." + name})
		}
		if len(kept) == 0 {
			if err == nil {
				err = fmt.Errorf("%w for steps.%s in a family other than the review model's", ErrNoCandidate, name)
			}
			return nil, nil, err
		}
		opts = kept
	}
	return opts, excluded, nil
}

// step decides one step. A non-empty banned family is removed from automatic choices.
func (s *selector) step(name string, decided map[string]chain.StepSelection, banned string) (chain.StepSelection, error) {
	t := s.template(name)
	if fullySpecified(t) {
		return s.explicit(name), nil
	}
	cfg := s.in.Config.Steps[name]
	source, followEffort := name, ""
	if cfg.Follow != "" {
		source, followEffort = cfg.Follow, cfg.Effort
		if from, ok := decided[cfg.Follow]; ok {
			if sel, ok := s.follow(name, from, followEffort); ok && (banned == "" || quota.ModelFamily(sel.Model) != banned) {
				return sel, nil
			}
		}
	}
	opts, excluded, err := s.options(name, source, followEffort)
	if err != nil {
		return chain.StepSelection{}, err
	}
	if banned != "" {
		opts, excluded = withoutFamily(opts, excluded, banned, "same family as review")
		if len(opts) == 0 {
			return chain.StepSelection{}, fmt.Errorf("%w for steps.%s in a family other than the review model's", ErrNoCandidate, name)
		}
	}
	if opts, excluded, err = s.followable(name, "", opts, excluded); err != nil {
		return chain.StepSelection{}, err
	}
	opts = s.evaluate(name, opts)
	chosen, code := s.decide(opts)
	if cfg.Follow != "" {
		code = CodeFollowConflict
	}
	return s.selection(name, opts, chosen, code, excluded), nil
}

// follow takes over the source step's model when the explicit fields allow it.
func (s *selector) follow(name string, from chain.StepSelection, followEffort string) (chain.StepSelection, bool) {
	t := s.template(name)
	effort := t.Effort
	if effort == "" && store.ValidateEffort(from.Agent, followEffort) == nil {
		effort = followEffort
	}
	pool := quota.ResolvePoolByAppliesTo(s.in.Pools, from.Agent, from.Model)
	if t.Agent != "" && t.Agent != from.Agent || t.Model != "" && t.Model != from.Model ||
		store.ValidateEffort(from.Agent, effort) != nil || t.Pool != "" && t.Pool != pool {
		return chain.StepSelection{}, false
	}
	if t.Pool != "" {
		pool = t.Pool
	}
	return chain.StepSelection{Step: name, Agent: from.Agent, Model: from.Model, Effort: effort, Pool: pool,
		Code: CodeFollow, Auto: true}, true
}

func withoutFamily(opts []option, excluded []chain.ExcludedOption, family, reason string) ([]option, []chain.ExcludedOption) {
	var kept []option
	for _, o := range opts {
		if o.family() == family {
			excluded = append(excluded, chain.ExcludedOption{Agent: o.agent, Model: o.model, Reason: reason})
			continue
		}
		kept = append(kept, o)
	}
	return kept, excluded
}

// implementAndReview decides implement, fix and review together so that the review
// model's family differs from the implementer's (docs/28).
func (s *selector) implementAndReview(decided map[string]chain.StepSelection) error {
	implementT, reviewT := s.template(store.ChainStepImplement), s.template(store.ChainStepReview)
	separate := s.in.Config.EffectiveSeparateImplementReview()
	banned := ""
	if separate && fullySpecified(reviewT) {
		banned = quota.ModelFamily(reviewT.Model)
	}
	var (
		cands    []option
		excluded []chain.ExcludedOption
		review   []option
		reviewEx []chain.ExcludedOption
		err      error
	)
	if !fullySpecified(implementT) {
		if cands, excluded, err = s.options(store.ChainStepImplement, store.ChainStepImplement, ""); err != nil {
			return err
		}
		if banned != "" {
			if cands, excluded = withoutFamily(cands, excluded, banned, "same family as review"); len(cands) == 0 {
				return fmt.Errorf("%w for steps.%s in a family other than the review model's", ErrNoCandidate, store.ChainStepImplement)
			}
		}
		if cands, excluded, err = s.followable(store.ChainStepImplement, banned, cands, excluded); err != nil {
			return err
		}
	}
	if !fullySpecified(reviewT) {
		if review, reviewEx, err = s.options(store.ChainStepReview, store.ChainStepReview, ""); err != nil {
			return err
		}
	}

	// allowed drops review options sharing a family with implement or fix.
	allowed := func(impl, fix chain.StepSelection) ([]option, []chain.ExcludedOption) {
		opts, ex := slices.Clone(review), slices.Clone(reviewEx)
		if separate {
			opts, ex = withoutFamily(opts, ex, quota.ModelFamily(impl.Model), "same family as implement")
			opts, ex = withoutFamily(opts, ex, quota.ModelFamily(fix.Model), "same family as fix")
		}
		return opts, ex
	}
	// assign commits implement and decides fix. When the preferred fix would take the only
	// family left for review, it returns instead every fix that reserves a review family.
	assign := func(impl chain.StepSelection) ([]chain.StepSelection, error) {
		s.commitStep(impl)
		decided[store.ChainStepImplement] = impl
		fixBanned := banned
		// Two explicit steps may share a family, and fix may then follow implement.
		if fullySpecified(implementT) && quota.ModelFamily(impl.Model) == banned {
			fixBanned = ""
		}
		fix, err := s.step(store.ChainStepFix, decided, fixBanned)
		if err != nil || fullySpecified(reviewT) {
			return []chain.StepSelection{fix}, err
		}
		if opts, _ := allowed(impl, fix); len(opts) > 0 {
			return []chain.StepSelection{fix}, nil
		}
		var fixes []chain.StepSelection
		for _, o := range review {
			// No candidate for fix outside this family only rules out this reservation.
			other, err := s.step(store.ChainStepFix, decided, o.family())
			if errors.Is(err, ErrNoCandidate) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if opts, _ := allowed(impl, other); len(opts) > 0 {
				fixes = append(fixes, other)
			}
		}
		return fixes, nil
	}
	finishReview := func(sel chain.StepSelection) {
		decided[store.ChainStepReview] = sel
		s.commitStep(sel)
	}

	committed, unknown := cloneMap(s.committed), cloneMap(s.unknown)
	reset := func() { s.committed, s.unknown = cloneMap(committed), cloneMap(unknown) }

	remaining := slices.Clone(cands)
	preferred, preferredUsable := "", false
	for {
		var impl chain.StepSelection
		var picked string
		if fullySpecified(implementT) {
			impl = s.explicit(store.ChainStepImplement)
		} else {
			if len(remaining) == 0 {
				break
			}
			opts := s.evaluate(store.ChainStepImplement, remaining)
			chosen, code := s.decide(opts)
			picked = opts[chosen].name()
			if preferred == "" {
				preferred, preferredUsable = picked, opts[chosen].usable
			} else if picked != preferred {
				// A blocked implementer is no better than a review held later.
				if preferredUsable && !opts[chosen].usable {
					break
				}
				code = CodeFamilySeparation
			}
			impl = s.selection(store.ChainStepImplement, opts, chosen, code, excluded)
		}
		fixes, err := assign(impl)
		if err != nil {
			return err
		}
		if fullySpecified(reviewT) {
			decided[store.ChainStepFix] = fixes[0]
			finishReview(s.explicit(store.ChainStepReview))
			return nil
		}
		for _, fix := range fixes {
			opts, ex := allowed(impl, fix)
			if len(opts) == 0 {
				continue
			}
			opts = s.evaluate(store.ChainStepReview, opts)
			chosen, code := s.decide(opts)
			if opts[chosen].usable {
				all := s.evaluate(store.ChainStepReview, review)
				if first, _ := s.decide(all); all[first].name() != opts[chosen].name() && all[first].family() != opts[chosen].family() {
					code = CodeFamilySeparation
				}
				decided[store.ChainStepFix] = fix
				finishReview(s.selection(store.ChainStepReview, opts, chosen, code, ex))
				return nil
			}
		}
		reset()
		if fullySpecified(implementT) {
			break
		}
		remaining = slices.DeleteFunc(remaining, func(o option) bool { return o.name() == picked })
	}

	// No candidate pair is usable now: keep the defaults and let the gate hold them.
	tries := len(cands)
	if fullySpecified(implementT) {
		tries = 1
	}
	for i := range tries {
		reset()
		var impl chain.StepSelection
		if fullySpecified(implementT) {
			impl = s.explicit(store.ChainStepImplement)
		} else {
			opts := s.evaluate(store.ChainStepImplement, cands)
			_, code := s.decide(opts[i : i+1])
			impl = s.selection(store.ChainStepImplement, opts, i, code, excluded)
		}
		fixes, err := assign(impl)
		if err != nil {
			return err
		}
		if len(fixes) == 0 {
			continue
		}
		fix := fixes[0]
		opts, ex := allowed(impl, fix)
		if len(opts) == 0 {
			continue
		}
		opts = s.evaluate(store.ChainStepReview, opts)
		_, code := s.decide(opts)
		decided[store.ChainStepFix] = fix
		finishReview(s.selection(store.ChainStepReview, opts, 0, code, ex))
		return nil
	}
	return fmt.Errorf("%w for steps.review in a family other than the implementer's", ErrNoCandidate)
}

func cloneMap[V any](m map[string]V) map[string]V {
	out := map[string]V{}
	for k, v := range m {
		out[k] = v
	}
	return out
}
