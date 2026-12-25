package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/integration"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// captureVerdict reads and validates the verdict of a chain review job (docs/22 §7.1).
// It returns (nil, nil) for jobs that are not chain review steps. A non-nil error is
// transient (host unreachable, DB busy) and is retried like an evaluation error; every
// other outcome is an artifact row (captured, missing, invalid or unavailable).
func (s *Shepherd) captureVerdict(ctx context.Context, job *store.Job) (*store.ChainArtifact, error) {
	if job.ChainRunID == "" {
		return nil, nil
	}
	step, err := s.store.GetChainStep(ctx, job.ChainRunID, job.ChainSeq)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read chain step: %w", err)
	}
	if step.Step != store.ChainStepDesignReview && step.Step != store.ChainStepReview && step.Step != store.ChainStepImplement && step.Step != store.ChainStepFix {
		return nil, nil
	}
	run, err := s.store.GetChainRun(ctx, job.ChainRunID)
	if err != nil {
		return nil, err
	}
	v2 := run.DefinitionVersion == 2
	var d *chain.Definition
	if v2 {
		d, err = chain.DecodeStored(run.DefinitionJSON)
		if err != nil {
			return nil, err
		}
	}
	headReport := v2 && d.StateTarget != nil
	if step.Step == store.ChainStepFix && !headReport {
		return nil, nil
	}
	target := step.Step == store.ChainStepImplement || step.Step == store.ChainStepFix
	if target && !v2 {
		return nil, nil
	}
	path := chain.VerdictPath(job.ChainRunID, job.ChainSeq)
	if target {
		path = chain.PublishTargetPath(job.ChainRunID, job.ChainSeq)
	}
	artifact := func(status, reason string) *store.ChainArtifact {
		a := s.verdictArtifact(job, status, reason)
		a.PublishTarget = target
		return a
	}

	provider, ok := s.adapter.(adapter.FileAccessProvider)
	if !ok {
		return artifact(store.ChainArtifactUnavailable, "the adapter provides no file access to read the verdict"), nil
	}
	fa, err := provider.FileAccessFor(job)
	if err != nil {
		return artifact(store.ChainArtifactUnavailable, "host file access unavailable"), fmt.Errorf("resolve host file access: %w", err)
	}
	nf, ok := fa.(adapter.NoFollowReader)
	if !ok {
		return artifact(store.ChainArtifactUnavailable, "the host file access cannot read without following symbolic links"), nil
	}
	// One operation checks the path for links, opens it, checks again while it is open
	// and reads at most MaxVerdictBytes+1 bytes from the opened file (docs/22 §7.1).
	rd, err := nf.ReadFileNoFollow(ctx, path, chain.MaxVerdictBytes)
	if err != nil {
		if errors.Is(err, adapter.ErrNotRelative) || errors.Is(err, adapter.ErrDeniedPath) {
			return artifact(store.ChainArtifactInvalid, err.Error()), nil
		}
		return artifact(store.ChainArtifactUnavailable, "artifact read unavailable"), fmt.Errorf("read %s: %w", path, err)
	}
	switch {
	case rd.Changed:
		return artifact(store.ChainArtifactInvalid, path+" changed while it was being read (link or replacement)"), nil
	case !rd.Exists:
		return artifact(store.ChainArtifactMissing, path+" does not exist"), nil
	case rd.Symlink:
		return artifact(store.ChainArtifactInvalid, path+" is or passes through a symbolic link"), nil
	case !rd.IsRegular:
		return artifact(store.ChainArtifactInvalid, path+" is not a regular file"), nil
	case rd.TooLarge:
		return artifact(store.ChainArtifactInvalid, fmt.Sprintf("%s is larger than %d bytes", path, chain.MaxVerdictBytes)), nil
	}
	data := rd.Data
	var a store.ChainArtifact
	if step.Step == store.ChainStepDesignReview {
		a = chain.ParseDesignVerdict(data, job.ChainRunID, job.ChainSeq, step.VerdictNonce)
	} else if v2 {
		pr := 0
		if step.Step != store.ChainStepImplement {
			snap, err := s.store.LoadChainSnapshot(ctx, job.ChainRunID)
			if err != nil {
				return nil, err
			}
			if snap.Target != nil {
				pr = snap.Target.PR
			}
		}
		if target && headReport {
			a = chain.ParseHeadReport(data, job.ChainRunID, job.ChainSeq, step.VerdictNonce, pr)
		} else if step.Step == store.ChainStepReview && d.ConvergenceGuard != nil {
			a = chain.ParseGuardedPublishVerdict(data, job.ChainRunID, job.ChainSeq, step.VerdictNonce, d.PublishRepo, pr)
		} else {
			a = chain.ParsePublishArtifact(data, job.ChainRunID, job.ChainSeq, step.VerdictNonce, d.PublishRepo, pr, target)
		}
		a.PublishTarget = target
	} else {
		a = chain.ParseVerdict(data, job.ChainRunID, job.ChainSeq, step.VerdictNonce)
	}
	a.JobID = job.ID
	a.CapturedAt = time.Now().UTC()
	return &a, nil
}

// captureReports digests the report files of a completing chain job so that a later resume
// can tell whether they are still the bytes this job left behind (docs/22 §15). A missing,
// linked or oversized file gets no digest. A non-nil error is transient.
func (s *Shepherd) captureReports(ctx context.Context, job *store.Job) ([]store.ChainReportDigest, error) {
	if job.ChainRunID == "" {
		return nil, nil
	}
	step, err := s.store.GetChainStep(ctx, job.ChainRunID, job.ChainSeq)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read chain step: %w", err)
	}
	run, err := s.store.GetChainRun(ctx, job.ChainRunID)
	if err != nil {
		return nil, err
	}
	provider, ok := s.adapter.(adapter.FileAccessProvider)
	if !ok || run.DefinitionVersion != 2 {
		return nil, nil
	}
	fa, err := provider.FileAccessFor(job)
	if err != nil {
		return nil, fmt.Errorf("resolve host file access: %w", err)
	}
	nf, ok := fa.(adapter.NoFollowReader)
	if !ok {
		return nil, nil
	}
	var out []store.ChainReportDigest
	for _, name := range chain.ReportNames(step.Step, step.Round) {
		path := chain.ReportPath(job.ChainRunID, name)
		rd, err := nf.ReadFileNoFollow(ctx, path, chain.MaxReportBytes)
		if errors.Is(err, adapter.ErrNotRelative) || errors.Is(err, adapter.ErrDeniedPath) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		if !rd.Exists || !rd.IsRegular || rd.Symlink || rd.Changed || rd.TooLarge || len(rd.Data) == 0 {
			continue
		}
		sum := sha256.Sum256(rd.Data)
		digest := store.ChainReportDigest{Name: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(rd.Data))}
		if step.Step == store.ChainStepFix && name == chain.FixReportName(step.Round) {
			digest.FixOutcome = chain.ParseFixOutcome(rd.Data)
		}
		if step.Step == store.ChainStepReview {
			digest.FindingTable = chain.ParseFindingTable(rd.Data)
		}
		out = append(out, digest)
	}
	return out, nil
}

// unavailablePredicted is the declaration of a design step whose file could not be read,
// or nil for other jobs.
func (s *Shepherd) unavailablePredicted(ctx context.Context, job *store.Job) *store.ChainPredictedPaths {
	if job.ChainRunID == "" {
		return nil
	}
	step, err := s.store.GetChainStep(ctx, job.ChainRunID, job.ChainSeq)
	if err != nil || (step.Step != store.ChainStepDesign && step.Step != store.ChainStepDesignFix) {
		return nil
	}
	return &store.ChainPredictedPaths{RunID: job.ChainRunID, Seq: job.ChainSeq, Source: integration.SourceDesign,
		Status: store.ChainArtifactUnavailable, Reason: "predicted-paths.json could not be read"}
}

// capturePredicted reads the declaration of a completing design or design_fix job
// (docs/30). A missing or bad file never fails the step; a non-nil error is transient.
func (s *Shepherd) capturePredicted(ctx context.Context, job *store.Job) (*store.ChainPredictedPaths, error) {
	out := s.unavailablePredicted(ctx, job)
	if out == nil {
		return nil, nil
	}
	provider, ok := s.adapter.(adapter.FileAccessProvider)
	if !ok {
		return out, nil
	}
	fa, err := provider.FileAccessFor(job)
	if err != nil {
		return nil, fmt.Errorf("resolve host file access: %w", err)
	}
	nf, ok := fa.(adapter.NoFollowReader)
	if !ok {
		return out, nil
	}
	path := chain.PredictedPath(job.ChainRunID)
	rd, err := nf.ReadFileNoFollow(ctx, path, chain.MaxPredictedBytes)
	switch {
	case errors.Is(err, adapter.ErrNotRelative) || errors.Is(err, adapter.ErrDeniedPath):
		out.Status, out.Reason = store.ChainArtifactInvalid, err.Error()
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", path, err)
	case !rd.Exists:
		out.Status, out.Reason = store.ChainArtifactMissing, path+" does not exist"
	case rd.Changed || rd.Symlink || !rd.IsRegular || rd.TooLarge:
		out.Status, out.Reason = store.ChainArtifactInvalid, path+" is a link, not a regular file, changed while read or too large"
	default:
		parsed := chain.ParsePredictedPaths(rd.Data, job.ChainRunID, job.ChainSeq)
		return &parsed, nil
	}
	return out, nil
}

// dropUnlistedFindingIDs makes the IDs unknown unless the review report, read for its
// digest, maps every one of them to a finding.
func dropUnlistedFindingIDs(a *store.ChainArtifact, reports []store.ChainReportDigest) {
	if a == nil || a.FindingIDs == nil {
		return
	}
	for _, r := range reports {
		if chain.FindingTableMatches(a.FindingIDs, r.FindingTable) {
			return
		}
	}
	a.FindingIDs = nil
}

func (s *Shepherd) verdictArtifact(job *store.Job, status, reason string) *store.ChainArtifact {
	return &store.ChainArtifact{
		JobID:      job.ID,
		RunID:      job.ChainRunID,
		Seq:        job.ChainSeq,
		Status:     status,
		Reason:     reason,
		CapturedAt: time.Now().UTC(),
	}
}

func (s *Shepherd) recordCaptureFailure(jobID int64, claimedBy string) int {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	if s.captureFailures == nil {
		s.captureFailures = make(map[int64]evalFailureState)
	}
	st := s.captureFailures[jobID]
	if st.claimedBy != claimedBy {
		st = evalFailureState{claimedBy: claimedBy}
	}
	st.count++
	s.captureFailures[jobID] = st
	return st.count
}

func (s *Shepherd) clearCaptureFailure(jobID int64) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	delete(s.captureFailures, jobID)
}
