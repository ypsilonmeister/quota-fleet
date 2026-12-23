package chain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// VerdictSchema is the only accepted "schema" value (docs/22 §7.1).
const VerdictSchema = "qf.review-verdict/1"

// MaxVerdictBytes bounds the verdict file.
const MaxVerdictBytes = 4 << 10

var commitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

var verdictKeys = []string{"schema", "run_id", "seq", "nonce", "verdict", "reviewed_commit"}

// ParseVerdict validates a verdict file against the step it must belong to and returns
// the artifact row (status captured or invalid). raw_sha256 is always the hash of raw.
func ParseVerdict(raw []byte, runID string, seq int, nonce string) store.ChainArtifact {
	return parseArtifact(raw, runID, seq, nonce, "", 0, false, false, false, false)
}

func ParsePublishArtifact(raw []byte, runID string, seq int, nonce, repo string, pr int, target bool) store.ChainArtifact {
	return parseArtifact(raw, runID, seq, nonce, repo, pr, target, false, false, false)
}

func ParseDesignVerdict(raw []byte, runID string, seq int, nonce string) store.ChainArtifact {
	return parseArtifact(raw, runID, seq, nonce, "", 0, false, true, false, false)
}

func parseArtifact(raw []byte, runID string, seq int, nonce, repo string, pr int, target, design, headReport, findingIDs bool) store.ChainArtifact {
	sum := sha256.Sum256(raw)
	a := store.ChainArtifact{RunID: runID, Seq: seq, RawSHA256: hex.EncodeToString(sum[:])}
	invalid := func(format string, args ...any) store.ChainArtifact {
		a.Status = store.ChainArtifactInvalid
		a.Reason = fmt.Sprintf(format, args...)
		return a
	}
	if len(raw) > MaxVerdictBytes {
		return invalid("verdict file is %d bytes (max %d)", len(raw), MaxVerdictBytes)
	}
	keys, expectedSchema := verdictKeys, VerdictSchema
	if target {
		keys = []string{"schema", "run_id", "seq", "nonce", "pr"}
		expectedSchema = "qf.publish-target/1"
		if headReport {
			keys = append(keys, "head_sha")
			expectedSchema = "qf.publish-target/2"
		}
	} else if design {
		keys = []string{"schema", "run_id", "seq", "nonce", "verdict"}
		expectedSchema = "qf.design-verdict/1"
	} else if repo != "" {
		keys = append(append([]string(nil), verdictKeys...), "repo", "pr")
		expectedSchema = "qf.review-verdict/2"
	}
	allowed := keys
	if !target {
		allowed = append(append([]string(nil), keys...), "unresolved_findings")
	}
	if findingIDs {
		allowed = append(allowed, "finding_ids")
	}
	fields, err := decodeStrictObject(raw, allowed)
	if err != nil {
		return invalid("%v", err)
	}
	for _, k := range keys {
		if _, ok := fields[k]; !ok {
			return invalid("missing key %q", k)
		}
	}
	var (
		schema, gotRun, gotNonce, verdict, commit string
		gotSeq                                    json.Number
	)
	for _, f := range []struct {
		key string
		dst *string
	}{{"schema", &schema}, {"run_id", &gotRun}, {"nonce", &gotNonce}} {
		if err := json.Unmarshal(fields[f.key], f.dst); err != nil {
			return invalid("key %q must be a string", f.key)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(fields["seq"]))
	dec.UseNumber()
	if err := dec.Decode(&gotSeq); err != nil {
		return invalid("key \"seq\" must be an integer")
	}
	seqVal, err := gotSeq.Int64()
	if err != nil {
		return invalid("key \"seq\" must be an integer")
	}
	switch {
	case schema != expectedSchema:
		return invalid("schema %q is not %q", schema, expectedSchema)
	case gotRun != runID:
		return invalid("run_id does not match this run")
	case seqVal != int64(seq):
		return invalid("seq %d does not match this step (%d)", seqVal, seq)
	case nonce == "" || gotNonce != nonce:
		return invalid("nonce does not match this review step")
	}
	if target || repo != "" || design {
		var exactSeq int
		if json.Unmarshal(fields["seq"], &exactSeq) != nil || exactSeq != seq {
			return invalid("invalid sequence")
		}
	}
	if target || repo != "" {
		if err := json.Unmarshal(fields["pr"], &a.PR); err != nil || a.PR < 1 || a.PR > 2147483647 {
			return invalid("invalid PR number")
		}
		if !target && (json.Unmarshal(fields["repo"], &a.Repo) != nil || a.Repo != repo || a.PR != pr) {
			return invalid("verdict publish target mismatch")
		}
	}
	if target {
		if headReport && (json.Unmarshal(fields["head_sha"], &a.HeadSHA) != nil || !commitRe.MatchString(a.HeadSHA) || (pr != 0 && a.PR != pr)) {
			return invalid("invalid head SHA or PR number")
		}
		a.Status = store.ChainArtifactCaptured
		a.PublishTarget = true
		return a
	}
	if json.Unmarshal(fields["verdict"], &verdict) != nil {
		return invalid("invalid verdict")
	}
	if design {
		if verdict != store.ChainBranchApproved && verdict != store.ChainBranchChangesNeeded {
			return invalid("invalid design verdict %q", verdict)
		}
		a.Status, a.Verdict = store.ChainArtifactCaptured, verdict
		a.UnresolvedFindings = parseFindings(fields["unresolved_findings"], verdict)
		return a
	}
	if json.Unmarshal(fields["reviewed_commit"], &commit) != nil {
		return invalid("invalid verdict or reviewed_commit")
	}
	switch {
	case verdict != store.ChainBranchOKToMerge && verdict != store.ChainBranchChangesNeeded:
		return invalid("verdict %q is not ok_to_merge or changes_needed", verdict)
	case !commitRe.MatchString(commit):
		return invalid("reviewed_commit must be 40 lowercase hex digits")
	}
	a.Status = store.ChainArtifactCaptured
	a.Verdict = verdict
	a.ReviewedCommit = commit
	a.UnresolvedFindings = parseFindings(fields["unresolved_findings"], verdict)
	if findingIDs {
		a.FindingIDs = parseFindingIDs(fields["finding_ids"])
	}
	return a
}

// ParseGuardedPublishVerdict is ParsePublishArtifact for a review of a run with a
// convergence_guard: the optional finding_ids key is accepted.
func ParseGuardedPublishVerdict(raw []byte, runID string, seq int, nonce, repo string, pr int) store.ChainArtifact {
	return parseArtifact(raw, runID, seq, nonce, repo, pr, false, false, false, true)
}

// A malformed optional list does not invalidate an otherwise valid verdict.
func parseFindings(raw json.RawMessage, verdict string) json.RawMessage {
	var findings []string
	if !utf8.Valid(raw) || json.Unmarshal(raw, &findings) != nil || findings == nil || len(findings) > 8 ||
		(len(findings) == 0 && verdict == store.ChainBranchChangesNeeded) {
		return nil
	}
	for _, finding := range findings {
		if strings.TrimSpace(finding) == "" || len(finding) > 240 {
			return nil
		}
	}
	normalized, _ := json.Marshal(findings)
	return normalized
}

// decodeStrictObject decodes exactly one JSON object with no duplicate keys, no unknown
// keys and no trailing data, returning each value raw.
func decodeStrictObject(raw []byte, keys []string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("not valid JSON: %v", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("verdict must be a JSON object")
	}
	allowed := map[string]bool{}
	for _, k := range keys {
		allowed[k] = true
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("not valid JSON: %v", err)
		}
		key, ok := kt.(string)
		if !ok {
			return nil, errors.New("not valid JSON: expected a key")
		}
		if !allowed[key] {
			return nil, fmt.Errorf("unknown key %q", key)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("not valid JSON: %v", err)
		}
		out[key] = v
	}
	if _, err := dec.Token(); err != nil { // closing brace
		return nil, fmt.Errorf("not valid JSON: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the verdict object")
	}
	return out, nil
}

// ParseHeadReport reads a v2 stateful implement or fix artifact. A fix supplies
// the frozen PR number so its report cannot replace the original target.
func ParseHeadReport(raw []byte, runID string, seq int, nonce string, pr int) store.ChainArtifact {
	return parseArtifact(raw, runID, seq, nonce, "", pr, true, false, true, false)
}
