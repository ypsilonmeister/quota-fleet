package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// stateCheckParallel is the number of dedicated external evaluation slots.
const stateCheckParallel = 2

// resumeStateEvaluation handles a claim that already reached the external stage: the
// retry time and lease are consulted before any evidence collection or evaluation, which
// are never repeated. It reports whether the job is in that stage.
func (s *Shepherd) resumeStateEvaluation(ctx context.Context, job *store.Job, source string) (bool, error) {
	run, err := s.store.GetStateRun(ctx, job.ID)
	if err != nil {
		return false, err
	}
	if run == nil || run.ClaimToken != job.ClaimedBy {
		return false, nil
	}
	if now := s.now(); !now.Before(run.NextAttemptAt) && !now.Before(run.LeaseUntil) {
		s.startStateAttempt(ctx, job, source)
	}
	return true, nil
}

// startStateAttempt runs one attempt on a free slot; with none free the next sweep tries
// again without spending an attempt.
func (s *Shepherd) startStateAttempt(ctx context.Context, job *store.Job, source string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	select {
	case s.stateSlots <- struct{}{}:
	default:
		return
	}
	id, token := job.ID, job.ClaimedBy
	s.stateWG.Add(1)
	go func() {
		defer s.stateWG.Done()
		defer func() { <-s.stateSlots }()
		if err := s.runStateAttempt(ctx, id, token, source); err != nil && ctx.Err() == nil &&
			!errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrTokenMismatch) {
			s.logger.Printf("%s state check of job #%d: persistence or host operation failed: %v", source, id, err)
		}
	}()
}

// WaitStateChecks blocks until the running state evaluations have finished.
func (s *Shepherd) WaitStateChecks() { s.stateWG.Wait() }

func (s *Shepherd) runStateAttempt(ctx context.Context, jobID int64, token, source string) error {
	tr, err := s.store.BeginStateAttempt(ctx, jobID, token, s.now())
	if err != nil {
		return err
	}
	if tr.Job != nil {
		s.finishStateTransition(ctx, tr, source)
		return nil
	}
	if tr.Attempt == nil {
		return nil
	}
	attemptCtx, cancel := context.WithTimeout(ctx, statecheck.AttemptTimeout)
	defer cancel()
	outcome, err := s.evaluateState(attemptCtx, tr.Attempt)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		// Shutting down: the lease expires and the attempt stays counted.
		return nil
	}
	tr, err = s.store.FinishStateAttempt(ctx, tr.Attempt, outcome, s.now())
	if err != nil {
		return err
	}
	if tr.Job != nil {
		s.finishStateTransition(ctx, tr, source)
	}
	return nil
}

func (s *Shepherd) finishStateTransition(ctx context.Context, tr *store.StateTransition, source string) {
	s.logger.Printf("%s state check finished job #%d -> %s", source, tr.Job.ID, tr.Job.Status)
	s.notifyLauncher()
	if tr.Job.Status == store.StatusCancelled {
		return
	}
	if err := deliverAndMark(ctx, s.store, s.notifier, tr.Job); err != nil && ctx.Err() == nil {
		s.logger.Printf("%s delivery error for job #%d: %v", source, tr.Job.ID, err)
	}
}

// readStateTarget reads the implement step's artifact through the worker's FileAccess.
func (s *Shepherd) readStateTarget(ctx context.Context, a *store.StateAttempt) (statecheck.Target, statecheck.Reason, error) {
	var none statecheck.Target
	job, err := s.store.GetJob(ctx, a.JobID)
	if err != nil {
		return none, "", err
	}
	provider, ok := s.adapter.(adapter.FileAccessProvider)
	if !ok {
		return none, statecheck.ReasonTargetUnreadable, nil
	}
	fa, err := provider.FileAccessFor(job)
	if err != nil {
		return none, statecheck.ReasonTargetUnreadable, nil
	}
	nf, ok := fa.(adapter.NoFollowReader)
	if !ok {
		return none, statecheck.ReasonTargetUnreadable, nil
	}
	rd, err := nf.ReadFileNoFollow(ctx, statecheck.TargetPath(a.RunID, a.Seq), statecheck.MaxTargetBytes)
	switch {
	case errors.Is(err, adapter.ErrNotRelative) || errors.Is(err, adapter.ErrDeniedPath):
		return none, statecheck.ReasonTargetInvalid, nil
	case err != nil:
		return none, statecheck.ReasonTargetUnreadable, nil
	case rd.Changed:
		return none, statecheck.ReasonTargetInvalid, nil
	case !rd.Exists:
		return none, statecheck.ReasonTargetMissing, nil
	case rd.Symlink || !rd.IsRegular || rd.TooLarge:
		return none, statecheck.ReasonTargetInvalid, nil
	}
	t, err := statecheck.ParseTarget(rd.Data, a.RunID, a.Seq, a.Nonce)
	if err != nil {
		return none, statecheck.ReasonTargetInvalid, nil
	}
	sum := sha256.Sum256(rd.Data)
	t.RawSHA256 = hex.EncodeToString(sum[:])
	return t, "", nil
}

// evaluateState performs the external IO of one attempt, outside any transaction. Every
// check is observed afresh; an earlier attempt's pass is never reused.
func (s *Shepherd) evaluateState(ctx context.Context, a *store.StateAttempt) (store.StateOutcome, error) {
	out := store.StateOutcome{Evidence: statecheck.Evidence{Checks: statecheck.Pending(a.Checks)}}
	end := func(reason statecheck.Reason, failReason string) (store.StateOutcome, error) {
		out.Evidence.Reason, out.FailReason = reason, failReason
		out.Retry = reason.Retryable()
		return out, nil
	}
	if a.V2 && (!s.config.V2StateChecksEnabled() || s.config.StateCheckRepoID(a.Registrant, a.PublishRepo) != a.PublishRepoID) {
		return end(statecheck.ReasonGrantRevoked, statecheck.FailUnavailable)
	}
	if a.NeedTarget && a.Target == nil {
		t, reason, err := s.readStateTarget(ctx, a)
		if err != nil {
			return out, err
		}
		switch reason {
		case "":
		case statecheck.ReasonTargetMissing:
			return end(reason, statecheck.FailTargetMissing)
		case statecheck.ReasonTargetInvalid:
			return end(reason, statecheck.FailTargetInvalid)
		default:
			return end(reason, "")
		}
		if err := s.store.SaveStateTarget(ctx, a, t, s.now()); err != nil {
			return out, err
		}
		a.Target = &t
	}
	checks := a.Checks
	if a.V2 {
		art := a.Artifact
		switch {
		case art == nil || art.Status == store.ChainArtifactMissing:
			return end(statecheck.ReasonTargetMissing, statecheck.FailTargetMissing)
		case art.Status == store.ChainArtifactUnavailable:
			out.Evidence.Reason, out.FailReason = statecheck.ReasonTargetUnreadable, statecheck.FailUnavailable
			return out, nil
		case !a.ValidV2Artifact():
			return end(statecheck.ReasonTargetInvalid, statecheck.FailTargetInvalid)
		}
		checks = checks.Resolve(statecheck.Values{PR: art.PR, HeadSHA: art.HeadSHA, FixHead: art.HeadSHA, ReviewedCommit: art.ReviewedCommit})
	}
	if a.Target != nil {
		checks = checks.Resolve(statecheck.Values{PR: a.Target.PR, HeadSHA: a.Target.HeadSHA})
	}
	out.Evidence.Checks = statecheck.Pending(checks)
	if checks.HasRefs() {
		return end(statecheck.ReasonTargetMissing, statecheck.FailTargetMissing)
	}
	repoIDs := map[string]string{}
	for _, repo := range checks.Repos() {
		// Rechecked at query time: disabling or revoking fails closed.
		if repoIDs[repo] = s.config.StateCheckRepoID(a.Registrant, repo); repoIDs[repo] == "" {
			return end(statecheck.ReasonGrantRevoked, statecheck.FailUnavailable)
		}
	}
	var retryAfter time.Duration
	results := make([]statecheck.CheckResult, len(checks))
	for _, repo := range checks.Repos() {
		observations := s.observeRepo(ctx, repo, checks)
		for i, c := range checks {
			if c.Repo != repo {
				continue
			}
			o := observations[i]
			results[i] = statecheck.Compare(i+1, c, o, repoIDs[repo])
			if a.V2 && a.Step == store.ChainStepReview && a.Artifact.ReviewedCommit != a.LatestHead && results[i].Reason == statecheck.ReasonOK {
				results[i].Result = statecheck.ResultMismatch
				results[i].Reason = statecheck.ReasonHeadSHA
			}
			retryAfter = max(retryAfter, o.RetryAfter)
		}
	}
	out.Evidence.Checks = results
	v := statecheck.Judge(results)
	switch {
	case v.Reason == statecheck.ReasonOK:
		return end(v.Reason, "")
	case v.Mismatch:
		return end(v.Reason, statecheck.FailMismatch)
	case !v.Reason.Retryable():
		return end(v.Reason, statecheck.FailUnavailable)
	case retryAfter > statecheck.MaxRetryAfter:
		// Asking again sooner than GitHub asked is not allowed.
		out.Evidence.Reason, out.FailReason = statecheck.ReasonRetryAfter, statecheck.FailUnavailable
		return out, nil
	}
	out.RetryAfter = retryAfter
	return end(v.Reason, "")
}

// githubObserver reads the state of one repository. The state checks (Shepherd) and the
// launch preconditions (Launcher) share it.
type githubObserver struct {
	gh *stateGitHub
	// stopOnAppFailure repeats a failure of the whole App instead of asking again.
	stopOnAppFailure bool
}

func (s *Shepherd) observeRepo(ctx context.Context, repo string, checks statecheck.List) map[int]statecheck.Observation {
	return githubObserver{gh: s.stateGitHub}.observeRepo(ctx, repo, checks)
}

// observeRepo queries the PRs and branches of one repository, pairing the n-th PR with the
// n-th branch so that both are read at once. It returns the observation of each check index.
func (g githubObserver) observeRepo(ctx context.Context, repo string, checks statecheck.List) map[int]statecheck.Observation {
	var prs []int
	var branches []string
	for _, c := range checks {
		switch {
		case c.Repo != repo:
		case c.Kind == statecheck.KindPR && !slices.Contains(prs, c.PR.N):
			prs = append(prs, c.PR.N)
		case c.Kind == statecheck.KindBranch && !slices.Contains(branches, c.Branch):
			branches = append(branches, c.Branch)
		}
	}
	token, failed := g.gh.token(ctx, repo)
	var queries []statecheck.Observation
	for i := 0; i < max(len(prs), len(branches)); i++ {
		o := failed
		if token != "" {
			number, branch := 0, ""
			if i < len(prs) {
				number = prs[i]
			}
			if i < len(branches) {
				branch = branches[i]
			}
			o = g.gh.observe(ctx, token, repo, number, branch)
			if g.stopOnAppFailure && o.AppWide {
				token, failed = "", o
			}
		}
		queries = append(queries, o)
	}
	out := map[int]statecheck.Observation{}
	for i, c := range checks {
		if c.Repo != repo {
			continue
		}
		if c.Kind == statecheck.KindPR {
			out[i] = queries[slices.Index(prs, c.PR.N)]
		} else {
			out[i] = queries[slices.Index(branches, c.Branch)]
		}
	}
	return out
}
