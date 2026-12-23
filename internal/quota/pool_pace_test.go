package quota

import (
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestPoolPaceCommitted(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	short := 4
	for _, weekly := range []int{0, 2, 3, 57, 100} {
		for _, hours := range []float64{-1, 1, 3, 100} {
			for _, reserve := range []float64{0, 6} {
				reset := now.Add(time.Duration(hours * float64(time.Hour)))
				ps := PoolSnapshot{WeeklyRemainingPercent: weekly, WeeklyResetAt: &reset, ShortRemainingPercent: &short, ShortResetAt: &reset}
				p := config.PoolConfig{ReservePercent: reserve}
				pace, weeklyFloored, shortFloored := poolPace("codex", ps, p, now)
				got := PoolPace("codex", ps, p, now, 0)
				if got.Pace != pace || got.WeeklyFloored != weeklyFloored || got.ShortFloored != shortFloored {
					t.Fatalf("committed=0 differs for %d/%v/%v", weekly, hours, reserve)
				}
				if less := PoolPace("codex", ps, p, now, 0.45); less.Headroom > got.Headroom-0.44 || less.Headroom < got.Headroom-0.46 {
					t.Fatalf("fraction truncated: %v -> %v", got.Headroom, less.Headroom)
				}
			}
		}
	}
}
