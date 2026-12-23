package runtime

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/reviewoutcome"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	reviewOutcomeSweepEvery = time.Minute
	reviewOutcomeSweepLimit = 20
	// An open pull request without a new verdict for this long, and a closed one, are
	// checked daily; a closed one is given up after it.
	reviewOutcomeStaleAfter  = 30 * 24 * time.Hour
	reviewOutcomeSlowRecheck = 24 * time.Hour
)

const reviewOutcomeQuery = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){id pullRequest(number:$number){number state mergedAt closedAt headRefOid commits(last:100){totalCount nodes{commit{oid parents(first:2){nodes{oid}}}}}}}}`

// ReviewOutcomeChecker reads the state of reviewed pull requests (docs/29). It is apart
// from the Chain Driver so that a slow GitHub never delays a chain. It never writes to
// GitHub and changes no chain.
type ReviewOutcomeChecker struct {
	store    *store.Store
	client   *githubPublishClient
	interval time.Duration
	now      func() time.Time
	logger   *log.Logger
}

// NewReviewOutcomeChecker returns nil unless chains.outcomes is enabled.
func NewReviewOutcomeChecker(cfg *config.Config, st *store.Store, now func() time.Time, logger *log.Logger) *ReviewOutcomeChecker {
	if cfg == nil || !cfg.Chains.Outcomes.Enabled {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = log.Default()
	}
	return &ReviewOutcomeChecker{store: st, client: newGitHubPublishClient(cfg),
		interval: cfg.Chains.Outcomes.EffectiveCheckInterval(), now: now, logger: logger}
}

// Run sweeps until ctx is cancelled.
func (c *ReviewOutcomeChecker) Run(ctx context.Context) error {
	ticker := time.NewTicker(reviewOutcomeSweepEvery)
	defer ticker.Stop()
	for {
		if err := c.SweepOnce(ctx); err != nil && ctx.Err() == nil {
			c.logger.Printf("review outcomes sweep error: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// SweepOnce checks up to reviewOutcomeSweepLimit due pull requests, one after another.
func (c *ReviewOutcomeChecker) SweepOnce(ctx context.Context) error {
	if err := c.store.SyncPROutcomeCandidates(ctx, c.now()); err != nil {
		return err
	}
	due, err := c.store.ListDuePROutcomes(ctx, c.now(), reviewOutcomeSweepLimit)
	if err != nil {
		return err
	}
	tokens := map[string]string{}
	for _, row := range due {
		if err := c.check(ctx, row, tokens); err != nil {
			return err
		}
	}
	return nil
}

func (c *ReviewOutcomeChecker) check(ctx context.Context, row *store.PROutcome, tokens map[string]string) error {
	observed, code := c.read(ctx, row, tokens)
	// A stop request is not a failure of the pull request.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	now := c.now()
	if code != "" {
		delay := time.Hour << min(row.Failures, 5)
		c.logger.Printf("review outcomes: %s#%d: %s", row.Repo, row.PR, code)
		return c.store.SavePRCheckFailure(ctx, row.RepoID, row.PR, code, now.Add(min(delay, reviewOutcomeSlowRecheck)))
	}
	next := *row
	next.State, next.HeadSHA, next.DecidedAt, next.ObservedAt = observed.state, observed.head, observed.decidedAt, &now
	next.NextCheckAt = c.nextCheck(observed, row.LastReviewAt, now)
	return c.store.SavePRObservation(ctx, next, func(reviewed string) string {
		return reviewoutcome.ChangeAfter(observed.commits, observed.total, reviewed)
	})
}

func (c *ReviewOutcomeChecker) nextCheck(o prObservation, lastReview, now time.Time) *time.Time {
	var next time.Time
	switch o.state {
	case reviewoutcome.StateOpen:
		next = now.Add(c.interval)
		if now.Sub(lastReview) > reviewOutcomeStaleAfter {
			next = now.Add(reviewOutcomeSlowRecheck)
		}
	case reviewoutcome.StateClosed:
		if now.Sub(*o.decidedAt) >= reviewOutcomeStaleAfter {
			return nil
		}
		next = now.Add(reviewOutcomeSlowRecheck)
	default:
		return nil
	}
	return &next
}

type prObservation struct {
	state     string
	head      string
	decidedAt *time.Time
	commits   []reviewoutcome.Commit
	total     int
}

// read returns the pull request, or a fixed code saying why it could not be read.
func (c *ReviewOutcomeChecker) read(ctx context.Context, row *store.PROutcome, tokens map[string]string) (prObservation, string) {
	var none prObservation
	token := tokens[row.Repo]
	if token == "" {
		token = c.client.installationTokenWith(ctx, row.Repo, map[string]string{"pull_requests": "read", "contents": "read", "metadata": "read"})
		if token == "" {
			return none, "token_unavailable"
		}
		tokens[row.Repo] = token
	}
	owner, name, _ := strings.Cut(row.Repo, "/")
	type variables struct {
		Owner  string `json:"owner"`
		Name   string `json:"name"`
		Number int    `json:"number"`
	}
	transport := &stateGitHub{http: c.client.http, now: c.now}
	r := transport.post(ctx, "/graphql", token, graphqlRequest[variables]{reviewOutcomeQuery, variables{owner, name, row.PR}})
	if r.failure != "" {
		return none, string(r.failure)
	}
	var response graphqlResponse[struct {
		Repository *struct {
			ID          string
			PullRequest *struct {
				Number     int
				State      string
				MergedAt   *time.Time
				ClosedAt   *time.Time
				HeadRefOid string
				Commits    *struct {
					TotalCount int
					Nodes      []struct {
						Commit struct {
							Oid     string
							Parents struct{ Nodes []struct{ Oid string } }
						}
					}
				}
			}
		}
	}]
	if json.Unmarshal(r.body, &response) != nil {
		return none, "response_invalid"
	}
	if len(response.Errors) != 0 {
		return none, "graphql_error"
	}
	repository := response.Data.Repository
	if repository == nil || repository.PullRequest == nil {
		return none, "pr_unavailable"
	}
	if repository.ID != row.RepoID {
		return none, "repo_mismatch"
	}
	p := repository.PullRequest
	if p.Number != row.PR || p.Commits == nil || !githubHeadPattern.MatchString(p.HeadRefOid) {
		return none, "response_invalid"
	}
	o := prObservation{head: p.HeadRefOid, total: p.Commits.TotalCount}
	switch {
	case p.State == "OPEN":
		o.state = reviewoutcome.StateOpen
	case p.State == "MERGED" && p.MergedAt != nil:
		o.state, o.decidedAt = reviewoutcome.StateMerged, p.MergedAt
	case p.State == "CLOSED" && p.ClosedAt != nil:
		o.state, o.decidedAt = reviewoutcome.StateClosed, p.ClosedAt
	default:
		return none, "response_invalid"
	}
	for _, n := range p.Commits.Nodes {
		commit := reviewoutcome.Commit{OID: n.Commit.Oid}
		for _, parent := range n.Commit.Parents.Nodes {
			commit.Parents = append(commit.Parents, parent.Oid)
		}
		o.commits = append(o.commits, commit)
	}
	return o, ""
}
