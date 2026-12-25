package api

import (
	"net/http"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// UsageStatsResponse is the body of GET /usage/stats (docs/28).
type UsageStatsResponse struct {
	Stats []store.UsageStat `json:"stats"`
}

func (s *Server) handleUsageStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.ListUsageStats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, UsageStatsResponse{Stats: stats})
}
