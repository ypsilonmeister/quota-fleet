package chain

import (
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// StateTarget fixes, at registration, the repository and branch the implement step must
// push to (docs/25). The artifact supplies only the PR number and head SHA.
type StateTarget struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
}

// HasStateChecks reports whether the definition declares any state check or target.
func (d *Definition) HasStateChecks() bool {
	return d.StateTarget != nil || len(d.StateRepos()) > 0
}

// StateRepos lists the distinct repositories the definition's state checks may query.
func (d *Definition) StateRepos() []string {
	var all statecheck.List
	if d.StateTarget != nil {
		all = append(all, statecheck.Check{Repo: d.StateTarget.Repo})
	}
	for _, name := range []string{store.ChainStepImplement, store.ChainStepReview, store.ChainStepFix, store.ChainStepPublish} {
		if t := d.Step(name); t != nil {
			all = append(all, t.StateChecks...)
		}
	}
	return all.Repos()
}

func (d *Definition) validateStateChecks() error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrInvalidDefinition}, args...)...)
	}
	if t := d.StateTarget; t != nil {
		t.Repo = strings.ToLower(t.Repo)
		if !statecheck.ValidRepo(t.Repo) || !statecheck.ValidBranch(t.Branch) {
			return invalid("state_target requires a GitHub owner/repo and a branch name")
		}
		for _, v := range []string{"state_target.path", "state_target.nonce"} {
			if !mentions(d.Steps.Implement.Instructions, v) {
				return invalid("implement instructions require {{%s}}", v)
			}
		}
	}
	for _, name := range []string{store.ChainStepImplement, store.ChainStepReview, store.ChainStepFix, store.ChainStepPublish} {
		step := d.Step(name)
		if step == nil {
			continue
		}
		for i, c := range step.StateChecks {
			if c.PR != nil && c.PR.From != "" {
				if d.StateTarget == nil || c.Repo != d.StateTarget.Repo {
					return invalid("steps.%s.state_checks[%d]: {from: implement.pr} requires state_target with the same repo", name, i)
				}
			}
			if c.HeadSHA == nil {
				continue
			}
			switch c.HeadSHA.From {
			case statecheck.RefImplementHead:
				if name != store.ChainStepImplement || d.StateTarget == nil || c.Repo != d.StateTarget.Repo {
					return invalid("steps.%s.state_checks[%d]: {from: implement.head_sha} is limited to implement with the state_target repo", name, i)
				}
			case statecheck.RefReviewedCommit:
				if name != store.ChainStepPublish {
					return invalid("steps.%s.state_checks[%d]: {from: verdict.reviewed_commit} is limited to publish", name, i)
				}
			}
		}
	}
	if t := d.StateTarget; t != nil {
		var branch, pr bool
		for _, c := range d.Steps.Implement.StateChecks {
			if c.Repo != t.Repo || c.HeadSHA == nil || c.HeadSHA.From != statecheck.RefImplementHead {
				continue
			}
			switch c.Kind {
			case statecheck.KindBranch:
				branch = branch || c.Branch == t.Branch
			case statecheck.KindPR:
				pr = pr || (c.PR.From == statecheck.RefImplementPR && c.State == "OPEN" && c.HeadBranch == t.Branch)
			}
		}
		if !branch || !pr {
			return invalid("state_target requires implement state_checks for both its branch and its OPEN pull request at {from: implement.head_sha}")
		}
	}
	return nil
}
