package chainselect

import (
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
)

const (
	basisSolo         = "solo"
	basisUpperBound   = "upper_bound"
	basisInsufficient = "insufficient"
)

// ratio is the weekly points one full short window costs; the snapshot wins over config.
func (s *selector) ratio(pool string) (float64, bool) {
	if s.in.Snapshot != nil {
		if r := s.in.Snapshot.Pools[pool].ShortWeeklyRatioPercent; r != nil {
			return *r, true
		}
	}
	if r := s.in.Pools[pool].ShortWeeklyRatioPercent; r != nil {
		return *r, true
	}
	return 0, false
}

// cost estimates the weekly consumption of one execution. Integer-percent pools round the
// weekly delta to 0 or 1, so the short window is converted when a ratio is known.
func (s *selector) cost(pool, agent, model, effort, step string) chain.CostEstimate {
	u, ok := s.stats[statKey{pool, agent, model, effort, step}]
	if !ok {
		return chain.CostEstimate{Basis: basisInsufficient}
	}
	c := chain.CostEstimate{SoloWeekly: u.SoloWeekly, SoloShort: u.SoloShort, AllWeekly: u.AllWeekly, AllShort: u.AllShort}
	least := s.in.Config.EffectiveMinSamples()
	ratio, convert := s.ratio(pool)
	convert = convert && u.Granularity == "integer_percent"
	switch {
	case convert && u.SoloShort.N >= least:
		c.Weekly, c.Basis, c.Converted = u.SoloShort.Median*ratio/100, basisSolo, true
	case u.SoloWeekly.N >= least:
		c.Weekly, c.Basis = u.SoloWeekly.Median, basisSolo
	case convert && u.AllShort.N >= least:
		c.Weekly, c.Basis, c.Converted = u.AllShort.Median*ratio/100, basisUpperBound, true
	case u.AllWeekly.N >= least:
		c.Weekly, c.Basis = u.AllWeekly.Median, basisUpperBound
	default:
		c.Basis = basisInsufficient
	}
	return c
}

// shortCost is the expected short window points of one execution.
func (s *selector) shortCost(c chain.CostEstimate) (float64, bool) {
	least := s.in.Config.EffectiveMinSamples()
	switch {
	case c.SoloShort.N >= least:
		return c.SoloShort.Median, true
	case c.AllShort.N >= least:
		return c.AllShort.Median, true
	}
	return 0, false
}

// describe is the text stored with the job and shown to users.
func describe(sel chain.StepSelection, least int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s/%s", sel.Step, sel.Agent, sel.Model)
	if sel.Effort != "" {
		fmt.Fprintf(&b, " effort=%s", sel.Effort)
	}
	fmt.Fprintf(&b, " (%s)", sel.Code)
	if c := sel.Cost; c != nil {
		if c.Basis == basisInsufficient {
			fmt.Fprintf(&b, "\n  cost: unknown (solo n=%d, all n=%d)", c.SoloWeekly.N, c.AllWeekly.N)
		} else {
			weekly, short, group := c.SoloWeekly, c.SoloShort, "solo"
			if c.Basis == basisUpperBound {
				weekly, short, group = c.AllWeekly, c.AllShort, "upper bound"
			}
			if c.Converted {
				fmt.Fprintf(&b, "\n  cost: weekly≈%.2fpt (short median %g converted, %s n=%d)", c.Weekly, short.Median, group, short.N)
			} else {
				fmt.Fprintf(&b, "\n  cost: weekly≈%.2fpt (weekly median, %s n=%d", c.Weekly, group, weekly.N)
				if short.N < least {
					fmt.Fprintf(&b, "; short n=%d is below %d", short.N, least)
				}
				b.WriteString(")")
			}
			fmt.Fprintf(&b, ", max weekly %g", weekly.Max)
		}
	}
	if p := sel.PoolState; p != nil {
		fmt.Fprintf(&b, "\n  pool %s: %s, weekly %d%%, committed %.2f", p.Name, p.Status, p.WeeklyRemaining, p.Committed)
		if p.CommittedUnknown > 0 {
			fmt.Fprintf(&b, " (+%d unknown)", p.CommittedUnknown)
		}
		fmt.Fprintf(&b, ", headroom %.1f", p.Headroom)
		if p.WeeklyResetAt != nil {
			fmt.Fprintf(&b, ", reset %s", p.WeeklyResetAt.Local().Format("01/02 15:04"))
		}
		fmt.Fprintf(&b, ", pace %.2f", p.Pace)
	}
	for _, e := range sel.Excluded {
		fmt.Fprintf(&b, "\n  %s/%s: %s", e.Agent, e.Model, e.Reason)
	}
	return b.String()
}
