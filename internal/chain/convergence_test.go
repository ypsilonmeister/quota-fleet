package chain

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func review(round int, commit string, ids ...string) store.ChainReviewRecord {
	return store.ChainReviewRecord{Seq: 2 * round, Round: round, Commit: commit, FindingIDs: ids}
}

func TestEvaluateUnresolvedStreak(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold int
		history   []store.ChainReviewRecord
		observed  int
		match     bool
		known     bool
	}{
		{"first review", 2, []store.ChainReviewRecord{review(1, "a", "r1-1")}, 0, false, true},
		{"one re-review", 2, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "b", "r1-1")}, 1, false, true},
		{"third review", 2, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "b", "r1-1"), review(3, "c", "r1-1", "r3-1")}, 2, true, true},
		{"threshold 3 not yet", 3, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "b", "r1-1"), review(3, "c", "r1-1")}, 2, false, true},
		{"threshold 3", 3, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "b", "r1-1"), review(3, "c", "r1-1"), review(4, "d", "r1-1")}, 3, true, true},
		{"new ID every time", 2, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "b", "r2-1"), review(3, "c", "r3-1")}, 0, false, true},
		{"unknown breaks", 2, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "b"), review(3, "c", "r1-1")}, 0, false, true},
		{"carried verdicts do not count", 2, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "a", "r1-1"), review(3, "a", "r1-1")}, 0, false, true},
		{"new ID of a group", 2, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "a", "r2-1"), review(3, "b", "r2-1")}, 1, false, true},
		{"reopened", 2, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "b", "r2-1"), review(3, "c", "r1-1")}, 0, false, true},
		{"future round", 2, []store.ChainReviewRecord{review(1, "a", "r3-1")}, 0, false, false},
		{"ID unseen in history poisons the review", 2, []store.ChainReviewRecord{review(1, "a", "r1-1"), review(2, "b", "r1-1", "r1-9"), review(3, "c", "r1-1", "r1-9")}, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateUnresolvedStreak(tc.history, tc.threshold)
			if got.Observed != tc.observed || got.Match != tc.match || (got.LastIDs != nil) != tc.known {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestFindingIDsAndTable(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	verdict := func(extra string) []byte {
		return []byte(`{"schema":"qf.review-verdict/2","run_id":"r","seq":2,"nonce":"n","repo":"o/r","pr":1,"verdict":"changes_needed","reviewed_commit":"` + commit + `"` + extra + `}`)
	}
	parse := func(extra string) store.ChainArtifact {
		return ParseGuardedPublishVerdict(verdict(extra), "r", 2, "n", "o/r", 1)
	}
	if a := parse(`,"finding_ids":["r1-1","r2-3"]`); a.Status != store.ChainArtifactCaptured || string(a.FindingIDs) != `["r1-1","r2-3"]` {
		t.Fatalf("%+v", a)
	}
	for _, bad := range []string{``, `,"finding_ids":null`, `,"finding_ids":[]`, `,"finding_ids":["r0-1"]`, `,"finding_ids":["r1-1","r1-1"]`, `,"finding_ids":"r1-1"`} {
		if a := parse(bad); a.Status != store.ChainArtifactCaptured || a.FindingIDs != nil {
			t.Fatalf("%s: %+v", bad, a)
		}
	}
	// Without a guard the key stays unknown.
	if a := ParsePublishArtifact(verdict(`,"finding_ids":["r1-1"]`), "r", 2, "n", "o/r", 1, false); a.Status != store.ChainArtifactInvalid {
		t.Fatalf("unguarded: %+v", a)
	}
	ids := json.RawMessage(`["r1-1","r2-1"]`)
	for body, want := range map[string]bool{
		"# R\n\n## Finding IDs\n- r2-1: b\n- r1-1: a\n\n## PR body sync\n- r9-9: x\n": true,
		"## Finding IDs\r\n- r1-1: a\r\n- r2-1: b\r\n":                                true,
		"- r1-1: a\n- r2-1: b\n":                                                      false,
		"## Finding IDs\n- r1-1: a\n":                                                 false,
		"## Finding IDs\n- r1-1: a\n- r2-1: b\n- r2-2: c\n":                           false,
		"## Finding IDs\n- r1-1: a\n- r2-1: b\n- r1-1: a\n":                           false,
		"## Finding IDs\n- r1-1: a\n- r2-1:  \n":                                      false,
	} {
		if got := FindingTableMatches(ids, ParseFindingTable([]byte(body))); got != want {
			t.Errorf("%q = %v", body, got)
		}
	}
}

func TestMatchTree(t *testing.T) {
	older := TreeCandidate{Commit: "a", Seq: 2, Tree: "t1"}
	prev := TreeCandidate{Commit: "b", Seq: 4, Tree: "t2", Previous: true}
	if m, kind, _ := MatchTree("t1", []TreeCandidate{older, prev}); m == nil || m.Commit != "a" || kind != store.ChainTreeStateRepeat {
		t.Fatalf("%+v %s", m, kind)
	}
	same := older
	same.Tree = "t2"
	if m, kind, _ := MatchTree("t2", []TreeCandidate{same, prev}); m == nil || m.Commit != "b" || kind != store.ChainTreeEmptyChange {
		t.Fatalf("%+v %s", m, kind)
	}
	if m, _, missing := MatchTree("t3", []TreeCandidate{older, {Commit: "c"}}); m != nil || !slices.Equal(missing, []string{"c"}) {
		t.Fatalf("%+v %v", m, missing)
	}
}

func TestConvergenceGuardDefinition(t *testing.T) {
	step := func(instructions string) map[string]any {
		return map[string]any{"title": "t", "agent": "codex", "instructions": instructions}
	}
	body := func(edit func(map[string]any)) []byte {
		m := map[string]any{
			"definition_version": 2, "request_id": "r", "title": "t", "publish_repo": "o/r",
			"stop_on_unchanged_fix": true, "workspace": map[string]any{"workdir": "/w"},
			"steps": map[string]any{
				"implement": step("{{publish_target.path}} {{publish_target.nonce}}"),
				"review":    step("{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"),
				"fix":       step("fix"),
				"publish":   map[string]any{"action": "gh_pr_ready"},
			},
		}
		edit(m)
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	guard := func(v any) func(map[string]any) {
		return func(m map[string]any) { m["convergence_guard"] = v }
	}
	plain, err := ParseDefinition(body(func(map[string]any) {}), 10)
	if err != nil {
		t.Fatal(err)
	}
	plainJSON, _, _ := plain.CanonicalJSON()
	if strings.Contains(plainJSON, "convergence_guard") {
		t.Fatal(plainJSON)
	}
	d, err := ParseDefinition(body(guard(map[string]any{"mode": "record"})), 10)
	if err != nil || d.ConvergenceGuard.UnresolvedStreak != 2 {
		t.Fatalf("%+v %v", d, err)
	}
	both, err := ParseDefinition(body(func(m map[string]any) {
		guard(map[string]any{"mode": "stop"})(m)
		m["change_guard"] = map[string]any{"max_files_changed": 3}
	}), 10)
	if err != nil || both.ConvergenceGuard == nil || both.ChangeGuard == nil {
		t.Fatalf("both guards: %+v %v", both, err)
	}
	managed, err := ParseDefinition(body(func(m map[string]any) {
		guard(map[string]any{"mode": "stop"})(m)
		m["workspace"] = map[string]any{"host": "h", "worktree_spec": map[string]any{"repo_path": "/r", "managed": true}}
		m["steps"].(map[string]any)["review"] = step("{{workspace.workdir}} {{workspace.branch}} {{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}} {{prev_review.finding_ids}}")
	}), 10)
	if err != nil || !managed.Managed() || managed.ConvergenceGuard == nil {
		t.Fatalf("managed worktree with a guard: %+v %v", managed, err)
	}
	withVars := func(m map[string]any) {
		m["steps"].(map[string]any)["review"] = step("{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}} {{prev_review.finding_ids}} {{prev_review.report_path}} {{prev_review.report_sha256}}")
	}
	if _, err := ParseDefinition(body(withVars), 10); err == nil {
		t.Fatal("finding variables without a guard")
	}
	for i, edit := range []func(map[string]any){
		guard(nil), guard(map[string]any{}), guard(map[string]any{"mode": "off"}),
		guard(map[string]any{"mode": "stop", "extra": 1}),
		guard(map[string]any{"mode": "stop", "unresolved_streak": nil}),
		guard(map[string]any{"mode": "stop", "unresolved_streak": 0}),
		guard(map[string]any{"mode": "stop", "unresolved_streak": 1}),
		guard(map[string]any{"mode": "stop", "unresolved_streak": 11}),
		func(m map[string]any) {
			m["convergence_guard"] = map[string]any{"mode": "stop"}
			delete(m, "stop_on_unchanged_fix")
		},
		func(m map[string]any) {
			m["convergence_guard"] = map[string]any{"mode": "stop"}
			m["definition_version"] = 1
			delete(m, "publish_repo")
			delete(m, "stop_on_unchanged_fix")
		},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			if _, err := ParseDefinition(body(edit), 10); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}
