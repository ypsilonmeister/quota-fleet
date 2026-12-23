package reviewoutcome

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

const (
	// MinSamples is the number of evaluated reviews below which a rate is only a
	// reference (the same threshold as docs/18 §6-2).
	MinSamples = 15
	// MaxMismatches bounds the list of disagreements in a report.
	MaxMismatches = 100
	// Basis names what agreement is measured against.
	Basis = "pr_outcome_proxy"
)

// Pairing of the implementer's and the reviewer's model families (#61).
const (
	PairingSame    = "same"
	PairingCross   = "cross"
	PairingUnknown = "unknown"
)

// Review is one captured review verdict with its pull request.
type Review struct {
	JobID  int64
	RunID  string
	Round  int
	RepoID string
	Repo   string
	PR     int

	Verdict        string
	ReviewedCommit string
	CapturedAt     time.Time

	Agent string
	// Model is the launched model of the review job, or the requested one.
	Model string
	// PrevModel is the model of the implement/fix step right before the review.
	PrevModel string

	State       string
	HeadSHA     string
	DecidedAt   *time.Time
	ChangeAfter string
	Failures    int
}

// Decision is one Decision 1 record that names a review job.
type Decision struct {
	ID          int64
	ReviewJobID int64
	CreatedAt   time.Time
	Verdict     string
	Score       float64
	Model       string
}

// Counts holds the chain verdict classes of a group of reviews.
type Counts struct {
	AgreeOK       int `json:"agree_ok"`
	OKThenChanged int `json:"ok_then_changed"`
	OKThenClosed  int `json:"ok_then_closed"`
	Overruled     int `json:"overruled"`
	AgreeRejected int `json:"agree_rejected"`
	FixFollowed   int `json:"fix_followed"`
	Undetermined  int `json:"undetermined"`
}

// Rate is the part of a group's figures shared by chain and Decision 1 results.
type Rate struct {
	Evaluated int `json:"evaluated"`
	Agreed    int `json:"agreed"`
	// Agreement is null when nothing was evaluated.
	Agreement     *float64 `json:"agreement"`
	ReferenceOnly bool     `json:"reference_only"`
}

func rate(agreed, evaluated int) Rate {
	r := Rate{Evaluated: evaluated, Agreed: agreed, ReferenceOnly: evaluated < MinSamples}
	if evaluated > 0 {
		v := float64(agreed) / float64(evaluated)
		r.Agreement = &v
	}
	return r
}

// Group is the chain verdict result of a set of reviews.
type Group struct {
	Rate
	Counts Counts `json:"counts"`
}

// ReviewerGroup is Group for one agent and model family.
type ReviewerGroup struct {
	Agent  string `json:"agent"`
	Family string `json:"family"`
	Group
}

// PairingGroup is Group for one family pairing.
type PairingGroup struct {
	Pairing string `json:"pairing"`
	Group
}

// DecisionCounts holds Decision 1 verdicts against the outcome labels.
type DecisionCounts struct {
	OKPassed         int `json:"ok_passed"`
	OKNotPassed      int `json:"ok_not_passed"`
	ChangesPassed    int `json:"changes_passed"`
	ChangesNotPassed int `json:"changes_not_passed"`
	Excluded         int `json:"excluded"`
}

// Band is one score interval: From is included, To is not (except 1.0).
type Band struct {
	From      float64 `json:"from"`
	To        float64 `json:"to"`
	Passed    int     `json:"passed"`
	NotPassed int     `json:"not_passed"`
	Excluded  int     `json:"excluded"`
}

// DecisionStats is the result of one judge model on a set of reviews.
type DecisionStats struct {
	Rate
	Counts DecisionCounts `json:"counts"`
	// AfterDecisionOnly counts reviews judged only after the pull request was decided.
	AfterDecisionOnly int    `json:"after_decision_only"`
	Bands             []Band `json:"bands"`
}

// DecisionReviewer is DecisionStats for one reviewing agent and family.
type DecisionReviewer struct {
	Agent  string `json:"agent"`
	Family string `json:"family"`
	DecisionStats
}

// DecisionGroup is DecisionStats for one judge model.
type DecisionGroup struct {
	Model string `json:"model"`
	DecisionStats
	ByReviewer []DecisionReviewer `json:"by_reviewer"`
}

// Mismatch is one review whose verdict disagrees with the outcome.
type Mismatch struct {
	Repo string `json:"repo"`
	PR   int    `json:"pr"`
	// PRURL is omitted when Repo is not an owner/repo name.
	PRURL          string    `json:"pr_url,omitempty"`
	RunID          string    `json:"run_id"`
	JobID          int64     `json:"job_id"`
	Round          int       `json:"round"`
	Agent          string    `json:"agent"`
	Family         string    `json:"family"`
	Class          Class     `json:"class"`
	ReviewedCommit string    `json:"reviewed_commit"`
	HeadSHA        string    `json:"head_sha"`
	DecidedAt      time.Time `json:"decided_at"`
}

// Unsettled counts pull requests by their current state, regardless of the period.
type Unsettled struct {
	Open       int `json:"open"`
	Unobserved int `json:"unobserved"`
	Failing    int `json:"failing"`
}

// Report is the aggregate over the pull requests decided in a period.
type Report struct {
	Totals              Group           `json:"totals"`
	ByReviewer          []ReviewerGroup `json:"by_reviewer"`
	ByPairing           []PairingGroup  `json:"by_pairing"`
	Decision1           []DecisionGroup `json:"decision1"`
	Mismatches          []Mismatch      `json:"mismatches"`
	MismatchesTruncated bool            `json:"mismatches_truncated"`
	Unsettled           Unsettled       `json:"unsettled"`
}

type reviewer struct{ agent, family string }

type prKey struct {
	repoID string
	pr     int
}

func pairing(prevModel, model string) string {
	a, b := quota.ModelFamily(prevModel), quota.ModelFamily(model)
	switch {
	case a == quota.ModelFamilyUnknown || b == quota.ModelFamilyUnknown:
		return PairingUnknown
	case a == b:
		return PairingSame
	}
	return PairingCross
}

// evaluated returns the reviews that are scored (docs/29): captured no later than the
// decision, and only the latest one per pull request and reviewed commit. The cut at the
// decision comes first, so that a later re-review never replaces the earlier verdict.
func evaluated(reviews []Review) []Review {
	type key struct {
		pr     prKey
		commit string
		job    int64 // set only when the commit is unknown
	}
	latest := map[key]Review{}
	for _, r := range reviews {
		if (r.State != StateMerged && r.State != StateClosed) || r.DecidedAt == nil || r.CapturedAt.After(*r.DecidedAt) {
			continue
		}
		k := key{pr: prKey{r.RepoID, r.PR}, commit: r.ReviewedCommit}
		if r.ReviewedCommit == "" {
			k.job = r.JobID
		}
		if old, ok := latest[k]; !ok || r.CapturedAt.After(old.CapturedAt) ||
			(r.CapturedAt.Equal(old.CapturedAt) && r.JobID > old.JobID) {
			latest[k] = r
		}
	}
	out := make([]Review, 0, len(latest))
	for _, r := range latest {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Review) int { return cmp.Compare(a.JobID, b.JobID) })
	return out
}

type tally struct{ Counts }

func (t *tally) add(c Class) {
	switch c {
	case ClassAgreeOK:
		t.AgreeOK++
	case ClassOKThenChanged:
		t.OKThenChanged++
	case ClassOKThenClosed:
		t.OKThenClosed++
	case ClassOverruled:
		t.Overruled++
	case ClassAgreeRejected:
		t.AgreeRejected++
	case ClassFixFollowed:
		t.FixFollowed++
	case ClassUndetermined:
		t.Undetermined++
	}
}

func (t tally) group() Group {
	c := t.Counts
	agreed := c.AgreeOK + c.AgreeRejected
	return Group{Rate: rate(agreed, agreed+c.OKThenChanged+c.OKThenClosed+c.Overruled), Counts: c}
}

var bandEdges = [...]float64{0, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 1.0}

func bandIndex(score float64) int {
	// Compared with constants: score*10 would misplace values such as 0.3 by rounding.
	for i := len(bandEdges) - 2; i > 0; i-- {
		if score >= bandEdges[i] {
			return i
		}
	}
	return 0
}

type decisionTally struct {
	counts    DecisionCounts
	afterOnly int
	bands     [len(bandEdges) - 1]Band
}

func (t *decisionTally) add(d *Decision, label Label) {
	if d == nil {
		t.afterOnly++
		return
	}
	band := &t.bands[bandIndex(d.Score)]
	ok := d.Verdict == VerdictOK
	switch label {
	case LabelPassed:
		band.Passed++
		if ok {
			t.counts.OKPassed++
		} else {
			t.counts.ChangesPassed++
		}
	case LabelNotPassed:
		band.NotPassed++
		if ok {
			t.counts.OKNotPassed++
		} else {
			t.counts.ChangesNotPassed++
		}
	default:
		band.Excluded++
		t.counts.Excluded++
	}
}

func (t *decisionTally) stats() DecisionStats {
	c := t.counts
	agreed := c.OKPassed + c.ChangesNotPassed
	bands := make([]Band, len(t.bands))
	for i := range t.bands {
		bands[i] = t.bands[i]
		bands[i].From, bands[i].To = bandEdges[i], bandEdges[i+1]
	}
	return DecisionStats{Rate: rate(agreed, agreed+c.OKNotPassed+c.ChangesPassed), Counts: c,
		AfterDecisionOnly: t.afterOnly, Bands: bands}
}

type judgeTally struct {
	all        decisionTally
	byReviewer map[reviewer]*decisionTally
}

func sortedReviewers[V any](m map[reviewer]V) []reviewer {
	keys := make([]reviewer, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b reviewer) int {
		return cmp.Or(cmp.Compare(a.agent, b.agent), cmp.Compare(a.family, b.family))
	})
	return keys
}

var repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func prURL(repo string, pr int) string {
	if !repoName.MatchString(repo) {
		return ""
	}
	return "https://github.com/" + repo + "/pull/" + strconv.Itoa(pr)
}

// Aggregate builds the report over the pull requests decided in [from, to).
func Aggregate(reviews []Review, decisions []Decision, from, to time.Time) Report {
	report := Report{ByReviewer: []ReviewerGroup{}, ByPairing: []PairingGroup{},
		Decision1: []DecisionGroup{}, Mismatches: []Mismatch{}}

	states, failing := map[prKey]string{}, map[prKey]bool{}
	for _, r := range reviews {
		k := prKey{r.RepoID, r.PR}
		states[k] = r.State
		if r.Failures > 0 {
			failing[k] = true
		}
	}
	for _, state := range states {
		switch state {
		case StateOpen:
			report.Unsettled.Open++
		case StateUnobserved, "":
			report.Unsettled.Unobserved++
		}
	}
	report.Unsettled.Failing = len(failing)

	byJob := map[int64][]Decision{}
	for _, d := range decisions {
		byJob[d.ReviewJobID] = append(byJob[d.ReviewJobID], d)
	}

	var totals tally
	reviewers := map[reviewer]*tally{}
	pairings := map[string]*tally{}
	judges := map[string]*judgeTally{}
	for _, r := range evaluated(reviews) {
		if r.DecidedAt.Before(from) || !r.DecidedAt.Before(to) {
			continue
		}
		who := reviewer{r.Agent, quota.ModelFamily(r.Model)}
		label, class := Judge(r.State, r.Verdict, r.ChangeAfter)
		totals.add(class)
		if reviewers[who] == nil {
			reviewers[who] = &tally{}
		}
		reviewers[who].add(class)
		pair := pairing(r.PrevModel, r.Model)
		if pairings[pair] == nil {
			pairings[pair] = &tally{}
		}
		pairings[pair].add(class)
		switch class {
		case ClassOKThenChanged, ClassOKThenClosed, ClassOverruled:
			report.Mismatches = append(report.Mismatches, Mismatch{Repo: r.Repo, PR: r.PR, PRURL: prURL(r.Repo, r.PR), RunID: r.RunID,
				JobID: r.JobID, Round: r.Round, Agent: who.agent, Family: who.family, Class: class,
				ReviewedCommit: r.ReviewedCommit, HeadSHA: r.HeadSHA, DecidedAt: *r.DecidedAt})
		}

		// Per judge model: the newest record made no later than the decision.
		chosen := map[string]*Decision{}
		for i := range byJob[r.JobID] {
			d := &byJob[r.JobID][i]
			best, seen := chosen[d.Model]
			if d.CreatedAt.After(*r.DecidedAt) {
				if !seen {
					chosen[d.Model] = nil
				}
				continue
			}
			if best == nil || d.ID > best.ID {
				chosen[d.Model] = d
			}
		}
		for model, d := range chosen {
			j := judges[model]
			if j == nil {
				j = &judgeTally{byReviewer: map[reviewer]*decisionTally{}}
				judges[model] = j
			}
			if j.byReviewer[who] == nil {
				j.byReviewer[who] = &decisionTally{}
			}
			j.all.add(d, label)
			j.byReviewer[who].add(d, label)
		}
	}

	report.Totals = totals.group()
	for _, who := range sortedReviewers(reviewers) {
		report.ByReviewer = append(report.ByReviewer, ReviewerGroup{who.agent, who.family, reviewers[who].group()})
	}
	for _, pair := range []string{PairingSame, PairingCross, PairingUnknown} {
		if t := pairings[pair]; t != nil {
			report.ByPairing = append(report.ByPairing, PairingGroup{pair, t.group()})
		}
	}
	models := make([]string, 0, len(judges))
	for model := range judges {
		models = append(models, model)
	}
	slices.Sort(models)
	for _, model := range models {
		j := judges[model]
		group := DecisionGroup{Model: model, DecisionStats: j.all.stats()}
		for _, who := range sortedReviewers(j.byReviewer) {
			group.ByReviewer = append(group.ByReviewer, DecisionReviewer{who.agent, who.family, j.byReviewer[who].stats()})
		}
		report.Decision1 = append(report.Decision1, group)
	}

	slices.SortFunc(report.Mismatches, func(a, b Mismatch) int {
		return cmp.Or(b.DecidedAt.Compare(a.DecidedAt), cmp.Compare(b.JobID, a.JobID))
	})
	if len(report.Mismatches) > MaxMismatches {
		report.Mismatches, report.MismatchesTruncated = report.Mismatches[:MaxMismatches], true
	}
	return report
}
