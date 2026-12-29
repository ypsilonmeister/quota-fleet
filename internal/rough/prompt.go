package rough

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Self-report statuses parsed from agent output.
const (
	SelfReportDone         = "done"
	SelfReportIncomplete   = "incomplete"
	SelfReportBlocked      = "blocked"
	SelfReportImplicitDone = "implicit_done"
)

// SelfReport holds the parsed completion declaration from a Todo turn's output.
type SelfReport struct {
	Status   string
	Summary  string
	Explicit bool
}

const todoSelfReportTrailer = `When you finish this task, end your final response with these two marker lines (using one of done, incomplete, or blocked):
[QF_ITEM_STATUS: done]
[QF_ITEM_SUMMARY: <one-line summary of what you did or what is blocking>]`

// BuildTodoPrompt constructs the turn prompt for a Todo item, prepending any
// one-time manual handoffNote and appending the self-report marker trailer.
func BuildTodoPrompt(title, body, handoffNote string) string {
	var parts []string
	if note := strings.TrimSpace(handoffNote); note != "" {
		parts = append(parts, fmt.Sprintf("[Handoff Note from Owner]\n%s", note))
	}
	title = strings.TrimSpace(title)
	body = strings.TrimSpace(body)
	if title != "" && body != "" {
		parts = append(parts, fmt.Sprintf("Task: %s\n\n%s", title, body))
	} else if title != "" {
		parts = append(parts, fmt.Sprintf("Task: %s", title))
	} else if body != "" {
		parts = append(parts, body)
	}
	parts = append(parts, todoSelfReportTrailer)
	return strings.Join(parts, "\n\n") + "\n"
}

// BuildManualPrompt constructs the turn prompt for an owner-submitted manual prompt,
// prepending any one-time manual handoffNote.
func BuildManualPrompt(prompt, handoffNote string) string {
	prompt = strings.TrimSpace(prompt)
	if note := strings.TrimSpace(handoffNote); note != "" {
		return fmt.Sprintf("[Handoff Note from Owner]\n%s\n\n%s\n", note, prompt)
	}
	if prompt == "" {
		return ""
	}
	return prompt + "\n"
}

var (
	statusMarkerRe  = regexp.MustCompile(`(?i)^\s*\[QF_ITEM_STATUS:\s*(done|incomplete|blocked)\s*\]\s*$`)
	summaryMarkerRe = regexp.MustCompile(`(?i)^\s*\[QF_ITEM_SUMMARY:\s*(.*?)\s*\]\s*$`)
)

// ParseSelfReport scans trailing non-empty lines of a Todo run's output for
// [QF_ITEM_STATUS: done|incomplete|blocked] and [QF_ITEM_SUMMARY: ...].
// When no explicit status marker is present, it returns implicit_done with the
// last non-empty line truncated to 200 runes.
func ParseSelfReport(output string) SelfReport {
	normalized := strings.ReplaceAll(output, "\r\n", "\n")
	rawLines := strings.Split(normalized, "\n")

	var nonEmpty []string
	for _, line := range rawLines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	if len(nonEmpty) == 0 {
		return SelfReport{Status: SelfReportImplicitDone}
	}

	// Scan up to the last 20 non-empty lines from the bottom so trailing noise or
	// markdown fences don't hide the markers, while avoiding matching instructions echoed
	// near the top of the log.
	scanStart := len(nonEmpty) - 20
	if scanStart < 0 {
		scanStart = 0
	}
	var (
		status      string
		summary     string
		statusIdx   = -1
		summaryIdx  = -1
		summaryCont []string
	)
	for i := len(nonEmpty) - 1; i >= scanStart; i-- {
		line := nonEmpty[i]
		if status == "" {
			if m := statusMarkerRe.FindStringSubmatch(line); m != nil {
				status = strings.ToLower(strings.TrimSpace(m[1]))
				statusIdx = i
				continue
			}
		}
		if summary == "" {
			if m := summaryMarkerRe.FindStringSubmatch(line); m != nil {
				summary = strings.TrimSpace(m[1])
				summaryIdx = i
				continue
			}
		}
	}

	if status == "" {
		// Fallback: no explicit status marker; use the last non-empty line as summary.
		fallback := nonEmpty[len(nonEmpty)-1]
		if summary != "" {
			fallback = summary
		}
		return SelfReport{
			Status:   SelfReportImplicitDone,
			Summary:  truncateRunes(fallback, 200),
			Explicit: false,
		}
	}

	// If summary was opened with [QF_ITEM_SUMMARY: ... without closing bracket on the same line,
	// collect continuation lines up to closing ']'.
	if summaryIdx < 0 {
		for i := len(nonEmpty) - 1; i >= scanStart; i-- {
			if i == statusIdx {
				continue
			}
			line := nonEmpty[i]
			upper := strings.ToUpper(line)
			if strings.HasPrefix(upper, "[QF_ITEM_SUMMARY:") {
				rest := strings.TrimSpace(line[len("[QF_ITEM_SUMMARY:"):])
				summaryCont = append(summaryCont, rest)
				for j := i + 1; j < len(nonEmpty); j++ {
					if j == statusIdx {
						break
					}
					part := nonEmpty[j]
					if idx := strings.IndexByte(part, ']'); idx >= 0 {
						if before := strings.TrimSpace(part[:idx]); before != "" {
							summaryCont = append(summaryCont, before)
						}
						break
					}
					summaryCont = append(summaryCont, part)
				}
				summary = strings.TrimSpace(strings.Join(summaryCont, " "))
				break
			}
		}
	}

	if summary == "" {
		// Pick the last non-marker line as a helpful summary if summary tag was omitted.
		for i := len(nonEmpty) - 1; i >= 0; i-- {
			if i == statusIdx || i == summaryIdx {
				continue
			}
			summary = nonEmpty[i]
			break
		}
	}

	return SelfReport{
		Status:   status,
		Summary:  truncateRunes(summary, 500),
		Explicit: true,
	}
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}
