package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/reviewoutcome"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const reviewOutcomesDefaultPeriod = 90 * 24 * time.Hour

// ReviewOutcomesResponse is returned by GET /review-outcomes (docs/29).
type ReviewOutcomesResponse struct {
	Enabled    bool      `json:"enabled"`
	From       time.Time `json:"from"`
	To         time.Time `json:"to"`
	MinSamples int       `json:"min_samples"`
	// Basis says that agreement is estimated from pull request outcomes.
	Basis string `json:"basis"`
	reviewoutcome.Report
}

// PROutcomeDTO is the pr_outcome of GET /chains/{id}.
type PROutcomeDTO struct {
	State      string     `json:"state"`
	DecidedAt  *time.Time `json:"decided_at,omitempty"`
	HeadSHA    string     `json:"head_sha,omitempty"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
}

func (s *Server) chainPROutcome(ctx context.Context, runID string) (*PROutcomeDTO, error) {
	o, err := s.store.GetChainPROutcome(ctx, runID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &PROutcomeDTO{State: o.State, DecidedAt: o.DecidedAt, HeadSHA: o.HeadSHA, ObservedAt: o.ObservedAt}, nil
}

// handleReviewOutcomes aggregates the pull requests decided in [from, to).
func (s *Server) handleReviewOutcomes(w http.ResponseWriter, r *http.Request) {
	var from, to time.Time
	for _, p := range []struct {
		name string
		out  *time.Time
	}{{"from", &from}, {"to", &to}} {
		raw := r.URL.Query().Get(p.name)
		if raw == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, p.name+" must be an RFC 3339 time")
			return
		}
		*p.out = t.UTC()
	}
	if to.IsZero() {
		to = s.nowFn().UTC()
	}
	if from.IsZero() {
		from = to.Add(-reviewOutcomesDefaultPeriod)
	}
	if !from.Before(to) {
		writeError(w, http.StatusBadRequest, "from must be before to")
		return
	}
	reviews, decisions, err := s.store.ReviewOutcomeInputs(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read review outcomes")
		return
	}
	writeJSON(w, http.StatusOK, ReviewOutcomesResponse{
		Enabled: s.reviewOutcomesEnabled, From: from, To: to,
		MinSamples: reviewoutcome.MinSamples, Basis: reviewoutcome.Basis,
		Report: reviewoutcome.Aggregate(reviews, decisions, from, to),
	})
}
