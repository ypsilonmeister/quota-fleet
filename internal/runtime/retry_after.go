package runtime

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

const (
	// maxParsedRetryAfter caps clock-only times and minute/second-only relative
	// durations so short-unit or ambiguous values cannot stall a pool for days.
	maxParsedRetryAfter = 24 * time.Hour

	// maxExtendedParsedRetryAfter caps explicit dates and day/hour-unit relative
	// durations on trusted provider error lines (e.g. weekly resets expressed as
	// "Dec 4th, 2026 8:05 PM", "4 days ...", or "141h31m20s").
	maxExtendedParsedRetryAfter = 7 * 24 * time.Hour

	// minParsedRelativeDelay ignores sub-second relative delays (e.g. "0.001s"),
	// falling back to the configured cooldown backoff.
	minParsedRelativeDelay = time.Second

	// clockMinuteMargin pads minute-precision clock times (e.g. "try again at 8:05 PM")
	// by one minute because providers display minute granularity while the actual reset
	// may occur later within that minute.
	clockMinuteMargin = time.Minute

	// maxClockRolloverWindow allows a clock-only time (e.g. "try again at 2:05 AM"
	// printed at 11:10 PM) to roll over midnight for short rolling windows, while
	// still treating genuinely past clock times (e.g. "8:05 PM" at 9:00 PM) as past.
	maxClockRolloverWindow = 6 * time.Hour
)

type providerCueSet struct {
	abs *regexp.Regexp
	rel *regexp.Regexp
}

var providerRetryCues = map[string]providerCueSet{
	"codex": {
		abs: regexp.MustCompile(`(?i)\btry again at\s+`),
		rel: regexp.MustCompile(`(?i)\btry again in\s+`),
	},
	"claude": {
		abs: regexp.MustCompile(`(?i)\b(?:resets(?:\s+at)?|will reset(?:\s+at)?|try again at)\s+`),
		rel: regexp.MustCompile(`(?i)\b(?:resets in|will reset in|try again in)\s+`),
	},
	"agy": {
		abs: regexp.MustCompile(`(?i)\b(?:will reset at|resets(?:\s+at)?|retry at|try again at)\s+`),
		rel: regexp.MustCompile(`(?i)\b(?:resets in|will reset in|will reset after|reset after|retry in|retry after|try again in)\s+`),
	},
}

var (
	rfc3339PrefixRe     = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))`)
	monthDayTimeRe      = regexp.MustCompile(`(?i)^(Jan(?:uary)?|Feb(?:ruary)?|Mar(?:ch)?|Apr(?:il)?|May|Jun(?:e)?|Jul(?:y)?|Aug(?:ust)?|Sep(?:t(?:ember)?)?|Oct(?:ober)?|Nov(?:ember)?|Dec(?:ember)?)\s+(\d{1,2})(?:st|nd|rd|th)?(?:(?:,\s*|\s+)(\d{4}))?(?:,\s*|\s+at\s+|\s+)(\d{1,2})(?::(\d{2})(?::(\d{2}))?)?\s*(am|pm)?`)
	clockOnlyTimeRe     = regexp.MustCompile(`(?i)^(\d{1,2})(?::(\d{2})(?::(\d{2}))?)?\s*(am|pm)?`)
	parenTZPrefixRe     = regexp.MustCompile(`^\s*\(([^)]+)\)`)
	namedTZPrefixRe     = regexp.MustCompile(`(?i)^\s+(UTC|GMT)(?:\s|$|[.,;)\]}"'])`)
	unknownTZAbbrRe     = regexp.MustCompile(`^\s+[A-Z]{3,5}(?:\s|$|[.,;)\]}"'])`)
	relDurPartRe        = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)`)
	relDurSepRe         = regexp.MustCompile(`(?i)^(?:\s*,\s*(?:and\s+)?|\s+and\s+|\s+)`)
	jsonErrorEnvelopeRe = regexp.MustCompile(`(?i)^\s*(?:\{.*)?"(?:message|error|short_error|detail|details|reason|status|text)"\s*:\s*"`)
	trustedPrefixRe     = regexp.MustCompile(`(?i)^(?:\[?\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\]?\s*)?(?:(?:\[(?:error|err|warn|warning|fatal)\]|agy_error|(?:claude|codex|openai|anthropic|gemini|google|agy|api|http|rpc|status)?\s*(?:error|err|warn|warning|fatal)|claude|codex|openai|anthropic|gemini|agy|429|code\s*=)\s*(?:\(\d+\))?\s*[:\-]?\s*|[✗×✖⚠•!]\s*)*$`)
)

// isTrustedRetryAfterLine reports whether the text preceding a matched rate-limit
// signature looks like a genuine provider error line (or JSON error envelope) rather
// than prose, code, or log output quoting a provider error message.
func isTrustedRetryAfterLine(line string, matchStart int) bool {
	if matchStart <= 0 {
		return true
	}
	if matchStart > len(line) {
		return false
	}
	prefix := line[:matchStart]
	// Strip a trusted outer prefix (e.g. "AGY_ERROR: ") before a JSON error object.
	if brace := strings.IndexByte(prefix, '{'); brace > 0 {
		outer := strings.TrimSpace(prefix[:brace])
		if outer == "" || trustedPrefixRe.MatchString(outer) {
			prefix = prefix[brace:]
		}
	}
	if loc := jsonErrorEnvelopeRe.FindStringIndex(prefix); loc != nil {
		prefix = prefix[loc[1]:]
	}
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return true
	}
	return trustedPrefixRe.MatchString(prefix)
}

type parsedRetryAfter struct {
	RetryAfter     *time.Time
	clockTime      time.Time
	clockPrecision time.Duration
}

// parseProviderRetryAfter extracts a provider-reported retry-after timestamp from the
// matched rate-limit line (and up to two immediately following lines for multi-line
// messages). Only recognized provider phrasings are parsed; past, out-of-range, or
// unparseable values return parsedRetryAfter{} so the caller falls back to cooldown backoff.
func parseProviderRetryAfter(provider string, lines []string, matchIdx int, now time.Time, measuredReset *time.Time) parsedRetryAfter {
	cues, ok := providerRetryCues[provider]
	if !ok || matchIdx < 0 || matchIdx >= len(lines) {
		return parsedRetryAfter{}
	}
	end := matchIdx + 3
	if end > len(lines) {
		end = len(lines)
	}
	for i := matchIdx; i < end; i++ {
		line := lines[i]
		if i > matchIdx {
			if strings.TrimSpace(line) == "" || nonProviderOutput.MatchString(line) {
				break
			}
		}
		if t := parseLineRetryAfter(cues, line, now, measuredReset); t.RetryAfter != nil {
			return t
		}
	}
	return parsedRetryAfter{}
}

func parseLineRetryAfter(cues providerCueSet, line string, now time.Time, measuredReset *time.Time) parsedRetryAfter {
	if cues.abs != nil {
		for _, loc := range cues.abs.FindAllStringIndex(line, -1) {
			if t := parseAbsoluteRetryTime(line[loc[1]:], now, measuredReset); t.RetryAfter != nil {
				return t
			}
		}
	}
	if cues.rel != nil {
		for _, loc := range cues.rel.FindAllStringIndex(line, -1) {
			if t := parseRelativeRetryDuration(line[loc[1]:], now); t != nil {
				return parsedRetryAfter{RetryAfter: t}
			}
		}
	}
	return parsedRetryAfter{}
}

func hasTokenBoundary(s string) bool {
	if s == "" {
		return true
	}
	switch s[0] {
	case ' ', '\t', '\r', '\n', '.', ',', ';', ')', ']', '}', '"', '\'':
		return true
	default:
		return false
	}
}

func parseOptionalTrailingTZ(after string, defaultLoc *time.Location) (*time.Location, bool) {
	if !hasTokenBoundary(after) {
		return nil, false
	}
	if m := parenTZPrefixRe.FindStringSubmatchIndex(after); m != nil {
		tzName := strings.TrimSpace(after[m[2]:m[3]])
		if !hasTokenBoundary(after[m[1]:]) {
			return nil, false
		}
		loc, err := time.LoadLocation(tzName)
		if err != nil {
			return nil, false
		}
		return loc, true
	}
	if m := namedTZPrefixRe.FindStringSubmatch(after); m != nil {
		return time.UTC, true
	}
	if unknownTZAbbrRe.MatchString(after) {
		return nil, false
	}
	if defaultLoc == nil {
		return time.UTC, true
	}
	return defaultLoc, true
}

func parseClockParts(hourStr, minStr, secStr, ampm string) (int, int, int, bool) {
	ampm = strings.ToLower(ampm)
	if minStr == "" && ampm == "" {
		return 0, 0, 0, false
	}
	hour, err := strconv.Atoi(hourStr)
	if err != nil {
		return 0, 0, 0, false
	}
	min := 0
	if minStr != "" {
		min, err = strconv.Atoi(minStr)
		if err != nil || min < 0 || min > 59 {
			return 0, 0, 0, false
		}
	}
	sec := 0
	if secStr != "" {
		sec, err = strconv.Atoi(secStr)
		if err != nil || sec < 0 || sec > 59 {
			return 0, 0, 0, false
		}
	}
	if ampm != "" {
		if hour < 1 || hour > 12 {
			return 0, 0, 0, false
		}
		if ampm == "am" {
			if hour == 12 {
				hour = 0
			}
		} else {
			if hour != 12 {
				hour += 12
			}
		}
	} else {
		if hour < 0 || hour > 23 {
			return 0, 0, 0, false
		}
	}
	return hour, min, sec, true
}

func parseMonthName(s string) (time.Month, bool) {
	switch strings.ToLower(s) {
	case "jan", "january":
		return time.January, true
	case "feb", "february":
		return time.February, true
	case "mar", "march":
		return time.March, true
	case "apr", "april":
		return time.April, true
	case "may":
		return time.May, true
	case "jun", "june":
		return time.June, true
	case "jul", "july":
		return time.July, true
	case "aug", "august":
		return time.August, true
	case "sep", "sept", "september":
		return time.September, true
	case "oct", "october":
		return time.October, true
	case "nov", "november":
		return time.November, true
	case "dec", "december":
		return time.December, true
	default:
		return 0, false
	}
}

func parseAbsoluteRetryTime(rest string, now time.Time, measuredReset *time.Time) parsedRetryAfter {
	// 1. RFC3339 / ISO-8601 timestamp (explicit date -> up to 7d).
	if loc := rfc3339PrefixRe.FindStringSubmatchIndex(rest); loc != nil {
		if !hasTokenBoundary(rest[loc[1]:]) {
			return parsedRetryAfter{}
		}
		t, err := time.Parse(time.RFC3339Nano, rest[loc[2]:loc[3]])
		if err != nil {
			return parsedRetryAfter{}
		}
		return parsedRetryAfter{RetryAfter: acceptFutureTimeWithMargin(t, now, 0, maxExtendedParsedRetryAfter)}
	}

	// 2. Month + Day (+ optional Year) + Time (+ optional TZ) (explicit date -> up to 7d).
	if m := monthDayTimeRe.FindStringSubmatchIndex(rest); m != nil {
		sub := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return rest[m[2*i]:m[2*i+1]]
		}
		month, ok := parseMonthName(sub(1))
		if !ok {
			return parsedRetryAfter{}
		}
		day, err := strconv.Atoi(sub(2))
		if err != nil || day < 1 || day > 31 {
			return parsedRetryAfter{}
		}
		secStr := sub(6)
		hour, min, sec, ok := parseClockParts(sub(4), sub(5), secStr, sub(7))
		if !ok {
			return parsedRetryAfter{}
		}
		tzLoc, ok := parseOptionalTrailingTZ(rest[m[1]:], now.Location())
		if !ok {
			return parsedRetryAfter{}
		}
		precision := time.Second
		if secStr == "" {
			precision = time.Minute
		}
		yearStr := sub(3)
		if yearStr != "" {
			year, err := strconv.Atoi(yearStr)
			if err != nil {
				return parsedRetryAfter{}
			}
			t := time.Date(year, month, day, hour, min, sec, 0, tzLoc)
			if t.Year() != year || t.Month() != month || t.Day() != day {
				return parsedRetryAfter{}
			}
			return acceptClockRetryTime(t, now, precision, maxExtendedParsedRetryAfter, measuredReset)
		}
		nowInLoc := now.In(tzLoc)
		year := nowInLoc.Year()
		t := time.Date(year, month, day, hour, min, sec, 0, tzLoc)
		if t.Year() == year && t.Month() == month && t.Day() == day {
			if accepted := acceptClockRetryTime(t, now, precision, maxExtendedParsedRetryAfter, measuredReset); accepted.RetryAfter != nil {
				return accepted
			}
		}
		// Allow year rollover (e.g. "resets Jan 2, 12am" on Dec 30) only within 7d.
		nextYear := year + 1
		tNext := time.Date(nextYear, month, day, hour, min, sec, 0, tzLoc)
		if tNext.Year() == nextYear && tNext.Month() == month && tNext.Day() == day {
			return acceptClockRetryTime(tNext, now, precision, maxExtendedParsedRetryAfter, measuredReset)
		}
		return parsedRetryAfter{}
	}

	// 3. Clock-only time (+ optional TZ) (capped at 24h).
	if m := clockOnlyTimeRe.FindStringSubmatchIndex(rest); m != nil {
		sub := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return rest[m[2*i]:m[2*i+1]]
		}
		secStr := sub(3)
		hour, min, sec, ok := parseClockParts(sub(1), sub(2), secStr, sub(4))
		if !ok {
			return parsedRetryAfter{}
		}
		tzLoc, ok := parseOptionalTrailingTZ(rest[m[1]:], now.Location())
		if !ok {
			return parsedRetryAfter{}
		}
		precision := time.Second
		if secStr == "" {
			precision = time.Minute
		}
		nowInLoc := now.In(tzLoc)
		candidate := time.Date(nowInLoc.Year(), nowInLoc.Month(), nowInLoc.Day(), hour, min, sec, 0, tzLoc)
		accepted := acceptClockRetryTime(candidate, now, precision, maxParsedRetryAfter, measuredReset)
		if accepted.RetryAfter != nil || candidate.After(now) {
			return accepted
		}
		tomorrow := candidate.AddDate(0, 0, 1)
		if tomorrow.After(now) && tomorrow.Sub(now) <= maxClockRolloverWindow {
			return acceptClockRetryTime(tomorrow, now, precision, maxParsedRetryAfter, measuredReset)
		}
		return parsedRetryAfter{}
	}

	return parsedRetryAfter{}
}

func parseRelativeRetryDuration(rest string, now time.Time) *time.Time {
	remaining := rest
	var totalSeconds float64
	seen := map[string]bool{}
	matched := 0

	for {
		if matched > 0 {
			sep := relDurSepRe.FindStringIndex(remaining)
			if sep == nil {
				// Allow compact adjacent units like "2h15m30s".
				if len(remaining) == 0 || remaining[0] < '0' || remaining[0] > '9' {
					break
				}
			} else {
				next := remaining[sep[1]:]
				if relDurPartRe.FindStringIndex(next) == nil {
					break
				}
				remaining = next
			}
		}
		loc := relDurPartRe.FindStringSubmatchIndex(remaining)
		if loc == nil {
			break
		}
		afterPart := remaining[loc[1]:]
		if !hasTokenBoundary(afterPart) && !(len(afterPart) > 0 && afterPart[0] >= '0' && afterPart[0] <= '9') {
			return nil
		}
		val, err := strconv.ParseFloat(remaining[loc[2]:loc[3]], 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			return nil
		}
		unitKey, mult := normalizeDurationUnit(remaining[loc[4]:loc[5]])
		if unitKey == "" || seen[unitKey] {
			return nil
		}
		seen[unitKey] = true
		totalSeconds += val * mult
		remaining = remaining[loc[1]:]
		matched++
	}
	if matched == 0 || !hasTokenBoundary(remaining) {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(remaining)), "ago") {
		return nil
	}
	maxHorizon := maxParsedRetryAfter
	if seen["d"] || seen["h"] {
		maxHorizon = maxExtendedParsedRetryAfter
	}
	if totalSeconds <= 0 || totalSeconds > maxHorizon.Seconds() {
		return nil
	}
	d := time.Duration(math.Ceil(totalSeconds * float64(time.Second)))
	if d < minParsedRelativeDelay || d > maxHorizon {
		return nil
	}
	u := now.Add(d).UTC()
	return &u
}

func normalizeDurationUnit(raw string) (string, float64) {
	switch strings.ToLower(raw) {
	case "d", "day", "days":
		return "d", 86400
	case "h", "hr", "hrs", "hour", "hours":
		return "h", 3600
	case "m", "min", "mins", "minute", "minutes":
		return "m", 60
	case "s", "sec", "secs", "second", "seconds":
		return "s", 1
	default:
		return "", 0
	}
}

func acceptClockRetryTime(t, now time.Time, precision, maxHorizon time.Duration, measuredReset *time.Time) parsedRetryAfter {
	margin := time.Duration(0)
	if precision == time.Minute {
		margin = clockMinuteMargin
	}
	deadline := acceptFutureTimeWithMargin(t, now, margin, maxHorizon)
	// A future measured reset can confirm a displayed minute that has already started.
	if !t.After(now) && precision == time.Minute && measuredReset != nil &&
		measuredReset.After(now) && t.Equal(measuredReset.Truncate(precision)) {
		deadline = acceptFutureTimeWithMargin(t.Add(margin), now, 0, maxHorizon)
	}
	return parsedRetryAfter{
		RetryAfter:     deadline,
		clockTime:      t,
		clockPrecision: precision,
	}
}

func acceptFutureTimeWithMargin(t, now time.Time, margin, maxHorizon time.Duration) *time.Time {
	if !t.After(now) {
		return nil
	}
	if t.Sub(now) > maxHorizon {
		return nil
	}
	padded := t.Add(margin)
	if padded.Sub(now) > maxHorizon {
		padded = now.Add(maxHorizon)
	}
	u := padded.UTC()
	return &u
}
