package simulate

import (
	"errors"
	"sort"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

var errUnobservedGap = errors.New("unobserved snapshot gap")

type timelineSegment struct {
	Row        store.UsageSnapshotRow
	Start      time.Time
	End        time.Time
	Decoded    *quota.Snapshot
	DecodeErr  error
	ParseErr   error // non-nil when Row.Status == "error"
	LegacyProj *quota.Snapshot
}

type gapInterval struct {
	Start time.Time
	End   time.Time
}

// SnapshotLookup is the resolved usage snapshot and format metadata at timestamp t.
type SnapshotLookup struct {
	Snap             *quota.Snapshot
	SnapErr          error
	RecordedFormat   string
	EffectiveFormat  string
	InGap            bool
	GapIndex         int // index into Timeline.gaps when InGap is true, else -1
	GapEnd           time.Time
	FormatMismatch   bool
	CarriedForward   bool
	ErrorFallback    bool
	CrossFormat      bool
	EstimationReason string
}

// SnapshotTimeline maps any timestamp in [from, to) to the active recorded usage snapshot
// observation, unobserved gap, or carry-forward fallback (design.md §§2–3).
type SnapshotTimeline struct {
	from     time.Time
	to       time.Time
	segments []timelineSegment
	okRows   []int // indices into segments where Row.Status == "ok" and Decoded != nil
	gaps     []gapInterval
	spans    []FormatSpan
	formats  []string
}

// BuildSnapshotTimeline constructs coverage intervals, unobserved gaps, and format spans
// from sorted usage_snapshot_history rows.
func BuildSnapshotTimeline(from, to time.Time, rows []store.UsageSnapshotRow) *SnapshotTimeline {
	tl := &SnapshotTimeline{
		from: from.UTC(),
		to:   to.UTC(),
	}
	if len(rows) == 0 {
		tl.gaps = []gapInterval{{Start: tl.from, End: tl.to}}
		return tl
	}

	sorted := append([]store.UsageSnapshotRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].FirstSeenAt.Equal(sorted[j].FirstSeenAt) {
			return sorted[i].FirstSeenAt.Before(sorted[j].FirstSeenAt)
		}
		return sorted[i].ID < sorted[j].ID
	})

	tl.segments = make([]timelineSegment, 0, len(sorted))
	for i, r := range sorted {
		pollSec := r.PollSeconds
		if pollSec <= 0 {
			pollSec = 60
		}
		poll := time.Duration(pollSec) * time.Second

		start := r.FirstSeenAt.UTC()
		var end time.Time
		if i+1 < len(sorted) {
			nextStart := sorted[i+1].FirstSeenAt.UTC()
			if nextStart.Sub(r.LastSeenAt.UTC()) <= 2*poll {
				// Continuous observation across content change (design.md §2 Decision 2).
				end = nextStart
			} else {
				end = r.LastSeenAt.UTC().Add(poll)
				if end.After(nextStart) {
					end = nextStart
				}
			}
		} else {
			end = r.LastSeenAt.UTC().Add(poll)
		}
		if !end.After(start) {
			end = start.Add(poll)
		}

		seg := timelineSegment{
			Row:   r,
			Start: start,
			End:   end,
		}
		if r.Status == store.UsageHistoryError {
			code := r.ErrorCode
			if code == "" {
				code = quota.ReasonSnapshotError
			}
			seg.ParseErr = &quota.ParseError{Code: code, Err: errors.New(code)}
		} else if r.SnapshotJSON != "" {
			snap, err := quota.DecodeHistorySnapshot([]byte(r.SnapshotJSON))
			if err != nil {
				seg.DecodeErr = err
			} else {
				seg.Decoded = snap
				if normFormat(r.Format) == quota.FormatV1 {
					seg.LegacyProj = projectV1ToLegacy(snap)
				}
			}
		}

		idx := len(tl.segments)
		tl.segments = append(tl.segments, seg)
		if seg.Row.Status == store.UsageHistoryOK && seg.Decoded != nil {
			tl.okRows = append(tl.okRows, idx)
		}
	}

	// Compute unobserved gaps and format spans clipped to [from, to).
	cursor := tl.from
	seenFormats := make(map[string]struct{})
	for _, seg := range tl.segments {
		if !seg.End.After(tl.from) {
			continue
		}
		if !seg.Start.Before(tl.to) {
			break
		}
		covStart := seg.Start
		if covStart.Before(tl.from) {
			covStart = tl.from
		}
		covEnd := seg.End
		if covEnd.After(tl.to) {
			covEnd = tl.to
		}
		if covStart.After(cursor) {
			tl.gaps = append(tl.gaps, gapInterval{Start: cursor, End: covStart})
		}
		if covEnd.After(cursor) {
			cursor = covEnd
		}

		f := normFormat(seg.Row.Format)
		seenFormats[f] = struct{}{}
		if len(tl.spans) > 0 && tl.spans[len(tl.spans)-1].Format == f && !covStart.After(tl.spans[len(tl.spans)-1].End) {
			if covEnd.After(tl.spans[len(tl.spans)-1].End) {
				tl.spans[len(tl.spans)-1].End = covEnd
			}
		} else {
			tl.spans = append(tl.spans, FormatSpan{Format: f, Start: covStart, End: covEnd})
		}
	}
	if cursor.Before(tl.to) {
		tl.gaps = append(tl.gaps, gapInterval{Start: cursor, End: tl.to})
	}

	for _, f := range []string{quota.FormatLegacy, quota.FormatV1} {
		if _, ok := seenFormats[f]; ok {
			tl.formats = append(tl.formats, f)
		}
	}
	return tl
}

func normFormat(f string) string {
	if f == quota.FormatV1 {
		return quota.FormatV1
	}
	return quota.FormatLegacy
}

// projectV1ToLegacy adapts a Schema v1 Snapshot for evaluation under Legacy gate rules
// without misclassifying collector error + WeeklyAbsent as 0% exhaustion (design.md §3).
func projectV1ToLegacy(snap *quota.Snapshot) *quota.Snapshot {
	if snap == nil {
		return nil
	}
	cp := *snap
	cp.Format = quota.FormatLegacy
	if cp.MeasuredAt.IsZero() {
		cp.MeasuredAt = cp.GeneratedAt
	}
	cp.Pools = make(map[string]quota.PoolSnapshot, len(snap.Pools))
	for name, ps := range snap.Pools {
		if ps.EffectiveStatus() == quota.PoolEntryStatusError {
			if ps.WeeklyAbsent {
				// Omit so Legacy evaluates as pool_not_found rather than 0% exhausted.
				continue
			}
			ps.ServiceStale = true
		}
		cp.Pools[name] = ps
	}
	return &cp
}

// Gaps returns the unobserved gap intervals clipped to [from, to).
func (tl *SnapshotTimeline) Gaps() []gapInterval {
	return tl.gaps
}

// Spans returns the observed format spans clipped to [from, to).
func (tl *SnapshotTimeline) Spans() []FormatSpan {
	out := make([]FormatSpan, len(tl.spans))
	copy(out, tl.spans)
	return out
}

// FormatsSeen returns the distinct observed snapshot formats in canonical order.
func (tl *SnapshotTimeline) FormatsSeen() []string {
	out := make([]string, len(tl.formats))
	copy(out, tl.formats)
	return out
}

// CoverageRatio returns the fraction of [from, to) covered by recorded observations.
func (tl *SnapshotTimeline) CoverageRatio() float64 {
	total := tl.to.Sub(tl.from).Seconds()
	if total <= 0 {
		return 1.0
	}
	var gapSec float64
	for _, g := range tl.gaps {
		gapSec += g.End.Sub(g.Start).Seconds()
	}
	covered := total - gapSec
	if covered < 0 {
		return 0
	}
	return covered / total
}

// ChangeTimes returns all distinct observation transition timestamps strictly inside (from, to).
func (tl *SnapshotTimeline) ChangeTimes() []time.Time {
	seen := make(map[int64]struct{})
	var out []time.Time
	add := func(t time.Time) {
		if !t.After(tl.from) || !t.Before(tl.to) {
			return
		}
		ns := t.UnixNano()
		if _, ok := seen[ns]; ok {
			return
		}
		seen[ns] = struct{}{}
		out = append(out, t)
	}
	for _, seg := range tl.segments {
		add(seg.Start)
		add(seg.End)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

// At resolves the snapshot observation at time t under the requested policy format,
// missing-snapshot mode, and snapshot-format mode.
func (tl *SnapshotTimeline) At(t time.Time, policyFormat, missingMode, formatMode string) SnapshotLookup {
	t = t.UTC()
	policyFormat = normFormat(policyFormat)

	// Binary search for the last segment with Start <= t.
	idx := sort.Search(len(tl.segments), func(i int) bool {
		return tl.segments[i].Start.After(t)
	}) - 1

	if idx >= 0 && t.Before(tl.segments[idx].End) {
		seg := &tl.segments[idx]
		recFmt := normFormat(seg.Row.Format)
		return tl.resolveSegment(seg, recFmt, policyFormat, formatMode)
	}

	// t falls in an unobserved gap.
	gapIdx, gapEnd := tl.findGap(t)
	res := SnapshotLookup{
		EffectiveFormat: policyFormat,
		InGap:           true,
		GapIndex:        gapIdx,
		GapEnd:          gapEnd,
	}

	switch missingMode {
	case MissingSnapshotCarryForward:
		res.CarriedForward = true
		res.EstimationReason = "carry_forward_snapshot"
		if prev := tl.latestOKBefore(t); prev != nil {
			recFmt := normFormat(prev.Row.Format)
			resolved := tl.resolveSegment(prev, recFmt, policyFormat, formatMode)
			resolved.InGap = true
			resolved.GapIndex = gapIdx
			resolved.GapEnd = gapEnd
			resolved.CarriedForward = true
			if resolved.EstimationReason == "" {
				resolved.EstimationReason = "carry_forward_snapshot"
			}
			return resolved
		}
		res.SnapErr = errUnobservedGap
		return res
	case MissingSnapshotError:
		res.ErrorFallback = true
		res.SnapErr = errUnobservedGap
		res.EstimationReason = "unobserved_as_error"
		return res
	default: // skip
		return res
	}
}

func (tl *SnapshotTimeline) resolveSegment(seg *timelineSegment, recFmt, policyFormat, formatMode string) SnapshotLookup {
	res := SnapshotLookup{
		RecordedFormat: recFmt,
		GapIndex:       -1,
	}

	switch formatMode {
	case FormatModeStrict:
		res.EffectiveFormat = policyFormat
		if recFmt != policyFormat {
			res.FormatMismatch = true
			return res
		}
	case FormatModePolicy:
		res.EffectiveFormat = policyFormat
	default: // recorded
		res.EffectiveFormat = recFmt
	}

	// Recorded read/parse error row is always passed as SnapshotErr (never treated as unobserved).
	if seg.Row.Status == store.UsageHistoryError {
		res.SnapErr = seg.ParseErr
		if res.EffectiveFormat != recFmt {
			res.CrossFormat = true
			res.EstimationReason = crossFormatReason(recFmt, res.EffectiveFormat)
		}
		return res
	}
	if seg.DecodeErr != nil {
		res.SnapErr = &quota.ParseError{Code: quota.ReasonSnapshotError, Err: seg.DecodeErr}
		return res
	}

	if res.EffectiveFormat != recFmt {
		res.CrossFormat = true
		res.EstimationReason = crossFormatReason(recFmt, res.EffectiveFormat)
		if recFmt == quota.FormatV1 && res.EffectiveFormat == quota.FormatLegacy {
			res.Snap = seg.LegacyProj
			return res
		}
	}
	res.Snap = seg.Decoded
	return res
}

func crossFormatReason(fromFmt, toFmt string) string {
	if fromFmt == quota.FormatLegacy && toFmt == quota.FormatV1 {
		return "cross_format_legacy_to_v1"
	}
	return "cross_format_v1_to_legacy"
}

func (tl *SnapshotTimeline) findGap(t time.Time) (int, time.Time) {
	for i, g := range tl.gaps {
		if !t.Before(g.Start) && t.Before(g.End) {
			return i, g.End
		}
	}
	return -1, tl.to
}

func (tl *SnapshotTimeline) latestOKBefore(t time.Time) *timelineSegment {
	pos := sort.Search(len(tl.okRows), func(i int) bool {
		return tl.segments[tl.okRows[i]].Start.After(t)
	}) - 1
	if pos < 0 {
		return nil
	}
	return &tl.segments[tl.okRows[pos]]
}
