package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Head observation after a fix (Issue #172, docs/22 §6). The branch function reads only
// DB rows, so the Driver observes the head and settles it in chain_fix_heads.

const (
	fixHeadRetryDelay = 30 * time.Second
	fixHeadReadLimit  = 10 * time.Second
)

const fixHeadQuery = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){id pullRequest(number:$number){state headRefName headRefOid headRepository{id} headRef{target{oid}}}}}`

type fixHeadObservation struct {
	ref, pr string
}

// settleFixHead advances the head observation of a finished fix step. It reports true
// when the row is final and snap does not show it yet.
func (d *ChainDriver) settleFixHead(ctx context.Context, snap *store.ChainSnapshot, now time.Time) (bool, error) {
	run, step, job := snap.Run, snap.Step, snap.Job
	if run.DefinitionVersion != 2 || step == nil || step.Step != store.ChainStepFix || job == nil ||
		job.Status != store.StatusDone || snap.FixHead != nil || snap.OwnershipProblem() != "" {
		return false, nil
	}
	def, err := chain.DecodeStored(run.DefinitionJSON)
	if err != nil || !def.StopOnUnchangedFix {
		return false, nil // Decide stops on an unreadable definition
	}
	compared := ""
	if p := chain.UnchangedFixReview(snap.PrevReview); p != nil {
		compared = p.ReviewedCommit
	}
	row, err := d.store.EnsureChainFixHead(ctx, run.ID, step.Seq, job.ID, compared, now)
	if err != nil {
		return false, err
	}
	if row.State == store.ChainFixHeadFinal {
		return true, nil
	}
	finalize := func(source, result, head, detail string) (bool, error) {
		row.State, row.Source, row.Result, row.HeadSHA, row.Detail = store.ChainFixHeadFinal, source, result, head, detail
		row.NextAttemptAt, row.FinalizedAt = nil, &now
		return true, d.store.SaveChainFixHead(ctx, row)
	}
	unavailable := func(detail string) (bool, error) {
		return finalize(store.ChainFixHeadUnavailable, "", "", detail)
	}
	if row.ComparedCommit == "" {
		return unavailable("previous review is unavailable")
	}
	if def.StateTarget != nil {
		// The state check verified this SHA against both the branch and the PR.
		h := snap.StateHead
		if h == nil || h.Seq != step.Seq || h.JobID != job.ID || h.Source != store.ChainStepFix {
			return unavailable("state head of the fix is missing")
		}
		result := store.ChainFixChanged
		if h.HeadSHA == row.ComparedCommit {
			result = store.ChainFixUnchanged
		}
		return finalize(store.ChainFixHeadStateHead, result, h.HeadSHA, "")
	}
	if !d.github.configured() {
		return unavailable("publish app is not configured")
	}
	if snap.Target == nil || snap.Target.PR <= 0 {
		return unavailable("publish target is unavailable")
	}
	if row.NextAttemptAt != nil && row.NextAttemptAt.After(now) {
		return false, nil
	}

	alloc, err := d.store.ChainWorktree(ctx, run)
	if err != nil {
		return false, err
	}
	branch := chain.ResolveWorkspace(def, alloc).Branch
	obs, err := d.github.observeFixHead(ctx, def.PublishRepo, run.PublishRepoID, snap.Target.PR, branch)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var mismatch branchMismatchError
	if errors.As(err, &mismatch) {
		return unavailable(mismatch.Error())
	}
	next := now.Add(fixHeadRetryDelay)
	row.Attempts++
	row.NextAttemptAt = &next
	if err != nil {
		if now.After(row.DoneSeenAt.Add(d.fixHeadTimeout)) {
			return unavailable(err.Error())
		}
		row.LastObservedSHA, row.Detail = "", err.Error()
		return false, d.store.SaveChainFixHead(ctx, row)
	}
	row.RefSHA, row.PRHeadSHA = obs.ref, obs.pr
	// Either side having moved counts as changed: the error is then only an extra review.
	if obs.ref != row.ComparedCommit {
		return finalize(store.ChainFixHeadGitHub, store.ChainFixChanged, obs.ref, "")
	}
	if obs.pr != row.ComparedCommit {
		return finalize(store.ChainFixHeadGitHub, store.ChainFixChanged, obs.pr, "")
	}
	row.Detail = ""
	// Unchanged needs two matching observations after the settle time.
	if !now.Before(row.DoneSeenAt.Add(d.fixHeadSettle)) {
		if row.LastObservedSHA == obs.ref {
			return finalize(store.ChainFixHeadGitHub, store.ChainFixUnchanged, obs.ref, "")
		}
		row.LastObservedSHA = obs.ref
	}
	return false, d.store.SaveChainFixHead(ctx, row)
}

// configured reports whether the publish App can sign token requests.
func (c *githubPublishClient) configured() bool {
	s := c.settings
	return s.AppID > 0 && s.InstallationID > 0 && filepath.IsAbs(s.PrivateKeyFile) && appJWT(s.AppID, s.PrivateKeyFile) != ""
}

type branchMismatchError struct{ want, got string }

func (e branchMismatchError) Error() string {
	return fmt.Sprintf("pull request head branch %q differs from the workspace branch %q", e.got, e.want)
}

// observeFixHead reads the PR head and its branch ref once, with a read-only token of the
// publish App. The GraphQL transport is the one of the state checks; its App is not used.
func (c *githubPublishClient) observeFixHead(ctx context.Context, repo, repoID string, pr int, branch string) (fixHeadObservation, error) {
	_, head, err := c.readFixHead(ctx, repo, repoID, pr, branch, fixHeadQuery)
	return fixHeadObservation{ref: head.ref, pr: head.pr}, err
}

type fixHeadResponse struct {
	ref, pr string
	// tree is the tree of ref; only queries that ask for it fill it.
	tree string
}

// readFixHead sends query and checks the repository, pull request and branch it returns.
func (c *githubPublishClient) readFixHead(ctx context.Context, repo, repoID string, pr int, branch, query string) ([]byte, fixHeadResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, fixHeadReadLimit)
	defer cancel()
	var none fixHeadResponse
	token := c.installationTokenWith(ctx, repo, map[string]string{"pull_requests": "read", "contents": "read", "metadata": "read"})
	if token == "" {
		return nil, none, errors.New("installation token is unavailable")
	}
	owner, name, _ := strings.Cut(repo, "/")
	type variables struct {
		Owner  string `json:"owner"`
		Name   string `json:"name"`
		Number int    `json:"number"`
	}
	transport := &stateGitHub{http: c.http, now: time.Now}
	r := transport.post(ctx, "/graphql", token, graphqlRequest[variables]{query, variables{owner, name, pr}})
	if r.failure != "" {
		return nil, none, fmt.Errorf("github request failed: %s", r.failure)
	}
	var response graphqlResponse[struct {
		Repository *struct {
			ID          string
			PullRequest *struct {
				State          string
				HeadRefName    string
				HeadRefOid     string
				HeadRepository *struct{ ID string }
				HeadRef        *struct {
					Target *struct {
						Oid  string
						Tree struct{ Oid string }
					}
				}
			}
		}
	}]
	if json.Unmarshal(r.body, &response) != nil || len(response.Errors) != 0 {
		return nil, none, errors.New("github response is invalid or has errors")
	}
	repository := response.Data.Repository
	if repository == nil || repository.PullRequest == nil {
		return nil, none, errors.New("pull request is unavailable")
	}
	p := repository.PullRequest
	switch {
	case repository.ID != repoID || p.HeadRepository == nil || p.HeadRepository.ID != repoID:
		return nil, none, errors.New("repository ID differs from the registered one")
	case p.State != "OPEN":
		return nil, none, errors.New("pull request is not open")
	case branch != "" && p.HeadRefName != branch:
		return nil, none, branchMismatchError{branch, p.HeadRefName}
	case p.HeadRef == nil || p.HeadRef.Target == nil:
		return nil, none, errors.New("head branch ref is unavailable")
	case !githubHeadPattern.MatchString(p.HeadRef.Target.Oid) || !githubHeadPattern.MatchString(p.HeadRefOid):
		return nil, none, errors.New("head SHA is invalid")
	}
	return r.body, fixHeadResponse{ref: p.HeadRef.Target.Oid, pr: p.HeadRefOid, tree: p.HeadRef.Target.Tree.Oid}, nil
}
