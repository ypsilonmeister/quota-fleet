package chain

import (
	"fmt"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// ApprovalAction is the only action of an approval step (docs/29).
const ApprovalAction = "approval"

func (d *Definition) normalizeApprovals() error {
	if d.Steps.DesignApproval == nil && d.Steps.PublishApproval == nil {
		return nil
	}
	if d.Version != 2 {
		return fmt.Errorf("%w: approval steps require v2", ErrInvalidDefinition)
	}
	for _, g := range []struct {
		gate, step string
		template   *StepTemplate
		rework     *StepTemplate
	}{
		{store.ChainGateDesign, store.ChainStepDesignFix, d.Steps.DesignApproval, d.Steps.DesignFix},
		{store.ChainGatePublish, store.ChainStepFix, d.Steps.PublishApproval, d.Steps.Fix},
	} {
		if g.template == nil {
			continue
		}
		if g.template.Action != ApprovalAction {
			return fmt.Errorf("%w: steps.%s.action must be %q", ErrInvalidDefinition, g.gate, ApprovalAction)
		}
		if g.gate == store.ChainGateDesign && (d.Start != store.ChainStepDesign || g.rework == nil) {
			return fmt.Errorf("%w: steps.design_approval requires start: design and steps.design_fix", ErrInvalidDefinition)
		}
		if g.rework == nil || !mentions(g.rework.Instructions, "approval.comment") {
			return fmt.Errorf("%w: steps.%s.instructions require {{approval.comment}} with steps.%s", ErrInvalidDefinition, g.step, g.gate)
		}
	}
	return nil
}

// ReachableApprovals lists the declared gates a run starting at entry can still reach.
func ReachableApprovals(d *Definition, entry string) []string {
	var out []string
	if d.Steps.DesignApproval != nil && (entry == store.ChainStepDesign || entry == store.ChainStepDesignReview || entry == store.ChainStepDesignFix) {
		out = append(out, store.ChainGateDesign)
	}
	if d.Steps.PublishApproval != nil {
		out = append(out, store.ChainGatePublish)
	}
	return out
}
