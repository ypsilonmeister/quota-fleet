package runtime

import (
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestConfirmCodexRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 1, 7, 57, 0, 0, time.UTC)
	jst := time.FixedZone("JST", 9*60*60)
	minuteReset := time.Date(2026, 12, 1, 18, 20, 30, 0, jst)
	secondReset := minuteReset.Add(500 * time.Millisecond)
	mismatchedReset := minuteReset.Add(time.Minute)

	for _, tc := range []struct {
		name         string
		cue          string
		now          time.Time
		reset        *time.Time
		wantBaseline bool
		want         time.Time
	}{
		{
			name: "missing reset", cue: "at 6:20 PM", now: now,
			wantBaseline: true,
		},
		{
			name: "mismatched reset", cue: "at 6:20 PM", now: now,
			reset: &mismatchedReset, wantBaseline: true,
		},
		{
			name: "relative deadline has no clock precision", cue: "in 10 minutes", now: now,
			reset: &minuteReset, wantBaseline: true,
		},
		{
			name: "minute precision adds margin", cue: "at 6:20 PM", now: now,
			reset: &minuteReset, want: time.Date(2026, 12, 1, 9, 21, 0, 0, time.UTC),
		},
		{
			name: "second precision truncates fractional seconds", cue: "at 6:20:30 PM", now: now,
			reset: &secondReset, want: time.Date(2026, 12, 1, 9, 20, 30, 0, time.UTC),
		},
		{
			name: "future reset confirms already-started minute", cue: "at 6:20 PM",
			now: time.Date(2026, 12, 1, 9, 20, 10, 0, time.UTC), reset: &minuteReset,
			want: time.Date(2026, 12, 1, 9, 21, 0, 0, time.UTC),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const agent = "codex"
			cfg := config.AgentConfig{}
			state := adapter.RunState{ExitCode: 1}
			ev := adapter.Evidence{ErrLogTail: "You've hit your usage limit. Try again " + tc.cue + "."}
			baseline := classifyRateLimit(agent, cfg, state, ev, false, "", tc.now, nil)
			got := confirmCodexRetryAfter(baseline, agent, cfg, state, ev, false, "", tc.now, tc.reset)
			if tc.wantBaseline {
				if got != baseline {
					t.Fatalf("match = %+v, want unchanged baseline %+v", got, baseline)
				}
				return
			}
			if got.Pattern != "codex:quota_limit" || got.Pattern != baseline.Pattern {
				t.Fatalf("pattern = %q, want baseline label %q", got.Pattern, baseline.Pattern)
			}
			if got.RetryAfter == nil || *got.RetryAfter != tc.want {
				t.Fatalf("retryAfter = %v, want %v", got.RetryAfter, tc.want)
			}
		})
	}
}

func TestAgyRateLimitPatternMatchesJSONOutput(t *testing.T) {
	re := rateLimitPatterns["agy"]
	for _, line := range []string{
		`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota"}}`,
		`{"error":"request failed","status": 429}`,
		`{"error":"request failed","status":429}`,
		`status: 429`,
	} {
		if !re.MatchString(line) {
			t.Errorf("agy pattern missed %s", line)
		}
	}
	if re.MatchString(`{"response":"all good","status":"ok"}`) {
		t.Error("agy pattern matched a success line")
	}
}
