package runtime

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/reviewoutcome"
	"github.com/ypsilonmeister/quota-fleet/internal/reviewoutcome/outcometest"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type outcomeTransport func(*http.Request) (*http.Response, error)

func (f outcomeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func outcomeResponse(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func outcomeFixture(t *testing.T) (*config.Config, *store.Store, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Chains.Publish = config.ChainPublishConfig{AppID: 1, InstallationID: 2, PrivateKeyFile: keyFile}
	cfg.Chains.Outcomes.Enabled = true
	st, path := openTestStore(t, "outcomes")
	return cfg, st, filepath.Join(path, "fleet.db")
}

func TestReviewOutcomeChecker(t *testing.T) {
	ctx := context.Background()
	cfg, st, path := outcomeFixture(t)
	db := outcometest.DB(t, path)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	impl, merge := strings.Repeat("a", 40), strings.Repeat("b", 40)
	outcometest.Seed(t, db, outcometest.Review{JobID: 1, PR: 7, Verdict: "ok_to_merge", ReviewedCommit: impl,
		CapturedAt: now.Add(-time.Hour), Agent: "codex"})

	var graphql func() (*http.Response, error)
	var tokenBody string
	requests := 0
	checker := NewReviewOutcomeChecker(cfg, st, func() time.Time { return now }, nil)
	checker.client.http = &http.Client{Transport: outcomeTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		raw, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			tokenBody = string(raw)
			return outcomeResponse(201, `{"token":"t"}`)
		}
		if strings.Contains(string(raw), "mutation") {
			t.Error("the checker must not write to GitHub")
		}
		return graphql()
	})}
	pr := func(repoID, state string) func() (*http.Response, error) {
		return func() (*http.Response, error) {
			decided := fmt.Sprintf(`"%s"`, now.Format(time.RFC3339))
			merged, closed := "null", "null"
			if state == "MERGED" {
				merged, closed = decided, decided
			} else if state == "CLOSED" {
				closed = decided
			}
			return outcomeResponse(200, fmt.Sprintf(`{"data":{"repository":{"id":%q,"pullRequest":{"number":7,"state":%q,
				"mergedAt":%s,"closedAt":%s,"headRefOid":%q,"commits":{"totalCount":2,"nodes":[
				{"commit":{"oid":%q,"parents":{"nodes":[{"oid":"m0"}]}}},
				{"commit":{"oid":%q,"parents":{"nodes":[{"oid":%q},{"oid":"m1"}]}}}]}}}}}`,
				repoID, state, merged, closed, merge, impl, merge, impl))
		}
	}
	sweep := func() *store.PROutcome {
		t.Helper()
		if err := checker.SweepOnce(ctx); err != nil {
			t.Fatal(err)
		}
		o, err := st.GetChainPROutcome(ctx, "run-1")
		if err != nil {
			t.Fatal(err)
		}
		return o
	}

	graphql = pr("R_1", "CLOSED")
	o := sweep()
	if o.State != reviewoutcome.StateClosed || o.NextCheckAt == nil || !o.NextCheckAt.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("closed = %+v", o)
	}
	var token struct{ Permissions map[string]string }
	if err := json.Unmarshal([]byte(tokenBody), &token); err != nil || len(token.Permissions) != 3 {
		t.Fatalf("token request = %s", tokenBody)
	}
	for name, level := range token.Permissions {
		if level != "read" {
			t.Errorf("permission %s = %s", name, level)
		}
	}

	// Every failure keeps the previous state and backs off 1h, 2h, ... up to 24h.
	failures := []struct {
		code  string
		reply func() (*http.Response, error)
	}{
		{"authentication_failed", func() (*http.Response, error) { return outcomeResponse(401, "") }},
		{"", func() (*http.Response, error) { return outcomeResponse(403, "") }},
		{"", func() (*http.Response, error) { return outcomeResponse(404, "") }},
		{"", func() (*http.Response, error) { return outcomeResponse(429, "") }},
		{"", func() (*http.Response, error) { return outcomeResponse(502, "") }},
		{"", func() (*http.Response, error) { return nil, context.DeadlineExceeded }},
		{"graphql_error", func() (*http.Response, error) { return outcomeResponse(200, `{"errors":[{}]}`) }},
		{"", func() (*http.Response, error) { return outcomeResponse(200, strings.Repeat(" ", 1<<20)) }},
		{"repo_mismatch", pr("R_other", "MERGED")},
	}
	for i, f := range failures {
		now = o.NextCheckAt.Add(time.Second)
		graphql = f.reply
		o = sweep()
		want := min(time.Hour<<i, 24*time.Hour)
		if o.State != reviewoutcome.StateClosed || o.Failures != i+1 || o.LastError == "" || !o.NextCheckAt.Equal(now.Add(want)) {
			t.Fatalf("failure %d = %+v", i, o)
		}
		if f.code == "graphql_error" || f.code == "repo_mismatch" {
			if o.LastError != f.code {
				t.Fatalf("code = %s, want %s", o.LastError, f.code)
			}
		}
	}

	// Reopened, then merged.
	now = o.NextCheckAt.Add(time.Second)
	graphql = pr("R_1", "OPEN")
	o = sweep()
	if o.State != reviewoutcome.StateOpen || o.Failures != 0 || !o.NextCheckAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("open = %+v", o)
	}
	now = o.NextCheckAt.Add(time.Second)
	graphql = pr("R_1", "MERGED")
	o = sweep()
	if o.State != reviewoutcome.StateMerged || o.NextCheckAt != nil || o.DecidedAt == nil {
		t.Fatalf("merged = %+v", o)
	}
	reviews, _, err := st.ReviewOutcomeInputs(ctx)
	if err != nil || reviews[0].ChangeAfter != reviewoutcome.ChangeSyncOnly {
		t.Fatalf("reviews = %+v %v", reviews, err)
	}
	before := requests
	now = now.Add(48 * time.Hour)
	sweep()
	if requests != before {
		t.Fatal("a merged pull request was read again")
	}

	// At most 20 pull requests are read in one sweep.
	for i := range 25 {
		outcometest.Seed(t, db, outcometest.Review{JobID: int64(100 + i), PR: 100 + i, Verdict: "ok_to_merge",
			ReviewedCommit: impl, CapturedAt: now, Agent: "codex"})
	}
	reads := 0
	graphql = func() (*http.Response, error) { reads++; return outcomeResponse(500, "") }
	if err := checker.SweepOnce(ctx); err != nil || reads != reviewOutcomeSweepLimit {
		t.Fatalf("reads = %d err = %v", reads, err)
	}

	// A stop request ends a hanging read and records no failure.
	stopCtx, cancel := context.WithCancel(ctx)
	graphql = func() (*http.Response, error) { cancel(); return nil, context.Canceled }
	if err := checker.Run(stopCtx); err != nil {
		t.Fatal(err)
	}
	var failed int
	if err := db.QueryRow(`SELECT count(*) FROM pr_outcomes WHERE failures > 0`).Scan(&failed); err != nil || failed != reviewOutcomeSweepLimit {
		t.Fatalf("failed rows = %d %v", failed, err)
	}
}

func TestReviewOutcomeCheckerDisabled(t *testing.T) {
	cfg, st, _ := outcomeFixture(t)
	cfg.Chains.Outcomes.Enabled = false
	if NewReviewOutcomeChecker(cfg, st, nil, nil) != nil {
		t.Fatal("a disabled checker must not exist")
	}
}
