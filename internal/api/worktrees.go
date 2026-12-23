package api

// Managed worktree endpoints (docs/28).

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// WorktreeOperator runs the cleanup requests of an operator.
type WorktreeOperator interface {
	Cleanup(ctx context.Context, id string, apply bool, generation int64) (store.WorktreeCheck, error)
	Forget(ctx context.Context, id string) (*store.WorktreeAllocation, error)
}

// WorktreeRefDTO is the managed worktree of a job or chain run.
type WorktreeRefDTO struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Branch string `json:"branch"`
	State  string `json:"state"`
}

// ListWorktreesResponse is returned by GET /worktrees.
type ListWorktreesResponse struct {
	Worktrees []*store.WorktreeAllocation `json:"worktrees"`
}

// CleanupWorktreeResponse is returned by POST /worktrees/{id}/cleanup.
type CleanupWorktreeResponse struct {
	Worktree *store.WorktreeAllocation `json:"worktree"`
	Check    store.WorktreeCheck       `json:"check"`
}

func writeWorktreeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) handleListWorktrees(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListWorktrees(r.Context(), strings.TrimSpace(r.URL.Query().Get("state")))
	if err != nil {
		writeWorktreeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ListWorktreesResponse{Worktrees: list})
}

func (s *Server) handleGetWorktree(w http.ResponseWriter, r *http.Request) {
	a, err := s.store.GetWorktree(r.Context(), r.PathValue("id"))
	if err != nil {
		writeWorktreeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (s *Server) handleCleanupWorktree(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Apply      bool  `json:"apply"`
		Generation int64 `json:"generation"`
	}
	if err := decodeJSON(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.worktrees == nil {
		writeError(w, http.StatusServiceUnavailable, "worktree cleanup needs worker host access")
		return
	}
	id := r.PathValue("id")
	check, err := s.worktrees.Cleanup(r.Context(), id, req.Apply, req.Generation)
	if err != nil {
		writeWorktreeError(w, err)
		return
	}
	a, err := s.store.GetWorktree(context.WithoutCancel(r.Context()), id)
	if err != nil {
		writeWorktreeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, CleanupWorktreeResponse{Worktree: a, Check: check})
}

func (s *Server) handleForgetWorktree(w http.ResponseWriter, r *http.Request) {
	if s.worktrees == nil {
		writeError(w, http.StatusServiceUnavailable, "worktree cleanup needs worker host access")
		return
	}
	a, err := s.worktrees.Forget(r.Context(), r.PathValue("id"))
	if err != nil {
		writeWorktreeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}
