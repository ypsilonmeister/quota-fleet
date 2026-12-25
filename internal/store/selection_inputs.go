package store

import (
	"context"
	"errors"
	"time"
)

// PendingStep is consumption the usage snapshot does not show yet: a job or a hold.
type PendingStep struct {
	Job   *Job     // nil for a hold
	Held  *HeldJob // nil for a job
	Step  string   // chain step, "" outside a chain run
	Round int
}

// RunningChain is a running run with the step it is on.
type RunningChain struct {
	Run   *ChainRun
	Step  string
	Round int
}

// LoadPendingSteps returns queued, waiting and claimed jobs, done jobs updated since
// doneSince (skipped when zero) and held holds.
func (s *Store) LoadPendingSteps(ctx context.Context, doneSince time.Time) ([]PendingStep, error) {
	query := `SELECT ` + jobColumns + ` FROM jobs WHERE status IN ('queued','waiting','claimed')`
	var args []any
	if !doneSince.IsZero() {
		query += ` OR (status = 'done' AND julianday(updated_at) >= julianday(?))`
		args = append(args, formatTime(doneSince))
	}
	jobs, err := queryJobs(ctx, s.readDB, query+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	var out []PendingStep
	stepOf := func(p *PendingStep, runID string, seq int) error {
		if runID == "" {
			return nil
		}
		st, err := s.GetChainStep(ctx, runID, seq)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		p.Step, p.Round = st.Step, st.Round
		return nil
	}
	for _, j := range jobs {
		p := PendingStep{Job: j}
		if err := stepOf(&p, j.ChainRunID, j.ChainSeq); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	filter := ListHeldJobsFilter{Status: HeldStatusHeld, Limit: MaxListLimit}
	for {
		page, err := s.ListHeldJobsPage(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, h := range page.Held {
			p := PendingStep{Held: h}
			if err := stepOf(&p, h.ChainRunID, h.ChainSeq); err != nil {
				return nil, err
			}
			out = append(out, p)
		}
		if !page.HasMore {
			return out, nil
		}
		filter.Cursor = page.NextCursor
	}
}

// ListRunningChains returns every running run with its current step.
func (s *Store) ListRunningChains(ctx context.Context) ([]RunningChain, error) {
	var (
		out          []RunningChain
		afterCreated time.Time
		afterID      string
	)
	for {
		runs, err := s.ListRunningChainRunsAfter(ctx, afterCreated, afterID, MaxListLimit)
		if err != nil {
			return nil, err
		}
		for _, run := range runs {
			st, err := s.GetChainStep(ctx, run.ID, run.CurrentSeq)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, RunningChain{Run: run, Step: st.Step, Round: st.Round})
		}
		if len(runs) < MaxListLimit {
			return out, nil
		}
		last := runs[len(runs)-1]
		afterCreated, afterID = last.CreatedAt, last.ID
	}
}
