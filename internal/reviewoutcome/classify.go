// Package reviewoutcome compares review verdicts with what happened to the pull request
// afterwards (docs/29, Issue #111). It is pure: no database and no GitHub access.
//
// The human judgment is not observed. Every class is an estimate from the pull request's
// final state and the commits added after the reviewed one.
package reviewoutcome

// Pull request states. An empty state is read as StateUnobserved.
const (
	StateUnobserved = "unobserved"
	StateOpen       = "open"
	StateMerged     = "merged"
	StateClosed     = "closed"
)

// What was added to the pull request after the reviewed commit (change_after).
const (
	ChangeNone     = "none"
	ChangeSyncOnly = "sync_only"
	ChangeChanged  = "changed"
	ChangeUnknown  = "unknown"
)

// Review verdicts, as stored in chain_artifacts and decision_log.
const (
	VerdictOK      = "ok_to_merge"
	VerdictChanges = "changes_needed"
)

// Label is what one review is scored against. It depends only on the chain's own
// verdict and the pull request, never on Decision 1.
type Label string

const (
	LabelPassed    Label = "passed"
	LabelNotPassed Label = "not_passed"
	LabelExcluded  Label = "excluded"
)

// Class is the classification of one chain review verdict.
type Class string

const (
	ClassAgreeOK       Class = "agree_ok"
	ClassOKThenChanged Class = "ok_then_changed"
	ClassOKThenClosed  Class = "ok_then_closed"
	ClassOverruled     Class = "overruled"
	ClassAgreeRejected Class = "agree_rejected"
	ClassFixFollowed   Class = "fix_followed"
	ClassUndetermined  Class = "undetermined"
	ClassPending       Class = "pending"
)

// Commit is one commit of a pull request with up to two parents.
type Commit struct {
	OID     string
	Parents []string
}

// MaxCommits is the largest pull request whose commits are read completely.
const MaxCommits = 100

// ChangeAfter reports what commits holds beyond the history of reviewed. total is the
// pull request's commit count.
func ChangeAfter(commits []Commit, total int, reviewed string) string {
	if total > MaxCommits || total > len(commits) {
		return ChangeUnknown
	}
	set := make(map[string]Commit, len(commits))
	for _, c := range commits {
		set[c.OID] = c
	}
	if _, ok := set[reviewed]; !ok {
		return ChangeUnknown
	}
	seen := map[string]bool{}
	for queue := []string{reviewed}; len(queue) > 0; {
		oid := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		c, ok := set[oid]
		if !ok || seen[oid] {
			continue
		}
		seen[oid] = true
		queue = append(queue, c.Parents...)
	}
	result := ChangeNone
	for oid, c := range set {
		if seen[oid] {
			continue
		}
		// A merge whose second parent is outside the pull request brings in the base.
		if len(c.Parents) < 2 {
			return ChangeChanged
		}
		if _, inside := set[c.Parents[1]]; inside {
			return ChangeChanged
		}
		result = ChangeSyncOnly
	}
	return result
}

// Judge returns the label and class of a chain verdict on a pull request.
func Judge(state, verdict, change string) (Label, Class) {
	var label Label
	switch state {
	case StateClosed:
		label = LabelNotPassed
	case StateMerged:
		switch change {
		case ChangeNone, ChangeSyncOnly:
			label = LabelPassed
		case ChangeChanged:
			if verdict != VerdictOK {
				return LabelExcluded, ClassFixFollowed
			}
			label = LabelNotPassed
		default:
			return LabelExcluded, ClassUndetermined
		}
	default:
		return LabelExcluded, ClassPending
	}
	ok := verdict == VerdictOK
	switch {
	case label == LabelPassed && ok:
		return label, ClassAgreeOK
	case label == LabelPassed:
		return label, ClassOverruled
	case !ok:
		return label, ClassAgreeRejected
	case state == StateClosed:
		return label, ClassOKThenClosed
	default:
		return label, ClassOKThenChanged
	}
}
