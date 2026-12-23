package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// The change guard at the API boundary (docs/28-change-guard.md).

const changeGuardWindowsMessage = "change_guard is not supported on a windows host"

// parseJobChangeGuard validates a POST /jobs declaration.
func parseJobChangeGuard(body, raw []byte) (*changeguard.Guard, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if err := statecheck.RejectDuplicateKeys(body); err != nil {
		return nil, err
	}
	return changeguard.Parse(raw)
}

// changeGuardDTO is the declaration, its base and the latest judgement.
type changeGuardDTO struct {
	Declaration *changeguard.Guard `json:"declaration"`
	BaseSHA     string             `json:"base_sha,omitempty"`
	Passed      *bool              `json:"passed,omitempty"`
	Result      json.RawMessage    `json:"result,omitempty"`
}

func (s *Server) addChangeGuard(ctx context.Context, dto *JobDTO, jobID int64) error {
	g, err := s.store.GetJobChangeGuard(ctx, jobID)
	if err != nil || g == nil {
		return err
	}
	out := &changeGuardDTO{Declaration: g.Guard}
	if g.Base != nil {
		out.BaseSHA = g.Base.SHA
	}
	passed, evidence, err := s.store.LatestChangeGuardResult(ctx, jobID)
	if err != nil {
		return err
	}
	if evidence != nil {
		out.Passed, out.Result = &passed, evidence
	}
	dto.ChangeGuard = out
	return nil
}

// resumeGuardBase reads the source run's base before GitHub or the worker are touched.
func (s *Server) resumeGuardBase(ctx context.Context, w http.ResponseWriter, def *chain.Definition, runID string) (*store.ChangeBase, bool) {
	if def.ChangeGuard == nil {
		return nil, true
	}
	base, err := s.store.GetChainChangeBase(ctx, runID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	if base == nil {
		writeResumeError(w, http.StatusConflict, "change_base_unavailable", "the source run has no saved change base", nil)
		return nil, false
	}
	return base, true
}

// verifyResumeChangeGuard judges the changes before a resume that starts at review, which
// would otherwise spend a reviewer on a violation. A fix is left to its own completion.
func (s *Server) verifyResumeChangeGuard(ctx context.Context, w http.ResponseWriter, fa adapter.FileAccess, def *chain.Definition,
	base *store.ChangeBase, branch, prHead string) bool {
	// branch is the run's resolved one: a managed worktree's branch is not in the definition.
	if branch == "" && def.StateTarget != nil {
		branch = def.StateTarget.Branch
	}
	var commits []string
	if prHead != "" {
		commits = []string{prHead}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	changes, err := changeguard.Inspect(ctx, adapter.ChangeGuardRunner(fa),
		changeguard.Target{Base: base.SHA, Root: base.Root, Branch: branch, Commits: commits})
	if err != nil {
		var unavailable *changeguard.Unavailable
		if errors.As(err, &unavailable) {
			writeResumeError(w, http.StatusConflict, "change_guard_unavailable", err.Error(), map[string]any{"reason": unavailable.Reason})
		} else {
			writeResumeError(w, http.StatusServiceUnavailable, "change_guard_unavailable", err.Error(), nil)
		}
		return false
	}
	if ev := changeguard.Judge(def.ChangeGuard, base.SHA, changes); !ev.Passed() {
		writeResumeError(w, http.StatusConflict, "change_guard_failed", ev.Summary(), map[string]any{"result": ev})
		return false
	}
	return true
}
