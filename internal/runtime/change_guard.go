package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// The change guard of a job (docs/28-change-guard.md): the base is fixed before the first
// launch, and the changes are judged before and after the acceptance evaluation.

const (
	changeGuardTimeout = 30 * time.Second

	codeChangeGuardFailed      = "change_guard_failed"
	codeChangeGuardUnavailable = "change_guard_unavailable"
	codeChangeBaseUnavailable  = "change_base_unavailable"
)

var errNoFileAccess = errors.New("the adapter has no file access to the worker")

func changeGuardRunner(a adapter.Adapter, job *store.Job) (changeguard.Runner, error) {
	provider, ok := a.(adapter.FileAccessProvider)
	if !ok {
		return nil, errNoFileAccess
	}
	fa, err := provider.FileAccessFor(job)
	if err != nil {
		return nil, fmt.Errorf("resolve host file access: %w", err)
	}
	if fa == nil {
		return nil, errNoFileAccess
	}
	return adapter.ChangeGuardRunner(fa), nil
}

// ensureChangeBase fixes the base of a guarded job before it is launched. A transport
// failure wraps adapter.ErrPreparationUnconfirmed; every other error is final.
func (l *Launcher) ensureChangeBase(ctx context.Context, job *store.Job) error {
	g, err := l.store.GetJobChangeGuard(ctx, job.ID)
	if err != nil {
		return fmt.Errorf("%w: read change guard: %w", adapter.ErrPreparationUnconfirmed, err)
	}
	if g == nil || g.Base != nil {
		return nil
	}
	if store.WorkdirOSForHost(l.config, job.Host) == store.WorkdirOSWindows {
		return errors.New("change_guard is not supported on a windows host")
	}
	run, err := changeGuardRunner(l.adapter, job)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithTimeout(ctx, changeGuardTimeout)
	defer cancel()
	unconfirmed := func(err error) error {
		if errors.Is(err, changeguard.ErrRun) {
			return fmt.Errorf("%w: %w", adapter.ErrPreparationUnconfirmed, err)
		}
		return err
	}
	sha, root, err := changeguard.Base(runCtx, run)
	if err != nil {
		return unconfirmed(err)
	}
	changes, err := changeguard.Inspect(runCtx, run, changeguard.Target{Base: sha, Root: root})
	if err != nil {
		return unconfirmed(err)
	}
	if len(changes.Files) > 0 {
		return fmt.Errorf("the working tree is not clean: %d path(s) differ from HEAD", len(changes.Files))
	}
	if err := l.store.FixChangeBase(ctx, job.ID, job.ClaimedBy, store.ChangeBase{SHA: sha, Root: root}); err != nil {
		return fmt.Errorf("%w: save the base: %w", adapter.ErrPreparationUnconfirmed, err)
	}
	return nil
}

func (l *Launcher) changeBaseFailed(ctx context.Context, job *store.Job, err error) {
	if errors.Is(err, adapter.ErrPreparationUnconfirmed) {
		l.preparationFailed(ctx, job, err)
		return
	}
	l.failUnlaunched(ctx, job, fmt.Sprintf("%s: %v", codeChangeBaseUnavailable, err))
}

// changeGuardCheck is the guard of one completing job; result is set by a pass.
type changeGuardCheck struct {
	decl   *store.JobChangeGuard
	branch string
	result *store.ChangeGuardResult
}

func (s *Shepherd) loadChangeGuard(ctx context.Context, job *store.Job) (*changeGuardCheck, error) {
	decl, err := s.store.GetJobChangeGuard(ctx, job.ID)
	if err != nil || decl == nil {
		return nil, err
	}
	g := &changeGuardCheck{decl: decl}
	if job.WorktreeAllocationID != "" {
		// A managed worktree's branch is decided by the allocation, not the job's spec.
		alloc, err := s.store.GetWorktree(ctx, job.WorktreeAllocationID)
		if err != nil {
			return nil, err
		}
		g.branch = alloc.Branch
	} else if job.WorktreeSpec != nil {
		g.branch = job.WorktreeSpec.Branch
	}
	if g.branch == "" && job.ChainRunID != "" {
		run, err := s.store.GetChainRun(ctx, job.ChainRunID)
		if err != nil {
			return nil, err
		}
		def, err := chain.DecodeStored(run.DefinitionJSON)
		if err != nil {
			return nil, err
		}
		if def.StateTarget != nil {
			g.branch = def.StateTarget.Branch
		}
	}
	return g, nil
}

// reportedCommits are the commits a captured artifact claims.
func reportedCommits(a *store.ChainArtifact) []string {
	var out []string
	if a == nil {
		return nil
	}
	for _, sha := range []string{a.HeadSHA, a.ReviewedCommit} {
		if sha = strings.ToLower(sha); changeguard.IsSHA(sha) {
			out = append(out, sha)
		}
	}
	return out
}

func (s *Shepherd) inspectChanges(ctx context.Context, job *store.Job, g *changeGuardCheck, reported []string) (*changeguard.Evidence, error) {
	if g.decl.Base == nil {
		return nil, &changeguard.Unavailable{Reason: changeguard.ReasonBaseMissing}
	}
	run, err := changeGuardRunner(s.adapter, job)
	if errors.Is(err, errNoFileAccess) {
		return nil, &changeguard.Unavailable{Reason: "no_file_access"}
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, changeGuardTimeout)
	defer cancel()
	changes, err := changeguard.Inspect(ctx, run, changeguard.Target{
		Base: g.decl.Base.SHA, Root: g.decl.Base.Root, Branch: g.branch, Commits: reported})
	if err != nil {
		return nil, err
	}
	return changeguard.Judge(g.decl.Guard, g.decl.Base.SHA, changes), nil
}

// checkChangeGuard reports whether the completion may proceed. failed is the job this
// call moved to failed; neither means the claim stays open for the next sweep.
func (s *Shepherd) checkChangeGuard(ctx context.Context, job *store.Job, g *changeGuardCheck, reported []string,
	source string) (proceed bool, failed *store.Job) {
	g.result = nil
	ev, err := s.inspectChanges(ctx, job, g, reported)
	var reason, text string
	var unavailable *changeguard.Unavailable
	switch {
	case err == nil && ev.Passed():
		g.result = &store.ChangeGuardResult{Passed: true, Evidence: ev}
		return true, nil
	case err == nil:
		reason = codeChangeGuardFailed + ": " + ev.Summary()
		text = "overall: FAIL\nchange_guard: FAIL\n" + ev.Text()
	default:
		if ctx.Err() != nil {
			return false, nil
		}
		detail := ""
		if errors.As(err, &unavailable) {
			detail = unavailable.Reason
		} else {
			count := s.recordGuardFailure(job.ID, job.ClaimedBy)
			s.logger.Printf("%s change guard error for job #%d (%d/%d): %v", source, job.ID, count, s.maxEvalRetries, err)
			if count < s.maxEvalRetries {
				return false, nil
			}
			detail = fmt.Sprintf("inspection failed %d times: %s", count, truncateTailUTF8(err.Error(), maxLastErrorLogBytes))
		}
		ev = &changeguard.Evidence{Schema: changeguard.EvidenceSchema, Code: codeChangeGuardUnavailable, Reason: detail}
		if g.decl.Base != nil {
			ev.BaseSHA = g.decl.Base.SHA
		}
		reason = codeChangeGuardUnavailable + ": reason=" + detail
		text = "overall: FAIL\nchange_guard: unavailable\nreason: " + detail
	}
	res, err := s.store.FailChangeGuard(ctx, job.ID, job.ClaimedBy, reason, appendRecoveryNote(text, source),
		&store.ChangeGuardResult{Evidence: ev})
	if err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrTokenMismatch) {
			s.clearGuardFailure(job.ID)
		} else {
			s.logger.Printf("%s fail job #%d on change guard error: %v", source, job.ID, err)
		}
		return false, nil
	}
	s.clearGuardFailure(job.ID)
	s.clearEvalFailure(job.ID)
	s.clearCaptureFailure(job.ID)
	s.logger.Printf("%s failed job #%d: %s (cancelled_children=%v)", source, job.ID, reason, res.CancelledChildIDs)
	return false, res.Job
}

// Guard failures are counted apart from evaluation failures, which every successful
// evaluation clears: check B would otherwise never reach the limit.
func (s *Shepherd) recordGuardFailure(jobID int64, claimedBy string) int {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	if s.guardFailures == nil {
		s.guardFailures = make(map[int64]evalFailureState)
	}
	st := s.guardFailures[jobID]
	if st.claimedBy != claimedBy {
		st = evalFailureState{claimedBy: claimedBy}
	}
	st.count++
	s.guardFailures[jobID] = st
	return st.count
}

func (s *Shepherd) clearGuardFailure(jobID int64) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	delete(s.guardFailures, jobID)
}

func (s *Shepherd) clearGuardFailureIfTerminal(job *store.Job) {
	if job != nil && job.Status != store.StatusClaimed && job.Status != store.StatusQueued {
		s.clearGuardFailure(job.ID)
	}
}
