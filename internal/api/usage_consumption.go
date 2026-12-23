package api

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// handleUsageConsumption serves GET /usage/consumption (docs/29).
func (s *Server) handleUsageConsumption(w http.ResponseWriter, r *http.Request) {
	limit := store.DefaultPlanHistoryLimit
	if q := r.URL.Query(); q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > maxUsageConsumptionLimit {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", maxUsageConsumptionLimit))
			return
		}
		limit = n
	}
	report, err := s.store.UsageConsumption(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

const maxUsageConsumptionLimit = 1000
