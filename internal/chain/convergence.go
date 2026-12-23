package chain

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Non-convergence rules (Issue #120, docs/22 §6). Every function here is pure: the Driver
// stores what it observed and these decide from the stored rows only.

const maxFindingIDs = 32

var (
	findingIDRe   = regexp.MustCompile(`^r([1-9][0-9]{0,2})-[1-9][0-9]{0,2}$`)
	findingLineRe = regexp.MustCompile(`^- (r[1-9][0-9]{0,2}-[1-9][0-9]{0,2}):(.*)$`)
)

var findingVarNames = []string{"prev_review.finding_ids", "prev_review.report_path", "prev_review.report_sha256"}

// PrevFindings is what the next reviewer of the same run may carry over.
type PrevFindings struct {
	IDs          []string
	ReportPath   string
	ReportSHA256 string
}

// addVars sets the three variables, or "null" for all of them.
func (p *PrevFindings) addVars(vars map[string]string) {
	for _, v := range findingVarNames {
		vars[v] = "null"
	}
	if p == nil || len(p.IDs) == 0 || p.ReportPath == "" || p.ReportSHA256 == "" {
		return
	}
	ids, _ := json.Marshal(p.IDs)
	vars[findingVarNames[0]], vars[findingVarNames[1]], vars[findingVarNames[2]] = string(ids), p.ReportPath, p.ReportSHA256
}

// PreviousFindings builds the variables from this run's review history (nil = unknown).
func PreviousFindings(runID string, history []store.ChainReviewRecord, threshold int) *PrevFindings {
	res := EvaluateUnresolvedStreak(history, threshold)
	if res.LastIDs == nil {
		return nil
	}
	last := history[len(history)-1]
	if last.ReportSHA256 == "" {
		return nil
	}
	return &PrevFindings{IDs: res.LastIDs, ReportSHA256: last.ReportSHA256,
		ReportPath: ReportPath(runID, strconv.Itoa(last.Round)+"-review.md")}
}

// parseFindingIDs returns the normalized list, or nil ("unknown") for anything malformed.
// A bad optional list never invalidates the verdict.
func parseFindingIDs(raw json.RawMessage) json.RawMessage {
	var ids []string
	if !utf8.Valid(raw) || json.Unmarshal(raw, &ids) != nil || len(ids) == 0 || len(ids) > maxFindingIDs {
		return nil
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !findingIDRe.MatchString(id) || seen[id] {
			return nil
		}
		seen[id] = true
	}
	out, _ := json.Marshal(ids)
	return out
}

// ParseFindingTable returns the IDs listed in the "## Finding IDs" section of a review
// report, or nil when the section is absent or an entry has no summary.
func ParseFindingTable(report []byte) []string {
	var ids []string
	in := false
	for _, line := range strings.Split(string(report), "\n") {
		line = strings.TrimRight(line, " \t\r")
		if strings.HasPrefix(line, "#") {
			in = line == "## Finding IDs"
			continue
		}
		if !in {
			continue
		}
		if m := findingLineRe.FindStringSubmatch(line); m != nil {
			if strings.TrimSpace(m[2]) == "" {
				return nil
			}
			ids = append(ids, m[1])
		}
	}
	return ids
}

// FindingTableMatches reports whether the table lists exactly the verdict's IDs, once each.
func FindingTableMatches(verdictIDs json.RawMessage, table []string) bool {
	var ids []string
	if json.Unmarshal(verdictIDs, &ids) != nil || len(ids) == 0 || len(ids) != len(table) {
		return false
	}
	table = slices.Clone(table)
	slices.Sort(ids)
	slices.Sort(table)
	return slices.Equal(ids, table)
}

// StreakResult is the outcome of the unresolved_streak rule.
type StreakResult struct {
	Match     bool
	Observed  int
	Threshold int
	// LastIDs are the valid IDs of the latest review; nil when they are unknown.
	LastIDs  []string
	evidence store.ChainConvergenceEvidence
}

// EvaluateUnresolvedStreak takes the run's captured changes_needed reviews in seq order.
// Adjacent reviews of one commit are one judgement (a carried-over verdict neither adds to
// nor breaks a streak). An ID is unresolved once more when it predates the group and the
// previous group had it. One ID that cannot be explained makes the whole group unknown.
func EvaluateUnresolvedStreak(history []store.ChainReviewRecord, threshold int) StreakResult {
	res := StreakResult{Threshold: threshold}
	var groups [][]store.ChainReviewRecord
	for _, r := range history {
		if n := len(groups); n > 0 && groups[n-1][0].Commit == r.Commit {
			groups[n-1] = append(groups[n-1], r)
			continue
		}
		groups = append(groups, []store.ChainReviewRecord{r})
	}
	var (
		prev     map[string]int // streaks of the previous group; nil when unknown
		seen     = map[string]bool{}
		reopened []string
		lastIDs  []string
	)
	for _, g := range groups {
		last := g[len(g)-1]
		current := map[string]int{}
		reopened = nil
		valid := len(last.FindingIDs) > 0
		for _, id := range last.FindingIDs {
			m := findingIDRe.FindStringSubmatch(id)
			if m == nil {
				valid = false
				break
			}
			k, _ := strconv.Atoi(m[1])
			n, inPrev := prev[id]
			switch {
			case slices.ContainsFunc(g, func(r store.ChainReviewRecord) bool { return r.Round == k }):
				current[id] = 0
			case k < g[0].Round && inPrev:
				current[id] = n + 1
			case k < g[0].Round && seen[id]:
				current[id] = 0
				reopened = append(reopened, id)
			default:
				valid = false
			}
		}
		if !valid {
			prev, lastIDs, reopened = nil, nil, nil
			continue
		}
		for id := range current {
			seen[id] = true
		}
		prev, lastIDs = current, last.FindingIDs
	}
	res.LastIDs = lastIDs
	if lastIDs == nil {
		return res
	}
	var matched []string
	for _, id := range lastIDs {
		res.Observed = max(res.Observed, prev[id])
		if prev[id] >= threshold {
			matched = append(matched, id)
		}
	}
	res.Match = len(matched) > 0
	res.evidence = store.ChainConvergenceEvidence{FindingIDs: matched, Reopened: reopened}
	if !res.Match {
		return res
	}
	last := history[len(history)-1]
	if len(last.Findings) == len(lastIDs) {
		for i, id := range lastIDs {
			if slices.Contains(matched, id) {
				res.evidence.Findings = append(res.evidence.Findings, store.ChainConvergenceFinding{ID: id, Text: last.Findings[i]})
			}
		}
	}
	for _, g := range groups[max(0, len(groups)-res.Observed-1):] {
		r := g[len(g)-1]
		res.evidence.Reviews = append(res.evidence.Reviews, store.ChainConvergenceReview{Seq: r.Seq, Round: r.Round, JobID: r.JobID, Commit: r.Commit})
	}
	return res
}

func (r StreakResult) check(mode string) store.ChainConvergenceCheck {
	c := store.ChainConvergenceCheck{Rule: store.ChainRuleUnresolvedStreak, Mode: mode, Result: store.ChainCheckClear,
		Observed: r.Observed, Threshold: r.Threshold, Evidence: r.evidence}
	switch {
	case r.LastIDs == nil:
		c.Result = store.ChainCheckUnavailable
	case r.Match:
		c.Result = store.ChainCheckMatch
	}
	return c
}

func (r StreakResult) detail() string {
	return fmt.Sprintf("%s: %s unresolved in %d consecutive re-reviews (threshold %d)",
		store.ChainRuleUnresolvedStreak, strings.Join(r.evidence.FindingIDs, ", "), r.Observed, r.Threshold)
}

// TreeCandidate is a reviewed commit a fixed tree is compared with.
type TreeCandidate struct {
	RunID  string
	Seq    int
	Commit string
	// Previous marks the review the fix answered.
	Previous bool
	// Tree is empty when GitHub did not return the commit.
	Tree string
}

// MatchTree returns the candidate whose tree equals tree, preferring the previous review
// (empty_change) over an older one (state_repeat), and the commits that could not be read.
func MatchTree(tree string, candidates []TreeCandidate) (match *TreeCandidate, kind string, missing []string) {
	for i := range candidates {
		c := &candidates[i]
		switch {
		case c.Tree == "":
			missing = append(missing, c.Commit)
		case c.Tree != tree:
		case c.Previous:
			match, kind = c, store.ChainTreeEmptyChange
		case kind != store.ChainTreeEmptyChange:
			match, kind = c, store.ChainTreeStateRepeat
		}
	}
	return match, kind, missing
}

func treeRepeatCheck(t *store.ChainFixTree, mode string) store.ChainConvergenceCheck {
	c := store.ChainConvergenceCheck{Rule: store.ChainRuleTreeRepeat, Mode: mode, Result: store.ChainCheckClear, Threshold: 1,
		Evidence: store.ChainConvergenceEvidence{HeadSHA: t.HeadSHA, TreeSHA: t.TreeSHA, Detail: t.Detail}}
	switch t.Result {
	case store.ChainTreeUnavailable:
		c.Result = store.ChainCheckUnavailable
	case store.ChainTreeRepeated:
		c.Result, c.Observed = store.ChainCheckMatch, 1
		confirmed := t.Confirmed
		c.Evidence.Confirmed = &confirmed
		c.Evidence.Kind = t.Kind
		c.Evidence.Match = &store.ChainConvergenceMatch{RunID: t.MatchedRunID, Seq: t.MatchedSeq, Commit: t.MatchedCommit}
	}
	return c
}

func treeRepeatDetail(round int, t *store.ChainFixTree) string {
	return fmt.Sprintf("%s: fix round %d head %s has the same tree as reviewed commit %s (%s)",
		store.ChainRuleTreeRepeat, round, t.HeadSHA, t.MatchedCommit, t.Kind)
}
