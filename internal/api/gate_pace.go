package api

import (
	"net/http"
	"time"
)

func (s *Server) handleGatePaceSummary(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, fromErr := time.Parse(time.RFC3339Nano, q.Get("from"))
	to, toErr := time.Parse(time.RFC3339Nano, q.Get("to"))
	if fromErr != nil || toErr != nil || !from.Before(to) {
		writeError(w, http.StatusBadRequest, "from and to must be RFC3339 timestamps with from before to")
		return
	}

	summary, err := s.store.SummarizeGatePace(r.Context(), from.UTC(), to.UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, summary)
}
