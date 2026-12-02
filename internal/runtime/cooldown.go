package runtime

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

var rateLimitPatterns = map[string]*regexp.Regexp{
	// Note: Claude's monthly/channel spend limits are intentionally included (matching base
	// behavior); requeue attempts remain bounded by max_retries and pool cooldown.
	"claude": regexp.MustCompile(`(?i)(you(?:['’]ve| have) (?:hit|reached) your (?:(?:(?:org(?:anization)?|channel|account|workspace)['’]s\s+)?(?:(?:5[- ]hour|weekly|daily|monthly|session|message|usage|credit|spend|extra|individual|opus|sonnet|haiku|fable|fast|rate)\s+)*limit\b|team['’]s pooled group budget\b)|usage limit reached|rate_limit_error|api error:\s*429|anthropic.*429.*too many requests)`),
	"codex":  regexp.MustCompile(`(?i)(you(?:['’]ve| have) hit your usage limit|usage_limit_reached|rate_limit_exceeded|exceeded your current quota|status\s*429.*too many requests|http[/ ]?[\d.]*\s+429)`),
	"agy":    regexp.MustCompile(`(?i)(RESOURCE_EXHAUSTED|you have exhausted your capacity on this model|quota exceeded|rate[-_ ]?limits?(?:\s+(?:for\s+this\s+model|has\s+been))?\s+exceeded|rate_limit_exceeded|429 too many requests|status[:= ]+429)`),
	"":       regexp.MustCompile(`(?i)(429 too many requests|rate_limit_exceeded|rate_limit_error|usage_limit_reached|RESOURCE_EXHAUSTED)`),
}

var nonProviderOutput = regexp.MustCompile(`(?i)^\s*(?:--- FAIL:|FAIL\b|(?-i:FAILED\b)|AssertionError:|[+-]{1,3}\s|npm\b|gh:|(?:curl|wget|fetch|tool output)\b|\x60|[^\s:]*[/\\][^\s:]+:\d+(?::\d+)?:|[^\s:/\\]+\.(?:go|md|txt|json|ya?ml|toml|py|ts|tsx|js|jsx|rs|java|rb|sh|c|cc|cpp|h|hpp|sql|html|css|log|rst|xml|csv|env|conf|cfg|ini|lock|mod|sum):\d+(?::\d+)?:)|\b(?:api\.github\.com|registry\.npmjs\.org|npm ERR!)\b`)

var quotedOutput = regexp.MustCompile(`^\s*["']`)
var jsonField = regexp.MustCompile(`^\s*"[^"]+"\s*:`)
var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
var exitCodePrefixRe = regexp.MustCompile(`^agent exited with code \d+:\s*`)

type rateLimitMatch struct {
	Pattern    string
	RetryAfter *time.Time
}

func canonicalRateLimitProvider(agent string) string {
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case "claude":
		return "claude"
	case "codex":
		return "codex"
	case "agy", "gemini":
		return "agy"
	default:
		return ""
	}
}

func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	return ansiEscapeRe.ReplaceAllString(s, "")
}

// Detect only in the final CLI output (falling back to lastError when evidence logs
// are empty). Custom patterns replace the built-in set.
func classifyRateLimit(agent string, cfg config.AgentConfig, state adapter.RunState, ev adapter.Evidence, evaluatorFailed bool, lastError string, now time.Time) rateLimitMatch {
	if state.ExitCodeUnknown {
		if !evaluatorFailed {
			return rateLimitMatch{}
		}
	} else {
		if state.ExitCode == 0 {
			return rateLimitMatch{}
		}
		if slices.Contains(cfg.RateLimitExitCodes, state.ExitCode) {
			return rateLimitMatch{Pattern: fmt.Sprintf("exit_code:%d", state.ExitCode)}
		}
	}
	provider := canonicalRateLimitProvider(agent)
	pattern := rateLimitPatterns[provider]
	if pattern == nil {
		pattern = rateLimitPatterns[""]
	}
	customPatterns := make([]*regexp.Regexp, len(cfg.RateLimitPatterns))
	for i, raw := range cfg.RateLimitPatterns {
		customPatterns[i], _ = regexp.Compile(raw) // fleet.yaml validation reports invalid patterns
	}

	tails := []string{ev.ErrLogTail, ev.FinalReport}
	// Never classify evaluator failure summaries (e.g. "acceptance criteria failed: ...")
	// as provider rate-limit output when the agent produced no logs.
	if !evaluatorFailed && strings.TrimSpace(ev.ErrLogTail) == "" && strings.TrimSpace(ev.FinalReport) == "" && strings.TrimSpace(lastError) != "" {
		tails = append(tails, exitCodePrefixRe.ReplaceAllString(lastError, ""))
	}

	for _, tail := range tails {
		tail = strings.TrimRight(tail, "\r\n")
		if tail == "" {
			continue
		}
		var longFinalLine string
		if len(tail) > 4096 {
			start := len(tail) - 4096
			clipped := tail[start:]
			// Prefer complete lines, but keep the suffix of a long final line.
			if tail[start-1] != '\n' {
				if _, rest, ok := strings.Cut(clipped, "\n"); ok {
					clipped = rest
				} else {
					longFinalLine = strings.TrimRight(stripANSI(tail[strings.LastIndexByte(tail[:start], '\n')+1:]), "\r")
				}
			}
			tail = clipped
		}
		lines := strings.Split(tail, "\n")
		if len(lines) > 30 {
			lines = lines[len(lines)-30:]
		}
		for i := range lines {
			lines[i] = strings.TrimRight(stripANSI(lines[i]), "\r")
		}
		for i := len(lines) - 1; i >= 0; i-- {
			line := lines[i]
			if cfg.RateLimitPatterns == nil {
				// Check the original prefix when the final line was clipped.
				guardLine := line
				if longFinalLine != "" {
					guardLine = longFinalLine
				}
				if nonProviderOutput.MatchString(guardLine) || (quotedOutput.MatchString(guardLine) && !jsonField.MatchString(guardLine)) {
					continue
				}
				// Codex command output can contain arbitrary HTTP headers.
				// Require an error envelope for generic HTTP status signatures.
				matchLoc := pattern.FindStringIndex(line)
				if matchLoc != nil {
					match := line[matchLoc[0]:matchLoc[1]]
					normalized := strings.ToLower(match)
					lowerLine := strings.ToLower(line)
					if strings.HasPrefix(normalized, "http") &&
						!strings.Contains(lowerLine, "error") &&
						!strings.Contains(lowerLine, "openai") {
						continue
					}
					if normalized == "quota exceeded" && strings.Contains(lowerLine, "disk quota exceeded") {
						continue
					}
					var retryAfter *time.Time
					if isTrustedRetryAfterLine(line, matchLoc[0]) {
						retryAfter = parseProviderRetryAfter(provider, lines, i, now)
					}
					switch {
					case strings.Contains(normalized, "429"):
						return rateLimitMatch{Pattern: agent + ":http_429", RetryAfter: retryAfter}
					default:
						return rateLimitMatch{Pattern: agent + ":quota_limit", RetryAfter: retryAfter}
					}
				}
			} else {
				for j, re := range customPatterns {
					if re != nil && re.MatchString(line) {
						return rateLimitMatch{
							Pattern:    fmt.Sprintf("custom:%d", j+1),
							RetryAfter: parseProviderRetryAfter(provider, lines, i, now),
						}
					}
				}
			}
		}
	}
	return rateLimitMatch{}
}

func codexShortReset(cfg config.QuotaConfig, pool string, now time.Time) *time.Time {
	if strings.TrimSpace(cfg.UsageFile) == "" {
		return nil
	}
	snap, err := quota.LoadUsageFileWithFormat(cfg.UsageFile, cfg.EffectiveUsageFormat())
	if err != nil {
		return nil
	}
	ps := snap.Pools[pool]
	reset := ps.ShortResetAt
	if reset == nil || ps.ShortResetAtApprox || !reset.After(now) {
		return nil
	}
	_, resetOffset := reset.Zone()
	_, currentOffset := now.In(reset.Location()).Zone()
	_, fleetOffset := now.Zone()
	if resetOffset == fleetOffset && currentOffset == fleetOffset {
		return nil
	}
	return reset
}

func (s *Shepherd) failExited(ctx context.Context, job *store.Job, state adapter.RunState, ev adapter.Evidence, evaluatorFailed bool, reason, result string) (*store.FailResult, error) {
	var match rateLimitMatch
	if cfg := s.config; cfg != nil {
		pool := job.Pool
		if pool == "" {
			pool = quota.ResolvePoolByAppliesTo(cfg.Pools, job.Agent, job.Model)
		}
		if _, defined := cfg.Pools[pool]; defined && cfg.CooldownFor(pool).Enabled {
			nowFn := s.now
			if nowFn == nil {
				nowFn = time.Now
			}
			now := nowFn()
			agentCfg := cfg.Agents[job.Agent]
			match = classifyRateLimit(job.Agent, agentCfg, state, ev, evaluatorFailed, reason, now)
			if match.Pattern != "" && canonicalRateLimitProvider(job.Agent) == "codex" {
				if reset := codexShortReset(cfg.Quota, pool, now); reset != nil {
					// Codex can omit the zone in "try again at". Use the measured reset's
					// zone only when the parsed deadline agrees with that reset plus the
					// existing minute margin. Explicit timestamps and unrelated clocks
					// keep their original interpretation.
					local := classifyRateLimit(job.Agent, agentCfg, state, ev, evaluatorFailed, reason, now.In(reset.Location()))
					if local.RetryAfter != nil && local.RetryAfter.Equal(reset.Truncate(time.Minute).Add(clockMinuteMargin)) {
						match.RetryAfter = local.RetryAfter
					}
				}
			}
		}
	}
	pattern := match.Pattern
	var (
		out *store.FailResult
		err error
	)
	if pattern != "" {
		// Issue #56 / #78: the Store decides in one transaction whether the job goes back to
		// queued (policy, retry budget, chain run state) or fails as before.
		out, err = s.store.RequeueOnRateLimitWithRetryAfter(ctx, job.ID, job.ClaimedBy, reason, result, pattern, match.RetryAfter)
	} else {
		out, err = s.store.FailWithCooldown(ctx, job.ID, job.ClaimedBy, reason, result, pattern)
	}
	if err != nil || pattern == "" {
		return out, err
	}
	if s.config.Quota.EffectiveGateMode() == config.GateModeOff {
		s.logger.Printf("pool rate limit detected: job #%d pattern=%s (gate off)", job.ID, pattern)
	}
	if c := out.Cooldown; c != nil && s.config.Quota.EffectiveGateMode() == config.GateModeEnforce && s.notifier != nil {
		err := s.notifier.Report(ctx, Report{
			DedupKey: "pool-cooldown:" + c.Pool + ":" + c.TriggeredAt.Format(time.RFC3339Nano),
			Kind:     "pool_cooldown", JobID: job.ID, Message: "pool " + c.Pool + " " + c.Reason(), Timestamp: c.TriggeredAt,
		})
		if err != nil {
			s.logger.Printf("pool cooldown notification error: %v", err)
		}
	}
	if out.Requeued && s.notifier != nil {
		// Informational only: a requeue is not terminal, so no delivery or failure push.
		j := out.Job
		retryAfter := "-"
		if j.RetryAfter != nil {
			retryAfter = j.RetryAfter.UTC().Format(time.RFC3339)
		}
		err := s.notifier.Report(ctx, Report{
			DedupKey:  fmt.Sprintf("job-rate-limit-requeued:%d:%d", j.ID, j.RateLimitRetries),
			Kind:      "job_rate_limit_requeued",
			JobID:     j.ID,
			ParentID:  j.ParentID,
			Message:   fmt.Sprintf("job #%d (%q) hit a rate limit (%s); requeued (retry %d), retry_after %s", j.ID, j.Title, pattern, j.RateLimitRetries, retryAfter),
			Timestamp: j.UpdatedAt,
		})
		if err != nil {
			s.logger.Printf("rate limit requeue notification error: %v", err)
		}
	}
	return out, nil
}
