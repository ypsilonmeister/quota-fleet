package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Key-shaped values are assembled at run time so that this repository stays publishable.
func scanKey(seed string) string { return "gh" + "p_" + seed + strings.Repeat("Ab3", 13) }

func scanPEM(body string) string {
	dash := strings.Repeat("-", 5)
	return dash + "BEGIN PRIVATE " + "KEY" + dash + "\n" + body + "\n" + dash + "END PRIVATE " + "KEY" + dash
}

func sha(n int) string { return fmt.Sprintf("%040x", n) }

// added is a file whose patch adds text.
func added(name, text string) scanFile {
	lines := strings.Split(text, "\n")
	return scanFile{Filename: name, Status: "added", SHA: sha(9999), Changes: len(lines),
		Patch: fmt.Sprintf("@@ -0,0 +1,%d @@\n+%s", len(lines), strings.Join(lines, "\n+"))}
}

type fakeCommit struct {
	sha, message string
	parents      []string
	files        []scanFile
}

// fakePR is the pull request the scan reads over REST.
type fakePR struct {
	head, base, title, body string
	files                   []scanFile
	changed                 int // overrides len(files)
	commits                 []fakeCommit
	total                   int // overrides len(commits)
	compare                 map[string][]scanFile
	blobs                   map[string]string
	draft                   bool
	// read may change the pull request before the n-th GraphQL query is answered.
	read func(n int, f *fakePR) string
	// rest may replace a REST response.
	rest func(path string) (int, string, bool)
	gets []string
	stub *githubPublishStub
}

type scanFixture struct {
	*chainEnv
	run *store.ChainRun
	pr  *fakePR
}

func newScanFixture(t *testing.T, change func(*fakePR)) *scanFixture {
	t.Helper()
	cfg := publishConfig(t)
	cfg.SecretScan.Mode = ""
	e := newChainEnv(t, "enforce")
	r := advancePublish(e, "scan")
	e.snap.set(true)
	pr := &fakePR{head: testCommit, base: sha(1), title: "title", body: "body", draft: true, compare: map[string][]scanFile{}, blobs: map[string]string{},
		files:   []scanFile{added("main.go", "package main")},
		commits: []fakeCommit{{sha: testCommit, message: "work", parents: []string{sha(1)}, files: []scanFile{added("main.go", "package main")}}}}
	if change != nil {
		change(pr)
	}
	f := &scanFixture{chainEnv: e, run: r, pr: pr}
	f.install(cfg)
	return f
}

func (f *scanFixture) install(cfg *config.Config) {
	p := f.pr
	p.stub = &githubPublishStub{
		Read: func(n int) string {
			if p.read != nil {
				if raw := p.read(n, p); raw != "" {
					return raw
				}
			}
			changed := len(p.files)
			if p.changed != 0 {
				changed = p.changed
			}
			raw, _ := json.Marshal(map[string]any{"data": map[string]any{"repository": map[string]any{"id": "repo-node",
				"pullRequest": map[string]any{"id": "pr-node", "number": 17, "state": "OPEN", "headRefOid": p.head,
					"isDraft": p.draft && p.stub.Mutations == 0, "body": p.body, "title": p.title, "baseRefOid": p.base, "changedFiles": changed}}}})
			return string(raw)
		},
		Mutate: func() (string, error) { return mutationSuccess, nil },
	}
	installGitHubStub(f.chainEnv, p.stub, cfg)
	post := f.drv.github.http.Transport
	f.drv.github.http.Transport = publishRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			return post.RoundTrip(r)
		}
		if r.URL.Host != "api.github.com" || r.Header.Get("Authorization") != "Bearer fake-private-token" {
			f.t.Fatalf("unexpected GET %s", r.URL)
		}
		status, body := p.serve(r)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
}

func (p *fakePR) serve(r *http.Request) (int, string) {
	path := strings.TrimPrefix(r.URL.Path, "/repos/owner/repo")
	p.gets = append(p.gets, path)
	if p.rest != nil {
		if status, body, ok := p.rest(path); ok {
			return status, body
		}
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	slice := func(files []scanFile) []scanFile {
		if page == 0 {
			return files
		}
		start := min((page-1)*scanPageSize, len(files))
		return append([]scanFile{}, files[start:min(start+scanPageSize, len(files))]...)
	}
	encode := func(v any) (int, string) {
		raw, _ := json.Marshal(v)
		return 200, string(raw)
	}
	switch {
	case path == "/pulls/17/files":
		return encode(slice(p.files))
	case strings.HasPrefix(path, "/compare/"):
		from, to, _ := strings.Cut(strings.TrimPrefix(path, "/compare/"), "...")
		if files, ok := p.compare[from+"..."+to]; ok {
			return encode(map[string]any{"files": files})
		}
		var commits []map[string]any
		for _, c := range p.commits {
			var parents []map[string]string
			for _, s := range c.parents {
				parents = append(parents, map[string]string{"sha": s})
			}
			commits = append(commits, map[string]any{"sha": c.sha, "commit": map[string]string{"message": c.message}, "parents": parents})
		}
		total := len(commits)
		if p.total != 0 {
			total = p.total
		}
		start := min((page-1)*scanPageSize, len(commits))
		return encode(map[string]any{"total_commits": total, "commits": commits[start:min(start+scanPageSize, len(commits))]})
	case strings.HasPrefix(path, "/commits/"):
		for _, c := range p.commits {
			if c.sha == strings.TrimPrefix(path, "/commits/") {
				return encode(map[string]any{"files": slice(c.files)})
			}
		}
	case strings.HasPrefix(path, "/git/blobs/"):
		if content, ok := p.blobs[strings.TrimPrefix(path, "/git/blobs/")]; ok {
			return encode(map[string]any{"content": base64.StdEncoding.EncodeToString([]byte(content)), "encoding": "base64", "size": len(content)})
		}
	}
	return 404, `{}`
}

type publishOutcome struct {
	status         store.ChainRunStatus
	reason, detail string
	mutations      int
	scan           *store.ChainSecretScan
	outcome        *store.ChainOutcomeDetail
}

func (f *scanFixture) publish() publishOutcome {
	f.t.Helper()
	if err := f.drv.publishOnce(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	snap := f.snapshot(f.run.ID)
	detail, err := f.st.GetChainOutcome(f.ctx, f.run.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return publishOutcome{snap.Run.Status, snap.Run.StopReason, snap.Publish.Detail, f.pr.stub.Mutations, detail.SecretScan, detail}
}

func expectStop(t *testing.T, got publishOutcome, reason, detail string) {
	t.Helper()
	if got.status != store.ChainRunStopped || got.reason != reason || !strings.HasPrefix(got.detail, detail) || got.mutations != 0 {
		t.Fatalf("got %s %s %q mutations=%d scan=%+v, want stop %s %q", got.status, got.reason, got.detail, got.mutations, got.scan, reason, detail)
	}
}

func expectReady(t *testing.T, got publishOutcome) {
	t.Helper()
	if got.status != store.ChainRunCompleted || got.mutations != 1 {
		t.Fatalf("got %s %s %q mutations=%d scan=%+v, want Ready", got.status, got.reason, got.detail, got.mutations, got.scan)
	}
}

func TestSecretScanStopsEverySource(t *testing.T) {
	value := scanKey("src")
	for name, change := range map[string]func(*fakePR){
		"diff":           func(p *fakePR) { p.files = []scanFile{added("a.go", value)} },
		"commit only":    func(p *fakePR) { p.commits[0].files = []scanFile{added("tmp", value)} },
		"commit message": func(p *fakePR) { p.commits[0].message = "use " + value },
		"file name":      func(p *fakePR) { p.files = []scanFile{added("keys/"+value, "x")} },
		"title":          func(p *fakePR) { p.title = value },
		"body":           func(p *fakePR) { p.body = "a\n" + value },
		"env file":       func(p *fakePR) { p.files = []scanFile{added("deploy/.env", "A=1")} },
		"no patch": func(p *fakePR) {
			p.files = []scanFile{{Filename: "bin", Status: "modified", SHA: sha(5)}}
			p.blobs[sha(5)] = "x\n" + value
		},
		"ready already": func(p *fakePR) { p.draft, p.body = false, value },
	} {
		t.Run(name, func(t *testing.T) {
			f := newScanFixture(t, change)
			got := f.publish()
			expectStop(t, got, "secret_detected", "blocked=")
			o := got.outcome
			if store.ChainOutcome(o.Run.Status, o.Run.StopReason) != "decision_required" || o.RoundLimit != nil ||
				o.Decision != "pending" || got.scan == nil || got.scan.BlockedTotal == 0 || len(got.scan.Findings) == 0 || got.scan.ResumeCommand == "" {
				t.Fatalf("outcome %+v scan %+v", o, got.scan)
			}
			// No output holds the value.
			notes, err := f.st.ListChainNotifications(f.ctx, f.run.ID)
			if err != nil || len(notes) != 1 {
				t.Fatal(notes, err)
			}
			message := chainNotificationMessage(notes[0])
			raw, _ := json.Marshal(o)
			if !strings.Contains(message, "判断待ち") || !strings.Contains(message, got.scan.Findings[0].Fingerprint) ||
				strings.Contains(message+notes[0].PayloadJSON+string(raw), value) {
				t.Fatalf("message %s", message)
			}
			// The stop is resumable from review.
			src, err := f.st.LoadChainResumeSource(f.ctx, f.run.ID)
			if err != nil {
				t.Fatal(err)
			}
			def, err := chain.DecodeStored(src.Run.DefinitionJSON)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := chain.PlanResumeCheckpoint(src, def, chain.ResumeRequest{})
			if err != nil || plan.EntryStep != store.ChainStepReview {
				t.Fatalf("resume plan %+v %v", plan, err)
			}
		})
	}
}

func TestSecretScanCleanOffAndDryRun(t *testing.T) {
	f := newScanFixture(t, nil)
	got := f.publish()
	expectReady(t, got)
	if got.scan == nil || got.scan.Result != store.SecretScanClean || f.pr.stub.Queries != 3 {
		t.Fatalf("scan %+v queries %d", got.scan, f.pr.stub.Queries)
	}
	for _, mode := range []string{config.SecretScanOff, config.SecretScanDryRun} {
		f := newScanFixture(t, func(p *fakePR) { p.body = scanKey("dry") })
		f.drv.config.SecretScan.Mode = mode
		got := f.publish()
		f.drv.config.SecretScan.Mode = ""
		expectReady(t, got)
		if mode == config.SecretScanOff && (len(f.pr.gets) != 0 || got.scan != nil) {
			t.Fatalf("off: %v %+v", f.pr.gets, got.scan)
		}
		if mode == config.SecretScanDryRun && (got.scan == nil || got.scan.BlockedTotal != 1 || f.pr.stub.Queries != 2) {
			t.Fatalf("dry_run: %+v %d", got.scan, f.pr.stub.Queries)
		}
	}
	// dry_run does not stop when GitHub cannot be read.
	f = newScanFixture(t, func(p *fakePR) { p.rest = func(string) (int, string, bool) { return 403, "{}", true } })
	f.drv.config.SecretScan.Mode = config.SecretScanDryRun
	got = f.publish()
	expectReady(t, got)
	if got.scan == nil || got.scan.Result != store.SecretScanUnavailable {
		t.Fatalf("%+v", got.scan)
	}
}

func (f *scanFixture) allow(rule, fingerprint string) {
	f.t.Helper()
	if _, err := f.st.AllowSecret(f.ctx, store.SecretAllowance{Fingerprint: fingerprint, Rule: rule, Reason: "test"}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *scanFixture) fingerprint(rule, value string) string {
	f.t.Helper()
	s, err := f.st.NewSecretScanner(f.ctx, secretscan.Options{})
	if err != nil {
		f.t.Fatal(err)
	}
	return s.Fingerprint(rule, value)
}

func TestSecretScanAllowedMatchesDoNotHideOthers(t *testing.T) {
	allowedKey, other := scanKey("ok"), scanKey("no")
	f := newScanFixture(t, func(p *fakePR) {
		p.files = []scanFile{added("a", strings.Repeat(allowedKey+"\n", 100)+other)}
	})
	f.allow("github-token", f.fingerprint("github-token", allowedKey))
	got := f.publish()
	expectStop(t, got, "secret_detected", "blocked=1 rules=github-token")
	if got.scan.BlockedTotal != 1 || got.scan.AllowedTotal < 100 || len(got.scan.Findings) != 1 || got.scan.Findings[0].Line != 101 {
		t.Fatalf("%+v", got.scan)
	}
	f = newScanFixture(t, func(p *fakePR) { p.files = []scanFile{added("a", "GITHUB_TOKEN="+allowedKey)} })
	f.allow("github-token", f.fingerprint("github-token", allowedKey))
	expectStop(t, f.publish(), "secret_detected", "blocked=1 rules=secret-assignment")
}

// mergeHistory is a merge commit whose value is removed by the next commit, so only the
// merge holds it.
func mergeHistory(p *fakePR, first []scanFile, others ...[]scanFile) {
	merge := fakeCommit{sha: sha(100), message: "merge", parents: []string{sha(10)}, files: first}
	for i, files := range others {
		parent := sha(20 + i)
		merge.parents = append(merge.parents, parent)
		p.compare[parent+"..."+merge.sha] = files
	}
	p.commits = []fakeCommit{merge, {sha: testCommit, message: "cleanup", parents: []string{merge.sha}, files: []scanFile{}}}
}

func TestSecretScanMergeCommits(t *testing.T) {
	added101 := scanKey("fix")
	var imported []string
	for i := range 100 {
		imported = append(imported, scanKey(fmt.Sprintf("base%03d", i)))
	}
	base := added("base.txt", strings.Join(imported, "\n"))

	t.Run("conflict resolution", func(t *testing.T) {
		f := newScanFixture(t, func(p *fakePR) {
			mergeHistory(p, []scanFile{added("x", added101)}, []scanFile{added("x", added101)})
		})
		expectStop(t, f.publish(), "secret_detected", "blocked=1")
	})
	t.Run("base only", func(t *testing.T) {
		f := newScanFixture(t, func(p *fakePR) { mergeHistory(p, []scanFile{base}, []scanFile{added("mine", "x")}) })
		expectReady(t, f.publish())
	})
	t.Run("101st", func(t *testing.T) {
		f := newScanFixture(t, func(p *fakePR) {
			mergeHistory(p, []scanFile{base, added("x", added101)}, []scanFile{added("x", added101)})
		})
		got := f.publish()
		expectStop(t, got, "secret_detected", "blocked=1")
		if got.scan.BlockedTotal != 1 || len(got.scan.Findings) != 1 || got.scan.Findings[0].Name != "x" {
			t.Fatalf("%+v", got.scan)
		}
	})
	t.Run("octopus", func(t *testing.T) {
		f := newScanFixture(t, func(p *fakePR) {
			mergeHistory(p, []scanFile{added("x", added101)}, []scanFile{added("x", added101)}, []scanFile{added("y", "clean")})
		})
		expectReady(t, f.publish())
	})
	t.Run("300 files", func(t *testing.T) {
		f := newScanFixture(t, func(p *fakePR) {
			var many []scanFile
			for i := range scanMaxCompareFiles {
				many = append(many, added(fmt.Sprintf("f%d", i), "x"))
			}
			mergeHistory(p, []scanFile{added("x", added101)}, many)
		})
		expectStop(t, f.publish(), "secret_scan_incomplete", "merge_diff")
	})
	t.Run("private key with one side allowed", func(t *testing.T) {
		f := newScanFixture(t, func(p *fakePR) {
			mergeHistory(p, []scanFile{added("k", scanPEM("MERGED"))}, []scanFile{added("k", scanPEM("PARTIAL"))})
		})
		f.allow("private-key", f.fingerprint("private-key", strings.ReplaceAll(scanPEM("PARTIAL"), "\r", "")))
		expectStop(t, f.publish(), "secret_detected", "blocked=1 rules=private-key")
	})
	t.Run("too many findings", func(t *testing.T) {
		f := newScanFixture(t, func(p *fakePR) { mergeHistory(p, []scanFile{base}, []scanFile{base}) })
		f.drv.scanMergeLimit = 10
		expectStop(t, f.publish(), "secret_scan_incomplete", "merge_findings")
	})
}

func TestSecretScanIncompleteAndAllowance(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fakePR)
		kind   string
	}{
		"commit limit":   {func(p *fakePR) { p.total = scanMaxCommits + 1 }, "commit_limit"},
		"file limit":     {func(p *fakePR) { p.changed = scanMaxFiles + 1 }, "file_limit"},
		"count mismatch": {func(p *fakePR) { p.changed = 2 }, "count_mismatch"},
		"invalid":        {func(p *fakePR) { p.files[0].Patch = "junk" }, "invalid_response"},
		"blob size": {func(p *fakePR) {
			p.files = []scanFile{{Filename: "big", Status: "added", SHA: sha(5)}}
			p.blobs[sha(5)] = strings.Repeat("a", scanMaxBlob+1)
		}, "blob_size"},
		"total size": {func(p *fakePR) {
			p.rest = func(path string) (int, string, bool) {
				return 200, strings.Repeat(" ", scanMaxTotal+1), path == "/pulls/17/files"
			}
		}, "total_size"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScanFixture(t, tc.change)
			got := f.publish()
			expectStop(t, got, "secret_scan_incomplete", tc.kind)
			if len(got.scan.Incomplete) == 0 || got.scan.Incomplete[0].Fingerprint == "" {
				t.Fatalf("%+v", got.scan)
			}
		})
	}
	// An allowance covers one compared range and one kind.
	limit := func(base string) func(*fakePR) {
		return func(p *fakePR) { p.total, p.base = scanMaxCommits+1, base }
	}
	first := newScanFixture(t, limit(sha(1)))
	gap := first.publish().scan.Incomplete[0]
	s, err := first.st.NewSecretScanner(first.ctx, secretscan.Options{})
	if err != nil {
		t.Fatal(err)
	}
	claim := &store.ChainPublishClaim{}
	claim.RepoID, claim.PR, claim.ExpectedSHA = "repo-node", 17, testCommit
	none := func(string, string) bool { return false }
	of := func(base, kind string) string { return scanGaps(s, none, claim, base, []string{kind})[0].Fingerprint }
	if of(sha(1), "commit_limit") != gap.Fingerprint || of(sha(2), "commit_limit") == gap.Fingerprint || of(sha(1), "file_limit") == gap.Fingerprint {
		t.Fatal("gap fingerprint is not bound to the range and kind")
	}
	// The fingerprint key is per database, so allow within the fixture under test.
	allowFirst := func(f *scanFixture, base string) {
		s, err := f.st.NewSecretScanner(f.ctx, secretscan.Options{})
		if err != nil {
			t.Fatal(err)
		}
		f.allow("scan-incomplete", scanGaps(s, none, claim, base, []string{"commit_limit"})[0].Fingerprint)
	}
	same := newScanFixture(t, limit(sha(1)))
	allowFirst(same, sha(1))
	expectReady(t, same.publish())
	moved := newScanFixture(t, limit(sha(2)))
	allowFirst(moved, sha(1))
	expectStop(t, moved.publish(), "secret_scan_incomplete", "commit_limit")
	during := newScanFixture(t, func(p *fakePR) {
		limit(sha(1))(p)
		p.read = func(n int, p *fakePR) string {
			if n > 1 {
				p.base = sha(2)
			}
			return ""
		}
	})
	allowFirst(during, sha(1))
	expectStop(t, during.publish(), "secret_scan_incomplete", "commit_limit")
	two := newScanFixture(t, func(p *fakePR) { limit(sha(1))(p); p.changed = 2 })
	allowFirst(two, sha(1))
	expectStop(t, two.publish(), "secret_scan_incomplete", "count_mismatch")
	found := newScanFixture(t, func(p *fakePR) { limit(sha(1))(p); p.body = scanKey("gap") })
	allowFirst(found, sha(1))
	expectStop(t, found.publish(), "secret_detected", "blocked=1")
}

func TestSecretScanUnavailableAndChanges(t *testing.T) {
	fail := func(status int) func(*fakePR) {
		return func(p *fakePR) { p.rest = func(string) (int, string, bool) { return status, "{}", true } }
	}
	later := func(change func(*fakePR)) func(*fakePR) {
		return func(p *fakePR) {
			p.read = func(n int, p *fakePR) string {
				if n == 2 {
					change(p)
				}
				return ""
			}
		}
	}
	for name, tc := range map[string]struct {
		change         func(*fakePR)
		reason, detail string
	}{
		"429": {fail(429), "publish_precondition_failed", "secret_scan_unavailable"},
		"502": {fail(502), "publish_precondition_failed", "secret_scan_unavailable"},
		"page": {func(p *fakePR) {
			for i := range scanPageSize {
				p.files = append(p.files, added(fmt.Sprintf("f%d", i), "x"))
			}
			p.rest = func() func(string) (int, string, bool) {
				n := 0
				return func(path string) (int, string, bool) {
					if path == "/pulls/17/files" {
						n++
					}
					return 500, "{}", path == "/pulls/17/files" && n > 1
				}
			}()
		}, "publish_precondition_failed", "secret_scan_unavailable"},
		"body key added": {later(func(p *fakePR) { p.body = scanKey("late") }), "secret_detected", "blocked=1"},
		"base moves twice": {func(p *fakePR) {
			p.read = func(n int, p *fakePR) string { p.base = sha(n); return "" }
		}, "publish_precondition_failed", "secret_scan_unavailable"},
		"second read fails": {func(p *fakePR) {
			p.read = func(n int, _ *fakePR) string {
				if n > 1 {
					return missingPullRequest
				}
				return ""
			}
		}, "publish_precondition_failed", "target_unavailable"},
		"head moves": {func(p *fakePR) {
			p.read = func(n int, _ *fakePR) string {
				if n > 1 {
					return publishObservation("repo-node", sha(3), true)
				}
				return ""
			}
		}, "publish_precondition_failed", "target_mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScanFixture(t, tc.change)
			expectStop(t, f.publish(), tc.reason, tc.detail)
		})
	}
	t.Run("base moves once", func(t *testing.T) {
		f := newScanFixture(t, later(func(p *fakePR) {
			p.base, p.files = sha(2), []scanFile{added("new", scanKey("moved"))}
		}))
		expectStop(t, f.publish(), "secret_detected", "blocked=1")
		f = newScanFixture(t, later(func(p *fakePR) { p.base = sha(2) }))
		got := f.publish()
		expectReady(t, got)
		if got.scan.BaseSHA != sha(2) {
			t.Fatal(got.scan.BaseSHA)
		}
	})
	t.Run("turns ready", func(t *testing.T) {
		f := newScanFixture(t, later(func(p *fakePR) { p.draft = false }))
		got := f.publish()
		if got.status != store.ChainRunCompleted || got.detail != "already_ready" || got.mutations != 0 {
			t.Fatalf("%+v", got)
		}
	})
}

func TestSecretScanDeadline(t *testing.T) {
	for name, lead := range map[string]time.Duration{
		// Less than scanMinTime of the lease is left for the scan: nothing is requested.
		"lease nearly used": 56 * time.Second,
		// The reads outlive the remaining time.
		"reads time out": 0,
	} {
		t.Run(name, func(t *testing.T) {
			f := newScanFixture(t, nil)
			if lead > 0 {
				f.drv.scanNow = func() time.Time { return time.Now().Add(lead) }
			} else {
				// 90s lease - 30s reserve - 54.9s leaves about 5.1s.
				f.drv.scanNow = func() time.Time { return time.Now().Add(54800 * time.Millisecond) }
				f.pr.rest = func(string) (int, string, bool) {
					time.Sleep(5500 * time.Millisecond)
					return 0, "", false
				}
			}
			expectStop(t, f.publish(), "publish_precondition_failed", "secret_scan_unavailable")
			if lead > 0 && len(f.pr.gets) != 0 {
				t.Fatalf("requests: %v", f.pr.gets)
			}
			if p, err := f.st.ClaimChainPublish(f.ctx, "again"); err != nil || p != nil {
				t.Fatalf("claimed again: %+v %v", p, err)
			}
		})
	}
}

func TestSecretScanDeduplicates(t *testing.T) {
	value := scanKey("dup")
	f := newScanFixture(t, func(p *fakePR) {
		p.files = []scanFile{added("a", value)}
		p.commits[0].files = slices.Clone(p.files)
	})
	got := f.publish()
	if got.scan.BlockedTotal != 1 {
		t.Fatalf("%+v", got.scan)
	}
}

// stopped → allowed → resumed from review → Ready, and a marker removed during the scan.
func TestSecretScanResumeToReadyAndMarker(t *testing.T) {
	e := newResumeEnv(t, "off")
	d := e.definition("secret-resume", 3, "codex")
	d.Version, d.PublishRepo, d.ReuseVerdictOnSameHead = 2, publishRepo, true
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready", RequireBodyHead: true}
	src := e.createDefinedRun(d)
	capturePublishTarget(e.chainEnv, src, 17)
	e.sweep()
	capturePublishReviewAt(e.chainEnv, src, 17, "ok_to_merge", e.head)
	e.sweep()

	cfg := publishConfig(t)
	cfg.SecretScan.Mode = ""
	value := scanKey("flow")
	marker := "<!-- qf-pr-body-head: " + e.head + " -->"
	pr := &fakePR{head: e.head, base: sha(1), body: marker, draft: true, compare: map[string][]scanFile{}, blobs: map[string]string{},
		files:   []scanFile{added("a", value)},
		commits: []fakeCommit{{sha: e.head, message: "work", parents: []string{sha(1)}, files: []scanFile{}}}}
	f := &scanFixture{chainEnv: e.chainEnv, run: src, pr: pr}
	f.install(cfg)
	first := f.publish()
	expectStop(t, first, "secret_detected", "blocked=1")
	finding := first.scan.Findings[0]
	f.allow(finding.Rule, finding.Fingerprint)

	f.run = e.run(e.mustResume(src.ID, "secret-resume-1", nil).Run.ID)
	if step := e.snapshot(f.run.ID).Step; step.Step != store.ChainStepReview {
		t.Fatalf("resumed at %s", step.Step)
	}
	capturePublishReviewAt(e.chainEnv, f.run, 17, "ok_to_merge", e.head)
	e.sweep()
	pr.read = func(n int, p *fakePR) string {
		if n%2 == 0 {
			p.body = "no marker"
		}
		return ""
	}
	pr.stub.Queries = 0
	stale := f.publish()
	expectStop(t, stale, "publish_precondition_failed", "pr_body_stale")

	pr.read, pr.body = nil, marker
	f.run = e.run(e.mustResume(f.run.ID, "secret-resume-2", nil).Run.ID)
	capturePublishReviewAt(e.chainEnv, f.run, 17, "ok_to_merge", e.head)
	e.sweep()
	expectReady(t, f.publish())
}

// A serve that stops during a scan leaves an expired lease; the next claim scans again and
// records one set of findings and one notification.
func TestSecretScanAfterExpiredLease(t *testing.T) {
	f := newScanFixture(t, func(p *fakePR) { p.body = scanKey("lease") })
	if p, err := f.st.ClaimChainPublish(f.ctx, "gone"); err != nil || p == nil {
		t.Fatal(p, err)
	}
	f.exec(`UPDATE chain_publish SET deadline=1`)
	expectStop(t, f.publish(), "secret_detected", "blocked=1")
	notes, err := f.st.ListChainNotifications(f.ctx, f.run.ID)
	var rows int
	if err2 := f.raw().QueryRow(`SELECT count(*) FROM chain_secret_findings`).Scan(&rows); err != nil || err2 != nil || rows != 1 || len(notes) != 1 {
		t.Fatal(rows, len(notes), err, err2)
	}
}

func TestWithholdDefinition(t *testing.T) {
	d := &ChainDriver{config: &config.Config{}}
	var err error
	if d.scanner, err = secretscan.New(secretscan.Options{Key: []byte(strings.Repeat("k", 32))}); err != nil {
		t.Fatal(err)
	}
	def := &chain.Definition{PublishRepo: "o/r"}
	if d.withholdDefinition(context.Background(), def) {
		t.Fatal("clean definition withheld")
	}
	def.PublishRepo = "gh" + "p_" + strings.Repeat("Ab3", 13)
	if !d.withholdDefinition(context.Background(), def) {
		t.Fatal("matching definition logged")
	}
}
