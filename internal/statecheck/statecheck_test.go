package statecheck

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const (
	sha1 = "0123456789abcdef0123456789abcdef01234567"
	sha2 = "89abcdef0123456789abcdef0123456789abcdef"
)

func TestParseStrict(t *testing.T) {
	ok := `[{"kind":"github_pr","repo":"Owner/Repo","pr":32,"state":"OPEN","is_draft":false,"head_sha":"` + sha1 + `"}]`
	l, err := Parse([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if l[0].Repo != "owner/repo" || l[0].IsDraft == nil || *l[0].IsDraft {
		t.Fatalf("normalization: %+v", l[0])
	}
	again, err := Parse([]byte(l.Canonical()))
	if err != nil || again.Canonical() != l.Canonical() {
		t.Fatalf("canonical form does not round-trip: %v %s", err, l.Canonical())
	}
	pr := func(extra string) string {
		return `[{"kind":"github_pr","repo":"o/r","pr":1,"state":"OPEN"` + extra + `}]`
	}
	branch := func(b string) string {
		raw, _ := json.Marshal(b)
		return `[{"kind":"github_branch","repo":"o/r","branch":` + string(raw) + `}]`
	}
	one := strings.TrimSuffix(strings.TrimPrefix(pr(""), "["), "]")
	for name, raw := range map[string]string{
		"null": `null`, "empty": `[]`, "object": `{}`, "five": "[" + strings.Repeat(one+",", 4) + one + "]",
		"unknown kind": `[{"kind":"command","repo":"o/r"}]`, "unknown key": pr(`,"query":"x"`),
		"duplicate": pr(`,"state":"OPEN"`), "null bool": pr(`,"is_draft":null`), "string bool": pr(`,"is_draft":"false"`),
		"upper sha": pr(`,"head_sha":"` + strings.ToUpper(sha1) + `"`), "short sha": pr(`,"head_sha":"abc"`),
		"bad ref": pr(`,"head_sha":{"from":"implement.pr"}`), "ref extra": pr(`,"head_sha":{"from":"implement.head_sha","x":1}`),
		"pr zero":      `[{"kind":"github_pr","repo":"o/r","pr":0,"state":"OPEN"}]`,
		"pr big":       `[{"kind":"github_pr","repo":"o/r","pr":2147483648,"state":"OPEN"}]`,
		"pr string":    `[{"kind":"github_pr","repo":"o/r","pr":"1","state":"OPEN"}]`,
		"pr fraction":  `[{"kind":"github_pr","repo":"o/r","pr":1.5,"state":"OPEN"}]`,
		"no state":     `[{"kind":"github_pr","repo":"o/r","pr":1}]`,
		"url repo":     `[{"kind":"github_branch","repo":"https://github.com/o/r","branch":"x"}]`,
		"branch dots":  branch("a..b"),
		"branch space": branch("a b"), "branch lock": branch("a.lock"), "branch slash": branch("/a"), "branch at": branch("a@{1}"),
		"branch kind key": `[{"kind":"github_branch","repo":"o/r","branch":"x","state":"OPEN"}]`,
	} {
		if _, err := Parse([]byte(raw)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := RejectDuplicateKeys([]byte(`{"a":[{"x":1,"X":2}]}`)); err == nil {
		t.Error("nested case-folded duplicate accepted")
	}
}

func parseOne(t *testing.T, raw string) Check {
	t.Helper()
	l, err := Parse([]byte("[" + raw + "]"))
	if err != nil {
		t.Fatal(err)
	}
	return l[0]
}

func TestCompare(t *testing.T) {
	pr := parseOne(t, `{"kind":"github_pr","repo":"o/r","pr":32,"state":"OPEN","is_draft":false,"head_sha":"`+sha1+`","head_branch":"fix/x"}`)
	branch := parseOne(t, `{"kind":"github_branch","repo":"o/r","branch":"fix/x","head_sha":"`+sha1+`","not_head_sha":"`+sha2+`"}`)
	good := PullRequest{Number: 32, State: "OPEN", HeadSHA: sha1, HeadBranch: "fix/x", HeadRepoID: "R", Mergeable: "UNKNOWN"}
	ref := Ref{Name: "fix/x", Prefix: "refs/heads/", TargetType: "Commit", SHA: sha1}
	prObs := func(f func(*PullRequest)) Observation {
		p := good
		if f != nil {
			f(&p)
		}
		return Observation{RepoID: "R", PR: &p}
	}
	refObs := func(f func(*Ref)) Observation {
		r := ref
		if f != nil {
			f(&r)
		}
		return Observation{RepoID: "R", Ref: &r}
	}
	mergeable := pr
	mergeable.Mergeable = "MERGEABLE"
	for _, tc := range []struct {
		name   string
		check  Check
		obs    Observation
		result string
		reason Reason
	}{
		{"pr pass", pr, prObs(nil), ResultPass, ReasonOK},
		{"rag-share #32 still draft", pr, prObs(func(p *PullRequest) { p.IsDraft = true }), ResultMismatch, ReasonDraft},
		{"closed", pr, prObs(func(p *PullRequest) { p.State = "CLOSED" }), ResultMismatch, ReasonState},
		{"fork head", pr, prObs(func(p *PullRequest) { p.HeadRepoID = "F" }), ResultMismatch, ReasonHeadRepo},
		{"pr missing", pr, Observation{RepoID: "R", PRMissing: true, Partial: true}, ResultMismatch, ReasonPRMissing},
		{"yui no ref", branch, Observation{RepoID: "R", RefMissing: true}, ResultMismatch, ReasonRefMissing},
		{"#1145 base only", branch, refObs(func(r *Ref) { r.SHA = sha2 }), ResultMismatch, ReasonHeadSHA},
		{"tag short name", branch, refObs(func(r *Ref) { r.Prefix = "refs/tags/" }), ResultMismatch, ReasonRefMissing},
		{"tag target", branch, refObs(func(r *Ref) { r.TargetType = "Tag" }), ResultMismatch, ReasonRefType},
		{"ref pass", branch, refObs(nil), ResultPass, ReasonOK},
		{"partial never passes", branch, Observation{RepoID: "R", Ref: &ref, Partial: true}, ResultUnavailable, ReasonResponseInvalid},
		{"other repo id", pr, Observation{RepoID: "X", PRMissing: true}, ResultUnavailable, ReasonRepoID},
		{"mergeable unknown", mergeable, prObs(nil), ResultUnavailable, ReasonMergeableUnknown},
		{"other number", pr, prObs(func(p *PullRequest) { p.Number = 33 }), ResultUnavailable, ReasonResponseInvalid},
		{"failure", pr, Observation{Failure: ReasonServer}, ResultUnavailable, ReasonServer},
	} {
		got := Compare(1, tc.check, tc.obs, "R")
		if got.Result != tc.result || got.Reason != tc.reason {
			t.Errorf("%s: %s/%s, want %s/%s", tc.name, got.Result, got.Reason, tc.result, tc.reason)
		}
	}
	both := Compare(1, pr, prObs(func(p *PullRequest) { p.IsDraft, p.HeadSHA = true, sha2 }), "R")
	if len(both.Differences) != 2 {
		t.Errorf("differences: %v", both.Differences)
	}
	same := parseOne(t, `{"kind":"github_branch","repo":"o/r","branch":"fix/x","not_head_sha":"`+sha1+`"}`)
	if got := Compare(1, same, refObs(nil), "R"); got.Reason != ReasonSameHead {
		t.Errorf("not_head_sha: %s", got.Reason)
	}
	if v := Judge(nil); v.Reason == ReasonOK {
		t.Error("no results must not pass")
	}
	if v := Judge([]CheckResult{{Result: ResultUnavailable, Reason: ReasonServer}, {Result: ResultMismatch, Reason: ReasonDraft}}); !v.Mismatch {
		t.Error("a mismatch must win over a transient failure")
	}
}

func TestParseTarget(t *testing.T) {
	body := func(extra string) []byte {
		return []byte(`{"schema":"qf.state-target/1","run_id":"run","seq":1,"nonce":"n","pr":17,"head_sha":"` + sha1 + `"` + extra + `}`)
	}
	if got, err := ParseTarget(body(""), "run", 1, "n"); err != nil || got.PR != 17 || got.HeadSHA != sha1 {
		t.Fatalf("valid target: %+v %v", got, err)
	}
	for name, err := range map[string]error{
		"extra":  func() error { _, e := ParseTarget(body(`,"repo":"o/r"`), "run", 1, "n"); return e }(),
		"dup":    func() error { _, e := ParseTarget(body(`,"pr":18`), "run", 1, "n"); return e }(),
		"run":    func() error { _, e := ParseTarget(body(""), "other", 1, "n"); return e }(),
		"seq":    func() error { _, e := ParseTarget(body(""), "run", 2, "n"); return e }(),
		"nonce":  func() error { _, e := ParseTarget(body(""), "run", 1, "m"); return e }(),
		"large":  func() error { _, e := ParseTarget(body(strings.Repeat(" ", MaxTargetBytes)), "run", 1, "n"); return e }(),
		"absent": func() error { _, e := ParseTarget([]byte(`{}`), "run", 1, "n"); return e }(),
	} {
		if err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
