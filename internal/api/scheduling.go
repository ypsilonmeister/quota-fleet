package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// authorizeUrgent requires operate for a new urgent registration (docs/29).
func (s *Server) authorizeUrgent(w http.ResponseWriter, r *http.Request) bool {
	if p, ok := authPrincipalFromContext(r.Context()); ok && p.hasScope(config.ScopeOperate) {
		return true
	}
	writeJSON(w, http.StatusForbidden, ForbiddenResponse{
		Error:         fmt.Sprintf("forbidden: priority urgent requires scope %q", config.ScopeOperate),
		RequiredScope: config.ScopeOperate,
	})
	return false
}

// notifyProjectSlotFreed wakes the Launcher after an external worker leaves claimed: under
// enforced project limits a queued job may be waiting for exactly that slot.
func (s *Server) notifyProjectSlotFreed() {
	if s.store.ProjectLimitsMode() == config.SchedulingEnforce {
		s.notifyAgentChangeLauncher()
	}
}

func (s *Server) handleListScheduleDecisions(w http.ResponseWriter, r *http.Request) {
	var cursor int64
	var limit int
	var err error
	q := r.URL.Query()
	if v := strings.TrimSpace(q.Get("cursor")); v != "" {
		if cursor, err = strconv.ParseInt(v, 10, 64); err != nil || cursor <= 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid cursor %q", v))
			return
		}
	}
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit <= 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid limit %q", v))
			return
		}
	}
	page, err := s.store.ListScheduleDecisions(r.Context(), cursor, limit)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrInvalidInput) {
			status = http.StatusBadRequest
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// ScheduleSummaryResponse is returned by GET /schedule/decisions/summary.
type ScheduleSummaryResponse struct {
	From    *time.Time              `json:"from,omitempty"`
	To      *time.Time              `json:"to,omitempty"`
	Periods []*store.SchedulePeriod `json:"periods"`
}

func (s *Server) handleScheduleSummary(w http.ResponseWriter, r *http.Request) {
	var out ScheduleSummaryResponse
	var from, to time.Time
	for _, p := range []struct {
		name string
		at   *time.Time
		dst  **time.Time
	}{{"from", &from, &out.From}, {"to", &to, &out.To}} {
		v := strings.TrimSpace(r.URL.Query().Get(p.name))
		if v == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid %s %q (want RFC3339)", p.name, v))
			return
		}
		*p.at, *p.dst = t, &t
	}
	periods, err := s.store.SummarizeScheduleDecisions(r.Context(), from, to)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out.Periods = periods
	writeJSON(w, http.StatusOK, out)
}
