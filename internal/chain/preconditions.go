package chain

import (
	"errors"
	"fmt"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// ErrPreconditionReference marks a reference whose saved value is missing or malformed.
// The run stops; retrying cannot produce it.
var ErrPreconditionReference = errors.New("precondition reference is unavailable")

var allChainSteps = []string{store.ChainStepDesign, store.ChainStepDesignReview, store.ChainStepDesignFix,
	store.ChainStepImplement, store.ChainStepReview, store.ChainStepFix, store.ChainStepPublish}

// HasPreconditions reports whether any step declares a launch precondition.
func (d *Definition) HasPreconditions() bool { return len(d.PreconditionRepos()) > 0 }

// PreconditionRepos lists the distinct repositories the definition's preconditions name.
func (d *Definition) PreconditionRepos() []string {
	var all statecheck.Preconditions
	for _, name := range allChainSteps {
		if t := d.Step(name); t != nil {
			all = append(all, t.Preconditions...)
		}
	}
	return all.Repos()
}

// validatePreconditions limits each reference to the steps whose saved artifacts give it.
func (d *Definition) validatePreconditions() error {
	v2 := d.Version == 2
	for _, name := range allChainSteps {
		t := d.Step(name)
		if t == nil {
			continue
		}
		for i, c := range t.Preconditions {
			invalid := func(format string, args ...any) error {
				return fmt.Errorf("%w: steps.%s.preconditions[%d]: "+format,
					append([]any{ErrInvalidDefinition, name, i}, args...)...)
			}
			if v2 && c.Repo != d.PublishRepo {
				return invalid("repo must be publish_repo")
			}
			if c.PR != nil && c.PR.From != "" {
				if name != store.ChainStepReview && name != store.ChainStepFix && name != store.ChainStepPublish {
					return invalid("pr must be a literal on this step")
				}
				if !v2 && (d.StateTarget == nil || c.Repo != d.StateTarget.Repo) {
					return invalid("{from: implement.pr} requires state_target with the same repo")
				}
			}
			if c.HeadSHA == nil {
				continue
			}
			switch c.HeadSHA.From {
			case "":
			case statecheck.RefLatestHead:
				if name != store.ChainStepReview || !v2 || d.StateTarget == nil {
					return invalid("{from: head.latest} is limited to v2 review with state_target")
				}
			case statecheck.RefReviewedCommit:
				if name != store.ChainStepFix && !(name == store.ChainStepPublish && !v2) {
					return invalid("{from: verdict.reviewed_commit} is limited to fix and v1 publish")
				}
			}
		}
	}
	return nil
}
