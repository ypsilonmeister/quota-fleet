package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Values of jobs.session_fallback besides the launch_attempts session policies (Issue #207).
const (
	sessionFallbackAgentMismatch         = "agent_mismatch"
	sessionFallbackModelMismatch         = "model_mismatch"
	sessionFallbackHostMismatch          = "host_mismatch"
	sessionFallbackNoSession             = "no_session"
	sessionFallbackLaunchedModelMismatch = "launched_model_mismatch"
	sessionFallbackResumeUnsupported     = "resume_unsupported"
	sessionFallbackResumeRejected        = "resume_rejected"
	sessionFallbackLaunchUnverified      = "launch_unverified"
)

// sessionOutcome decides what a finished attempt writes to the job's session and
// launch-time model (Issue #176). required means the job must not finish until the write
// succeeds: otherwise a rejected session or a model that was not used would be kept.
func sessionOutcome(job *store.Job, ev adapter.Evidence) (out store.JobSessionOutcome, required bool) {
	return sessionOutcomeFor(job, ev, nil)
}

// sessionOutcomeFor is sessionOutcome with the attempt record of the claim, when there is
// one. A fallback run's launch-time model then comes from what was planned for that attempt
// (launch_attempts.fallback_*), not from the job's current model (Issue #177).
func sessionOutcomeFor(job *store.Job, ev adapter.Evidence, att *store.LaunchAttempt) (out store.JobSessionOutcome, required bool) {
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
			if att != nil && att.FallbackPinned {
				model = att.FallbackModel
			}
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

// attemptSessionOutcome decides what the attempt of job's claim leaves in the job's session
// and in its launch_attempts row. It is shared by the Shepherd (a finished attempt) and the
// reconciler (an interrupted one). An error means the outcome is unknown, which is not the
// same as "no change": the caller has to keep the claim and retry.
//
// A reviewer's outcome is always required, so that the next round never continues a session
// other than the one of the attempt that wrote the findings (Issue #207).
func attemptSessionOutcome(ctx context.Context, st *store.Store, job *store.Job, ev adapter.Evidence) (out store.JobSessionOutcome, required bool, err error) {
	reviewer, err := st.ReviewerStep(ctx, job)
	if err != nil {
		return out, true, fmt.Errorf("step lookup: %w", err)
	}
	// What a reviewer ran is recorded like any other step's; whether it may resume was
	// decided at launch.
	job.FreshOnly = false
	att, err := st.LaunchAttempt(ctx, job.ID, adapter.LaunchNonce(job))
	if err != nil {
		if reviewer && !errors.Is(err, store.ErrNotFound) {
			return out, true, fmt.Errorf("attempt lookup: %w", err)
		}
		att = nil
	}
	out, required = sessionOutcomeFor(job, ev, att)
	accountMismatch := false
	if att != nil {
		out.Attempt = &store.LaunchAttemptResult{
			Nonce:       att.Nonce,
			SessionID:   ev.SessionID,
			RejectedLog: ev.RejectedLog,
			Outcome:     store.AttemptOutcomeExited,
		}
		if ev.LaunchRecord == adapter.LaunchRecordOK {
			out.Attempt.ObservedMode = ev.LaunchMode
			out.Attempt.AccountFP = ev.AccountFP
			// run.sh skips the resume only when the account differs from the one the plan
			// embedded, so these three conditions identify that fallback (a rejected resume
			// runs under the same account). The attempt row's expected value never changes,
			// which keeps the verdict independent of what is written to the job.
			accountMismatch = ev.LaunchMode == adapter.LaunchModeFallback && att.ExpectedAccount != "" &&
				ev.AccountFP != "" && ev.AccountFP != att.ExpectedAccount
			if accountMismatch {
				out.Attempt.SessionPolicy = store.SessionPolicyAccountMismatch
			}
		}
		if out.SessionID != "" {
			// The fingerprints of the attempt that recorded the session travel with it.
			out.SessionEndpoint, out.SessionAccount = att.EndpointFP, ev.AccountFP
		}
	}
	if !reviewer {
		return out, required, nil
	}
	if ev.LaunchRecord == adapter.LaunchRecordOK && ev.LaunchMode == adapter.LaunchModeFresh &&
		ev.SessionID == "" && job.SessionID != "" {
		// The stored ID belongs to another attempt's conversation.
		out.ClearSession = true
	}
	if job.SessionSource == store.SessionSourceInherited {
		if reason := reviewerFallback(ev, att, accountMismatch); reason != "" {
			out.SessionFallback = &reason
		}
	}
	return out, true, nil
}

// reviewerFallback names why an attempt of a reviewer that was to resume an inherited
// session did not, or returns "" when it did (or nothing is known to have run).
func reviewerFallback(ev adapter.Evidence, att *store.LaunchAttempt, accountMismatch bool) string {
	switch ev.LaunchRecord {
	case adapter.LaunchRecordMissing, adapter.LaunchRecordInvalid:
		return sessionFallbackLaunchUnverified
	case adapter.LaunchRecordOK:
	default:
		return ""
	}
	switch {
	case accountMismatch:
		return store.SessionPolicyAccountMismatch
	case ev.LaunchMode == adapter.LaunchModeFallback:
		return sessionFallbackResumeRejected
	case ev.LaunchMode != adapter.LaunchModeFresh:
		return ""
	case att != nil && att.SessionPolicy != "":
		return att.SessionPolicy
	}
	// The plan chose a fresh launch on its own: the driver no longer resumes this session.
	return sessionFallbackResumeUnsupported
}

// recordSession stores the session outcome before the job leaves claimed. It returns false
// when the job has to stay claimed so that a later sweep retries the write.
func (s *Shepherd) recordSession(ctx context.Context, job *store.Job, ev adapter.Evidence, source string) bool {
	if ev.LaunchMode == adapter.LaunchModeResume && ev.SessionID != "" && !strings.EqualFold(ev.SessionID, job.SessionID) {
		s.logger.Printf("%s warning: job #%d resumed session %s but reported %s", source, job.ID, job.SessionID, ev.SessionID)
	}
	out, required, err := attemptSessionOutcome(ctx, s.store, job, ev)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("%s session outcome of job #%d error: %v (claim kept)", source, job.ID, err)
		}
		return false
	}
	if err := s.store.RecordJobSession(ctx, job, out); err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("%s record session of job #%d error: %v", source, job.ID, err)
		}
		return !required
	}
	return true
}
