package reviewoutcome

import (
	"testing"
	"time"
)

func c(oid string, parents ...string) Commit { return Commit{OID: oid, Parents: parents} }

func TestChangeAfter(t *testing.T) {
	base := c("impl", "main0")
	for _, tc := range []struct {
		name    string
		commits []Commit
		total   int
		want    string
	}{
		{"nothing added", []Commit{c("a", "main0"), c("impl", "a")}, 2, ChangeNone},
		{"base merge only (PR #213)", []Commit{base, c("merge", "impl", "main1")}, 2, ChangeSyncOnly},
		{"two base merges", []Commit{base, c("m1", "impl", "main1"), c("m2", "m1", "main2")}, 3, ChangeSyncOnly},
		{"fix commit", []Commit{base, c("fix", "impl")}, 2, ChangeChanged},
		{"base merge and fix", []Commit{base, c("merge", "impl", "main1"), c("fix", "merge")}, 3, ChangeChanged},
		{"merge of another branch in the PR", []Commit{base, c("side", "main0"), c("merge", "impl", "side")}, 3, ChangeChanged},
		{"reviewed commit gone", []Commit{c("rebased", "main1")}, 1, ChangeUnknown},
		{"more than 100 commits", []Commit{base}, 101, ChangeUnknown},
		{"truncated read", []Commit{base}, 2, ChangeUnknown},
	} {
		if got := ChangeAfter(tc.commits, tc.total, "impl"); got != tc.want {
			t.Errorf("%s: ChangeAfter = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestJudge(t *testing.T) {
	for _, tc := range []struct {
		state, verdict, change string
		label                  Label
		class                  Class
	}{
		{StateMerged, VerdictOK, ChangeNone, LabelPassed, ClassAgreeOK},
		{StateMerged, VerdictOK, ChangeSyncOnly, LabelPassed, ClassAgreeOK},
		{StateMerged, VerdictOK, ChangeChanged, LabelNotPassed, ClassOKThenChanged},
		{StateClosed, VerdictOK, ChangeNone, LabelNotPassed, ClassOKThenClosed},
		{StateClosed, VerdictOK, ChangeUnknown, LabelNotPassed, ClassOKThenClosed},
		{StateMerged, VerdictChanges, ChangeNone, LabelPassed, ClassOverruled},
		{StateMerged, VerdictChanges, ChangeSyncOnly, LabelPassed, ClassOverruled},
		{StateClosed, VerdictChanges, ChangeChanged, LabelNotPassed, ClassAgreeRejected},
		{StateMerged, VerdictChanges, ChangeChanged, LabelExcluded, ClassFixFollowed},
		{StateMerged, VerdictOK, ChangeUnknown, LabelExcluded, ClassUndetermined},
		{StateMerged, VerdictChanges, ChangeUnknown, LabelExcluded, ClassUndetermined},
		{StateOpen, VerdictOK, ChangeNone, LabelExcluded, ClassPending},
	} {
		label, class := Judge(tc.state, tc.verdict, tc.change)
		if label != tc.label || class != tc.class {
			t.Errorf("Judge(%s, %s, %s) = %s, %s; want %s, %s", tc.state, tc.verdict, tc.change, label, class, tc.label, tc.class)
		}
	}
}

var (
	decided = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	from    = decided.Add(-24 * time.Hour)
	to      = decided.Add(24 * time.Hour)
)

func review(job int64, verdict, commit string, at time.Time, change string) Review {
	d := decided
	return Review{JobID: job, RepoID: "R", Repo: "o/r", PR: 1, Verdict: verdict, ReviewedCommit: commit,
		CapturedAt: at, Agent: "codex", Model: "gpt-5", State: StateMerged, DecidedAt: &d, ChangeAfter: change}
}

func TestAggregateSelection(t *testing.T) {
	before := decided.Add(-time.Hour)
	// The verdict at the decision replaces the older one; the one after it does not.
	got := Aggregate([]Review{
		review(1, VerdictOK, "a", before, ChangeNone),
		review(2, VerdictChanges, "a", decided, ChangeNone), // same instant counts
		review(3, VerdictOK, "a", decided.Add(500*time.Millisecond), ChangeNone),
		review(4, VerdictOK, "b", decided.Add(time.Hour), ChangeNone), // only after
	}, nil, from, to)
	if got.Totals.Counts != (Counts{Overruled: 1}) {
		t.Fatalf("counts = %+v", got.Totals.Counts)
	}
	// ok -> fix -> ok -> merged keeps the first ok as a disagreement.
	got = Aggregate([]Review{
		review(1, VerdictOK, "a", before, ChangeChanged),
		review(2, VerdictOK, "b", before, ChangeNone),
	}, nil, from, to)
	if got.Totals.Counts != (Counts{AgreeOK: 1, OKThenChanged: 1}) || len(got.Mismatches) != 1 {
		t.Fatalf("counts = %+v mismatches = %v", got.Totals.Counts, got.Mismatches)
	}
	// from is inclusive and to is not.
	one := []Review{review(1, VerdictOK, "a", before, ChangeNone)}
	if Aggregate(one, nil, decided, to).Totals.Evaluated != 1 || Aggregate(one, nil, from, decided).Totals.Evaluated != 0 {
		t.Fatal("period boundaries")
	}
}

func TestAggregateRatesPairingsAndLimits(t *testing.T) {
	empty := Aggregate(nil, nil, from, to)
	if empty.Totals.Agreement != nil || !empty.Totals.ReferenceOnly {
		t.Fatalf("empty totals = %+v", empty.Totals)
	}
	var reviews []Review
	for i := range 101 {
		r := review(int64(i+1), VerdictOK, "a", decided, ChangeChanged)
		r.PR = i + 1
		reviews = append(reviews, r)
	}
	got := Aggregate(reviews, nil, from, to)
	if len(got.Mismatches) != MaxMismatches || !got.MismatchesTruncated || got.Mismatches[0].JobID != 101 {
		t.Fatalf("mismatches = %d truncated = %v", len(got.Mismatches), got.MismatchesTruncated)
	}
	if !Aggregate(reviews[:14], nil, from, to).Totals.ReferenceOnly || Aggregate(reviews[:15], nil, from, to).Totals.ReferenceOnly {
		t.Fatal("reference_only must switch at 15")
	}

	prev := []string{"gpt-4", "claude-opus", "", "something"}
	reviews = nil
	for i, m := range prev {
		r := review(int64(i+1), VerdictOK, "a", decided, ChangeNone)
		r.PR, r.PrevModel = i+1, m
		reviews = append(reviews, r)
	}
	counts := map[string]int{}
	for _, p := range Aggregate(reviews, nil, from, to).ByPairing {
		counts[p.Pairing] = p.Evaluated
	}
	if counts[PairingSame] != 1 || counts[PairingCross] != 1 || counts[PairingUnknown] != 2 {
		t.Fatalf("pairings = %v", counts)
	}
}

func TestAggregateDecision1(t *testing.T) {
	before := decided.Add(-time.Hour)
	ok := review(1, VerdictOK, "a", before, ChangeChanged) // not_passed
	fix := review(2, VerdictChanges, "b", before, ChangeChanged)
	fix.PR = 2
	claude := review(3, VerdictOK, "c", before, ChangeNone) // passed
	claude.PR, claude.Agent, claude.Model = 3, "claude", "claude-opus"
	late := review(4, VerdictOK, "d", before, ChangeNone)
	late.PR = 4

	d := func(id, job int64, model, verdict string, score float64, at time.Time) Decision {
		return Decision{ID: id, ReviewJobID: job, Model: model, Verdict: verdict, Score: score, CreatedAt: at}
	}
	got := Aggregate([]Review{ok, fix, claude, late}, []Decision{
		d(1, 1, "A", VerdictOK, 0.3, before),
		d(2, 1, "A", VerdictOK, 0.4, before), // newest id before the decision
		d(3, 1, "A", VerdictOK, 0.9, decided.Add(time.Hour)),
		d(4, 1, "B", VerdictChanges, 0.5, before),
		d(5, 2, "A", VerdictOK, 1.0, before),
		d(6, 2, "B", VerdictChanges, 0.0, before),
		d(7, 3, "A", VerdictOK, 0.7, before),
		d(8, 4, "A", VerdictOK, 0.7, decided.Add(time.Hour)),
	}, from, to)
	if len(got.Decision1) != 2 {
		t.Fatalf("decision1 = %+v", got.Decision1)
	}
	a, b := got.Decision1[0], got.Decision1[1]
	if a.Counts != (DecisionCounts{OKPassed: 1, OKNotPassed: 1, Excluded: 1}) || a.AfterDecisionOnly != 1 {
		t.Fatalf("A = %+v after=%d", a.Counts, a.AfterDecisionOnly)
	}
	if a.Bands[4].NotPassed != 1 || a.Bands[9].Excluded != 1 || a.Bands[7].Passed != 1 {
		t.Fatalf("A bands = %+v", a.Bands)
	}
	if b.Counts != (DecisionCounts{ChangesNotPassed: 1, Excluded: 1}) || b.Bands[0].Excluded != 1 || b.Bands[5].NotPassed != 1 {
		t.Fatalf("B = %+v %+v", b.Counts, b.Bands)
	}
	if len(a.ByReviewer) != 2 || a.ByReviewer[0].Agent != "claude" || a.ByReviewer[0].Family != "claude" ||
		*a.ByReviewer[0].Agreement != 1 || *a.ByReviewer[1].Agreement != 0 ||
		a.ByReviewer[0].Evaluated+a.ByReviewer[1].Evaluated != a.Evaluated ||
		a.ByReviewer[0].Bands[7].Passed != 1 || a.ByReviewer[1].Bands[7].Passed != 0 {
		t.Fatalf("A by reviewer = %+v", a.ByReviewer)
	}
}

func TestPRURL(t *testing.T) {
	if got := prURL("o/r", 7); got != "https://github.com/o/r/pull/7" {
		t.Error(got)
	}
	for _, bad := range []string{"<img>", "o/r/x", "o", ""} {
		if prURL(bad, 7) != "" {
			t.Errorf("%q must not be linked", bad)
		}
	}
}

func TestBandEdges(t *testing.T) {
	for i, edge := range bandEdges[:10] {
		if got := bandIndex(edge); got != i {
			t.Errorf("bandIndex(%v) = %d, want %d", edge, got, i)
		}
	}
	if bandIndex(1.0) != 9 || bandIndex(0.29999999) != 2 {
		t.Error("edge handling")
	}
}
