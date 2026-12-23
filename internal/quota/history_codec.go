package quota

import (
	"encoding/json"
	"fmt"
	"time"
)

// Storage form of a usage snapshot for the input history (docs/29). Snapshot itself
// cannot be marshalled for storage: WeeklyAbsent is json:"-", so a missing weekly window
// would read back as 0% remaining. The collector block is not stored at all.

type historySnapshot struct {
	Format        string                 `json:"format"`
	SchemaVersion int                    `json:"schema_version"`
	GeneratedAt   time.Time              `json:"generated_at"`
	MeasuredAt    time.Time              `json:"measured_at"`
	Pools         map[string]historyPool `json:"pools"`
}

type historyPool struct {
	Status                  string     `json:"status"`
	Error                   string     `json:"error"`
	WeeklyAbsent            bool       `json:"weekly_absent"`
	WeeklyRemainingPercent  int        `json:"weekly_remaining_percent"`
	WeeklyResetAt           *time.Time `json:"weekly_reset_at"`
	WeeklyResetAtApprox     bool       `json:"weekly_reset_at_approx"`
	ShortApplicable         *bool      `json:"short_applicable"`
	ShortRemainingPercent   *int       `json:"short_remaining_percent"`
	ShortResetAt            *time.Time `json:"short_reset_at"`
	ShortResetAtApprox      bool       `json:"short_reset_at_approx"`
	ShortWindow             string     `json:"short_window"`
	ShortWeeklyRatioPercent *float64   `json:"short_weekly_ratio_percent"`
	ShortWeeklyRatioSource  string     `json:"short_weekly_ratio_source"`
	ShortNormalized         bool       `json:"short_normalized"`
	MeasuredAt              time.Time  `json:"measured_at"`
	ServiceStale            bool       `json:"service_stale"`
	FetchedAt               *time.Time `json:"fetched_at"`
}

// EncodeHistorySnapshot returns the canonical stored form of snap. The same content
// yields the same bytes.
func EncodeHistorySnapshot(snap *Snapshot) ([]byte, error) {
	if snap == nil {
		return nil, fmt.Errorf("encode history snapshot: nil snapshot")
	}
	dto := historySnapshot{
		Format:        snap.Format,
		SchemaVersion: snap.SchemaVersion,
		GeneratedAt:   snap.GeneratedAt,
		MeasuredAt:    snap.MeasuredAt,
		Pools:         make(map[string]historyPool, len(snap.Pools)),
	}
	for name, p := range snap.Pools {
		dto.Pools[name] = historyPool{
			Status:                  p.Status,
			Error:                   SanitizeCollectorError(p.Error),
			WeeklyAbsent:            p.WeeklyAbsent,
			WeeklyRemainingPercent:  p.WeeklyRemainingPercent,
			WeeklyResetAt:           p.WeeklyResetAt,
			WeeklyResetAtApprox:     p.WeeklyResetAtApprox,
			ShortApplicable:         p.ShortApplicable,
			ShortRemainingPercent:   p.ShortRemainingPercent,
			ShortResetAt:            p.ShortResetAt,
			ShortResetAtApprox:      p.ShortResetAtApprox,
			ShortWindow:             p.ShortWindow,
			ShortWeeklyRatioPercent: p.ShortWeeklyRatioPercent,
			ShortWeeklyRatioSource:  p.ShortWeeklyRatioSource,
			ShortNormalized:         p.ShortNormalized,
			MeasuredAt:              p.MeasuredAt,
			ServiceStale:            p.ServiceStale,
			FetchedAt:               p.FetchedAt,
		}
	}
	return json.Marshal(dto)
}

// DecodeHistorySnapshot restores a snapshot written by EncodeHistorySnapshot.
func DecodeHistorySnapshot(data []byte) (*Snapshot, error) {
	var dto historySnapshot
	if err := json.Unmarshal(data, &dto); err != nil {
		return nil, fmt.Errorf("decode history snapshot: %w", err)
	}
	snap := &Snapshot{
		Format:        dto.Format,
		SchemaVersion: dto.SchemaVersion,
		GeneratedAt:   dto.GeneratedAt,
		MeasuredAt:    dto.MeasuredAt,
		Pools:         make(map[string]PoolSnapshot, len(dto.Pools)),
	}
	for name, p := range dto.Pools {
		snap.Pools[name] = PoolSnapshot{
			Status:                  p.Status,
			Error:                   p.Error,
			WeeklyAbsent:            p.WeeklyAbsent,
			WeeklyRemainingPercent:  p.WeeklyRemainingPercent,
			WeeklyResetAt:           p.WeeklyResetAt,
			WeeklyResetAtApprox:     p.WeeklyResetAtApprox,
			ShortApplicable:         p.ShortApplicable,
			ShortRemainingPercent:   p.ShortRemainingPercent,
			ShortResetAt:            p.ShortResetAt,
			ShortResetAtApprox:      p.ShortResetAtApprox,
			ShortWindow:             p.ShortWindow,
			ShortWeeklyRatioPercent: p.ShortWeeklyRatioPercent,
			ShortWeeklyRatioSource:  p.ShortWeeklyRatioSource,
			ShortNormalized:         p.ShortNormalized,
			MeasuredAt:              p.MeasuredAt,
			ServiceStale:            p.ServiceStale,
			FetchedAt:               p.FetchedAt,
		}
	}
	return snap, nil
}
