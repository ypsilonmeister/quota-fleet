package chainselect

import (
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
	"github.com/ypsilonmeister/quota-fleet/internal/usagestats"
)

// Work is one execution whose consumption the usage snapshot does not show yet.
type Work struct {
	Agent, Model, Effort, Pool, StepKind string
}

// remainingSteps is the shortest path after the current step, assuming every review
// passes. A running fix or design_fix still needs its re-review.
func remainingSteps(step string, round int) []string {
	switch step {
	case store.ChainStepDesign:
		return []string{store.ChainStepDesignReview, store.ChainStepImplement, store.ChainStepReview}
	case store.ChainStepDesignReview:
		return []string{store.ChainStepImplement, store.ChainStepReview}
	case store.ChainStepDesignFix:
		return []string{store.ChainStepDesignReview + "_r2", store.ChainStepImplement, store.ChainStepReview}
	case store.ChainStepImplement:
		return []string{store.ChainStepReview}
	case store.ChainStepFix:
		return []string{usagestats.StepKind(store.ChainStepReview, round)}
	}
	return nil
}

// MeasuredSince is the oldest pool measurement: jobs finished after it may be missing
// from the snapshot. It is zero without a snapshot.
func MeasuredSince(snap *quota.Snapshot) time.Time {
	var oldest time.Time
	if snap == nil {
		return oldest
	}
	for _, p := range snap.Pools {
		if at := measured(snap, p); !at.IsZero() && (oldest.IsZero() || at.Before(oldest)) {
			oldest = at
		}
	}
	return oldest
}

func measured(snap *quota.Snapshot, p quota.PoolSnapshot) time.Time {
	if !p.MeasuredAt.IsZero() {
		return p.MeasuredAt
	}
	return snap.MeasuredAt
}

// Pending lists what is committed: queued, claimed and held work, jobs that finished
// after their pool was measured, and the unstarted steps of running chains.
func Pending(steps []store.PendingStep, runs []store.RunningChain, snap *quota.Snapshot, pools map[string]config.PoolConfig) ([]Work, error) {
	var out []Work
	for _, p := range steps {
		kind := ""
		if p.Step != "" {
			kind = usagestats.StepKind(p.Step, p.Round)
		}
		if h := p.Held; h != nil {
			model, pool := h.Payload.Model, h.Pool
			if pool == "" {
				pool = quota.ResolvePoolByAppliesTo(pools, h.Payload.Agent, model)
			}
			out = append(out, Work{h.Payload.Agent, model, h.Payload.Effort, pool, kind})
			continue
		}
		j := p.Job
		pool := usagestats.Pool(j, pools)
		if j.Status == store.StatusDone {
			if snap == nil {
				continue
			}
			end := j.UpdatedAt
			if j.CompletedAt != nil {
				end = *j.CompletedAt
			}
			if j.UsageEnd != nil && !j.UsageEnd.MeasuredAt.IsZero() {
				end = j.UsageEnd.MeasuredAt
			}
			ps, ok := snap.Pools[pool]
			if !ok || !end.After(measured(snap, ps)) {
				continue
			}
		}
		out = append(out, Work{j.Agent, usagestats.Model(j), j.Effort, pool, kind})
	}
	for _, r := range runs {
		def, err := chain.EffectiveDefinition(r.Run)
		if err != nil {
			return nil, err
		}
		for _, kind := range remainingSteps(r.Step, r.Round) {
			name := kind
			switch kind {
			case store.ChainStepReview + "_r2":
				name = store.ChainStepReview
			case store.ChainStepDesignReview + "_r2":
				name = store.ChainStepDesignReview
			}
			t := def.Step(name)
			if t == nil {
				continue
			}
			pool := t.Pool
			if pool == "" {
				pool = quota.ResolvePoolByAppliesTo(pools, t.Agent, t.Model)
			}
			out = append(out, Work{t.Agent, t.Model, t.Effort, pool, kind})
		}
	}
	return out, nil
}
