package runtime

import (
	"context"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// sessionOutcome decides what a finished attempt writes to the job's session and
// launch-time model (Issue #176). required means the job must not finish until the write
// succeeds: otherwise a rejected session or a model that was not used would be kept.
func sessionOutcome(job *store.Job, ev adapter.Evidence) (out store.JobSessionOutcome, required bool) {
	none := ""
	if job.FreshOnly {
		// A reviewer's own conversation is never handed on, and its stored ID is kept
		// as it is for the audit trail.
		return out, false
	}
	switch ev.LaunchRecord {
	case adapter.LaunchRecordOK:
		if ev.LaunchMode == adapter.LaunchModeResume {
			return out, false
		}
		if ev.SessionID != "" {
			out.SessionID, out.SessionSource = ev.SessionID, store.SessionSourceCaptured
			if ev.LaunchPinned != adapter.LaunchPinnedYes {
				out.SessionSource = store.SessionSourceCapturedUnpinned
			}
		}
		if ev.LaunchMode != adapter.LaunchModeFallback {
			return out, false
		}
		out.ClearSession = ev.SessionID == ""
		out.LaunchedModel = &none
		if ev.LaunchPinned == adapter.LaunchPinnedYes {
			model := job.Model
			out.LaunchedModel = &model
		}
		return out, true
	case adapter.LaunchRecordMissing, adapter.LaunchRecordInvalid:
		// What ran cannot be confirmed, so neither the session nor the model is trusted.
		if job.SessionID == "" {
			return out, false
		}
		return store.JobSessionOutcome{ClearSession: true, LaunchedModel: &none}, true
	}
	return out, false
}

// recordSession stores the session outcome before the job leaves claimed. It returns false
// when the job has to stay claimed so that a later sweep retries the write.
func (s *Shepherd) recordSession(ctx context.Context, job *store.Job, ev adapter.Evidence, source string) bool {
	if ev.LaunchMode == adapter.LaunchModeResume && ev.SessionID != "" && !strings.EqualFold(ev.SessionID, job.SessionID) {
		s.logger.Printf("%s warning: job #%d resumed session %s but reported %s", source, job.ID, job.SessionID, ev.SessionID)
	}
	if fresh, err := s.store.FreshOnlyStep(ctx, job); err == nil {
		job.FreshOnly = fresh
	} else {
		// Same fail-safe as the launcher: a chain job of unknown step is fresh-only.
		job.FreshOnly = job.ChainRunID != ""
	}
	out, required := sessionOutcome(job, ev)
	if err := s.store.RecordJobSession(ctx, job, out); err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("%s record session of job #%d error: %v", source, job.ID, err)
		}
		return !required
	}
	return true
}
