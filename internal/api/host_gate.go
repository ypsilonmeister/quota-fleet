package api

import (
	"errors"
	"net/http"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func (s *Server) handleHostGate(w http.ResponseWriter, r *http.Request) {
	states, err := s.store.HostGateStates(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	excluded := 0
	for _, host := range states {
		if host.Probed && host.Isolated {
			excluded += host.Claimed
		}
	}
	heartbeat, err := s.store.GetMeta(r.Context(), store.MetaKeyHostGateHeartbeat)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mode": s.store.HostGateMode(), "hosts": states,
		"prepare_retry": s.store.PrepareRetryEnabled(), "isolated_claimed": excluded,
		"last_sweep": heartbeat,
	})
}

func (s *Server) handlePauseHost(w http.ResponseWriter, r *http.Request) {
	err := s.store.PauseHost(r.Context(), r.PathValue("host"), r.Method == http.MethodPut)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleResumePreparation(w http.ResponseWriter, r *http.Request) {
	id, ok := parseJobID(w, r)
	if !ok {
		return
	}
	if err := s.store.ResumePreparation(r.Context(), id); err != nil {
		s.writeTransitionError(w, r, id, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleResolveStoppedClaim(w http.ResponseWriter, r *http.Request) {
	id, ok := parseJobID(w, r)
	if !ok {
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	job, err := s.store.ResolveStoppedClaim(r.Context(), id, req.Token)
	if err != nil {
		s.writeTransitionError(w, r, id, err)
		return
	}
	writeJSON(w, http.StatusOK, JobActionResponse{Job: toJobDTO(job)})
}
