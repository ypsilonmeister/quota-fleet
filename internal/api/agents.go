package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/agentmodels"
	"github.com/ypsilonmeister/quota-fleet/internal/agentver"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func (s *Server) usesConfiguredCatalog(agent string) bool {
	return s.cfg != nil && strings.EqualFold(strings.TrimSpace(agent), "claude")
}

func (s *Server) resolveModelCatalog(agent string, probed []store.AgentModelItem) []store.AgentModelItem {
	if len(probed) > 0 && !s.usesConfiguredCatalog(agent) {
		return probed
	}
	return agentmodels.CatalogFromConfig(s.cfg, agent)
}

func (s *Server) handleGetAgents(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ListAgentVersions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	matrix := agentver.BuildMatrix(s.cfg, rows)
	writeJSON(w, http.StatusOK, AgentsResponse{Matrix: matrix})
}

func (s *Server) handleListAgentEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var filter store.AgentVersionEventsFilter

	if v := strings.TrimSpace(q.Get("since")); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid since timestamp %q (expected RFC3339)", v))
			return
		}
		t = t.UTC()
		filter.Since = &t
	}
	if v := strings.TrimSpace(q.Get("agent")); v != "" {
		filter.Agent = v
	}
	if v := strings.TrimSpace(q.Get("host")); v != "" {
		filter.Host = v
	}
	if v := strings.TrimSpace(q.Get("type")); v != "" {
		et := store.AgentVersionEventType(v)
		if !et.Valid() {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid event type %q", v))
			return
		}
		filter.EventType = et
	}
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid limit %q", v))
			return
		}
		filter.Limit = n
	}

	events, err := s.store.ListAgentVersionEvents(r.Context(), filter)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, AgentEventsResponse{
		Events: toAgentVersionEventDTOs(events),
	})
}

func (s *Server) handleCheckAgents(w http.ResponseWriter, r *http.Request) {
	if s.agentChecker == nil {
		writeError(w, http.StatusServiceUnavailable, "agent version checker is not configured")
		return
	}
	res, err := s.agentChecker.CheckOnce(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, AgentCheckResponse{
		Matrix: res.Matrix,
		Events: toAgentVersionEventDTOs(res.Events),
	})
}
