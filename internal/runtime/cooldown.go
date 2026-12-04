package runtime

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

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
			match = classifyRateLimit(job.Agent, agentCfg, state, ev, evaluatorFailed, reason, now, nil)
			if match.Pattern != "" && canonicalRateLimitProvider(job.Agent) == "codex" {
				reset := codexShortReset(cfg.Quota, pool, now)
				match = confirmCodexRetryAfter(match, job.Agent, agentCfg, state, ev, evaluatorFailed, reason, now, reset)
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
