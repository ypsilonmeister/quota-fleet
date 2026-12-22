package statecheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

func TestParsePreconditions(t *testing.T) {
	for _, bad := range []string{
		`null`, `[]`, `[{}]`, `[{"kind":"github_pr","repo":"o/r","pr":1}]`,
		`[{"kind":"github_pr","repo":"o/r","pr":1,"state":"OPEN","mergeable":"MERGEABLE"}]`,
		`[{"kind":"github_pr","repo":"o/r","pr":1,"state":"OPEN","head_sha_scope":"every_launch"}]`,
		`[{"kind":"workdir_repo","repo":"o/r","branch":"x"}]`,
		`[{"kind":"workdir_repo","repo":"o/r","repo":"o/r"}]`,
		`[{"kind":"github_branch","repo":"o/r","branch":"x","not_head_sha":{"from":"verdict.reviewed_commit"}}]`,
		`[{"kind":"github_branch","repo":"o/r","branch":"x","head_sha":{"from":"fix.head_sha"}}]`,
	} {
		if _, err := ParsePreconditions([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	p, err := ParsePreconditions([]byte(`[{"kind":"workdir_repo","repo":"O/R"},{"kind":"github_branch","repo":"o/r","branch":"x","head_sha":"0000000000000000000000000000000000000000","head_sha_scope":"first_launch"}]`))
	if err != nil || p[0].Repo != "o/r" || p[1].HeadSHAScope != ScopeFirstLaunch || !p.UsesGitHub() {
		t.Fatal(p, err)
	}
	if again, err := ParsePreconditions([]byte(p.Canonical())); err != nil || again.Canonical() != p.Canonical() {
		t.Fatal(err)
	}
}

func TestOriginRepo(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/O/R":                  "o/r",
		"https://x-access-token:s@github.com/o/r": "o/r",
		"git@github.com:o/r.git":                  "o/r",
		"ssh://git@ssh.github.com:443/o/r.git":    "o/r",
		"gh-alias:o/r.git":                        "",
		"/srv/repo":                               "",
		"https://example.com/o/r":                 "",
		"git://github.com/o/r":                    "",
		"":                                        "",
	} {
		got, ok := OriginRepo(in)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
}

// Every reason code has a fixed class. A new constant fails here until it is listed, so a
// transient failure cannot silently become a 15 minute permanent wait.
func TestReasonClasses(t *testing.T) {
	transient := map[string]bool{"target_unreadable": true, "network_error": true, "timeout": true, "rate_limited": true,
		"server_error": true, "mergeable_unknown": true, "workdir_unreadable": true, "pass_expired": true, "check_interrupted": true}
	other := map[string]bool{
		"ok": true, "state_mismatch": true, "draft_mismatch": true, "head_sha_mismatch": true, "head_branch_mismatch": true,
		"head_repo_mismatch": true, "mergeable_mismatch": true, "not_head_sha_mismatch": true, "pr_missing": true,
		"ref_missing": true, "ref_not_commit": true, "workdir_repo_mismatch": true, "target_missing": true,
		"target_invalid": true, "auth_failed": true, "forbidden": true, "repo_id_mismatch": true, "repo_unconfirmed": true,
		"response_invalid": true, "grant_revoked": true, "retry_after_too_long": true, "attempts_exhausted": true,
		"attempt_incomplete": true, "not_run": true, "workdir_repo_unrecognized": true, "workdir_repo_unconfirmed": true,
	}
	file, err := parser.ParseFile(token.NewFileSet(), "evaluate.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ast.Inspect(file, func(node ast.Node) bool {
		spec, ok := node.(*ast.ValueSpec)
		if !ok {
			return true
		}
		if id, ok := spec.Type.(*ast.Ident); !ok || id.Name != "Reason" {
			return true
		}
		for _, v := range spec.Values {
			code, err := strconv.Unquote(v.(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			n++
			if transient[code] == other[code] {
				t.Errorf("%s is not in exactly one class", code)
			}
			if Reason(code).Retryable() != transient[code] {
				t.Errorf("%s: Retryable() = %v", code, Reason(code).Retryable())
			}
		}
		return true
	})
	if n != len(transient)+len(other) {
		t.Errorf("%d constants, %d listed", n, len(transient)+len(other))
	}
}
