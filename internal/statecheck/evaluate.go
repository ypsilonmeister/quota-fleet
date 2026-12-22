package statecheck

import (
	"fmt"
	"strings"
	"time"
)

// Reason is the closed set of reason codes. Unknown failures map to ReasonResponseInvalid.
type Reason string

const (
	ReasonOK Reason = "ok"

	// Mismatches: the job fails at once.
	ReasonState      Reason = "state_mismatch"
	ReasonDraft      Reason = "draft_mismatch"
	ReasonHeadSHA    Reason = "head_sha_mismatch"
	ReasonHeadBranch Reason = "head_branch_mismatch"
	ReasonHeadRepo   Reason = "head_repo_mismatch"
	ReasonMergeable  Reason = "mergeable_mismatch"
	ReasonSameHead   Reason = "not_head_sha_mismatch"
	ReasonPRMissing  Reason = "pr_missing"
	ReasonRefMissing Reason = "ref_missing"
	ReasonRefType    Reason = "ref_not_commit"

	// Artifact problems.
	ReasonTargetMissing    Reason = "target_missing"
	ReasonTargetInvalid    Reason = "target_invalid"
	ReasonTargetUnreadable Reason = "target_unreadable"

	// Transient: only the evaluation is retried.
	ReasonNetwork          Reason = "network_error"
	ReasonTimeout          Reason = "timeout"
	ReasonRateLimited      Reason = "rate_limited"
	ReasonServer           Reason = "server_error"
	ReasonMergeableUnknown Reason = "mergeable_unknown"

	// Permanent: the check cannot be made.
	ReasonAuth            Reason = "auth_failed"
	ReasonForbidden       Reason = "forbidden"
	ReasonRepoID          Reason = "repo_id_mismatch"
	ReasonRepoUnconfirmed Reason = "repo_unconfirmed"
	ReasonResponseInvalid Reason = "response_invalid"
	ReasonGrantRevoked    Reason = "grant_revoked"
	ReasonRetryAfter      Reason = "retry_after_too_long"
	ReasonExhausted       Reason = "attempts_exhausted"

	// Launch preconditions (docs/28). The first is a mismatch, then transient, then
	// permanent ones.
	ReasonWorkdirRepo         Reason = "workdir_repo_mismatch"
	ReasonWorkdirUnreadable   Reason = "workdir_unreadable"
	ReasonPassExpired         Reason = "pass_expired"
	ReasonCheckInterrupted    Reason = "check_interrupted"
	ReasonWorkdirUnrecognized Reason = "workdir_repo_unrecognized"
	ReasonWorkdirUnconfirmed  Reason = "workdir_repo_unconfirmed"

	ReasonIncomplete Reason = "attempt_incomplete"
	ReasonNotRun     Reason = "not_run"
)

// Retryable reports whether only the evaluation should be repeated.
func (r Reason) Retryable() bool {
	switch r {
	case ReasonTargetUnreadable, ReasonNetwork, ReasonTimeout, ReasonRateLimited, ReasonServer, ReasonMergeableUnknown,
		ReasonWorkdirUnreadable, ReasonPassExpired, ReasonCheckInterrupted:
		return true
	}
	return false
}

// Check results.
const (
	ResultPass        = "pass"
	ResultMismatch    = "mismatch"
	ResultUnavailable = "unavailable"
	ResultNotRun      = "not_run"
)

// Job failure reasons.
const (
	FailMismatch      = "state_check_failed"
	FailUnavailable   = "state_check_unavailable"
	FailTargetMissing = "target_missing"
	FailTargetInvalid = "target_invalid"
)

// Attempt policy.
const (
	MaxAttempts    = 3
	AttemptTimeout = 30 * time.Second
	RequestTimeout = 10 * time.Second
	MaxRetryAfter  = 60 * time.Second
)

// RetryDelay is the minimum wait after failed attempt n (1-based).
func RetryDelay(n int) time.Duration {
	if n <= 1 {
		return 5 * time.Second
	}
	return 15 * time.Second
}

// PullRequest holds the observed fields of one pull request.
type PullRequest struct {
	Number     int    `json:"number"`
	State      string `json:"state"`
	IsDraft    bool   `json:"is_draft"`
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	HeadRepoID string `json:"head_repo_id"`
	Mergeable  string `json:"mergeable"`
}

// Ref holds the observed fields of one ref.
type Ref struct {
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	TargetType string `json:"target_type"`
	SHA        string `json:"sha"`
}

// Observation is the typed result of one fixed query. Failure is set when the response
// as a whole cannot be used.
type Observation struct {
	Failure    Reason
	RetryAfter time.Duration
	HTTPStatus int
	RepoID     string
	PR         *PullRequest
	PRMissing  bool
	Ref        *Ref
	RefMissing bool
	// Partial marks a response that carried errors: it can never produce a pass.
	Partial bool
	// AppWide marks a failure of the whole GitHub App (not of one repository), set
	// where the failure happens. It is not part of any evidence.
	AppWide bool
}

// Observed is the part of an observation recorded as evidence for one check.
type Observed struct {
	RepoID string       `json:"repo_id,omitempty"`
	PR     *PullRequest `json:"pull_request,omitempty"`
	Ref    *Ref         `json:"ref,omitempty"`
}

// CheckResult is the evidence of one check in one attempt.
type CheckResult struct {
	Index      int       `json:"index"`
	Query      string    `json:"query"`
	Expected   Check     `json:"expected"`
	Observed   *Observed `json:"observed,omitempty"`
	HTTPStatus int       `json:"http_status,omitempty"`
	Result     string    `json:"result"`
	Reason     Reason    `json:"reason"`
	// Differences lists every mismatching field when there is more than one.
	Differences []Reason `json:"differences,omitempty"`
}

// Evidence is the versioned record of one attempt (qf.state-check/1). It never carries
// raw responses, error text, headers, paths or credentials.
type Evidence struct {
	Schema          string        `json:"schema"`
	JobID           int64         `json:"job_id"`
	RunID           string        `json:"run_id,omitempty"`
	Seq             int           `json:"seq,omitempty"`
	ClaimGeneration int           `json:"claim_generation"`
	Attempt         int           `json:"attempt"`
	ObservedAt      time.Time     `json:"observed_at"`
	Location        string        `json:"location"`
	Reason          Reason        `json:"reason"`
	Checks          []CheckResult `json:"checks"`
}

// EvidenceSchema is the evidence format version.
const EvidenceSchema = "qf.state-check/1"

// MaxEvidenceBytes bounds the evidence of one attempt.
const MaxEvidenceBytes = 16 << 10

// Pending returns the not_run rows of l.
func Pending(l List) []CheckResult {
	out := make([]CheckResult, len(l))
	for i, c := range l {
		out[i] = CheckResult{Index: i + 1, Query: c.Kind + ".v1", Expected: c, Result: ResultNotRun, Reason: ReasonNotRun}
	}
	return out
}

// Compare judges one resolved check against its observation. repoID is the administrator
// configured node ID of the repository.
func Compare(index int, c Check, o Observation, repoID string) CheckResult {
	r := CheckResult{Index: index, Query: c.Kind + ".v1", Expected: c, HTTPStatus: o.HTTPStatus}
	unavailable := func(reason Reason) CheckResult {
		r.Result, r.Reason = ResultUnavailable, reason
		return r
	}
	if o.Failure != "" {
		return unavailable(o.Failure)
	}
	if o.RepoID == "" {
		return unavailable(ReasonRepoUnconfirmed)
	}
	if o.RepoID != repoID {
		return unavailable(ReasonRepoID)
	}
	r.Observed = &Observed{RepoID: o.RepoID}
	var diffs []Reason
	diff := func(bad bool, reason Reason) {
		if bad {
			diffs = append(diffs, reason)
		}
	}
	unknown := false
	switch c.Kind {
	case KindPR:
		if c.PR == nil || c.PR.From != "" || (c.HeadSHA != nil && c.HeadSHA.From != "") {
			return unavailable(ReasonResponseInvalid)
		}
		p := o.PR
		switch {
		case o.PRMissing:
			diffs = []Reason{ReasonPRMissing}
		case p == nil || p.Number != c.PR.N:
			return unavailable(ReasonResponseInvalid)
		default:
			r.Observed.PR = p
			diff(p.State != c.State, ReasonState)
			diff(c.IsDraft != nil && p.IsDraft != *c.IsDraft, ReasonDraft)
			diff(c.HeadSHA != nil && p.HeadSHA != c.HeadSHA.SHA, ReasonHeadSHA)
			diff(c.HeadBranch != "" && p.HeadBranch != c.HeadBranch, ReasonHeadBranch)
			diff(c.HeadBranch != "" && p.HeadRepoID != repoID, ReasonHeadRepo)
			if c.Mergeable != "" {
				unknown = p.Mergeable == "UNKNOWN"
				diff(!unknown && p.Mergeable != c.Mergeable, ReasonMergeable)
			}
		}
	case KindBranch:
		if c.HeadSHA != nil && c.HeadSHA.From != "" {
			return unavailable(ReasonResponseInvalid)
		}
		ref := o.Ref
		// GitHub resolves short names with fallbacks, so prefix and name must match.
		switch {
		case o.RefMissing:
			diffs = []Reason{ReasonRefMissing}
		case ref == nil:
			return unavailable(ReasonResponseInvalid)
		case ref.Prefix != "refs/heads/" || ref.Name != c.Branch:
			diffs = []Reason{ReasonRefMissing}
			r.Observed.Ref = ref
		default:
			r.Observed.Ref = ref
			if ref.TargetType != "Commit" {
				diffs = []Reason{ReasonRefType}
				break
			}
			diff(c.HeadSHA != nil && ref.SHA != c.HeadSHA.SHA, ReasonHeadSHA)
			diff(c.NotHeadSHA != nil && ref.SHA == c.NotHeadSHA.SHA, ReasonSameHead)
		}
	default:
		return unavailable(ReasonResponseInvalid)
	}
	switch {
	case len(diffs) > 0:
		r.Result, r.Reason = ResultMismatch, diffs[0]
		if len(diffs) > 1 {
			r.Differences = diffs
		}
	case unknown:
		return unavailable(ReasonMergeableUnknown)
	case o.Partial:
		return unavailable(ReasonResponseInvalid)
	default:
		r.Result, r.Reason = ResultPass, ReasonOK
	}
	return r
}

// Verdict summarises one attempt.
type Verdict struct {
	// Reason is ReasonOK only when every check passed.
	Reason Reason
	// Mismatch is set when at least one check observed a different state.
	Mismatch bool
}

// Judge combines check results: any mismatch wins, then any permanent problem, then any
// transient one. An empty list never passes.
func Judge(results []CheckResult) Verdict {
	var permanent, transient Reason
	for _, r := range results {
		switch {
		case r.Result == ResultPass:
		case r.Result == ResultMismatch:
			return Verdict{Reason: r.Reason, Mismatch: true}
		case r.Reason.Retryable():
			transient = r.Reason
		default:
			permanent = r.Reason
		}
	}
	switch {
	case permanent != "":
		return Verdict{Reason: permanent}
	case transient != "":
		return Verdict{Reason: transient}
	case len(results) == 0:
		return Verdict{Reason: ReasonResponseInvalid}
	}
	return Verdict{Reason: ReasonOK}
}

// Summary lists job ID, check number, result and reason code only: it is safe for
// result_text, lists and notifications.
func Summary(jobID int64, results []CheckResult) string {
	var b strings.Builder
	for _, r := range results {
		fmt.Fprintf(&b, "state_check: job=%d check=%d result=%s reason=%s\n", jobID, r.Index, r.Result, r.Reason)
	}
	return b.String()
}
