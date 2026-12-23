// Package statecheck holds the deterministic parts of GitHub state acceptance checks
// (docs/25, Issue #95): strict parsing of declarations, references to chain artifacts,
// comparison against a typed observation and the evidence format. It performs no I/O.
package statecheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

const (
	KindPR     = "github_pr"
	KindBranch = "github_branch"

	// MaxChecks bounds one declaration list.
	MaxChecks = 4
	maxPR     = 2147483647

	RefImplementPR     = "implement.pr"
	RefImplementHead   = "implement.head_sha"
	RefLatestHead      = "head.latest"
	RefFixHead         = "fix.head_sha"
	RefReviewedCommit  = "verdict.reviewed_commit"
	maxBranchNameBytes = 200
)

// ErrInvalid marks a declaration or artifact the server rejects.
var ErrInvalid = errors.New("invalid state check")

var (
	repoPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?/[a-z0-9_.-]{1,100}$`)
	shaPattern  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// ValidRepo reports whether repo is a normalized (lower-case) owner/repo.
func ValidRepo(repo string) bool {
	return repoPattern.MatchString(repo) && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

// ValidSHA reports whether s is a 40-digit lower-case hex object ID.
func ValidSHA(s string) bool { return shaPattern.MatchString(s) }

// ValidBranch applies git's ref name rules to a short branch name.
func ValidBranch(b string) bool {
	if b == "" || len(b) > maxBranchNameBytes || b == "@" || strings.HasSuffix(b, ".") ||
		strings.Contains(b, "..") || strings.Contains(b, "@{") || strings.ContainsAny(b, " ~^:?*[\\") {
		return false
	}
	for _, r := range b {
		if r < 0x20 || r == 0x7f || r == '�' {
			return false
		}
	}
	for _, part := range strings.Split(b, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// PRValue is a literal pull request number or a reference to a chain artifact.
type PRValue struct {
	N    int
	From string
}

// SHAValue is a literal commit ID or a reference to a chain artifact.
type SHAValue struct {
	SHA  string
	From string
}

type fromRef struct {
	From string `json:"from"`
}

func (v PRValue) MarshalJSON() ([]byte, error) {
	if v.From != "" {
		return json.Marshal(fromRef{v.From})
	}
	return json.Marshal(v.N)
}

func (v SHAValue) MarshalJSON() ([]byte, error) {
	if v.From != "" {
		return json.Marshal(fromRef{v.From})
	}
	return json.Marshal(v.SHA)
}

// UnmarshalJSON reads the saved forms (evidence); declarations are validated by List.
func (v *PRValue) UnmarshalJSON(raw []byte) error {
	if isObject(raw) {
		var r fromRef
		err := json.Unmarshal(raw, &r)
		*v = PRValue{From: r.From}
		return err
	}
	*v = PRValue{}
	return json.Unmarshal(raw, &v.N)
}

// UnmarshalJSON reads the saved forms (evidence); declarations are validated by List.
func (v *SHAValue) UnmarshalJSON(raw []byte) error {
	if isObject(raw) {
		var r fromRef
		err := json.Unmarshal(raw, &r)
		*v = SHAValue{From: r.From}
		return err
	}
	*v = SHAValue{}
	return json.Unmarshal(raw, &v.SHA)
}

// Check is one declared condition. Optional fields are nil/empty when not declared, so
// is_draft: false stays distinct from an omitted is_draft.
type Check struct {
	Kind       string    `json:"kind"`
	Repo       string    `json:"repo"`
	PR         *PRValue  `json:"pr,omitempty"`
	State      string    `json:"state,omitempty"`
	IsDraft    *bool     `json:"is_draft,omitempty"`
	HeadSHA    *SHAValue `json:"head_sha,omitempty"`
	HeadBranch string    `json:"head_branch,omitempty"`
	Mergeable  string    `json:"mergeable,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	NotHeadSHA *SHAValue `json:"not_head_sha,omitempty"`
}

// List is the state_checks declaration: 1 to MaxChecks conditions, all ANDed.
type List []Check

// UnmarshalJSON parses strictly: unknown or duplicate keys, wrong types, null and an
// empty list are errors.
func (l *List) UnmarshalJSON(raw []byte) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return fmt.Errorf("%w: state_checks must be an array", ErrInvalid)
	}
	if len(items) < 1 || len(items) > MaxChecks {
		return fmt.Errorf("%w: state_checks must hold 1 to %d checks", ErrInvalid, MaxChecks)
	}
	out := make(List, len(items))
	for i, item := range items {
		c, err := parseCheck(item)
		if err != nil {
			return fmt.Errorf("%w: state_checks[%d]: %v", ErrInvalid, i, err)
		}
		out[i] = c
	}
	*l = out
	return nil
}

// Parse parses one state_checks value.
func Parse(raw []byte) (List, error) {
	var l List
	if err := l.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return l, nil
}

// StrictObject decodes exactly one JSON object whose keys are all in allowed, without
// duplicates or trailing data.
func StrictObject(raw []byte, allowed ...string) (map[string]json.RawMessage, error) {
	ok := map[string]bool{}
	for _, k := range allowed {
		ok[k] = true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("want a JSON object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, errors.New("not valid JSON")
		}
		key, _ := kt.(string)
		if !ok[key] {
			return nil, fmt.Errorf("unknown key (allowed: %s)", strings.Join(allowed, ", "))
		}
		if _, dup := out[key]; dup {
			return nil, errors.New("duplicate key")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, errors.New("not valid JSON")
		}
		out[key] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, errors.New("not valid JSON")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data")
	}
	return out, nil
}

// RejectDuplicateKeys rejects a document that repeats a key (ignoring case, as
// encoding/json matches it) in any object.
func RejectDuplicateKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var walk func(depth int) error
	walk = func(depth int) error {
		if depth > 32 {
			return fmt.Errorf("%w: JSON is nested too deeply", ErrInvalid)
		}
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("%w: not valid JSON", ErrInvalid)
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return fmt.Errorf("%w: not valid JSON", ErrInvalid)
				}
				key, _ := kt.(string)
				if k := strings.ToLower(key); seen[k] {
					return fmt.Errorf("%w: duplicate key at byte %d", ErrInvalid, dec.InputOffset())
				} else {
					seen[k] = true
				}
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		case json.Delim('['):
			for dec.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		default:
			return nil
		}
		_, err = dec.Token()
		return err
	}
	return walk(0)
}

func str(raw json.RawMessage, key string) (string, error) {
	var s *string
	if err := json.Unmarshal(raw, &s); err != nil || s == nil {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return *s, nil
}

func parsePRNumber(raw json.RawMessage) (int, error) {
	n, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	if err != nil || n < 1 || n > maxPR {
		return 0, fmt.Errorf("pr must be an integer between 1 and %d", maxPR)
	}
	return int(n), nil
}

func parseFrom(raw json.RawMessage, allowed ...string) (string, error) {
	fields, err := StrictObject(raw, "from")
	if err != nil {
		return "", err
	}
	from, err := str(fields["from"], "from")
	if err != nil {
		return "", err
	}
	for _, a := range allowed {
		if from == a {
			return from, nil
		}
	}
	return "", fmt.Errorf("reference is not allowed here (allowed: %s)", strings.Join(allowed, ", "))
}

func isObject(raw json.RawMessage) bool {
	return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{"))
}

func parseSHA(raw json.RawMessage, key string) (string, error) {
	s, err := str(raw, key)
	if err != nil {
		return "", err
	}
	if !ValidSHA(s) {
		return "", fmt.Errorf("%s must be 40 lower-case hex digits", key)
	}
	return s, nil
}

func parseCheck(raw json.RawMessage) (Check, error) {
	var c Check
	var probe struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return c, errors.New("want a JSON object with a kind")
	}
	keys := []string{"kind", "repo"}
	switch probe.Kind {
	case KindPR:
		keys = append(keys, "pr", "state", "is_draft", "head_sha", "head_branch", "mergeable")
	case KindBranch:
		keys = append(keys, "branch", "head_sha", "not_head_sha")
	default:
		return c, fmt.Errorf("kind must be %q or %q", KindPR, KindBranch)
	}
	fields, err := StrictObject(raw, keys...)
	if err != nil {
		return c, err
	}
	required := []string{"kind", "repo", "branch"}
	if probe.Kind == KindPR {
		required = []string{"kind", "repo", "pr", "state"}
	}
	for _, k := range required {
		if _, ok := fields[k]; !ok {
			return c, fmt.Errorf("%s is required", k)
		}
	}
	for key, v := range fields {
		switch key {
		case "kind":
			c.Kind, err = str(v, key)
		case "repo":
			var repo string
			repo, err = str(v, key)
			c.Repo = strings.ToLower(repo)
			if err == nil && !ValidRepo(c.Repo) {
				err = errors.New("repo must be a GitHub owner/repo")
			}
		case "pr":
			p := PRValue{}
			if isObject(v) {
				p.From, err = parseFrom(v, RefImplementPR)
			} else {
				p.N, err = parsePRNumber(v)
			}
			c.PR = &p
		case "state":
			c.State, err = str(v, key)
			if err == nil && c.State != "OPEN" && c.State != "CLOSED" && c.State != "MERGED" {
				err = errors.New("state must be OPEN, CLOSED or MERGED")
			}
		case "is_draft":
			var b *bool
			if e := json.Unmarshal(v, &b); e != nil || b == nil {
				err = errors.New("is_draft must be a boolean")
			}
			c.IsDraft = b
		case "head_sha":
			s := SHAValue{}
			if isObject(v) {
				s.From, err = parseFrom(v, RefImplementHead, RefReviewedCommit, RefLatestHead, RefFixHead)
			} else {
				s.SHA, err = parseSHA(v, key)
			}
			c.HeadSHA = &s
		case "not_head_sha":
			s := SHAValue{}
			if isObject(v) {
				s.From, err = parseFrom(v, RefReviewedCommit)
			} else {
				s.SHA, err = parseSHA(v, key)
			}
			c.NotHeadSHA = &s
		case "head_branch", "branch":
			var b string
			b, err = str(v, key)
			if err == nil && !ValidBranch(b) {
				err = fmt.Errorf("%s is not a valid branch name", key)
			}
			if key == "branch" {
				c.Branch = b
			} else {
				c.HeadBranch = b
			}
		case "mergeable":
			c.Mergeable, err = str(v, key)
			if err == nil && c.Mergeable != "MERGEABLE" && c.Mergeable != "CONFLICTING" {
				err = errors.New("mergeable must be MERGEABLE or CONFLICTING")
			}
		}
		if err != nil {
			return c, err
		}
	}
	return c, nil
}

// HasRefs reports whether any value is still a reference.
func (l List) HasRefs() bool { return l.HasRefsExcept("") }

// HasRefsExcept reports whether any reference other than the deferred one remains.
func (l List) HasRefsExcept(deferred string) bool {
	for _, c := range l {
		if (c.PR != nil && c.PR.From != "" && c.PR.From != deferred) ||
			(c.HeadSHA != nil && c.HeadSHA.From != "" && c.HeadSHA.From != deferred) ||
			(c.NotHeadSHA != nil && c.NotHeadSHA.From != "" && c.NotHeadSHA.From != deferred) {
			return true
		}
	}
	return false
}

// Repos returns the distinct repositories in declaration order.
func (l List) Repos() []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range l {
		if !seen[c.Repo] {
			seen[c.Repo] = true
			out = append(out, c.Repo)
		}
	}
	return out
}

// Values are the saved artifact values references resolve to. A zero value leaves the
// reference in place.
type Values struct {
	PR             int
	HeadSHA        string
	LatestHead     string
	FixHead        string
	ReviewedCommit string
}

// Resolve returns a copy of l with the references v can satisfy replaced by literals.
func (l List) Resolve(v Values) List {
	if l == nil {
		return nil
	}
	out := append(List(nil), l...)
	for i := range out {
		if p := out[i].PR; p != nil && p.From == RefImplementPR && v.PR > 0 {
			out[i].PR = &PRValue{N: v.PR}
		}
		if h := out[i].HeadSHA; h != nil {
			switch {
			case h.From == RefImplementHead && v.HeadSHA != "":
				out[i].HeadSHA = &SHAValue{SHA: v.HeadSHA}
			case h.From == RefLatestHead && ValidSHA(v.LatestHead):
				out[i].HeadSHA = &SHAValue{SHA: v.LatestHead}
			case h.From == RefFixHead && ValidSHA(v.FixHead):
				out[i].HeadSHA = &SHAValue{SHA: v.FixHead}
			case h.From == RefReviewedCommit && ValidSHA(v.ReviewedCommit):
				out[i].HeadSHA = &SHAValue{SHA: v.ReviewedCommit}
			}
		}
		if h := out[i].NotHeadSHA; h != nil && h.From == RefReviewedCommit && ValidSHA(v.ReviewedCommit) {
			out[i].NotHeadSHA = &SHAValue{SHA: v.ReviewedCommit}
		}
	}
	return out
}

// Canonical is the normalized JSON of l ("" for none), used for comparisons.
func (l List) Canonical() string {
	if len(l) == 0 {
		return ""
	}
	b, err := json.Marshal(l)
	if err != nil {
		return "invalid"
	}
	return string(b)
}

// Target is the validated qf.state-target/1 artifact of an implement step.
type Target struct {
	PR        int    `json:"pr"`
	HeadSHA   string `json:"head_sha"`
	RawSHA256 string `json:"raw_sha256"`
}

// MaxTargetBytes bounds the state target artifact.
const MaxTargetBytes = 4 << 10

// TargetPath is the workdir-relative state target file of an implement step.
func TargetPath(runID string, seq int) string {
	return ".qf-chain/" + runID + "/" + strconv.Itoa(seq) + "/state-target.json"
}

// ParseTarget validates the artifact bytes against the step that must have written them.
func ParseTarget(raw []byte, runID string, seq int, nonce string) (Target, error) {
	var t Target
	if len(raw) > MaxTargetBytes {
		return t, fmt.Errorf("%w: state target is too large", ErrInvalid)
	}
	keys := []string{"schema", "run_id", "seq", "nonce", "pr", "head_sha"}
	fields, err := StrictObject(raw, keys...)
	if err != nil || len(fields) != len(keys) {
		return t, fmt.Errorf("%w: state target must be an object with exactly %v", ErrInvalid, keys)
	}
	schema, e1 := str(fields["schema"], "schema")
	run, e2 := str(fields["run_id"], "run_id")
	gotNonce, e3 := str(fields["nonce"], "nonce")
	gotSeq, e4 := strconv.Atoi(string(bytes.TrimSpace(fields["seq"])))
	t.PR, err = parsePRNumber(fields["pr"])
	head, e5 := parseSHA(fields["head_sha"], "head_sha")
	if err := errors.Join(err, e1, e2, e3, e4, e5); err != nil ||
		schema != "qf.state-target/1" || run != runID || gotSeq != seq || nonce == "" || gotNonce != nonce {
		return Target{}, fmt.Errorf("%w: state target does not match this step", ErrInvalid)
	}
	t.HeadSHA = head
	return t, nil
}
