package chain

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// ErrChangeGuardIntegration marks a run whose conflicts are not resolved automatically:
// merging the base would count upstream changes as violations (docs/28).
var ErrChangeGuardIntegration = errors.New("change_guard is not supported by integration runs")

// IntegrationInput names one attempt to resolve a queued pull request.
type IntegrationInput struct {
	EntryID int64
	Attempt int
	// BaseRef, BaseSHA and HeadSHA are what serve read from GitHub.
	BaseRef string
	BaseSHA string
	HeadSHA string
}

const resolveInstructions = `Resolve the merge conflict of {{publish.repo}} PR #{{publish.pr}} with its base branch.
1. Check that the pull request head is still %[2]s. If it differs, push nothing and stop.
2. Fetch the base branch %[1]s from origin (it was at %[3]s) and merge it into the pull request branch with a merge commit. Do not rebase and do not force push: reviewed commits stay in the history.
3. Resolve the conflicts keeping the intent of both sides, then run the tests. Do not add features or unrelated cleanups.
4. If the two sides have requirements that cannot both hold, do not guess: push nothing, write the reason to .qf-chain/{{run.id}}/resolve-blocked.md instead of resolve.md, and stop.
5. After pushing, write the base SHA, the conflicting files, your decisions, the test results and the pushed head to .qf-chain/{{run.id}}/resolve.md.
Do not merge the pull request, do not enable auto-merge and do not mark it ready for review. Keep .qf-chain out of commits.`

const reviewAppendix = `

This is a re-review after the base branch was merged to resolve a conflict. Read .qf-chain/{{run.id}}/resolve.md, look hardest at the resolved parts and how they combine with the base branch, and still judge the whole pull request.`

// ComposeIntegration builds the definition of an integration run from the definition of
// the run that first queued the pull request (docs/30). It does not pass ParseDefinition,
// which rejects start: resolve, but gets the same validation.
func ComposeIntegration(origin *Definition, in IntegrationInput, maxRoundsCap int) (*Definition, error) {
	if origin.ChangeGuard != nil {
		return nil, ErrChangeGuardIntegration
	}
	if origin.Version != 2 || origin.Steps.Fix == nil || origin.Steps.Review == nil || origin.Steps.Publish == nil {
		return nil, fmt.Errorf("%w: integration needs a v2 definition", ErrInvalidDefinition)
	}
	if !statecheck.ValidBranch(in.BaseRef) || strings.Contains(in.BaseRef, "{{") ||
		!commitRe.MatchString(in.BaseSHA) || !commitRe.MatchString(in.HeadSHA) {
		return nil, fmt.Errorf("%w: the base branch or a commit cannot be used", ErrInvalidDefinition)
	}
	clone := func(t *StepTemplate) *StepTemplate {
		if t == nil {
			return nil
		}
		c := *t
		c.AltPools = append([]string(nil), t.AltPools...)
		c.StateChecks, c.Preconditions = nil, nil
		return &c
	}
	fix := origin.Steps.Fix
	title := "[integration] " + strings.TrimPrefix(origin.Title, "[integration] ")
	for len(title) > 200 {
		_, n := utf8.DecodeLastRuneInString(title)
		title = title[:len(title)-n]
	}
	review := clone(origin.Steps.Review)
	if !strings.Contains(review.Instructions, reviewAppendix) {
		review.Instructions += reviewAppendix
	}
	d := &Definition{
		Version: 2, PublishRepo: origin.PublishRepo, Scope: origin.Scope, Title: title,
		Project: origin.Project, Priority: origin.Priority, Workspace: origin.Workspace,
		RequestID: fmt.Sprintf("%s%d:%d", store.IntegrationRequestIDPrefix, in.EntryID, in.Attempt),
		Start:     store.ChainStepResolve, MaxRounds: 1,
		ReuseVerdictOnSameHead: origin.ReuseVerdictOnSameHead,
		StopOnUnchangedFix:     origin.StopOnUnchangedFix,
		ConvergenceGuard:       origin.ConvergenceGuard,
		Steps: Steps{
			Resolve: &StepTemplate{
				Title: "Resolve conflicts with the base branch", Agent: fix.Agent, Model: fix.Model, Effort: fix.Effort,
				Pool: fix.Pool, AltPools: append([]string(nil), fix.AltPools...), OnRateLimit: fix.OnRateLimit,
				Instructions:       fmt.Sprintf(resolveInstructions, in.BaseRef, in.HeadSHA, in.BaseSHA),
				AcceptanceCriteria: "file_nonempty: .qf-chain/{{run.id}}/" + ResolveReportName,
			},
			Review: review, Fix: clone(fix), Publish: clone(origin.Steps.Publish),
			PublishApproval: clone(origin.Steps.PublishApproval),
		},
	}
	if err := d.normalize(max(maxRoundsCap, 1), true); err != nil {
		return nil, err
	}
	raw, _, err := d.CanonicalJSON()
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxDefinitionBytes {
		return nil, fmt.Errorf("%w: definition exceeds %d bytes", ErrInvalidDefinition, MaxDefinitionBytes)
	}
	return d, nil
}
