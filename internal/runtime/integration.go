package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/integration"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	integrationIdleInterval = 10 * time.Minute
	integrationMaxBackoff   = 30 * time.Minute
	// A worker that stays unreachable or a workspace that stays busy parks the entry so
	// that one entry never stops the queue.
	integrationWorkerPatience = time.Hour
	integrationIntakeWindow   = 30 * 24 * time.Hour
	integrationWorkerTimeout  = time.Minute
)

// IntegrationQueue serializes the integration of Ready pull requests per repository
// (docs/30). It has its own goroutine so that a slow GitHub never delays the Chain Driver,
// whose GitHub client, admission and clock it shares. It never merges a pull request.
type IntegrationQueue struct {
	driver   *ChainDriver
	repos    []string
	interval time.Duration
	// workdirs is nil when the adapter cannot reach a workspace without a job.
	workdirs adapter.WorkdirFileAccessProvider
}

// NewIntegrationQueue returns nil unless chains.integration lists a repository.
func NewIntegrationQueue(driver *ChainDriver, workdirs adapter.WorkdirFileAccessProvider) *IntegrationQueue {
	cfg := driver.config
	repos := cfg.IntegrationRepositories()
	if len(repos) == 0 || !cfg.Chains.Publish.Enabled {
		return nil
	}
	return &IntegrationQueue{driver: driver, repos: repos, interval: cfg.Chains.Integration.EffectiveCheckInterval(), workdirs: workdirs}
}

// Run sweeps until ctx is cancelled.
func (q *IntegrationQueue) Run(ctx context.Context) error {
	ticker := time.NewTicker(q.interval)
	defer ticker.Stop()
	for {
		if err := q.SweepOnce(ctx); err != nil && ctx.Err() == nil {
			q.driver.logger.Printf("integration queue sweep error: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// sweepTokens caches the read tokens of one sweep.
type sweepTokens map[string]string

func (q *IntegrationQueue) token(ctx context.Context, tokens sweepTokens, repo string) string {
	t, ok := tokens[repo]
	if !ok {
		t = q.driver.github.installationTokenWith(ctx, repo, map[string]string{"pull_requests": "read", "contents": "read"})
		tokens[repo] = t
	}
	return t
}

func (q *IntegrationQueue) read(ctx context.Context, tokens sweepTokens, query, repo, repoID string, pr int) (*queuedRepository, string) {
	token := q.token(ctx, tokens, repo)
	if token == "" {
		return nil, "github_auth_unavailable"
	}
	return q.driver.github.readQueued(ctx, token, query, repo, repoID, pr)
}

// SweepOnce consumes completed publishes, then handles every due entry.
func (q *IntegrationQueue) SweepOnce(ctx context.Context) error {
	tokens := sweepTokens{}
	if err := q.intake(ctx, tokens); err != nil {
		return err
	}
	entries, err := q.driver.store.ListIntegrationEntries(ctx)
	if err != nil {
		return err
	}
	// The target first: what leaves it decides who is checked next.
	slices.SortStableFunc(entries, func(a, b *store.IntegrationEntry) int {
		switch x, y := integration.Active(a.State), integration.Active(b.State); {
		case x && !y:
			return -1
		case y && !x:
			return 1
		}
		return 0
	})
	for _, listed := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !slices.Contains(q.repos, listed.Repo) {
			continue
		}
		// Read again: an earlier entry may have promoted this one.
		e, err := q.driver.store.GetIntegrationEntry(ctx, listed.ID)
		if err != nil {
			return err
		}
		due := !e.NextCheckAt.After(q.driver.now())
		switch e.State {
		case integration.StateChecking, integration.StateMergeable:
			if due {
				err = q.checkTarget(ctx, tokens, e)
			}
		case integration.StateResolving:
			err = q.driveAttempt(ctx, tokens, e)
		case integration.StateWaiting, integration.StateParked:
			if due {
				err = q.checkIdle(ctx, tokens, e)
			}
		}
		// A person or another transition moved it on: the next sweep sees the new state.
		if err != nil && !errors.Is(err, store.ErrConflict) {
			q.driver.logger.Printf("integration queue: %s#%d: %v", e.Repo, e.PR, err)
		}
	}
	return nil
}

func (q *IntegrationQueue) intake(ctx context.Context, tokens sweepTokens) error {
	st := q.driver.store
	pubs, err := st.PendingIntegrationPublishes(ctx, q.repos, q.driver.now().Add(-integrationIntakeWindow))
	if err != nil {
		return err
	}
	for _, p := range pubs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		open, err := st.OpenIntegrationEntry(ctx, p.RepoID, p.PR)
		if err != nil {
			return err
		}
		eligible := false
		if open == nil {
			r, code := q.read(ctx, tokens, integrationPRQuery, p.Repo, p.RepoID, p.PR)
			if code != "" {
				q.driver.logger.Printf("integration queue: %s#%d: %s", p.Repo, p.PR, code)
				continue // not recorded: read again next time
			}
			eligible = r.PR.State == "OPEN" && !*r.PR.IsDraft && r.PR.Base == r.DefaultBranchRef.Name
		}
		outcome, e, err := st.ConsumeIntegrationPublish(ctx, p, eligible)
		if err != nil {
			return err
		}
		if outcome == "queued" {
			q.driver.logger.Printf("integration queue: queued %s#%d as entry %d", p.Repo, p.PR, e.ID)
			if err := q.saveActualPaths(ctx, tokens, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *IntegrationQueue) saveActualPaths(ctx context.Context, tokens sweepTokens, p store.IntegrationPublish) error {
	declared := store.ChainPredictedPaths{RunID: p.RunID, Status: store.ChainArtifactUnavailable, Reason: "the changed files could not be read"}
	if token := q.token(ctx, tokens, p.Repo); token != "" {
		if files, ok := q.driver.github.changedFiles(ctx, token, p.Repo, p.RepoID, p.PR); ok {
			declared.Status, declared.Reason, declared.Paths = store.ChainArtifactCaptured, "", files
		}
	}
	return q.driver.store.SaveActualPaths(ctx, declared)
}

// fail records a failed read; the state does not change and the reads back off.
func (q *IntegrationQueue) fail(ctx context.Context, e *store.IntegrationEntry, code string) error {
	now := q.driver.now()
	_, err := q.driver.store.UpdateIntegrationEntry(ctx, e.ID, e.Revision, func(x *store.IntegrationEntry) error {
		x.Failures++
		x.LastError = code
		x.NextCheckAt = now.Add(min(q.interval<<min(x.Failures, 6), integrationMaxBackoff))
		return nil
	})
	return err
}

// ended moves an entry whose pull request left the queue to done, and reports that.
func ended(e *store.IntegrationEntry, r *queuedRepository) bool {
	switch {
	case r.PR.State == "MERGED":
		e.State, e.Reason = integration.StateDone, integration.DoneMerged
	case r.PR.State == "CLOSED":
		e.State, e.Reason = integration.StateDone, integration.DoneClosed
	case r.PR.Base != r.DefaultBranchRef.Name:
		e.State, e.Reason = integration.StateDone, integration.DoneBaseChanged
	default:
		return false
	}
	return true
}

func (q *IntegrationQueue) checked(e *store.IntegrationEntry, next time.Duration) {
	now := q.driver.now()
	e.CheckedAt, e.NextCheckAt, e.Failures, e.LastError = now, now.Add(next), 0, ""
}

// checkIdle reads only the state of a waiting or parked pull request.
func (q *IntegrationQueue) checkIdle(ctx context.Context, tokens sweepTokens, e *store.IntegrationEntry) error {
	r, code := q.read(ctx, tokens, integrationPRQuery, e.Repo, e.RepoID, e.PR)
	if code != "" {
		return q.fail(ctx, e, code)
	}
	_, err := q.driver.store.UpdateIntegrationEntry(ctx, e.ID, e.Revision, func(x *store.IntegrationEntry) error {
		q.checked(x, integrationIdleInterval)
		if ended(x, r) {
			return nil
		}
		if *r.PR.IsDraft {
			switch {
			case x.State == integration.StateParked:
				x.DraftSeen = true
			case !x.FleetDraft:
				x.State, x.Reason, x.DraftSeen = integration.StateParked, integration.ReasonNotReady, true
			}
			return nil
		}
		x.FleetDraft = false
		// Ready alone is not a reason to return: only Ready after Draft.
		if x.State == integration.StateParked && x.DraftSeen && x.Reason != integration.ReasonOperator {
			x.State, x.Reason, x.DraftSeen, x.ConflictReads = integration.StateWaiting, "", false, 0
			x.NextCheckAt = time.Time{}
		}
		return nil
	})
	return err
}

// checkTarget compares the target with the latest default branch.
func (q *IntegrationQueue) checkTarget(ctx context.Context, tokens sweepTokens, e *store.IntegrationEntry) error {
	r, code := q.read(ctx, tokens, integrationTargetQuery, e.Repo, e.RepoID, e.PR)
	if code != "" {
		return q.fail(ctx, e, code)
	}
	head, base := r.PR.Head, r.DefaultBranchRef.Target.OID
	e, err := q.driver.store.UpdateIntegrationEntry(ctx, e.ID, e.Revision, func(x *store.IntegrationEntry) error {
		q.checked(x, q.interval)
		if ended(x, r) {
			return nil
		}
		draft := *r.PR.IsDraft
		if draft && !x.FleetDraft {
			x.State, x.Reason, x.DraftSeen = integration.StateParked, integration.ReasonNotReady, true
			return nil
		}
		if !draft {
			x.FleetDraft = false
		}
		same := x.HeadSHA == head && x.BaseSHA == base
		x.HeadSHA, x.BaseSHA, x.Mergeable = head, base, r.PR.Mergeable
		switch r.PR.Mergeable {
		case "MERGEABLE":
			x.ConflictReads = 0
			if draft {
				// Nothing to resolve, and nothing that makes this head Ready again.
				x.State, x.Reason, x.DraftSeen = integration.StateParked, integration.ReasonReviewRequired, true
				return nil
			}
			x.State = integration.StateMergeable
		case "CONFLICTING":
			if same && x.ConflictReads > 0 {
				x.ConflictReads++
			} else {
				x.ConflictReads = 1
			}
			x.State = integration.StateChecking
		default: // UNKNOWN: GitHub is still computing
			x.ConflictReads = 0
			if !same {
				x.State = integration.StateChecking
			}
		}
		return nil
	})
	if err != nil || e.State != integration.StateChecking || e.ConflictReads < 2 {
		return err
	}
	return q.resolve(ctx, tokens, e)
}

func (q *IntegrationQueue) park(ctx context.Context, e *store.IntegrationEntry, reason string, draft bool) error {
	q.driver.logger.Printf("integration queue: %s#%d parked: %s", e.Repo, e.PR, reason)
	_, err := q.driver.store.UpdateIntegrationEntry(ctx, e.ID, e.Revision, func(x *store.IntegrationEntry) error {
		x.State, x.Reason = integration.StateParked, reason
		x.FleetDraft = x.FleetDraft || draft
		x.DraftSeen = x.FleetDraft
		return nil
	})
	return err
}

// resolve starts one attempt for a confirmed conflict.
func (q *IntegrationQueue) resolve(ctx context.Context, tokens sweepTokens, e *store.IntegrationEntry) error {
	st := q.driver.store
	last, err := st.LatestIntegrationAttempt(ctx, e.ID)
	if err != nil {
		return err
	}
	switch {
	case last != nil && last.Phase == integration.PhaseSucceeded && last.HeadSHA == e.HeadSHA:
		return q.park(ctx, e, integration.ReasonResolveNoChange, false)
	case e.AutoAttempts >= integration.MaxAutoAttempts:
		return q.park(ctx, e, integration.ReasonResolveLimit, false)
	}
	e, err = st.StartIntegrationAttempt(ctx, e.ID, e.Revision, e.HeadSHA, e.BaseSHA, q.driver.now())
	if err != nil {
		return err
	}
	return q.driveAttempt(ctx, tokens, e)
}

// driveAttempt advances the attempt of a resolving entry by as far as it can.
func (q *IntegrationQueue) driveAttempt(ctx context.Context, tokens sweepTokens, e *store.IntegrationEntry) error {
	st := q.driver.store
	a, err := st.LatestIntegrationAttempt(ctx, e.ID)
	if err != nil {
		return err
	}
	if a == nil || !integration.InProgress(a.Phase) {
		return q.park(ctx, e, integration.ReasonRunCancelled, false)
	}
	due := !e.NextCheckAt.After(q.driver.now())
	var run *store.ChainRun
	if a.Phase == integration.PhaseRunCreated {
		if run, err = st.GetChainRun(ctx, a.RunID); err != nil {
			return err
		}
		if run.Status == store.ChainRunStopped || run.Status == store.ChainRunCancelled {
			reason := run.StopReason
			if reason == "" {
				reason = integration.ReasonRunCancelled
			}
			failed := *a
			failed.Phase, failed.Reason = integration.PhaseFailed, reason
			if err := st.SaveIntegrationAttempt(ctx, failed, a.Phase); err != nil {
				return err
			}
			return q.park(ctx, e, reason, false)
		}
	}
	if !due && (run != nil || e.Failures > 0) {
		return nil
	}
	r, code := q.read(ctx, tokens, integrationPRQuery, e.Repo, e.RepoID, e.PR)
	if code != "" {
		return q.fail(ctx, e, code)
	}
	probe := *e
	if ended(&probe, r) {
		// A completed run's publish is consumed by intake; only a running one is cancelled.
		if run != nil && run.Status == store.ChainRunRunning {
			if _, err := st.CancelChainRun(ctx, run.ID, "integration: the pull request left the queue"); err != nil {
				return err
			}
		}
		_, err := st.UpdateIntegrationEntry(ctx, e.ID, e.Revision, func(x *store.IntegrationEntry) error {
			q.checked(x, q.interval)
			ended(x, r)
			return nil
		})
		return err
	}
	if run != nil {
		_, err := st.UpdateIntegrationEntry(ctx, e.ID, e.Revision, func(x *store.IntegrationEntry) error {
			q.checked(x, q.interval)
			return nil
		})
		return err
	}
	return q.prepare(ctx, tokens, e, a, r)
}

type integrationPlan struct {
	def      *chain.Definition
	owner    string
	location chain.EffectiveWorkspace
	alloc    *store.WorktreeAllocation
	key      string
	activity store.ChainWorkspaceActivity
}

// prepare verifies the workspace, turns the pull request into a draft and registers the
// run. Each step is recorded before the next so that a restart continues from it.
func (q *IntegrationQueue) prepare(ctx context.Context, tokens sweepTokens, e *store.IntegrationEntry, a *store.IntegrationAttempt, r *queuedRepository) error {
	st := q.driver.store
	// A head pushed by someone else is never overwritten or reviewed by this attempt.
	draft := func() bool { return *r.PR.IsDraft && a.Phase != integration.PhaseVerifying }
	if r.PR.Head != a.HeadSHA {
		return q.park(ctx, e, integration.ReasonHeadMismatch, draft())
	}
	var plan *integrationPlan
	if a.Phase != integration.PhaseDraftIntent {
		if *r.PR.IsDraft && a.Phase == integration.PhaseVerifying && !e.FleetDraft {
			return q.park(ctx, e, integration.ReasonNotReady, false)
		}
		var (
			reason string
			err    error
		)
		if plan, reason, err = q.verify(ctx, e, a, r.DefaultBranchRef.Name); err != nil {
			return err
		}
		if reason != "" {
			return q.blocked(ctx, e, a, reason, *r.PR.IsDraft && e.FleetDraft)
		}
	}
	save := func(phase string) error {
		from := a.Phase
		a.Phase = phase
		return st.SaveIntegrationAttempt(ctx, *a, from)
	}
	switch a.Phase {
	case integration.PhaseVerifying:
		if *r.PR.IsDraft {
			// Already a draft of ours from an earlier attempt: nothing to send.
			if err := save(integration.PhaseDrafted); err != nil {
				return err
			}
		} else {
			a.PRNode, a.IntentAt = r.PR.ID, q.driver.now().UTC().Format(time.RFC3339Nano)
			if err := save(integration.PhaseDraftIntent); err != nil {
				return err
			}
		}
		return q.prepare(ctx, tokens, e, a, r)
	case integration.PhaseDraftIntent:
		if !*r.PR.IsDraft {
			token := q.driver.github.installationToken(ctx, e.Repo)
			if token == "" {
				return q.fail(ctx, e, "github_auth_unavailable")
			}
			if q.driver.github.convertToDraft(ctx, token, a.PRNode) == githubRejected {
				return q.park(ctx, e, integration.ReasonPublishNotAllowed, false)
			}
			// Whatever the answer, only a read decides.
			after, code := q.read(ctx, tokens, integrationPRQuery, e.Repo, e.RepoID, e.PR)
			if code != "" {
				return q.fail(ctx, e, code)
			}
			if after.PR.Head != a.HeadSHA {
				return q.park(ctx, e, integration.ReasonHeadMismatch, *after.PR.IsDraft)
			}
			if !*after.PR.IsDraft {
				return q.fail(ctx, e, "draft_not_observed")
			}
			r = after
		}
		if err := save(integration.PhaseDrafted); err != nil {
			return err
		}
		updated, err := st.UpdateIntegrationEntry(ctx, e.ID, e.Revision, func(x *store.IntegrationEntry) error {
			x.FleetDraft, x.Failures, x.LastError = true, 0, ""
			return nil
		})
		if err != nil {
			return err
		}
		return q.prepare(ctx, tokens, updated, a, r)
	case integration.PhaseDrafted:
		if !*r.PR.IsDraft {
			// Someone made it Ready again before the run existed.
			a.PRNode = r.PR.ID
			return save(integration.PhaseDraftIntent)
		}
		if !e.FleetDraft {
			updated, err := st.UpdateIntegrationEntry(ctx, e.ID, e.Revision, func(x *store.IntegrationEntry) error {
				x.FleetDraft = true
				return nil
			})
			if err != nil {
				return err
			}
			e = updated
		}
		return q.register(ctx, e, a, plan)
	}
	return nil
}

// blocked parks the entry, after some patience when the reason can pass by itself.
func (q *IntegrationQueue) blocked(ctx context.Context, e *store.IntegrationEntry, a *store.IntegrationAttempt, reason string, draft bool) error {
	transient := reason == integration.ReasonWorkspaceInUse || reason == integration.ReasonHostUnavailable
	if transient && q.driver.now().Sub(a.CreatedAt) < integrationWorkerPatience {
		return nil
	}
	return q.park(ctx, e, reason, draft)
}

// verify checks everything that must hold before the pull request is touched. reason is
// the parking reason, "" when the run may be registered.
func (q *IntegrationQueue) verify(ctx context.Context, e *store.IntegrationEntry, a *store.IntegrationAttempt, baseRef string) (*integrationPlan, string, error) {
	st, cfg := q.driver.store, q.driver.config
	load := func(id string) (*store.ChainRun, *chain.Definition, error) {
		run, err := st.GetChainRun(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		// The models chosen at registration (docs/28) are in selection_json, not in the
		// stored definition.
		def, err := chain.EffectiveDefinition(run)
		return run, def, err
	}
	originRun, origin, err := load(e.OriginRunID)
	if err != nil {
		return nil, "", err
	}
	lastRun, last, err := load(e.LastPublishRunID)
	if err != nil {
		return nil, "", err
	}
	if q.workdirs == nil || store.WorkdirOSForHost(cfg, last.Workspace.Host) == store.WorkdirOSWindows {
		return nil, integration.ReasonHostUnsupported, nil
	}
	source := *origin
	source.Workspace = last.Workspace
	def, err := chain.ComposeIntegration(&source, chain.IntegrationInput{EntryID: e.ID, Attempt: a.Attempt,
		BaseRef: baseRef, BaseSHA: a.BaseSHA, HeadSHA: a.HeadSHA}, cfg.Chains.EffectiveMaxRoundsCap())
	switch {
	case errors.Is(err, chain.ErrChangeGuardIntegration):
		return nil, integration.ReasonChangeGuard, nil
	case err != nil:
		q.driver.logger.Printf("integration queue: %s#%d: compose: %v", e.Repo, e.PR, err)
		return nil, integration.ReasonAdmissionRejected, nil
	case !cfg.PublishTokenAllowed(originRun.Owner):
		return nil, integration.ReasonPublishNotAllowed, nil
	case def.Steps.PublishApproval != nil && !cfg.HasApprover(originRun.Owner):
		return nil, integration.ReasonApproverUnavailable, nil
	}
	alloc, err := st.ChainWorktree(ctx, lastRun)
	if err != nil {
		return nil, "", err
	}
	if alloc != nil && alloc.ResumeConflict() != nil {
		return nil, integration.ReasonWorkdirMissing, nil
	}
	plan := &integrationPlan{def: def, owner: originRun.Owner, alloc: alloc, location: chain.ResolveWorkspace(last, alloc)}
	plan.key = store.ChainWorkspaceKey(plan.location.Host, plan.location.Workdir)
	// Read before the checkout: the commit rejects any chain work after this point.
	if plan.activity, err = st.ChainWorkspaceActivity(ctx, plan.key); err != nil {
		return nil, "", err
	}
	running, err := st.RunningChainRunInWorkspace(ctx, plan.key)
	if err != nil {
		return nil, "", err
	}
	claimed, err := st.WorkspaceClaimed(ctx, plan.location.Host, plan.location.Workdir)
	if err != nil {
		return nil, "", err
	}
	if running || claimed || plan.activity.ClaimedJobs > 0 {
		return nil, integration.ReasonWorkspaceInUse, nil
	}
	ctx, cancel := context.WithTimeout(ctx, integrationWorkerTimeout)
	defer cancel()
	fa, err := q.workdirs.FileAccessForWorkdir(plan.location.Host, plan.location.Workdir)
	if err != nil {
		return nil, integration.ReasonHostUnavailable, nil
	}
	info, err := fa.Stat(ctx, plan.location.Workdir)
	if err != nil {
		return nil, integration.ReasonHostUnavailable, nil
	}
	if !info.Exists || !info.IsDir {
		return nil, integration.ReasonWorkdirMissing, nil
	}
	head, problem, _, err := adapter.VerifyWorkdirGit(ctx, fa)
	switch {
	case err != nil:
		return nil, integration.ReasonHostUnavailable, nil
	case problem == adapter.WorkdirDirty:
		return nil, integration.ReasonWorkdirDirty, nil
	case problem != "" || head != a.HeadSHA:
		return nil, integration.ReasonHeadMismatch, nil
	}
	return plan, "", nil
}

func (q *IntegrationQueue) register(ctx context.Context, e *store.IntegrationEntry, a *store.IntegrationAttempt, plan *integrationPlan) error {
	d := q.driver
	runID, err := chain.NewRunID()
	if err != nil {
		return err
	}
	def := plan.def
	defJSON, defHash, err := def.CanonicalJSON()
	if err != nil {
		return err
	}
	in := chain.StepInput{Run: &store.ChainRun{ID: runID, Scope: def.Scope, Owner: plan.owner},
		Step: store.ChainStepResolve, Seq: 1, PublishPR: e.PR}
	if plan.alloc != nil {
		in.Workspace = &plan.location
	}
	adm := d.adm
	if d.withholdDefinition(ctx, def) {
		adm = adm.Withholding()
	}
	first, reject, err := chain.PlanStep(ctx, adm, def, in)
	if err != nil {
		return err
	}
	if reject != nil {
		d.logger.Printf("integration queue: %s#%d: resolve step rejected: %v", e.Repo, e.PR, reject)
		return q.park(ctx, e, integration.ReasonAdmissionRejected, true)
	}
	p := store.CreateIntegrationRunParams{
		EntryID: e.ID, EntryRevision: e.Revision, Attempt: a.Attempt, RunID: runID, Owner: plan.owner,
		Title: def.Title, Scope: def.Scope, DefinitionJSON: defJSON, DefinitionHash: defHash, RequestID: def.RequestID,
		OriginRunID: e.OriginRunID, PR: e.PR, HeadSHA: a.HeadSHA, Host: plan.location.Host, Workdir: plan.location.Workdir,
		WorkspaceKey: plan.key, ExpectedActivity: plan.activity, First: first,
	}
	if plan.alloc != nil {
		p.AllocationID, p.AllocationVersion = plan.alloc.ID, plan.alloc.Generation
	}
	run, err := d.store.CreateIntegrationRun(ctx, p)
	var conflict *store.ChainResumeError
	switch {
	case errors.Is(err, store.ErrIntegrationRequestIDTaken):
		return d.store.ReplaceIntegrationAttempt(ctx, *a)
	case errors.Is(err, store.ErrIntegrationWorkspaceBusy):
		return q.blocked(ctx, e, a, integration.ReasonWorkspaceInUse, true)
	case errors.As(err, &conflict):
		return q.park(ctx, e, integration.ReasonWorkdirMissing, true)
	case err != nil:
		return fmt.Errorf("create integration run: %w", err)
	}
	d.logger.Printf("integration queue: %s#%d: run %s resolves the conflict (attempt %d)", e.Repo, e.PR, run.ID, a.Attempt)
	d.notifyLauncher()
	return nil
}
