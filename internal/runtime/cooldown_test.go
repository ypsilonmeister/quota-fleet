package runtime

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestShepherdCooldownDetection(t *testing.T) {
	for _, tc := range []struct {
		name, agent, stderr, report       string
		exit                              int
		unknown, evaluatorFails, cooldown bool
	}{
		{name: "done", agent: "claude", report: "API Error: 429"},
		{name: "exit zero evaluator failure", agent: "codex", stderr: "usage_limit_reached", evaluatorFails: true},
		{name: "downstream", agent: "codex", exit: 1, stderr: "gh: HTTP 429: Too Many Requests (https://api.github.com/graphql)"},
		{name: "test fail", agent: "agy", exit: 1, report: "--- FAIL: expected 429 Too Many Requests"},
		{name: "bare number", agent: "agy", exit: 1, report: "429"},
		{name: "old signature", agent: "codex", exit: 1, stderr: "usage_limit_reached\n" + strings.Repeat("normal output\n", 30)},
		{name: "claude combined tail", agent: "claude", exit: 1, report: "API Error: 429", cooldown: true},
		{name: "codex stderr", agent: "codex", exit: 1, stderr: "usage_limit_reached", report: "other output", cooldown: true},
		{name: "agy", agent: "agy", exit: 1, stderr: "RESOURCE_EXHAUSTED", cooldown: true},
		{name: "claude JSON", agent: "claude", exit: 1, stderr: "{\n  \"type\": \"rate_limit_error\"\n}\n", cooldown: true},
		{name: "codex JSON", agent: "codex", exit: 1, stderr: "{\n  \"code\": \"rate_limit_exceeded\"\n}\n", cooldown: true},
		{name: "agy JSON", agent: "agy", exit: 1, stderr: "{\n  \"status\": \"RESOURCE_EXHAUSTED\"\n}\n", cooldown: true},
		{name: "long final line", agent: "agy", exit: 1, stderr: strings.Repeat("x", 4200) + " RESOURCE_EXHAUSTED\n", cooldown: true},
		{name: "long downstream line", agent: "agy", exit: 1, stderr: "gh: " + strings.Repeat("x", 4200) + " RESOURCE_EXHAUSTED\n"},
		{name: "quoted prose", agent: "agy", exit: 1, stderr: `"RESOURCE_EXHAUSTED"`},
		{name: "custom quoted pattern", agent: "wrapped", exit: 1, stderr: `"wrapper quota blocked"`, cooldown: true},
		{name: "unknown pass", agent: "codex", unknown: true, stderr: "usage_limit_reached"},
		{name: "unknown fail", agent: "codex", unknown: true, evaluatorFails: true, stderr: "usage_limit_reached", cooldown: true},
		{name: "custom exit", agent: "wrapped", exit: 42, cooldown: true},
		{name: "custom pattern", agent: "wrapped", exit: 1, stderr: "wrapper quota blocked", cooldown: true},
		{name: "custom replaces default", agent: "wrapped", exit: 1, stderr: "usage_limit_reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			yes := true
			cfg := &config.Config{
				Quota:  config.QuotaConfig{GateMode: config.GateModeEnforce, Cooldown: config.CooldownConfig{Enabled: &yes}},
				Pools:  map[string]config.PoolConfig{"p": {AppliesTo: []config.PoolTarget{{Agent: tc.agent}}}},
				Agents: map[string]config.AgentConfig{"wrapped": {RateLimitPatterns: []string{"wrapper quota blocked"}, RateLimitExitCodes: []int{42}}},
			}
			st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fleet.db"), store.Options{Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "job", Title: "job", Agent: tc.agent}); err != nil {
				t.Fatal(err)
			}
			job, ok, err := st.Claim(ctx, 1)
			if err != nil || !ok {
				t.Fatalf("claim=%t error=%v", ok, err)
			}
			mock := adapter.NewMock(adapter.MockOptions{})
			mock.SetJobBehavior(job.ID, adapter.MockBehavior{Evidence: &adapter.Evidence{FinalReport: tc.report, ErrLogTail: tc.stderr}})
			if _, err := mock.Launch(ctx, job, nil); err != nil {
				t.Fatal(err)
			}
			eval := &scriptedEvaluator{handler: func(int) (evaluator.Result, error) { return evaluator.Result{Passed: !tc.evaluatorFails}, nil }}
			notify := &recordingNotifier{}
			s := NewShepherd(ShepherdOptions{Config: cfg, Store: st, Adapter: mock, Evaluator: eval, Notifier: notify, Logger: discardLogger()})
			result := s.finishExitedJobFrom(ctx, job, adapter.RunState{ExitCode: tc.exit, ExitCodeUnknown: tc.unknown}, "reconciler")
			if result == nil {
				t.Fatal("job did not reach terminal status")
			}
			wantStatus := store.StatusDone
			if tc.exit != 0 || tc.evaluatorFails {
				wantStatus = store.StatusFailed
			}
			if result.Status != wantStatus {
				t.Fatalf("status=%s want %s", result.Status, wantStatus)
			}
			rows, err := st.ListCooldowns(ctx)
			if err != nil || (len(rows) == 1) != tc.cooldown {
				t.Fatalf("cooldowns=%+v err=%v", rows, err)
			}
			if reports := notify.Reports(); (len(reports) == 1) != tc.cooldown {
				t.Fatalf("reports=%+v", reports)
			}
		})
	}
}

func TestClassifyRateLimitAndRetryAfter(t *testing.T) {
	jst := time.FixedZone("JST", 9*60*60)
	baseNow := time.Date(2026, 12, 1, 16, 57, 0, 0, jst)

	wantTime := func(y int, m time.Month, d, hh, mm, ss int, loc *time.Location) *time.Time {
		u := time.Date(y, m, d, hh, mm, ss, 0, loc).UTC()
		return &u
	}

	const usageLimit = "You've hit your usage limit."
	const retryCue = "Try again in 10 minutes."
	const codexMessage = usageLimit + " " + retryCue
	const testFailure = "--- FAIL: TestLimit: " + codexMessage

	utcNow := baseNow.UTC()
	retryAt := wantTime(2026, 12, 1, 8, 7, 0, time.UTC)
	exitOverride := config.AgentConfig{RateLimitExitCodes: []int{23}}
	custom := config.AgentConfig{RateLimitPatterns: []string{"first", "second"}}

	tests := []struct {
		name            string
		agent           string
		cfg             config.AgentConfig
		now             time.Time
		exit            int
		unknown         bool
		evaluatorFailed bool
		stderr          string
		report          string
		lastError       string
		wantPat         string
		wantAt          *time.Time
	}{
		{
			name:    "codex usage limit with try again at 8:05 PM",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "ERROR: You've hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 6, 0, jst),
		},
		{
			name:    "codex curly apostrophe and ANSI color",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "\x1b[31mERROR:\x1b[0m You\u2019ve hit your usage limit. Please try again at \x1b[1m8:05 PM\x1b[0m.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 6, 0, jst),
		},
		{
			name:    "codex JSON error envelope parses retry time",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  `{"type":"error","message":"You've hit your usage limit. Try again at 8:05 PM."}`,
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 6, 0, jst),
		},
		{
			name:    "codex 24h clock",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at 20:05.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 6, 0, jst),
		},
		{
			name:    "codex 24h clock with explicit seconds is not padded",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at 20:05:30.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 5, 30, jst),
		},
		{
			name:    "codex minute precision right before boundary gets 1m margin",
			agent:   "codex",
			now:     time.Date(2026, 12, 1, 20, 4, 59, 900_000_000, jst),
			exit:    1,
			stderr:  "ERROR: You've hit your usage limit. Try again at 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 6, 0, jst),
		},
		{
			name:    "codex explicit date with ordinal within 24h",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at Dec 2nd, 2026 8:05 AM.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 2, 8, 6, 0, jst),
		},
		{
			name:    "codex month day without year within 24h",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at Dec 2, 8:05 AM.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 2, 8, 6, 0, jst),
		},
		{
			name:    "codex explicit date within 7d without weekly wording is parsed",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "ERROR: You've hit your usage limit. Try again at Dec 7, 2026 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 7, 20, 6, 0, jst),
		},
		{
			name:    "codex explicit ordinal date beyond 24h with curly apostrophe",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "ERROR: You\u2019ve hit your usage limit. Try again at Dec 4th, 2026 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 4, 20, 6, 0, jst),
		},
		{
			name:    "codex relative days beyond 24h without weekly wording",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "ERROR: You've hit your usage limit. Try again in 4 days 2 hours 5 minutes.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 5, 19, 2, 0, jst),
		},
		{
			name:    "codex explicit date beyond 7d falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "ERROR: You've hit your usage limit. Try again at Dec 10, 2026 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex minute-only duration beyond 24h falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "ERROR: You've hit your usage limit. Try again in 2000 minutes.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex hour duration beyond 7d falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "ERROR: You've hit your usage limit. Try again in 169 hours.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex midnight rollover within short window",
			agent:   "codex",
			now:     time.Date(2026, 12, 1, 23, 10, 0, 0, jst),
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at 2:05 AM.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 2, 2, 6, 0, jst),
		},
		{
			name:    "codex RFC3339 retry time",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at 2026-12-01T11:05:00Z.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 11, 5, 0, time.UTC),
		},
		{
			name:    "codex relative duration",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again in 3 hours 25 minutes.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 22, 0, jst),
		},
		{
			name:    "codex sub-second relative duration falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again in 0.001s.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex multiline message",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "ERROR: You've hit your usage limit.\nPlease try again at 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 6, 0, jst),
		},
		{
			name:    "codex untrusted prose prefix ignores retry time",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "Codex prints You've hit your usage limit. Try again at 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex untrusted prose prefix before JSON ignores retry time",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  `Codex prints {"message":"You've hit your usage limit. Try again at Dec 4th, 2026 8:05 PM."}`,
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex grep file:line output is not classified",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "docs/x.md:3:Codex prints You've hit your usage limit. Try again at 8:05 PM.",
			wantPat: "",
		},
		{
			name:    "codex root file:line output is not classified",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "cooldown_test.go:119: You've hit your usage limit. Try again at 8:05 PM.",
			wantPat: "",
		},
		{
			name:    "codex past clock time falls back to backoff",
			agent:   "codex",
			now:     time.Date(2026, 12, 1, 21, 0, 0, 0, jst),
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex exact current time falls back to backoff",
			agent:   "codex",
			now:     time.Date(2026, 12, 1, 20, 5, 0, 0, jst),
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex past explicit date falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at Dec 1, 2026 3:00 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex far future date falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at Dec 2, 2099 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex invalid clock time falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at 13:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex invalid calendar date falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at Feb 30, 2026 8:05 PM.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex unknown timezone falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at 8:05 PM (Mars/Olympus).",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex ambiguous tz abbreviation falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at 8:05 PM PST.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex unparseable time phrase falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again at a later time.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex invalid relative duration unit falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again in 5months.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex zero relative duration falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again in 0 minutes.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex excessive relative duration falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again in 999 hours.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex relative duration followed by ago falls back to backoff",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "You've hit your usage limit. Try again in 5 minutes ago.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "codex log prefix timestamp is ignored",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			stderr:  "2026-12-01T12:00:00Z ERROR: You've hit your usage limit.",
			wantPat: "codex:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "claude usage limit with IANA tz",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your limit · resets 8pm (Asia/Tokyo)",
			wantPat: "claude:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 1, 0, jst),
		},
		{
			name:    "claude Opus model limit with IANA tz",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your Opus limit · resets 8pm (Asia/Tokyo)",
			wantPat: "claude:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 1, 0, jst),
		},
		{
			name:    "claude Sonnet model limit",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your Sonnet limit · resets 8pm (Asia/Tokyo)",
			wantPat: "claude:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 1, 0, jst),
		},
		{
			name:    "claude Fable model limit",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your Fable limit · resets 8pm (Asia/Tokyo)",
			wantPat: "claude:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 1, 0, jst),
		},
		{
			name:    "claude fast limit",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your fast limit",
			wantPat: "claude:quota_limit",
		},
		{
			name:    "claude 5 hour limit with space",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your 5 hour limit · resets 8pm (Asia/Tokyo)",
			wantPat: "claude:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 1, 0, jst),
		},
		{
			name:    "claude usage credit limit",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your usage credit limit.",
			wantPat: "claude:quota_limit",
		},
		{
			name:    "claude monthly spend limit",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your monthly spend limit.",
			wantPat: "claude:quota_limit",
		},
		{
			name:    "claude channel monthly spend limit",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your channel's monthly spend limit.",
			wantPat: "claude:quota_limit",
		},
		{
			name:    "claude org monthly usage limit",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your org's monthly usage limit",
			wantPat: "claude:quota_limit",
		},
		{
			name:    "claude Opus model limit with explicit date beyond 24h",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your Opus limit · resets Dec 4, 8pm (Asia/Tokyo)",
			wantPat: "claude:quota_limit",
			wantAt:  wantTime(2026, 12, 4, 20, 1, 0, jst),
		},
		{
			name:    "claude generic limit with explicit date beyond 24h",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your limit · resets Dec 4, 8pm (Asia/Tokyo)",
			wantPat: "claude:quota_limit",
			wantAt:  wantTime(2026, 12, 4, 20, 1, 0, jst),
		},
		{
			name:    "claude individual spend limit",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your individual spend limit",
			wantPat: "claude:quota_limit",
		},
		{
			name:    "claude individual usage limit",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your individual usage limit",
			wantPat: "claude:quota_limit",
		},
		{
			name:    "claude team pooled group budget with higher limit note",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your team's pooled group budget · ask your admin for a higher limit",
			wantPat: "claude:quota_limit",
		},
		{
			name:    "claude team pooled group budget bare",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your team's pooled group budget",
			wantPat: "claude:quota_limit",
		},
		{
			name:    "claude assertion error is not classified",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "AssertionError: You have reached your daily limit",
			wantPat: "",
		},
		{
			name:    "claude rate limiter substring is not classified",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your rate limiter threshold",
			wantPat: "",
		},
		{
			name:    "claude usage limit reached with UTC",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "Claude usage limit reached. Your limit will reset at 8:30pm (UTC).",
			wantPat: "claude:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 20, 31, 0, time.UTC),
		},
		{
			name:    "claude weekly limit new year rollover within 7d",
			agent:   "claude",
			now:     time.Date(2026, 12, 30, 22, 0, 0, 0, time.UTC),
			exit:    1,
			report:  "You've hit your weekly limit · resets Jan 2, 12am (UTC)",
			wantPat: "claude:quota_limit",
			wantAt:  wantTime(2027, 1, 2, 0, 1, 0, time.UTC),
		},
		{
			name:    "claude weekly limit beyond 7d falls back to backoff",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your weekly limit · resets Dec 10, 12am (UTC)",
			wantPat: "claude:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "gemini RESOURCE_EXHAUSTED with reset after duration",
			agent:   "gemini",
			now:     baseNow,
			exit:    1,
			stderr:  "RESOURCE_EXHAUSTED: You have exhausted your capacity on this model. Your quota will reset after 2h15m.",
			wantPat: "gemini:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 19, 12, 0, jst),
		},
		{
			name:    "agy AGY_ERROR JSON short_error with Resets in hours",
			agent:   "agy",
			now:     baseNow,
			exit:    3,
			report:  `AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Third-party quota reached. Resets in 4h10m8s.","status":"RESOURCE_EXHAUSTED"}`,
			wantPat: "agy:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 21, 7, 8, jst),
		},
		{
			name:    "agy AGY_ERROR JSON short_error with Resets in 141h",
			agent:   "agy",
			now:     baseNow,
			exit:    3,
			report:  `AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Third-party quota reached. Resets in 141h31m20s.","status":"RESOURCE_EXHAUSTED"}`,
			wantPat: "agy:quota_limit",
			wantAt:  wantTime(2026, 12, 7, 14, 28, 20, jst),
		},
		{
			name:    "agy RESOURCE_EXHAUSTED with retry in seconds",
			agent:   "agy",
			now:     baseNow,
			exit:    1,
			stderr:  "Error: RESOURCE_EXHAUSTED. Please retry in 45s.",
			wantPat: "agy:quota_limit",
			wantAt:  wantTime(2026, 12, 1, 16, 57, 45, jst),
		},
		{
			name:    "agy sub-second retry in falls back to backoff",
			agent:   "agy",
			now:     baseNow,
			exit:    1,
			stderr:  "Error: RESOURCE_EXHAUSTED. Please retry in 0.5s.",
			wantPat: "agy:quota_limit",
			wantAt:  nil,
		},
		{
			name:    "agy hyphenated rate-limit exceeded",
			agent:   "agy",
			now:     baseNow,
			exit:    1,
			stderr:  "Rate-limit exceeded",
			wantPat: "agy:quota_limit",
		},
		{
			name:    "agy compact ratelimit exceeded",
			agent:   "agy",
			now:     baseNow,
			exit:    1,
			stderr:  "ratelimit exceeded",
			wantPat: "agy:quota_limit",
		},
		{
			name:    "agy rate limit for this model exceeded",
			agent:   "agy",
			now:     baseNow,
			exit:    1,
			stderr:  "Rate limit for this model exceeded",
			wantPat: "agy:quota_limit",
		},
		{
			name:    "gemini FAILED test output mentioning quota exceeded is not classified",
			agent:   "gemini",
			now:     baseNow,
			exit:    1,
			report:  "FAILED test: expected quota exceeded error",
			wantPat: "",
		},
		{
			name:    "gemini mixed-case Failed provider error is still classified",
			agent:   "gemini",
			now:     baseNow,
			exit:    1,
			stderr:  "Failed to call model: RESOURCE_EXHAUSTED",
			wantPat: "gemini:quota_limit",
		},
		{
			name:    "gemini disk quota exceeded is not a provider limit",
			agent:   "gemini",
			now:     baseNow,
			exit:    1,
			stderr:  "write /tmp/out: Disk quota exceeded",
			wantPat: "",
		},
		{
			name:      "last_error fallback when evidence tails are empty",
			agent:     "codex",
			now:       baseNow,
			exit:      1,
			lastError: "agent exited with code 1: You've hit your usage limit. Try again at 8:05 PM.",
			wantPat:   "codex:quota_limit",
			wantAt:    wantTime(2026, 12, 1, 20, 6, 0, jst),
		},
		{
			name:            "evaluator failure summary in last_error is never classified",
			agent:           "codex",
			now:             baseNow,
			unknown:         true,
			evaluatorFailed: true,
			lastError:       "acceptance criteria failed (1): contains: docs.md :: usage_limit_reached",
			wantPat:         "",
		},
		{
			name:      "last_error fallback still respects nonProviderOutput guard",
			agent:     "codex",
			now:       baseNow,
			exit:      1,
			lastError: "agent exited with code 1: --- FAIL: TestLimit: You've hit your usage limit.",
			wantPat:   "",
		},
		{
			name:    "generic exit code 1 without rate limit text",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "compile error: undefined: foo",
			wantPat: "",
		},
		{
			name:    "loose limit substring does not trigger codex",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "error: memory limit exceeded while running go test",
			wantPat: "",
		},
		{
			name:    "loose limit substring does not trigger claude",
			agent:   "claude",
			now:     baseNow,
			exit:    1,
			report:  "You've hit your recursion limit in parser",
			wantPat: "",
		},
		{
			name:    "unit test failure mentioning usage limit is not classified",
			agent:   "codex",
			now:     baseNow,
			exit:    1,
			report:  "--- FAIL: TestUsageLimit\nFAIL\tpkg/foo\t0.12s",
			wantPat: "",
		},
		{
			name:    "unknown provider does not parse retry time",
			agent:   "other",
			now:     baseNow,
			exit:    1,
			stderr:  "usage_limit_reached: try again at 8:05 PM.",
			wantPat: "other:quota_limit",
			wantAt:  nil,
		},
		{
			name:  "known successful exit ignores text",
			agent: "codex", now: utcNow, exit: 0,
			stderr:  codexMessage,
			wantPat: "", wantAt: nil,
		},
		{
			name:  "configured exit takes precedence over custom and built-in text",
			agent: "codex", now: utcNow, exit: 23,
			cfg:     config.AgentConfig{RateLimitExitCodes: []int{23}, RateLimitPatterns: []string{"usage limit"}},
			stderr:  codexMessage,
			wantPat: "exit_code:23", wantAt: nil,
		},
		{
			name:  "unknown exit without evaluator failure ignores text and numeric override",
			agent: "codex", now: utcNow, exit: 23,
			cfg:     exitOverride,
			unknown: true,
			stderr:  codexMessage,
			wantPat: "", wantAt: nil,
		},
		{
			name:  "evaluator failure with unknown exit only uses text",
			agent: "codex", now: utcNow, exit: 23,
			cfg:     exitOverride,
			unknown: true, evaluatorFailed: true,
			stderr:  codexMessage,
			wantPat: "codex:quota_limit", wantAt: retryAt,
		},
		{
			name:  "nil custom patterns use built-ins",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  codexMessage,
			wantPat: "codex:quota_limit", wantAt: retryAt,
		},
		{
			name:  "empty custom patterns disable built-ins",
			agent: "codex", now: utcNow, exit: 1,
			cfg:     config.AgentConfig{RateLimitPatterns: []string{}},
			stderr:  codexMessage,
			wantPat: "", wantAt: nil,
		},
		{
			name:  "nonmatching custom pattern disables built-ins",
			agent: "codex", now: utcNow, exit: 1,
			cfg:     custom,
			stderr:  codexMessage,
			wantPat: "", wantAt: nil,
		},
		{
			name:  "first matching custom pattern wins within a line",
			agent: "codex", now: utcNow, exit: 1,
			cfg:     config.AgentConfig{RateLimitPatterns: []string{"usage limit", "Try again"}},
			stderr:  codexMessage,
			wantPat: "custom:1", wantAt: retryAt,
		},
		{
			name:  "newest line wins over earlier custom pattern",
			agent: "codex", now: utcNow, exit: 1,
			cfg:     custom,
			stderr:  "first\nsecond " + codexMessage,
			wantPat: "custom:2", wantAt: retryAt,
		},
		{
			name:  "stderr custom match wins over final report",
			agent: "codex", now: utcNow, exit: 1,
			cfg:     custom,
			stderr:  "second " + codexMessage,
			report:  "first Try again in 20 minutes.",
			wantPat: "custom:2", wantAt: retryAt,
		},
		{
			name:  "test failure marker blocks built-in detection",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  testFailure,
			wantPat: "", wantAt: nil,
		},
		{
			name:  "custom pattern accepts test failure marker and deadline",
			agent: "codex", now: utcNow, exit: 1,
			cfg:     config.AgentConfig{RateLimitPatterns: []string{"usage limit"}},
			stderr:  testFailure,
			wantPat: "custom:1", wantAt: retryAt,
		},
		{
			name:  "ordinary prose allows label but not deadline",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  "The message said: " + codexMessage,
			wantPat: "codex:quota_limit", wantAt: nil,
		},
		{
			name:  "unknown agent uses generic HTTP label without deadline",
			agent: "other", now: utcNow, exit: 1,
			stderr:  "429 Too Many Requests. " + retryCue,
			wantPat: "other:http_429", wantAt: nil,
		},
		{
			name:  "unknown agent uses generic quota label without deadline",
			agent: "other", now: utcNow, exit: 1,
			stderr:  "usage_limit_reached. " + retryCue,
			wantPat: "other:quota_limit", wantAt: nil,
		},
		{
			name:  "unknown agent ignores Codex-only wording",
			agent: "other", now: utcNow, exit: 1,
			stderr:  codexMessage,
			wantPat: "", wantAt: nil,
		},
		{
			name:  "blank line ends deadline scan",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  usageLimit + "\n \n" + retryCue,
			wantPat: "codex:quota_limit", wantAt: nil,
		},
		{
			name:  "non-provider line ends deadline scan",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  usageLimit + "\n--- FAIL: TestLimit\n" + retryCue,
			wantPat: "codex:quota_limit", wantAt: nil,
		},
		{
			name:  "second following line can supply deadline",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  usageLimit + "\nPlease wait.\n" + retryCue,
			wantPat: "codex:quota_limit", wantAt: retryAt,
		},
		{
			name:  "third following line cannot supply deadline",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  usageLimit + "\nPlease wait.\nMore information follows.\n" + retryCue,
			wantPat: "codex:quota_limit", wantAt: nil,
		},
		{
			name:  "line 31 from end is outside tail",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  codexMessage + strings.Repeat("\nnormal output", 30),
			wantPat: "", wantAt: nil,
		},
		{
			name:  "line 30 from end is inside tail",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  codexMessage + strings.Repeat("\nnormal output", 29),
			wantPat: "codex:quota_limit", wantAt: retryAt,
		},
		{
			name:  "line clipped at byte limit is discarded",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  "x" + codexMessage + "\n" + strings.Repeat("x", 4095-len(codexMessage)),
			wantPat: "", wantAt: nil,
		},
		{
			name:  "complete line at byte limit is retained",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  "older output\n" + codexMessage + "\n" + strings.Repeat("x", 4095-len(codexMessage)),
			wantPat: "codex:quota_limit", wantAt: retryAt,
		},
		{
			name:  "long final line keeps its matching suffix",
			agent: "agy", now: utcNow, exit: 1,
			stderr:  strings.Repeat("x", 4200) + " RESOURCE_EXHAUSTED",
			wantPat: "agy:quota_limit", wantAt: nil,
		},
		{
			name:  "long final line retains original prefix for guards",
			agent: "agy", now: utcNow, exit: 1,
			stderr:  "gh: " + strings.Repeat("x", 4200) + " RESOURCE_EXHAUSTED",
			wantPat: "", wantAt: nil,
		},
		{
			name:  "bare HTTP status does not classify as Codex",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  "HTTP/1.1 429 " + retryCue,
			wantPat: "", wantAt: nil,
		},
		{
			name:  "HTTP status with error envelope classifies as Codex",
			agent: "codex", now: utcNow, exit: 1,
			stderr:  "ERROR: HTTP/1.1 429 " + retryCue,
			wantPat: "codex:http_429", wantAt: retryAt,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyRateLimit(
				tc.agent,
				tc.cfg,
				adapter.RunState{ExitCode: tc.exit, ExitCodeUnknown: tc.unknown},
				adapter.Evidence{ErrLogTail: tc.stderr, FinalReport: tc.report},
				tc.evaluatorFailed,
				tc.lastError,
				tc.now,
				nil,
			)
			if got.Pattern != tc.wantPat {
				t.Fatalf("pattern = %q, want %q", got.Pattern, tc.wantPat)
			}
			if tc.wantAt == nil {
				if got.RetryAfter != nil {
					t.Fatalf("retryAfter = %v, want nil", got.RetryAfter)
				}
			} else {
				if got.RetryAfter == nil || !got.RetryAfter.Equal(*tc.wantAt) || got.RetryAfter.Location() != time.UTC {
					t.Fatalf("retryAfter = %v, want %v", got.RetryAfter, *tc.wantAt)
				}
			}
		})
	}
}

// PR #227 carry-over e2e check: drives claimed jobs through Shepherd hitting provider
// rate limits and verifies cooldown_events rows (triggered, extended, cleared) persisted
// and ingested cleanly by store.SimulateReader.
func TestShepherdCooldownEventsEndToEnd(t *testing.T) {
	ctx := context.Background()
	yes := true
	dbPath := filepath.Join(t.TempDir(), "fleet.db")
	cfg := &config.Config{
		InstanceID: "cd-e2e",
		Limits:     config.LimitsConfig{MaxClaimed: 4, AttemptsCap: 3},
		Quota: config.QuotaConfig{
			GateMode: config.GateModeEnforce,
			Cooldown: config.CooldownConfig{Enabled: &yes},
		},
		Pools: map[string]config.PoolConfig{
			"codex": {AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
		},
	}
	st, err := store.Open(ctx, dbPath, store.Options{InstanceID: "cd-e2e", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InitInstanceID(ctx, "cd-e2e"); err != nil {
		t.Fatal(err)
	}

	windowStart := time.Now().UTC().Add(-time.Second)

	// Create and claim two concurrent codex jobs so job2 can extend job1's active cooldown.
	if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "j1", Title: "j1", Agent: "codex", Pool: "codex"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "j2", Title: "j2", Agent: "codex", Pool: "codex"}); err != nil {
		t.Fatal(err)
	}
	job1, ok, err := st.Claim(ctx, 2)
	if err != nil || !ok {
		t.Fatalf("claim job1: ok=%t err=%v", ok, err)
	}
	job2, ok, err := st.Claim(ctx, 2)
	if err != nil || !ok {
		t.Fatalf("claim job2: ok=%t err=%v", ok, err)
	}

	mock := adapter.NewMock(adapter.MockOptions{})
	mock.SetJobBehavior(job1.ID, adapter.MockBehavior{
		Evidence: &adapter.Evidence{ErrLogTail: "You've hit your usage limit. Try again in 10 minutes."},
	})
	mock.SetJobBehavior(job2.ID, adapter.MockBehavior{
		Evidence: &adapter.Evidence{ErrLogTail: "You've hit your usage limit. Try again in 30 minutes."},
	})
	if _, err := mock.Launch(ctx, job1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mock.Launch(ctx, job2, nil); err != nil {
		t.Fatal(err)
	}

	eval := &scriptedEvaluator{handler: func(int) (evaluator.Result, error) { return evaluator.Result{Passed: false}, nil }}
	notify := &recordingNotifier{}
	s := NewShepherd(ShepherdOptions{
		Config:    cfg,
		Store:     st,
		Adapter:   mock,
		Evaluator: eval,
		Notifier:  notify,
		Logger:    discardLogger(),
	})

	// 1. Job 1 hits rate limit -> triggers cooldown (event='triggered').
	if res := s.finishExitedJobFrom(ctx, job1, adapter.RunState{ExitCode: 1}, "shepherd"); res == nil {
		t.Fatal("job1 did not finish")
	}

	// 2. Concurrent job 2 hits a longer retry_after -> extends active cooldown (event='extended').
	if res := s.finishExitedJobFrom(ctx, job2, adapter.RunState{ExitCode: 1}, "shepherd"); res == nil {
		t.Fatal("job2 did not finish")
	}

	// 3. Snapshot recovery clears the cooldown (event='cleared', reason_code='snapshot_recovered').
	future := time.Now().UTC().Add(time.Minute)
	eighty := 80
	snap := &quota.Snapshot{
		Format:      quota.FormatV1,
		GeneratedAt: future,
		MeasuredAt:  future,
		Pools: map[string]quota.PoolSnapshot{
			"codex": {Status: "ok", WeeklyRemainingPercent: 80, ShortRemainingPercent: &eighty, MeasuredAt: future},
		},
	}
	evalOpts := quota.EvalOptions{Now: future, StaleAfter: 45 * time.Minute, Pools: cfg.Pools, Format: quota.FormatV1}
	if err := st.LoadCooldowns(ctx, snap, &evalOpts); err != nil {
		t.Fatalf("LoadCooldowns snapshot recovery: %v", err)
	}

	// 4. Trigger once more and clear manually (event='cleared', reason_code='manual').
	if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "j3", Title: "j3", Agent: "codex", Pool: "codex"}); err != nil {
		t.Fatal(err)
	}
	job3, ok, err := st.Claim(ctx, 2)
	if err != nil || !ok {
		t.Fatalf("claim job3: ok=%t err=%v", ok, err)
	}
	mock.SetJobBehavior(job3.ID, adapter.MockBehavior{
		Evidence: &adapter.Evidence{ErrLogTail: "usage_limit_reached"},
	})
	if _, err := mock.Launch(ctx, job3, nil); err != nil {
		t.Fatal(err)
	}
	if res := s.finishExitedJobFrom(ctx, job3, adapter.RunState{ExitCode: 1}, "shepherd"); res == nil {
		t.Fatal("job3 did not finish")
	}
	if cleared, err := st.ClearCooldown(ctx, "codex"); err != nil || !cleared {
		t.Fatalf("ClearCooldown: cleared=%t err=%v", cleared, err)
	}

	windowEnd := time.Now().UTC().Add(time.Second)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify read-only SimulateReader ingests all 5 cooldown_events cleanly.
	reader, err := store.NewSimulateReader(dbPath)
	if err != nil {
		t.Fatalf("NewSimulateReader: %v", err)
	}
	defer reader.Close()

	ds, err := reader.Read(ctx, store.SimReadOptions{
		InstanceID: "cd-e2e",
		From:       windowStart,
		To:         windowEnd,
	})
	if err != nil {
		t.Fatalf("SimulateReader.Read: %v", err)
	}
	if len(ds.CooldownEvents) != 5 {
		t.Fatalf("expected 5 cooldown_events (triggered, extended, cleared/snapshot_recovered, triggered, cleared/manual), got %d: %+v",
			len(ds.CooldownEvents), ds.CooldownEvents)
	}
	e0, e1, e2, e3, e4 := ds.CooldownEvents[0], ds.CooldownEvents[1], ds.CooldownEvents[2], ds.CooldownEvents[3], ds.CooldownEvents[4]
	if e0.Event != "triggered" || e0.ConsecutiveHits != 1 || e0.JobID == nil || *e0.JobID != job1.ID {
		t.Errorf("event[0] = %+v, want triggered hits=1 job=%d", e0, job1.ID)
	}
	if e1.Event != "extended" || e1.JobID == nil || *e1.JobID != job2.ID || !e1.ActiveUntil.After(e0.ActiveUntil) {
		t.Errorf("event[1] = %+v, want extended job=%d active_until>%v", e1, job2.ID, e0.ActiveUntil)
	}
	if e2.Event != "cleared" || e2.ConsecutiveHits != 0 || e2.ReasonCode != "snapshot_recovered" {
		t.Errorf("event[2] = %+v, want cleared/snapshot_recovered hits=0", e2)
	}
	if e3.Event != "triggered" || e3.ConsecutiveHits != 1 || e3.JobID == nil || *e3.JobID != job3.ID {
		t.Errorf("event[3] = %+v, want triggered hits=1 job=%d", e3, job3.ID)
	}
	if e4.Event != "cleared" || e4.ConsecutiveHits != 0 || e4.ReasonCode != "manual" {
		t.Errorf("event[4] = %+v, want cleared/manual hits=0", e4)
	}
}
