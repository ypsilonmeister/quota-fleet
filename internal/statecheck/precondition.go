package statecheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Launch preconditions (docs/28, Issue #117): conditions judged right before a job's CLI
// is launched. They share the GitHub comparison of the state checks.

const (
	// KindWorkdir requires the origin of the job's workdir to be a repository.
	KindWorkdir = "workdir_repo"

	// ScopeEveryLaunch (the default) and ScopeFirstLaunch bound when head_sha is compared.
	ScopeEveryLaunch = "every_launch"
	ScopeFirstLaunch = "first_launch"
)

// Codes of a job cancelled because a precondition no longer holds.
const (
	CodeStaleTarget         = "stale_target"
	CodeWorkdirRepoMismatch = "workdir_repo_mismatch"
)

// Policy of the launch precondition evaluation.
const (
	// PreconditionTimeout bounds one whole observation.
	PreconditionTimeout = 30 * time.Second
	// PreconditionPassTTL is how long a pass allows a launch.
	PreconditionPassTTL = 60 * time.Second
	// PreconditionAbandonAfter is when a silent evaluation is taken back.
	PreconditionAbandonAfter = 2 * time.Minute
	// PreconditionRecheckDelay precedes the second read of a head or branch mismatch.
	PreconditionRecheckDelay = 5 * time.Second
	// PreconditionAppBackoff delays other jobs after a failure of the whole App.
	PreconditionAppBackoff = time.Minute
	// PreconditionMaxDelay is the longest wait between evaluations.
	PreconditionMaxDelay = 15 * time.Minute
)

// PreconditionDelay is the wait after the n-th consecutive unavailable evaluation.
func PreconditionDelay(reason Reason, n int, retryAfter time.Duration) time.Duration {
	d := PreconditionMaxDelay
	if reason.Retryable() {
		d = min(time.Minute<<min(max(n, 1)-1, 4), PreconditionMaxDelay)
	}
	return max(d, retryAfter)
}

// Precondition is one declared launch condition.
type Precondition struct {
	Kind         string    `json:"kind"`
	Repo         string    `json:"repo"`
	PR           *PRValue  `json:"pr,omitempty"`
	State        string    `json:"state,omitempty"`
	IsDraft      *bool     `json:"is_draft,omitempty"`
	HeadSHA      *SHAValue `json:"head_sha,omitempty"`
	HeadSHAScope string    `json:"head_sha_scope,omitempty"`
	HeadBranch   string    `json:"head_branch,omitempty"`
	Branch       string    `json:"branch,omitempty"`
	NotHeadSHA   *SHAValue `json:"not_head_sha,omitempty"`
}

// Check is the GitHub comparison of p (only for github_pr and github_branch).
func (p Precondition) Check() Check {
	return Check{Kind: p.Kind, Repo: p.Repo, PR: p.PR, State: p.State, IsDraft: p.IsDraft,
		HeadSHA: p.HeadSHA, HeadBranch: p.HeadBranch, Branch: p.Branch, NotHeadSHA: p.NotHeadSHA}
}

// Preconditions is the declaration: 1 to MaxChecks conditions, all ANDed.
type Preconditions []Precondition

// UnmarshalJSON parses strictly, as List does.
func (l *Preconditions) UnmarshalJSON(raw []byte) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return fmt.Errorf("%w: preconditions must be an array", ErrInvalid)
	}
	if len(items) < 1 || len(items) > MaxChecks {
		return fmt.Errorf("%w: preconditions must hold 1 to %d conditions", ErrInvalid, MaxChecks)
	}
	out := make(Preconditions, len(items))
	for i, item := range items {
		p, err := parsePrecondition(item)
		if err != nil {
			return fmt.Errorf("%w: preconditions[%d]: %v", ErrInvalid, i, err)
		}
		out[i] = p
	}
	*l = out
	return nil
}

// ParsePreconditions parses one preconditions value.
func ParsePreconditions(raw []byte) (Preconditions, error) {
	var l Preconditions
	if err := l.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return l, nil
}

func parsePrecondition(raw json.RawMessage) (Precondition, error) {
	var p Precondition
	var probe struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return p, errors.New("want a JSON object with a kind")
	}
	keys := []string{"kind", "repo"}
	required := []string{"kind", "repo"}
	switch probe.Kind {
	case KindPR:
		keys = append(keys, "pr", "state", "is_draft", "head_sha", "head_sha_scope", "head_branch")
		required = append(required, "pr", "state")
	case KindBranch:
		keys = append(keys, "branch", "head_sha", "head_sha_scope", "not_head_sha")
		required = append(required, "branch")
	case KindWorkdir:
	default:
		return p, fmt.Errorf("kind must be %q, %q or %q", KindPR, KindBranch, KindWorkdir)
	}
	fields, err := StrictObject(raw, keys...)
	if err != nil {
		return p, err
	}
	for _, k := range required {
		if _, ok := fields[k]; !ok {
			return p, fmt.Errorf("%s is required", k)
		}
	}
	if v, ok := fields["head_sha_scope"]; ok {
		if p.HeadSHAScope, err = str(v, "head_sha_scope"); err != nil {
			return p, err
		}
		if p.HeadSHAScope != ScopeEveryLaunch && p.HeadSHAScope != ScopeFirstLaunch {
			return p, fmt.Errorf("head_sha_scope must be %q or %q", ScopeEveryLaunch, ScopeFirstLaunch)
		}
		if _, ok := fields["head_sha"]; !ok {
			return p, errors.New("head_sha_scope requires head_sha")
		}
		delete(fields, "head_sha_scope")
	}
	if probe.Kind == KindWorkdir {
		p.Kind = KindWorkdir
		repo, err := str(fields["repo"], "repo")
		p.Repo = strings.ToLower(repo)
		if err == nil && !ValidRepo(p.Repo) {
			err = errors.New("repo must be a GitHub owner/repo")
		}
		return p, err
	}
	// The remaining fields have the form of the state checks.
	rest, err := json.Marshal(fields)
	if err != nil {
		return p, err
	}
	c, err := parseCheck(rest)
	if err != nil {
		return p, err
	}
	if c.NotHeadSHA != nil && c.NotHeadSHA.From != "" {
		return p, errors.New("not_head_sha must be a literal")
	}
	if h := c.HeadSHA; h != nil && h.From != "" && h.From != RefLatestHead && h.From != RefReviewedCommit {
		return p, fmt.Errorf("reference %q is not allowed here", h.From)
	}
	p.Kind, p.Repo, p.PR, p.State, p.IsDraft = c.Kind, c.Repo, c.PR, c.State, c.IsDraft
	p.HeadSHA, p.HeadBranch, p.Branch, p.NotHeadSHA = c.HeadSHA, c.HeadBranch, c.Branch, c.NotHeadSHA
	return p, nil
}

// HasRefs reports whether any value is still a reference.
func (l Preconditions) HasRefs() bool {
	for _, p := range l {
		if (p.PR != nil && p.PR.From != "") || (p.HeadSHA != nil && p.HeadSHA.From != "") {
			return true
		}
	}
	return false
}

// Resolve returns a copy of l with the references v can satisfy replaced by literals.
func (l Preconditions) Resolve(v Values) Preconditions {
	if l == nil {
		return nil
	}
	out := append(Preconditions(nil), l...)
	for i := range out {
		if p := out[i].PR; p != nil && p.From == RefImplementPR && v.PR > 0 {
			out[i].PR = &PRValue{N: v.PR}
		}
		if h := out[i].HeadSHA; h != nil {
			switch {
			case h.From == RefLatestHead && ValidSHA(v.LatestHead):
				out[i].HeadSHA = &SHAValue{SHA: v.LatestHead}
			case h.From == RefReviewedCommit && ValidSHA(v.ReviewedCommit):
				out[i].HeadSHA = &SHAValue{SHA: v.ReviewedCommit}
			}
		}
	}
	return out
}

// Canonical is the normalized JSON of l ("" for none).
func (l Preconditions) Canonical() string {
	if len(l) == 0 {
		return ""
	}
	b, err := json.Marshal(l)
	if err != nil {
		return "invalid"
	}
	return string(b)
}

// Repos returns the distinct repositories in declaration order.
func (l Preconditions) Repos() []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range l {
		if !seen[p.Repo] {
			seen[p.Repo] = true
			out = append(out, p.Repo)
		}
	}
	return out
}

// UsesGitHub reports whether any condition asks GitHub.
func (l Preconditions) UsesGitHub() bool {
	for _, p := range l {
		if p.Kind != KindWorkdir {
			return true
		}
	}
	return false
}

// PreconditionResult is the evidence of one condition in one evaluation.
type PreconditionResult struct {
	Index       int          `json:"index"`
	Expected    Precondition `json:"expected"`
	Observed    *Observed    `json:"observed,omitempty"`
	HTTPStatus  int          `json:"http_status,omitempty"`
	Result      string       `json:"result"`
	Reason      Reason       `json:"reason"`
	Differences []Reason     `json:"differences,omitempty"`
	// HeadSHASkipped is "relaunch" when first_launch left head_sha uncompared.
	HeadSHASkipped string `json:"head_sha_skipped,omitempty"`
}

// PreconditionEvidenceSchema is the evidence format version.
const PreconditionEvidenceSchema = "qf.precondition/1"

// PreconditionEvidence is the record of one evaluation. It never carries raw responses,
// error text, URLs, paths or credentials.
type PreconditionEvidence struct {
	Schema     string               `json:"schema"`
	JobID      int64                `json:"job_id"`
	Generation int                  `json:"generation"`
	ObservedAt time.Time            `json:"observed_at"`
	Reason     Reason               `json:"reason"`
	Checks     []PreconditionResult `json:"checks"`
}

// OriginRepo returns the lower-case owner/repo of a github.com remote URL. ok is false
// for anything else (SSH aliases, local paths, other hosts).
func OriginRepo(remote string) (string, bool) {
	remote = strings.TrimSpace(remote)
	var host, path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || (u.Scheme != "https" && u.Scheme != "ssh") || u.RawQuery != "" || u.Fragment != "" {
			return "", false
		}
		host, path = u.Hostname(), u.Path
	} else {
		// scp form: [user@]host:owner/repo
		head, rest, ok := strings.Cut(remote, ":")
		if !ok || strings.ContainsAny(head, `/\`) {
			return "", false
		}
		host, path = head[strings.LastIndex(head, "@")+1:], rest
	}
	if !strings.EqualFold(host, "github.com") && !strings.EqualFold(host, "ssh.github.com") {
		return "", false
	}
	repo := strings.ToLower(strings.TrimSuffix(strings.Trim(path, "/"), ".git"))
	if !ValidRepo(repo) {
		return "", false
	}
	return repo, true
}
