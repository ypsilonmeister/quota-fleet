package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func (s *Server) handleListHeldJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := store.HeldStatusHeld
	if v := strings.TrimSpace(q.Get("status")); v != "" {
		st := store.HeldStatus(v)
		if st != "all" && !st.Valid() {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid held status %q", v))
			return
		}
		status = st
	}

	var limit int
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid limit %q", v))
			return
		}
		limit = n
	}

	page, err := s.store.ListHeldJobsPage(r.Context(), store.ListHeldJobsFilter{
		Status: status,
		Cursor: strings.TrimSpace(q.Get("cursor")),
		Limit:  limit,
	})
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	items := toHeldJobDTOs(page.Held, s.nowFn())
	ids := make([]string, len(page.Held))
	for i, held := range page.Held {
		ids[i] = held.ID
	}
	infos, err := s.store.HeldSupersedeInfo(r.Context(), ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i, held := range page.Held {
		items[i].SupersedeInfo = infos[held.ID]
		items[i].WorkspaceConflict, err = s.store.HeldWorkspaceConflict(r.Context(), held)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, ListHeldJobsResponse{
		Held:       items,
		NextCursor: page.NextCursor,
		HasMore:    page.HasMore,
	})
}

func (s *Server) handleCancelHeldJob(w http.ResponseWriter, r *http.Request) {
	heldID := strings.TrimSpace(r.PathValue("id"))
	if heldID == "" {
		writeError(w, http.StatusBadRequest, "held id is required")
		return
	}

	var req ReasonRequest
	if err := decodeOptionalJSONObject(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	held, err := s.store.CancelHeldJob(r.Context(), heldID, req.effectiveReason())
	if err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, store.ErrConflict):
			resp := HeldConflictResponse{Error: err.Error()}
			if cur, gerr := s.store.GetHeldJob(r.Context(), heldID); gerr == nil && cur != nil {
				resp.CurrentStatus = string(cur.Status)
				resp.Held = toHeldJobDTO(cur, s.nowFn())
			}
			writeJSON(w, http.StatusConflict, resp)
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	writeJSON(w, http.StatusOK, HeldJobActionResponse{
		Held: toHeldJobDTO(held, s.nowFn()),
	})
}

func (s *Server) handleReleaseHeldJob(w http.ResponseWriter, r *http.Request) {
	heldID := strings.TrimSpace(r.PathValue("id"))
	if heldID == "" {
		writeError(w, http.StatusBadRequest, "held id is required")
		return
	}
	if s.gateReleaser == nil {
		writeError(w, http.StatusServiceUnavailable, "gate releaser is not configured")
		return
	}

	res, err := s.gateReleaser.ReleaseHeld(r.Context(), heldID)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, store.ErrConflict):
			reason := err.Error()
			if res != nil && strings.TrimSpace(res.Reason) != "" {
				reason = res.Reason
			}
			writeJSON(w, http.StatusConflict, ReleaseHeldResponse{
				Released: false,
				Reason:   reason,
			})
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	if res == nil || !res.Released {
		reason := "not releasable"
		if res != nil && strings.TrimSpace(res.Reason) != "" {
			reason = res.Reason
		}
		writeJSON(w, http.StatusConflict, ReleaseHeldResponse{
			Released: false,
			Reason:   reason,
		})
		return
	}

	writeJSON(w, http.StatusOK, ReleaseHeldResponse{
		Released: true,
		JobID:    res.JobID,
	})
}

func (s *Server) handleListGateDecisions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var filter store.GateDecisionsFilter

	if v := strings.TrimSpace(q.Get("job_id")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid job_id %q", v))
			return
		}
		filter.JobID = &n
	}
	if v := strings.TrimSpace(q.Get("held_id")); v != "" {
		filter.HeldID = v
	}
	if v := strings.TrimSpace(q.Get("cursor")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid cursor %q", v))
			return
		}
		filter.Cursor = n
	}
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid limit %q", v))
			return
		}
		filter.Limit = n
	}

	page, err := s.store.ListGateDecisionsPage(r.Context(), filter)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, ListGateDecisionsResponse{
		Decisions:  toGateDecisionDTOs(page.Decisions),
		NextCursor: page.NextCursor,
		HasMore:    page.HasMore,
	})
}

func cooldownSummary(c quota.CooldownState, now time.Time) CooldownSummaryDTO {
	return CooldownSummaryDTO{Until: c.ActiveUntil, RemainingSeconds: int64(c.ActiveUntil.Sub(now).Seconds()),
		ConsecutiveHits: c.ConsecutiveHits, LastJobID: c.LastJobID}
}

func (s *Server) cooldownEvaluation(ctx context.Context, snap *quota.Snapshot) (quota.EvalOptions, error) {
	opts := quota.EvalOptions{Now: s.nowFn(), StaleAfter: s.quotaStaleAfter, Pools: s.pools, Format: s.quotaUsageFormat}
	err := s.store.LoadCooldowns(ctx, snap, &opts)
	return opts, err
}

func (s *Server) cooldownEvaluationReadOnly(ctx context.Context) (quota.EvalOptions, error) {
	opts := quota.EvalOptions{Now: s.nowFn(), StaleAfter: s.quotaStaleAfter, Pools: s.pools, Format: s.quotaUsageFormat}
	err := s.store.ReadCooldowns(ctx, &opts)
	return opts, err
}

func (s *Server) handleClearCooldown(w http.ResponseWriter, r *http.Request) {
	pool := r.PathValue("pool")
	if _, ok := s.pools[pool]; !ok {
		writeError(w, http.StatusNotFound, "pool is not configured")
		return
	}
	cleared, err := s.store.ClearCooldown(r.Context(), pool)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if notifier, ok := s.gateReleaser.(interface{ NotifyLauncher() }); cleared && ok {
		notifier.NotifyLauncher()
	}
	w.WriteHeader(http.StatusNoContent)
}
