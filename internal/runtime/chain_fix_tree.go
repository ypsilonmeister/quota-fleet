package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Tree observation after a fix (Issue #120, docs/22 §6). "changed" of the head
// observation only starts it: the compared tree always belongs to a commit that the branch
// ref and the pull request agree on in the same response.

const (
	fixTreeRetryDelay = 30 * time.Second // also the lifetime of a claim
	fixTreeMinTries   = 3
)

type fixTreeObservation struct {
	ref, pr, tree string
	// trees maps a compared commit to its tree; unreadable commits are absent.
	trees map[string]string
}

// settleFixTree advances the tree observation of a finished fix step of a guarded run. It
// reports true when the row is final and snap does not show it yet.
func (d *ChainDriver) settleFixTree(ctx context.Context, snap *store.ChainSnapshot, now time.Time) (bool, error) {
	run, step, job, head := snap.Run, snap.Step, snap.Job, snap.FixHead
	if run.DefinitionVersion != 2 || step == nil || step.Step != store.ChainStepFix || job == nil || job.Status != store.StatusDone ||
		head == nil || head.Result == store.ChainFixUnchanged || snap.FixTree != nil || snap.OwnershipProblem() != "" {
		return false, nil
	}
	def, err := chain.DecodeStored(run.DefinitionJSON)
	if err != nil || def.ConvergenceGuard == nil {
		return false, nil
	}
	row, err := d.store.EnsureChainFixTree(ctx, run.ID, step.Seq, job.ID, head.DoneSeenAt)
	if err != nil {
		return false, err
	}
	if row.State == store.ChainTreeFinal {
		return true, nil
	}
	record := def.ConvergenceGuard.Mode == chain.ConvergenceRecord
	save := func() (bool, error) {
		ok, err := d.store.SaveChainFixTree(ctx, row)
		return ok && row.State == store.ChainTreeFinal, err
	}
	final := func(result, detail string) (bool, error) {
		row.State, row.Result, row.Detail = store.ChainTreeFinal, result, detail
		row.ConfirmSHA, row.NextAttemptAt, row.FinalizedAt = "", nil, &now
		return save()
	}
	switch {
	case head.Result != store.ChainFixChanged:
		return final(store.ChainTreeUnavailable, "fix head was not observed")
	case !d.github.configured():
		return final(store.ChainTreeUnavailable, "publish app is not configured")
	case snap.Target == nil || snap.Target.PR <= 0:
		return final(store.ChainTreeUnavailable, "publish target is unavailable")
	}
	candidates := treeCandidates(snap)
	if len(candidates) == 0 {
		return final(store.ChainTreeUnavailable, "no reviewed commit to compare with")
	}
	if row.NextAttemptAt != nil && row.NextAttemptAt.After(now) {
		return false, nil
	}
	expired := func() bool {
		return now.After(row.DoneSeenAt.Add(d.fixHeadTimeout)) && row.Attempts >= fixTreeMinTries
	}
	if row.Generation%2 == 1 { // a claim that was never saved
		if record {
			return final(store.ChainTreeUnavailable, "observation was interrupted")
		}
		if expired() {
			return final(store.ChainTreeUnavailable, "observation timed out")
		}
	}
	confirm := row.ConfirmSHA
	if ok, err := d.store.ClaimChainFixTree(ctx, row, now.Add(fixTreeRetryDelay)); err != nil || !ok {
		return false, err
	}

	alloc, err := d.store.ChainWorktree(ctx, run)
	if err != nil {
		return false, err
	}
	branch := chain.ResolveWorkspace(def, alloc).Branch
	commits := make([]string, len(candidates))
	for i := range candidates {
		commits[i] = candidates[i].Commit
	}
	obs, err := d.github.observeFixTree(ctx, def.PublishRepo, run.PublishRepoID, snap.Target.PR, branch, commits)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	retry := func(detail string) (bool, error) {
		if record || expired() {
			return final(store.ChainTreeUnavailable, detail)
		}
		row.Detail = detail
		return save()
	}
	var mismatch branchMismatchError
	if errors.As(err, &mismatch) {
		return final(store.ChainTreeUnavailable, mismatch.Error())
	}
	if err != nil {
		return retry(err.Error())
	}
	row.RefSHA, row.PRHeadSHA = obs.ref, obs.pr
	if obs.ref != obs.pr {
		return retry("branch ref and pull request head differ")
	}
	if def.StateTarget != nil {
		h := snap.StateHead
		if h == nil || h.Seq != step.Seq || h.JobID != job.ID || h.Source != store.ChainStepFix || h.HeadSHA != obs.ref {
			return retry("observed head differs from the checked state head")
		}
	}
	for i := range candidates {
		candidates[i].Tree = obs.trees[candidates[i].Commit]
	}
	match, kind, missing := chain.MatchTree(obs.tree, candidates)
	row.HeadSHA, row.TreeSHA = obs.ref, obs.tree
	if match == nil {
		if len(missing) > 0 {
			return final(store.ChainTreeUnavailable, "commits are unavailable: "+strings.Join(missing, " "))
		}
		return final(store.ChainTreeDistinct, "")
	}
	row.Kind, row.MatchedRunID, row.MatchedSeq, row.MatchedCommit = kind, match.RunID, match.Seq, match.Commit
	switch {
	case def.StateTarget != nil:
		row.Confirmed = true
		return final(store.ChainTreeRepeated, "")
	case record:
		return final(store.ChainTreeRepeated, "")
	}
	// Without a state check, stopping needs two matches of one head after the settle time.
	if !now.Before(row.DoneSeenAt.Add(d.fixHeadSettle)) {
		if confirm == obs.ref {
			row.Confirmed = true
			return final(store.ChainTreeRepeated, "")
		}
		row.ConfirmSHA = obs.ref
	}
	row.Kind, row.MatchedRunID, row.MatchedSeq, row.MatchedCommit, row.HeadSHA, row.TreeSHA = "", "", 0, "", "", ""
	if expired() {
		return final(store.ChainTreeUnavailable, "the matching head was not confirmed in time")
	}
	row.Detail = ""
	return save()
}

// treeCandidates lists the reviewed commits of this run that asked for changes, plus the
// review the fix answered (which a resumed run carries from its source).
func treeCandidates(snap *store.ChainSnapshot) []chain.TreeCandidate {
	var out []chain.TreeCandidate
	index := map[string]int{}
	add := func(c chain.TreeCandidate) {
		if i, ok := index[c.Commit]; ok {
			c.Previous = c.Previous || out[i].Previous
			out[i] = c
			return
		}
		index[c.Commit] = len(out)
		out = append(out, c)
	}
	for _, r := range snap.ReviewHistory {
		if githubHeadPattern.MatchString(r.Commit) {
			add(chain.TreeCandidate{RunID: snap.Run.ID, Seq: r.Seq, Commit: r.Commit})
		}
	}
	if p := chain.UnchangedFixReview(snap.PrevReview); p != nil {
		add(chain.TreeCandidate{RunID: p.RunID, Seq: p.Seq, Commit: p.ReviewedCommit, Previous: true})
	}
	return out
}

// fixTreeQuery reads the PR head, its branch ref with that commit's tree, and the tree of
// every compared commit in one request. commits must be validated 40-digit SHAs.
func fixTreeQuery(commits []string) string {
	var b strings.Builder
	b.WriteString(`query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){id pullRequest(number:$number){state headRefName headRefOid headRepository{id} headRef{target{oid ... on Commit{tree{oid}}}}}`)
	for i, sha := range commits {
		fmt.Fprintf(&b, ` c%d:object(oid:"%s"){... on Commit{oid tree{oid}}}`, i, sha)
	}
	b.WriteString(`}}`)
	return b.String()
}

func (c *githubPublishClient) observeFixTree(ctx context.Context, repo, repoID string, pr int, branch string, commits []string) (fixTreeObservation, error) {
	var none fixTreeObservation
	raw, head, err := c.readFixHead(ctx, repo, repoID, pr, branch, fixTreeQuery(commits))
	if err != nil {
		return none, err
	}
	if !githubHeadPattern.MatchString(head.tree) {
		return none, errors.New("head tree is unavailable")
	}
	var response graphqlResponse[struct{ Repository map[string]json.RawMessage }]
	if json.Unmarshal(raw, &response) != nil {
		return none, errors.New("github response is invalid")
	}
	obs := fixTreeObservation{ref: head.ref, pr: head.pr, tree: head.tree, trees: map[string]string{}}
	for i, sha := range commits {
		var commit struct {
			Oid  string
			Tree struct{ Oid string }
		}
		if json.Unmarshal(response.Data.Repository[fmt.Sprintf("c%d", i)], &commit) == nil &&
			commit.Oid == sha && githubHeadPattern.MatchString(commit.Tree.Oid) {
			obs.trees[sha] = commit.Tree.Oid
		}
	}
	return obs, nil
}
