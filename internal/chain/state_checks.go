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
	if d.Version == 2 {
		return d.validateV2StateChecks()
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
			if c.NotHeadSHA != nil && c.NotHeadSHA.From != "" {
				return invalid("not_head_sha references require v2")
			}
			if c.HeadSHA == nil {
				continue
			}
			switch c.HeadSHA.From {
			case statecheck.RefLatestHead, statecheck.RefFixHead:
				return invalid("reference %q requires v2", c.HeadSHA.From)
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

// validateV2StateChecks ensures each head-writing step checks the frozen PR and branch.
func (d *Definition) validateV2StateChecks() error {
	invalid := func(message string) error { return fmt.Errorf("%w: %s", ErrInvalidDefinition, message) }
	target := d.StateTarget
	if target != nil {
		target.Repo = strings.ToLower(target.Repo)
		if !statecheck.ValidRepo(target.Repo) || target.Repo != d.PublishRepo || !statecheck.ValidBranch(target.Branch) {
			return invalid("state_target requires publish_repo and a valid branch")
		}
		if wt := d.Workspace.WorktreeSpec; wt != nil && wt.Branch != "" && wt.Branch != target.Branch {
			return invalid("state_target.branch must match workspace.worktree_spec.branch")
		}
		for _, v := range []string{"publish_target.path", "publish_target.nonce"} {
			if !mentions(d.Steps.Fix.Instructions, v) {
				return invalid("fix instructions require {{" + v + "}}")
			}
		}
	}
	for _, name := range []string{store.ChainStepDesign, store.ChainStepDesignReview, store.ChainStepDesignFix,
		store.ChainStepImplement, store.ChainStepReview, store.ChainStepFix, store.ChainStepPublish} {
		step := d.Step(name)
		if step == nil {
			continue
		}
		var headRef string
		switch name {
		case store.ChainStepImplement:
			headRef = statecheck.RefImplementHead
		case store.ChainStepFix:
			headRef = statecheck.RefFixHead
		case store.ChainStepReview:
		default:
			if len(step.StateChecks) != 0 {
				return invalid("state_checks are limited to implement, review and fix on v2")
			}
		}
		var branch, pr bool
		for _, c := range step.StateChecks {
			if target == nil || c.Repo != target.Repo {
				return invalid("v2 state_checks require state_target and must query publish_repo")
			}
			if c.PR != nil && c.PR.From != statecheck.RefImplementPR {
				return invalid("v2 state_checks must reference implement.pr")
			}
			if c.NotHeadSHA != nil && c.NotHeadSHA.From != "" && name != store.ChainStepFix {
				return invalid("not_head_sha references are limited to fix")
			}
			if c.HeadSHA == nil || c.HeadSHA.From == "" {
				continue
			}
			ref := c.HeadSHA.From
			if name == store.ChainStepReview && (ref == statecheck.RefLatestHead || ref == statecheck.RefReviewedCommit) {
				continue
			}
			if ref != headRef {
				return invalid("invalid head_sha reference for " + name)
			}
			branch = branch || (c.Kind == statecheck.KindBranch && c.Branch == target.Branch)
			pr = pr || (c.Kind == statecheck.KindPR && c.State == "OPEN" && c.HeadBranch == target.Branch)
		}
		if target != nil && headRef != "" && (!branch || !pr) {
			return invalid("state_target requires " + name + " state_checks for its branch and OPEN pull request at " + headRef)
		}
	}
	return nil
}
