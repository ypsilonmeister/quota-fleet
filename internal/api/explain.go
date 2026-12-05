package api

import (
	"errors"
	"net/http"
	"path"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/jobexplain"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// explainRoutes applies auth before examining raw path segments, ahead of ServeMux cleaning.
// Match the decoded route family as well so escaped separators cannot bypass validation.
func (s *Server) explainRoutes(next http.Handler) http.Handler {
	handler := s.authMiddleware(s.requireScope(config.ScopeRead, s.handleExplain))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoded := "/" + strings.Join(strings.FieldsFunc(r.URL.Path, func(c rune) bool { return c == '/' || c == '\\' }), "/")
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			(explainPath(decoded) || explainPath(path.Clean(decoded))) {
			handler.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func explainPath(path string) bool {
	return (strings.HasPrefix(path, "/jobs/") || strings.HasPrefix(path, "/gate/held/")) &&
		strings.HasSuffix(path, "/explain")
}

func (s *Server) handleExplain(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	var jobID int64
	var heldID string
	var valid bool
	if id, ok := strings.CutPrefix(path, "/jobs/"); ok {
		if id, ok = strings.CutSuffix(id, "/explain"); ok {
			jobID, valid = jobexplain.ParseJobID(id)
		}
	} else if id, ok := strings.CutPrefix(path, "/gate/held/"); ok {
		if id, ok = strings.CutSuffix(id, "/explain"); ok && jobexplain.ValidHeldID(id) {
			heldID, valid = id, true
		}
	}
	if !valid {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "explain_invalid_target"})
		return
	}
	now := s.nowFn().UTC()
	auto := "disabled"
	if s.explainAutoRelease != nil {
		auto = s.explainAutoRelease()
	}
	snap, snapshotErr := s.loadUsageSnapshot()
	if snapshotErr != nil {
		snap = nil
	}

	out, err := s.store.Explain(r.Context(), jobID, heldID, store.ExplainOptions{
		Quota:    quota.EvalOptions{Now: now, StaleAfter: s.quotaStaleAfter, Pools: s.pools, Format: s.quotaUsageFormat},
		Snapshot: snap, SnapshotError: snapshotErr, GateMode: s.gateMode, AutoRelease: auto, MaxClaimed: s.maxClaimed,
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"code": jobexplain.TargetNotFound})
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "explain_failed"})
	default:
		writeJSON(w, http.StatusOK, out)
	}
}
