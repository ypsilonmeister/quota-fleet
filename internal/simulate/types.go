// Package simulate implements the read-only counterfactual policy replay engine
// for `quota-fleet simulate` (docs/29-simulate.md, Issue #112).
package simulate

import (
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
)

const (
	SchemaVersion = 1

	MissingSnapshotSkip         = "skip"
	MissingSnapshotCarryForward = "carry-forward"
	MissingSnapshotError        = "error"

	FormatModeRecorded = "recorded"
	FormatModePolicy   = "policy"
	FormatModeStrict   = "strict"

	BaselineRecorded = "recorded"
	BaselineConfig   = "config"
)

// ConfigOverrides captures CLI policy overrides applied onto the candidate config.
type ConfigOverrides struct {
	GateMode          string
	SelectorMode      string
	UsageFormat       string
	StaleAfter        *time.Duration
	GateCheckInterval *time.Duration
	PaceMode          string // "" | "off" | "shadow" | "apply"
	PaceUrgent        *float64
	PaceTie           *float64
	ReservePercents   map[string]float64
	ProjectBudgetMode string
}

// Options configures one simulation run.
type Options struct {
	From                time.Time
	To                  time.Time
	BaseConfig          *config.Config
	CandidateConfig     *config.Config
	CandidatePaceApply  bool
	SelectorTable       map[string]map[string][]selector.Candidate
	AltPoolOverrides    map[string][]string
	IgnoreCooldown      bool
	BaselineMode        string // recorded | config
	MissingSnapshotMode string // skip | carry-forward | error
	SnapshotFormatMode  string // recorded | policy | strict
	IncludeDetails      bool
	MaxDiffs            int
}

// Report is the versioned JSON output schema (schema_version: 1).
type Report struct {
	SchemaVersion           int                        `json:"schema_version"`
	Window                  WindowInfo                 `json:"window"`
	BaselineMode            string                     `json:"baseline_mode"`
	MissingSnapshotMode     string                     `json:"missing_snapshot_mode"`
	SnapshotFormatMode      string                     `json:"snapshot_format_mode"`
	PolicySummary           PolicySummaryDiff          `json:"policy_summary"`
	Coverage                CoverageReport             `json:"coverage"`
	FormatSummary           FormatSummaryReport        `json:"format_summary"`
	HoldRelease             HoldReleaseDiff            `json:"hold_release"`
	SelectedPool            SelectedPoolDiff           `json:"selected_pool"`
	WaitTime                WaitTimeDiff               `json:"wait_time"`
	ExecutionAndConsumption ExecutionConsumptionReport `json:"execution_and_consumption"`
	ByFormat                map[string]FormatBreakdown `json:"by_format,omitempty"`
	Diffs                   []RegistrationDiff         `json:"diffs,omitempty"`
	Assumptions             []string                   `json:"assumptions"`
	Uncertainties           []string                   `json:"uncertainties"`
	Warnings                []string                   `json:"warnings"`
}

type WindowInfo struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type PolicySummary struct {
	GateMode                 string              `json:"gate_mode"`
	SelectorMode             string              `json:"selector_mode"`
	UsageFormat              string              `json:"usage_format"`
	StaleAfterSeconds        int64               `json:"stale_after_seconds"`
	GateCheckIntervalSeconds int64               `json:"gate_check_interval_seconds"`
	PaceMode                 string              `json:"pace_mode"`
	PaceUrgent               float64             `json:"pace_urgent"`
	PaceTie                  float64             `json:"pace_tie"`
	ProjectBudgetMode        string              `json:"project_budget_mode"`
	CooldownIgnored          bool                `json:"cooldown_ignored,omitempty"`
	CustomSelectorTable      bool                `json:"custom_selector_table,omitempty"`
	AltPoolOverrides         map[string][]string `json:"alt_pool_overrides,omitempty"`
}

type PolicySummaryDiff struct {
	Baseline  PolicySummary `json:"baseline"`
	Candidate PolicySummary `json:"candidate"`
}

type GapReport struct {
	Start                 time.Time `json:"start"`
	End                   time.Time `json:"end"`
	DurationSeconds       float64   `json:"duration_seconds"`
	AffectedRegistrations int       `json:"affected_registrations"`
}

type FormatSpan struct {
	Format        string    `json:"format"`
	Start         time.Time `json:"start"`
	End           time.Time `json:"end"`
	Registrations int       `json:"registrations"`
}

type CoverageReport struct {
	TotalRegistrations        int          `json:"total_registrations"`
	ReplayedRegistrations     int          `json:"replayed_registrations"`
	SkippedNoAdmissionRequest int          `json:"skipped_no_admission_request"`
	SkippedUnobservedSnapshot int          `json:"skipped_unobserved_snapshot"`
	SkippedFormatMismatch     int          `json:"skipped_format_mismatch"`
	CarriedForwardDecisions   int          `json:"carried_forward_decisions"`
	ErrorFallbackDecisions    int          `json:"error_fallback_decisions"`
	InitialHeldBacklog        int          `json:"initial_held_backlog"`
	CoverageRatio             float64      `json:"coverage_ratio"`
	MissingSnapshotGaps       []GapReport  `json:"missing_snapshot_gaps"`
	FormatMismatchSpans       []FormatSpan `json:"format_mismatch_spans,omitempty"`
}

type FormatSummaryReport struct {
	MixedPeriod          bool         `json:"mixed_period"`
	FormatsSeen          []string     `json:"formats_seen"`
	Spans                []FormatSpan `json:"spans"`
	CrossFormatDecisions int          `json:"cross_format_decisions"`
}

type HoldCounts struct {
	Held               int `json:"held"`
	Released           int `json:"released"`
	StillHeld          int `json:"still_held"`
	CancelledWhileHeld int `json:"cancelled_while_held"`
	Rejected           int `json:"rejected"`
}

type HoldDelta struct {
	Held      int `json:"held"`
	Released  int `json:"released"`
	StillHeld int `json:"still_held"`
	Rejected  int `json:"rejected"`
}

type HoldTransitions struct {
	HeldToPass int `json:"held_to_pass"`
	PassToHeld int `json:"pass_to_held"`
	HeldInBoth int `json:"held_in_both"`
	PassInBoth int `json:"pass_in_both"`
}

type DistributionStats struct {
	Status      string   `json:"status"` // ok | unmeasurable
	SampleCount int      `json:"sample_count"`
	Min         *float64 `json:"min,omitempty"`
	P25         *float64 `json:"p25,omitempty"`
	Median      *float64 `json:"median,omitempty"`
	P75         *float64 `json:"p75,omitempty"`
	P90         *float64 `json:"p90,omitempty"`
	Max         *float64 `json:"max,omitempty"`
}

type ReleaseTimeDiff struct {
	ComparedCount  int               `json:"compared_count"`
	EarlierCount   int               `json:"earlier_count"`
	LaterCount     int               `json:"later_count"`
	UnchangedCount int               `json:"unchanged_count"`
	EstimatedCount int               `json:"estimated_count"`
	Distribution   DistributionStats `json:"distribution"`
}

type HoldReleaseDiff struct {
	Baseline               HoldCounts      `json:"baseline"`
	Candidate              HoldCounts      `json:"candidate"`
	Delta                  HoldDelta       `json:"delta"`
	Transitions            HoldTransitions `json:"transitions"`
	ReleaseTimeDiffSeconds ReleaseTimeDiff `json:"release_time_diff_seconds"`
}

type PoolCountDiff struct {
	Baseline  int `json:"baseline"`
	Candidate int `json:"candidate"`
	Delta     int `json:"delta"`
}

type PoolTransition struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Count int    `json:"count"`
}

type SelectedPoolDiff struct {
	ChangedCount   int                      `json:"changed_count"`
	UnchangedCount int                      `json:"unchanged_count"`
	ByPool         map[string]PoolCountDiff `json:"by_pool"`
	Transitions    []PoolTransition         `json:"transitions"`
}

type WaitDeltaSeconds struct {
	Median *float64 `json:"median,omitempty"`
	P90    *float64 `json:"p90,omitempty"`
	Max    *float64 `json:"max,omitempty"`
}

type HoldWaitSection struct {
	Baseline       DistributionStats `json:"baseline"`
	Candidate      DistributionStats `json:"candidate"`
	DeltaSeconds   WaitDeltaSeconds  `json:"delta_seconds"`
	HeldOnly       HeldOnlyWait      `json:"held_only"`
	EstimatedCount int               `json:"estimated_count"`
}

type HeldOnlyWait struct {
	Baseline  DistributionStats `json:"baseline"`
	Candidate DistributionStats `json:"candidate"`
}

type TotalWaitSection struct {
	Estimated      bool              `json:"estimated"`
	EstimationNote string            `json:"estimation_note"`
	Baseline       DistributionStats `json:"baseline"`
	Candidate      DistributionStats `json:"candidate"`
	DeltaSeconds   WaitDeltaSeconds  `json:"delta_seconds"`
}

type WaitTimeDiff struct {
	HoldWaitSeconds  HoldWaitSection  `json:"hold_wait_seconds"`
	TotalWaitSeconds TotalWaitSection `json:"total_wait_seconds"`
}

type ExecutionDurationSummary struct {
	RecordedCount     int `json:"recorded_count"`
	EstimatedCount    int `json:"estimated_count"`
	UnmeasurableCount int `json:"unmeasurable_count"`
}

type PoolConsumptionSummary struct {
	Status           string   `json:"status"` // ok | unmeasurable
	WeeklyPctSum     *float64 `json:"weekly_pct_sum,omitempty"`
	ShortPctSum      *float64 `json:"short_pct_sum,omitempty"`
	RecordedJobs     int      `json:"recorded_jobs"`
	EstimatedJobs    int      `json:"estimated_jobs"`
	UnmeasurableJobs int      `json:"unmeasurable_jobs"`
	Estimated        bool     `json:"estimated"`
}

type PoolConsumptionPair struct {
	Baseline  PoolConsumptionSummary `json:"baseline"`
	Candidate PoolConsumptionSummary `json:"candidate"`
}

type ExecutionConsumptionReport struct {
	ExecutionDuration ExecutionDurationSummary       `json:"execution_duration"`
	ConsumptionByPool map[string]PoolConsumptionPair `json:"consumption_by_pool"`
}

type FormatBreakdown struct {
	HoldRelease  HoldReleaseDiff  `json:"hold_release"`
	SelectedPool SelectedPoolDiff `json:"selected_pool"`
	WaitTime     WaitTimeDiff     `json:"wait_time"`
}

type SideOutcome struct {
	Held               bool       `json:"held"`
	StillHeld          bool       `json:"still_held,omitempty"`
	CancelledWhileHeld bool       `json:"cancelled_while_held,omitempty"`
	Rejected           bool       `json:"rejected,omitempty"`
	ReleasedAt         *time.Time `json:"released_at"`
	Pool               string     `json:"pool"`
	Agent              string     `json:"agent,omitempty"`
	Model              string     `json:"model,omitempty"`
	HoldWaitSeconds    *float64   `json:"hold_wait_seconds"`
	TotalWaitSeconds   *float64   `json:"total_wait_seconds,omitempty"`
	Reason             string     `json:"reason,omitempty"`
	ManualNotes        []string   `json:"manual_notes,omitempty"`
}

type RegistrationDiff struct {
	RegistrationID    string      `json:"registration_id"`
	RegisteredAt      time.Time   `json:"registered_at"`
	SnapshotFormat    string      `json:"snapshot_format"`
	Baseline          SideOutcome `json:"baseline"`
	Candidate         SideOutcome `json:"candidate"`
	Estimated         bool        `json:"estimated"`
	EstimationReasons []string    `json:"estimation_reasons"`
}
