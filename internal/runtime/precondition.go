package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Evaluation of launch preconditions (docs/28). No agent or LLM is involved.

// checkPreconditions judges the declared conditions of a prepared claim and records the
// result. It returns true when the launch may go on to BeginLaunch.
func (l *Launcher) checkPreconditions(ctx context.Context, job *store.Job) bool {
	pre, err := l.store.GetJobPreconditions(ctx, job.ID)
	if err != nil {
		if ctx.Err() == nil {
			l.logger.Printf("launcher read preconditions of job #%d: %v", job.ID, err)
		}
		return false
	}
	if pre == nil {
		return true
	}
	if err := l.store.BeginPreconditions(ctx, job); err != nil {
		if ctx.Err() == nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrTokenMismatch) {
			l.logger.Printf("launcher begin preconditions of job #%d: %v", job.ID, err)
		}
		return false
	}
	observeCtx, cancel := context.WithTimeout(ctx, statecheck.PreconditionTimeout)
	defer cancel()
	outcome := l.evaluatePreconditions(observeCtx, job, pre)
	if ctx.Err() != nil {
		// Shutting down: the Reconciler takes the checking claim back.
		return false
	}
	return l.finishPreconditions(ctx, job, outcome) && outcome.Result == statecheck.ResultPass
}

func (l *Launcher) finishPreconditions(ctx context.Context, job *store.Job, o store.PreconditionOutcome) bool {
	got, err := l.store.FinishPreconditions(ctx, job, o)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrTokenMismatch) {
			l.logger.Printf("launcher record preconditions of job #%d: %v", job.ID, err)
		}
		return false
	}
	if o.Result != statecheck.ResultPass {
		l.logger.Printf("launcher job #%d not launched: preconditions %s (%s) -> %s", job.ID, o.Result, o.Reason, got.Status)
	}
	if o.Reason == statecheck.ReasonWorkdirUnreadable && l.probeHost != nil {
		l.probeHost(job.Host)
	}
	return got.Status == store.StatusClaimed
}

// preconditionRound is the state of one evaluation.
type preconditionRound struct {
	results []statecheck.PreconditionResult
	// retryAfter and appWide summarise the GitHub observations.
	retryAfter time.Duration
	appWide    bool
}

func (l *Launcher) evaluatePreconditions(ctx context.Context, job *store.Job, pre *store.JobPreconditions) store.PreconditionOutcome {
	unavailable := func(reason statecheck.Reason) store.PreconditionOutcome {
		return store.PreconditionOutcome{Result: statecheck.ResultUnavailable, Reason: reason}
	}
	launched, err := l.store.LaunchMayHaveStarted(ctx, job.ID)
	if err != nil {
		l.logger.Printf("launcher job #%d attempt lookup: %v", job.ID, err)
		return unavailable(statecheck.ReasonCheckInterrupted)
	}
	round := preconditionRound{results: make([]statecheck.PreconditionResult, len(pre.Checks))}
	// The workdir first, GitHub last: the newest observation is the one that can move.
	for i, c := range pre.Checks {
		if c.Kind == statecheck.KindWorkdir {
			round.results[i] = l.observeWorkdir(ctx, job, pre.Registrant, i, c)
		}
	}
	l.observeGitHubPreconditions(ctx, pre, launched, &round)
	verdict := judgePreconditions(round.results)
	if verdict.Mismatch && mayBeLagging(round.results) {
		// A push just before may not have reached the read side yet.
		select {
		case <-ctx.Done():
			return unavailable(statecheck.ReasonTimeout)
		case <-time.After(l.recheckDelay):
		}
		l.observeGitHubPreconditions(ctx, pre, launched, &round)
		verdict = judgePreconditions(round.results)
	}

	out := store.PreconditionOutcome{Checks: round.results, Reason: verdict.Reason}
	switch {
	case verdict.Mismatch:
		out.Result, out.Code = statecheck.ResultMismatch, statecheck.CodeStaleTarget
		for _, r := range round.results {
			if r.Result != statecheck.ResultMismatch {
				continue
			}
			if r.Reason == statecheck.ReasonWorkdirRepo {
				out.Code, out.Check, out.Reason = statecheck.CodeWorkdirRepoMismatch, r.Index, r.Reason
				break
			}
			if out.Check == 0 {
				out.Check, out.Reason = r.Index, r.Reason
			}
		}
	case verdict.Reason == statecheck.ReasonOK:
		out.Result = statecheck.ResultPass
	default:
		out.Result, out.RetryAfter, out.AppWide = statecheck.ResultUnavailable, round.retryAfter, round.appWide
	}
	return out
}

func judgePreconditions(results []statecheck.PreconditionResult) statecheck.Verdict {
	checks := make([]statecheck.CheckResult, len(results))
	for i, r := range results {
		checks[i] = statecheck.CheckResult{Result: r.Result, Reason: r.Reason}
	}
	return statecheck.Judge(checks)
}

// mayBeLagging reports whether every mismatch is one a fresh push can produce.
func mayBeLagging(results []statecheck.PreconditionResult) bool {
	for _, r := range results {
		if r.Result != statecheck.ResultMismatch {
			continue
		}
		for _, reason := range append([]statecheck.Reason{r.Reason}, r.Differences...) {
			switch reason {
			case statecheck.ReasonHeadSHA, statecheck.ReasonSameHead, statecheck.ReasonHeadBranch, statecheck.ReasonRefMissing:
			default:
				return false
			}
		}
	}
	return true
}

// preconditionGrant returns the configured node ID while the registrant may still check
// repo, and "" once the feature or the grant is gone.
func (l *Launcher) preconditionGrant(registrant, repo string) string {
	if !l.config.PreconditionsEnabled() {
		return ""
	}
	return l.config.StateCheckRepoID(registrant, repo)
}

func (l *Launcher) observeWorkdir(ctx context.Context, job *store.Job, registrant string, i int, c statecheck.Precondition) statecheck.PreconditionResult {
	r := statecheck.PreconditionResult{Index: i + 1, Expected: c, Result: statecheck.ResultUnavailable}
	if l.preconditionGrant(registrant, c.Repo) == "" {
		r.Reason = statecheck.ReasonGrantRevoked
		return r
	}
	r.Reason = statecheck.ReasonWorkdirUnreadable
	if provider, ok := l.adapter.(adapter.FileAccessProvider); ok {
		if fa, err := provider.FileAccessFor(job); err == nil {
			r.Reason = adapter.ObserveOrigin(ctx, fa, c.Repo)
		}
	}
	switch r.Reason {
	case statecheck.ReasonOK:
		r.Result = statecheck.ResultPass
	case statecheck.ReasonWorkdirRepo:
		r.Result = statecheck.ResultMismatch
	}
	return r
}

// observeGitHubPreconditions queries each repository once and fills the results of the
// GitHub conditions. After a failure of the whole App no further request is made.
func (l *Launcher) observeGitHubPreconditions(ctx context.Context, pre *store.JobPreconditions, launched bool, round *preconditionRound) {
	round.retryAfter, round.appWide = 0, false
	var appFailure *statecheck.Observation
	seen := map[string]bool{}
	for _, first := range pre.Checks {
		repo := first.Repo
		if first.Kind == statecheck.KindWorkdir || seen[repo] {
			continue
		}
		seen[repo] = true
		var indexes []int
		var checks statecheck.List
		skipped := map[int]string{}
		for i, c := range pre.Checks {
			if c.Kind == statecheck.KindWorkdir || c.Repo != repo {
				continue
			}
			check := c.Check()
			if c.HeadSHAScope == statecheck.ScopeFirstLaunch && launched {
				check.HeadSHA, skipped[i] = nil, "relaunch"
			}
			indexes, checks = append(indexes, i), append(checks, check)
		}
		repoID := l.preconditionGrant(pre.Registrant, repo)
		var observations map[int]statecheck.Observation
		if repoID != "" && appFailure == nil {
			observations = githubObserver{gh: l.stateGitHub, stopOnAppFailure: true}.observeRepo(ctx, repo, checks)
		}
		for n, i := range indexes {
			var o statecheck.Observation
			switch {
			case repoID == "":
				o = statecheck.Observation{Failure: statecheck.ReasonGrantRevoked}
			case appFailure != nil:
				o = *appFailure
			default:
				o = observations[n]
			}
			if o.AppWide && appFailure == nil {
				copied := o
				appFailure = &copied
			}
			round.retryAfter = max(round.retryAfter, o.RetryAfter)
			round.appWide = round.appWide || o.AppWide
			c := statecheck.Compare(i+1, checks[n], o, repoID)
			round.results[i] = statecheck.PreconditionResult{Index: i + 1, Expected: pre.Checks[i], Observed: c.Observed,
				HTTPStatus: c.HTTPStatus, Result: c.Result, Reason: c.Reason, Differences: c.Differences,
				HeadSHASkipped: skipped[i]}
		}
	}
}
