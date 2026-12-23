package store

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	GatePeriodicReleasePrefix = "gate_periodic_release:"
	GateManualReleasePrefix   = "gate_manual_release:"
	gateAgentReassignPrefix   = "gate_agent_reassign:"
)

type GatePaceSummary struct {
	From    time.Time                 `json:"from"`
	To      time.Time                 `json:"to"`
	Entries map[string]*GatePaceEntry `json:"entries"`
}

type GatePaceEntry struct {
	Decisions                int                      `json:"decisions"`
	ShadowSamples            int                      `json:"shadow_samples"`
	MultipleHealthy          int                      `json:"multiple_healthy"`
	MultipleHealthyPercent   *float64                 `json:"multiple_healthy_percent"`
	ComparedToActual         int                      `json:"compared_to_actual"`
	DifferentFromActual      int                      `json:"different_from_actual"`
	MultiComparedToActual    int                      `json:"multi_compared_to_actual"`
	MultiDifferentFromActual int                      `json:"multi_different_from_actual"`
	WeeklyFloored            int                      `json:"weekly_floored"`
	ShortFloored             int                      `json:"short_floored"`
	UnspecifiedFloor         int                      `json:"unspecified_floor"`
	Pools                    map[string]*GatePacePool `json:"pools"`
	// Profiles is keyed by "pool/profile" and covers every shadow sample.
	Profiles map[string]*GatePaceProfile `json:"profiles,omitempty"`
}

type GatePaceProfile struct {
	Eligible      int `json:"eligible"`
	WeeklyFloored int `json:"weekly_floored"`
	FloorChanged  int `json:"floor_changed"`
}

type GatePacePool struct {
	Eligible    int `json:"eligible"`
	Actual      int `json:"actual"`
	Shadow      int `json:"shadow"`
	MultiActual int `json:"multi_actual"`
	MultiShadow int `json:"multi_shadow"`
}

// SummarizeGatePace reads the same persisted decisions as the history endpoint.
// The SQL filter compares whole UTC seconds as a prefilter. RFC3339Nano text
// with optional fractional seconds cannot be compared lexically at the boundary.
func (s *Store) SummarizeGatePace(ctx context.Context, from, to time.Time) (*GatePaceSummary, error) {
	const second = "2006-01-02T15:04:05"
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT job_id IS NOT NULL, held_id, mode, selected_pool, reason, decided_at
		FROM gate_decisions
		WHERE substr(decided_at, 1, 19) BETWEEN ? AND ?
	`, from.UTC().Format(second), to.UTC().Format(second))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := &GatePaceSummary{From: from, To: to, Entries: map[string]*GatePaceEntry{}}
	for _, source := range []string{"registration", "periodic_release", "manual_release", "unclassified_release", "other"} {
		result.Entries[source] = &GatePaceEntry{Pools: map[string]*GatePacePool{}}
	}
	for rows.Next() {
		var hasJob bool
		var heldID, mode, selected, reason, timestamp string
		if err := rows.Scan(&hasJob, &heldID, &mode, &selected, &reason, &timestamp); err != nil {
			return nil, err
		}
		at, err := parseTime(timestamp)
		if err != nil {
			return nil, fmt.Errorf("parse gate decision decided_at: %w", err)
		}
		if !at.Before(from) && at.Before(to) {
			result.Entries[gatePaceSource(hasJob, heldID, mode, reason)].observe(mode, selected, reason)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, entry := range result.Entries {
		if entry.ShadowSamples > 0 {
			percent := 100 * float64(entry.MultipleHealthy) / float64(entry.ShadowSamples)
			entry.MultipleHealthyPercent = &percent
		}
	}
	return result, nil
}

func gatePaceSource(hasJob bool, heldID, mode, reason string) string {
	switch {
	case hasJob && heldID != "":
		switch {
		case strings.HasPrefix(reason, GatePeriodicReleasePrefix):
			return "periodic_release"
		case strings.HasPrefix(reason, GateManualReleasePrefix):
			return "manual_release"
		default:
			return "unclassified_release"
		}
	case strings.HasPrefix(reason, gateAgentReassignPrefix),
		strings.HasPrefix(reason, "rate_limit_requeue_failover:"),
		mode == "dry-run" && heldID == "" && strings.HasPrefix(reason, "cooldown: until "):
		return "other"
	default:
		return "registration"
	}
}

var gatePaceReason = regexp.MustCompile(`(?:^|; |^gate_(?:periodic|manual)_release: |^gate_agent_reassign: |^rate_limit_requeue_failover: )pace_(?:shadow|diff) current=(.+?) shadow=(.+?) mode=(?:equal|urgent) candidates=\[(.+)\]$`)
var gatePaceCandidate = regexp.MustCompile(`^(.+)\(pace=\S+ floored=(true|false)(?: weekly_floored=(true|false) short_floored=(true|false))? in_band=(?:true|false) load=\d+(?: profile=([a-z0-9_-]{1,32}) reserve=\S+ static_weekly_floored=(true|false))?\)$`)

func (e *GatePaceEntry) observe(mode, selected, reason string) {
	e.Decisions++
	match := gatePaceReason.FindStringSubmatch(reason)
	if match == nil || selected == "" || match[1] != selected || !strings.HasSuffix(match[3], ")") {
		return
	}
	shadow := match[2]
	candidates := map[string]struct{}{}
	type flags struct{ weekly, changed bool }
	profiles := map[string]flags{}
	var weekly, short, unspecified bool
	for _, candidate := range strings.Split(strings.TrimSuffix(match[3], ")"), "), ") {
		fields := gatePaceCandidate.FindStringSubmatch(candidate + ")")
		// A profiled candidate without window floors is not a line we write.
		if fields == nil || fields[5] != "" && fields[3] == "" {
			return
		}
		if fields[5] != "" {
			key := fields[1] + "/" + fields[5]
			f := profiles[key]
			f.weekly = f.weekly || fields[3] == "true"
			f.changed = f.changed || fields[3] != fields[6]
			profiles[key] = f
		}
		candidates[fields[1]] = struct{}{}
		weekly = weekly || fields[3] == "true"
		short = short || fields[4] == "true"
		unspecified = unspecified || fields[2] == "true" && fields[3] == ""
	}
	if _, ok := candidates[shadow]; !ok {
		return
	}

	e.ShadowSamples++
	multiple := len(candidates) > 1
	if multiple {
		e.MultipleHealthy++
	}
	if weekly {
		e.WeeklyFloored++
	}
	if short {
		e.ShortFloored++
	}
	if unspecified {
		e.UnspecifiedFloor++
	}
	for pool := range candidates {
		e.pool(pool).Eligible++
	}
	for key, f := range profiles {
		if e.Profiles == nil {
			e.Profiles = map[string]*GatePaceProfile{}
		}
		if e.Profiles[key] == nil {
			e.Profiles[key] = &GatePaceProfile{}
		}
		p := e.Profiles[key]
		p.Eligible++
		if f.weekly {
			p.WeeklyFloored++
		}
		if f.changed {
			p.FloorChanged++
		}
	}

	// Dry-run Gate selections are proposals, so the comparison and allocation
	// counts use enforce samples where selected_pool was applied.
	if mode != "enforce" {
		return
	}
	e.ComparedToActual++
	actualPool, shadowPool := e.pool(selected), e.pool(shadow)
	actualPool.Actual++
	shadowPool.Shadow++
	if multiple {
		e.MultiComparedToActual++
		actualPool.MultiActual++
		shadowPool.MultiShadow++
	}
	if selected != shadow {
		e.DifferentFromActual++
		if multiple {
			e.MultiDifferentFromActual++
		}
	}
}

func (e *GatePaceEntry) pool(name string) *GatePacePool {
	if e.Pools[name] == nil {
		e.Pools[name] = &GatePacePool{}
	}
	return e.Pools[name]
}
