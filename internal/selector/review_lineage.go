package selector

import (
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

// reviewSeries refines the GPT family for review independence. Quota classification
// still treats both series as GPT. Unlisted GPT models keep the broader GPT family.
var reviewSeries = map[string]string{
	"gpt-6.2-sol":   "sol",
	"gpt-6.2-astra": "astra",
}

// CheckReviewLineage requires distinct lines. A recognizable model ID wins over
// the agent. Unrecognized IDs can fall back to the native family for single-family agents.
// An unresolved family cannot establish independence.
func CheckReviewLineage(implementation, review Candidate) error {
	from, to := reviewModelLine(implementation), reviewModelLine(review)
	if from == quota.ModelFamilyUnknown || to == quota.ModelFamilyUnknown {
		return fmt.Errorf("review lineage unknown: implementation %s/%s (%s), review %s/%s (%s)",
			implementation.Agent, implementation.Model, from, review.Agent, review.Model, to)
	}
	if from != to {
		return nil
	}
	fromSeries := reviewSeries[strings.ToLower(strings.TrimSpace(implementation.Model))]
	toSeries := reviewSeries[strings.ToLower(strings.TrimSpace(review.Model))]
	if fromSeries != "" && toSeries != "" && fromSeries != toSeries {
		return nil
	}
	return fmt.Errorf("same review lineage: implementation %s/%s and review %s/%s share %s",
		implementation.Agent, implementation.Model, review.Agent, review.Model, from)
}

func reviewModelLine(c Candidate) string {
	if strings.TrimSpace(c.Model) == "" || strings.EqualFold(c.Agent, "agy") {
		return quota.ModelFamily(c.Model)
	}
	return modelLine(c)
}
