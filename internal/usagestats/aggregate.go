// Package usagestats turns the usage boundary measurements of finished jobs into
// per-model consumption statistics (Issue #211, docs/28). It performs no I/O.
package usagestats

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// OverlapClaimedCompleted reproduces the overlap rule of the 2026-12-22 study
// (claimed_at..completed_at only). It is for reconciliation and is never saved.
const OverlapClaimedCompleted = "claimed-completed"

// Options controls one aggregation.
type Options struct {
	Now time.Time
	// Window limits samples by their end measurement; zero means unlimited.
	Window time.Duration
	Pools  map[string]config.PoolConfig
	// Overlap is "" (production rule) or OverlapClaimedCompleted.
	Overlap string
	// Until drops samples measured after it when non-zero.
	Until time.Time
	// Attempts are the recorded intervals of every claim, shared with the consumption
	// statistics (#108). OverlapClaimedCompleted ignores them.
	Attempts []store.AttemptInterval
}

// Result is the statistics plus the jobs that have no usable occupancy interval.
type Result struct {
	Stats      []store.UsageStat `json:"stats"`
	NoInterval int               `json:"no_interval"`
}

// StepKind splits re-reviews from first reviews. The first review is round 1, the first
// design review is round 0.
func StepKind(step string, round int) string {
	if step == store.ChainStepReview && round >= 2 || step == store.ChainStepDesignReview && round >= 1 {
		return step + "_r2"
	}
	return step
}

// Model is the model a job ran: the launch record, else the requested one.
func Model(j *store.Job) string {
	if m := strings.TrimSpace(j.LaunchedModel); m != "" {
		return m
	}
	return strings.TrimSpace(j.Model)
}

// Pool resolves usage_start.pool, then jobs.pool, then applies_to.
func Pool(j *store.Job, pools map[string]config.PoolConfig) string {
	if j.UsageStart != nil && j.UsageStart.Pool != "" {
		return j.UsageStart.Pool
	}
	if j.Pool != "" {
		return j.Pool
	}
	return quota.ResolvePoolByAppliesTo(pools, j.Agent, Model(j))
}

// measuredAt returns the time of a measurement that belongs to the job's last claim.
func measuredAt(j *store.Job, m *store.UsageMeasurement) time.Time {
	if m == nil || (m.ClaimNonce != "" && m.ClaimNonce != store.ClaimNonce(j.ClaimedBy)) {
		return time.Time{}
	}
	return m.MeasuredAt
}

type interval struct {
	id         int64
	start, end time.Time
}

// occupancy returns the interval the job's last attempt held its pool. ok is false for
// jobs that never ran; bad is true when the job ran but no interval can be formed.
func occupancy(j *store.Job, opts Options) (iv interval, ok, bad bool) {
	switch j.Status {
	case store.StatusDone, store.StatusFailed, store.StatusCancelled, store.StatusClaimed:
	default:
		return iv, false, false
	}
	var start, end time.Time
	if opts.Overlap != OverlapClaimedCompleted {
		start, end = measuredAt(j, j.UsageStart), measuredAt(j, j.UsageEnd)
	}
	if start.IsZero() && j.ClaimedAt != nil {
		start = *j.ClaimedAt
	}
	switch {
	case j.Status == store.StatusClaimed:
		end = opts.Now
	case end.IsZero() && j.CompletedAt != nil:
		end = *j.CompletedAt
	case end.IsZero() && opts.Overlap != OverlapClaimedCompleted:
		end = j.UpdatedAt
	}
	if start.IsZero() {
		// A job cancelled before anything claimed it never held the pool.
		return iv, false, j.Status != store.StatusCancelled || j.UsageStart != nil
	}
	if end.IsZero() || end.Before(start) {
		return iv, false, true
	}
	return interval{id: j.ID, start: start, end: end}, true, false
}

type key struct{ pool, agent, model, effort, step string }

type group struct {
	soloWeekly, soloShort, allWeekly, allShort []float64
	granularity                                []string
}

type sample struct {
	id           int64
	key          key
	account      string
	at           time.Time
	weekly       *float64
	short        *float64
	granularity  string
	mixed, valid bool
}

// Aggregate computes the statistics. launches must be in launch order per job.
func Aggregate(jobs []store.UsageSampleJob, launches []store.LaunchPoint, opts Options) Result {
	res := Result{Stats: []store.UsageStat{}}
	intervals := map[string][]interval{}
	pools := map[int64]string{}
	status := map[int64]store.Status{}
	// The claim of each job whose interval comes from the job itself.
	own := map[int64]string{}
	var samples []sample
	for _, sj := range jobs {
		j := sj.Job
		pool := Pool(j, opts.Pools)
		pools[j.ID], status[j.ID] = pool, j.Status
		iv, ok, bad := occupancy(j, opts)
		if bad {
			res.NoInterval++
		}
		if ok {
			intervals[pool] = append(intervals[pool], iv)
			own[j.ID] = store.ClaimNonce(j.ClaimedBy)
		}
		if j.Status != store.StatusDone || sj.Step == "" {
			continue
		}
		d := store.ComputeUsageDelta(j.UsageStart, j.UsageEnd)
		if d == nil || d.Reason != "" || (d.WeeklyUsedPct == nil && d.ShortUsedPct == nil) {
			continue
		}
		s := sample{
			id:      j.ID,
			key:     key{j.UsageStart.Pool, j.Agent, Model(j), j.Effort, StepKind(sj.Step, sj.Round)},
			account: d.AccountFP, at: j.UsageEnd.MeasuredAt,
			weekly: d.WeeklyUsedPct, short: d.ShortUsedPct, granularity: d.Granularity, valid: true,
		}
		if !opts.Until.IsZero() && s.at.After(opts.Until) {
			continue
		}
		samples = append(samples, s)
	}

	// Recorded claims cover earlier attempts, which the job itself no longer shows. The claim
	// already taken from the job keeps its measured interval: the record starts at the claim.
	if opts.Overlap != OverlapClaimedCompleted {
		for _, a := range opts.Attempts {
			if nonce, ok := own[a.JobID]; ok && nonce == a.ClaimNonce {
				continue
			}
			end := a.End
			if end.IsZero() {
				end = opts.Now
			}
			intervals[a.Pool] = append(intervals[a.Pool], interval{id: a.JobID, start: a.Start, end: end})
		}
	}

	// Attempts older than that record have no end time, so only their start counts.
	points := map[string][]store.LaunchPoint{}
	if opts.Overlap != OverlapClaimedCompleted {
		for i, p := range launches {
			last := i == len(launches)-1 || launches[i+1].JobID != p.JobID
			requeued := status[p.JobID] == store.StatusQueued || status[p.JobID] == store.StatusWaiting || status[p.JobID] == store.StatusDraft
			if !last || requeued {
				points[pools[p.JobID]] = append(points[pools[p.JobID]], p)
			}
		}
	}
	for i := range samples {
		s := &samples[i]
		pool := pools[s.id]
		var own interval
		found := false
		// The job's own occupancy was appended before any recorded claim.
		for _, iv := range intervals[pool] {
			if iv.id == s.id {
				own, found = iv, true
				break
			}
		}
		if !found {
			// The study cannot see overlaps of a job without both ends.
			s.valid = opts.Overlap == OverlapClaimedCompleted
			continue
		}
		for _, iv := range intervals[pool] {
			if iv.id != s.id && iv.start.Before(own.end) && own.start.Before(iv.end) {
				s.mixed = true
				break
			}
		}
		for _, p := range points[pool] {
			if p.JobID != s.id && !p.CreatedAt.Before(own.start) && p.CreatedAt.Before(own.end) {
				s.mixed = true
				break
			}
		}
	}

	// Only the account currently behind each pool is comparable.
	latest := map[string]sample{}
	for _, s := range samples {
		if cur, ok := latest[s.key.pool]; !ok || s.at.After(cur.at) {
			latest[s.key.pool] = s
		}
	}
	groups := map[key]*group{}
	for _, s := range samples {
		if !s.valid || s.account != latest[s.key.pool].account {
			continue
		}
		if opts.Window > 0 && opts.Now.Sub(s.at) > opts.Window {
			continue
		}
		g := groups[s.key]
		if g == nil {
			g = &group{}
			groups[s.key] = g
		}
		g.granularity = append(g.granularity, s.granularity)
		add := func(solo, all *[]float64, v *float64) {
			if v == nil {
				return
			}
			*all = append(*all, *v)
			if !s.mixed {
				*solo = append(*solo, *v)
			}
		}
		add(&g.soloWeekly, &g.allWeekly, s.weekly)
		add(&g.soloShort, &g.allShort, s.short)
	}
	for k, g := range groups {
		res.Stats = append(res.Stats, store.UsageStat{
			Pool: k.pool, Agent: k.agent, Model: k.model, Effort: k.effort, StepKind: k.step,
			SoloWeekly: summarize(g.soloWeekly), SoloShort: summarize(g.soloShort),
			AllWeekly: summarize(g.allWeekly), AllShort: summarize(g.allShort),
			Granularity: granularity(g.granularity), ComputedAt: opts.Now.UTC(),
		})
	}
	slices.SortFunc(res.Stats, func(a, b store.UsageStat) int {
		return strings.Compare(
			strings.Join([]string{a.Pool, a.Agent, a.Model, a.Effort, a.StepKind}, "\x00"),
			strings.Join([]string{b.Pool, b.Agent, b.Model, b.Effort, b.StepKind}, "\x00"))
	})
	return res
}

func granularity(seen []string) string {
	if slices.Contains(seen, "integer_percent") {
		return "integer_percent"
	}
	for _, g := range seen {
		if g != "fractional" {
			return ""
		}
	}
	return "fractional"
}

func summarize(v []float64) store.WindowStat {
	if len(v) == 0 {
		return store.WindowStat{}
	}
	slices.Sort(v)
	n := len(v)
	median := v[n/2]
	if n%2 == 0 {
		median = math.Round((v[n/2-1]+v[n/2])/2*10000) / 10000
	}
	return store.WindowStat{N: n, Median: median, Max: v[n-1]}
}
