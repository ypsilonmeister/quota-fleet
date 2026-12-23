package runtime

import (
	"context"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func (d *ChainDriver) runPublish(ctx context.Context) {
	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := d.publishOnce(ctx); err != nil && ctx.Err() == nil {
			d.logger.Printf("chain publish: persistence operation failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *ChainDriver) publishOnce(ctx context.Context) error {
	id, err := chain.NewNonce()
	if err != nil {
		return err
	}
	p, err := d.store.ClaimChainPublish(ctx, id)
	if p == nil || err != nil {
		return err
	}
	deadline, cancel := context.WithDeadline(ctx, time.Unix(0, p.Deadline))
	defer cancel()
	finish := func(r store.ChainPublishResult) error { return d.store.FinishChainPublish(ctx, p, r) }
	// Local only, so a GitHub outage adds no stop path: the repository-scoped write token
	// proves the installation and matchesPublish proves the repository identity.
	allowed := func(owner, _, repoID string) bool {
		return repoID != "" && d.config.PublishTokenAllowed(owner)
	}
	before := p.State == "checking"
	if before && !allowed(p.Owner, p.Repo, p.RepoID) {
		return finish(store.ChainPublishResult{Reason: "publish_precondition_failed", Detail: "grant_unavailable"})
	}
	if p.RecoveryExpired {
		return finish(store.ChainPublishResult{Reason: "publish_outcome_unknown", Detail: "reconciliation_expired"})
	}
	token := d.github.installationToken(deadline, p.Repo)
	if token == "" {
		if before {
			return finish(store.ChainPublishResult{Reason: "publish_precondition_failed", Detail: "github_auth_unavailable"})
		}
		return finish(store.ChainPublishResult{Reason: "publish_outcome_unknown", Detail: "github_auth_unavailable"})
	}
	result := githubInvalid
	if before {
		repo, ok := d.github.readPR(deadline, token, p.Repo, p.PR)
		if failed := publishConditions(repo, ok, p); failed != nil {
			return finish(*failed)
		}
		// Before the draft state: a Ready pull request is not a completed publish until
		// it has been scanned (docs/28).
		repo, scan, failed := d.publishScan(ctx, token, p, repo)
		if failed != nil {
			failed.SecretScan = scan
			return finish(*failed)
		}
		observed := observePublish(repo)
		if !*repo.PR.Draft {
			observed.Detail, observed.SecretScan = "already_ready", scan
			return finish(observed)
		}
		intent, err := d.store.MarkChainPublishIntent(deadline, p, repo.PR.ID, allowed)
		if err != nil {
			return err
		}
		if !intent {
			return finish(store.ChainPublishResult{Reason: "publish_precondition_failed", Detail: "intent_unavailable", SecretScan: scan})
		}
		p.State, p.PRNode = "mutation_intent", repo.PR.ID
		if deadline.Err() == nil {
			result = d.github.markReady(deadline, token, p.PRNode)
		}
		final := d.reconcilePublish(deadline, token, p, result)
		final.SecretScan = scan
		return finish(final)
	}
	return finish(d.reconcilePublish(deadline, token, p, result))
}

// publishConditions is applied to every read of the pull request before the mutation. It
// returns nil when the run may go on.
func publishConditions(repo *githubRepository, ok bool, p *store.ChainPublishClaim) *store.ChainPublishResult {
	observed := observePublish(repo)
	switch {
	case !ok:
		observed.Reason, observed.Detail = "publish_precondition_failed", "target_unavailable"
	case !matchesPublish(repo, p):
		observed.Reason, observed.Detail = "publish_precondition_failed", "target_mismatch"
	// Checked before the draft state: a Ready pull request with a stale body is not a
	// completed publish.
	case p.RequireBodyHead && bodyHeadMarker(repo.PR.Body) != p.ExpectedSHA:
		observed.Reason, observed.Detail = "publish_precondition_failed", "pr_body_stale"
		observed.BodyHead = bodyHeadMarker(repo.PR.Body)
	default:
		return nil
	}
	return &observed
}

func matchesPublish(repo *githubRepository, p *store.ChainPublishClaim) bool {
	return repo != nil && repo.ID == p.RepoID && repo.PR != nil && repo.PR.Number == p.PR &&
		(p.PRNode == "" || repo.PR.ID == p.PRNode) && repo.PR.State == "OPEN" && repo.PR.Head == p.ExpectedSHA
}

func observePublish(repo *githubRepository) store.ChainPublishResult {
	if repo == nil || repo.PR == nil {
		return store.ChainPublishResult{}
	}
	return store.ChainPublishResult{SHA: repo.PR.Head, Draft: repo.PR.Draft}
}

func (d *ChainDriver) reconcilePublish(ctx context.Context, token string, p *store.ChainPublishClaim, mutation githubOutcome) store.ChainPublishResult {
	repo, ok := d.github.readPR(ctx, token, p.Repo, p.PR)
	observed := observePublish(repo)
	switch {
	case !ok:
		observed.Reason, observed.Detail = "publish_outcome_unknown", "postcheck_unavailable"
	case !matchesPublish(repo, p):
		observed.Reason, observed.Detail = "publish_target_changed", "postcheck_target_mismatch"
	case !*repo.PR.Draft:
		observed.Detail = "ready_observed"
		if mutation == githubOK {
			observed.Detail = "ready_confirmed"
		}
	case mutation == githubOK:
		observed.Reason, observed.Detail = "publish_target_changed", "draft_after_success"
	case mutation == githubRejected:
		observed.Reason, observed.Detail = "publish_rejected", "draft_after_rejection"
	default:
		observed.Reason, observed.Detail = "publish_outcome_unknown", "draft_after_uncertain_mutation"
	}
	return observed
}
