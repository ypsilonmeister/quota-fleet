// Package criteria defines the single canonical grammar and parser for
// acceptance_criteria lines shared by registration validation and the evaluator.
package criteria

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	prefixFileExists   = "file_exists:"
	prefixFileNonEmpty = "file_nonempty:"
	prefixContains     = "contains:"
	prefixCommand      = "command:"

	containsSeparator = " :: "

	maxErrorRawBytes = 200
)

// Kind identifies the syntactic kind of an acceptance criterion line.
type Kind string

const (
	KindFreeform     Kind = "freeform"
	KindFileExists   Kind = "file_exists"
	KindFileNonEmpty Kind = "file_nonempty"
	KindContains     Kind = "contains"
	KindCommand      Kind = "command"
)

// Criterion holds a parsed acceptance criterion line.
type Criterion struct {
	Line    int // 1-based line number in raw input (0 when parsed standalone)
	Kind    Kind
	Raw     string // trimmed line text
	Path    string // file_exists, file_nonempty, contains
	Text    string // contains needle (untrimmed)
	Command string // command
}

// SyntaxError describes a malformed typed acceptance criterion line.
type SyntaxError struct {
	Line     int    // 1-based original line number (0 if standalone)
	Raw      string // trimmed offending line
	Kind     Kind
	Reason   string
	Expected string // e.g., "contains: <path> :: <text>"
}

// ParsedLine pairs a parsed Criterion with any SyntaxError found on that line.
type ParsedLine struct {
	Criterion Criterion
	Err       *SyntaxError
}

// Error formats the syntax error including the line number, sanitized quote of
// the offending line, reason, and expected syntax.
func (e *SyntaxError) Error() string {
	if e == nil {
		return ""
	}
	snippet := sanitizeQuoteSnippet(e.Raw, maxErrorRawBytes)
	if e.Line > 0 {
		return fmt.Sprintf("acceptance_criteria line %d (%q): %s (expected '%s')", e.Line, snippet, e.Reason, e.Expected)
	}
	return fmt.Sprintf("acceptance_criteria (%q): %s (expected '%s')", snippet, e.Reason, e.Expected)
}

// RedactedError formats the syntax error without quoting the offending line.
// Use when secret withholding is active so unscanned, matched, or allowed
// input values are never echoed.
func (e *SyntaxError) RedactedError() string {
	if e == nil {
		return ""
	}
	if e.Line > 0 {
		return fmt.Sprintf("acceptance_criteria line %d: %s (expected '%s')", e.Line, e.Reason, e.Expected)
	}
	return fmt.Sprintf("acceptance_criteria: %s (expected '%s')", e.Reason, e.Expected)
}

// EvaluatorEvidence returns the legacy evaluator failure evidence string so
// jobs evaluated at runtime preserve identical evidence text.
func (e *SyntaxError) EvaluatorEvidence() string {
	if e == nil {
		return ""
	}
	if e.Kind == KindContains && e.Reason == "invalid syntax" {
		return "typed contains: invalid syntax (expected '<path> :: <text>')"
	}
	return fmt.Sprintf("typed %s: %s", e.Kind, e.Reason)
}

// sanitizeQuoteSnippet makes raw strictly single-line by replacing ASCII
// control characters (< 0x20 and 0x7f, including bare \r) with spaces and caps
// the result at maxBytes on a UTF-8 rune boundary.
func sanitizeQuoteSnippet(raw string, maxBytes int) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x20 || c == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteByte(c)
		}
	}
	s := b.String()
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "..."
}

// Split splits raw acceptance criteria (one criterion per line) into trimmed
// non-empty criterion strings.
func Split(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	return out
}

// Parse splits raw acceptance criteria and parses each non-empty line,
// preserving its 1-based original line number across blank lines.
func Parse(raw string) []ParsedLine {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []ParsedLine
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		c, err := ParseLine(trimmed)
		c.Line = i + 1
		if err != nil {
			err.Line = i + 1
		}
		out = append(out, ParsedLine{Criterion: c, Err: err})
	}
	return out
}

// ParseLine parses a single acceptance criterion line. Leading and trailing
// whitespace is trimmed before matching typed prefixes.
func ParseLine(line string) (Criterion, *SyntaxError) {
	trimmed := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(trimmed, prefixFileExists):
		rest := strings.TrimPrefix(trimmed, prefixFileExists)
		p := strings.TrimSpace(rest)
		c := Criterion{Kind: KindFileExists, Raw: trimmed, Path: p}
		if p == "" {
			return c, &SyntaxError{
				Raw:      trimmed,
				Kind:     KindFileExists,
				Reason:   "empty path",
				Expected: "file_exists: <path>",
			}
		}
		return c, nil
	case strings.HasPrefix(trimmed, prefixFileNonEmpty):
		rest := strings.TrimPrefix(trimmed, prefixFileNonEmpty)
		p := strings.TrimSpace(rest)
		c := Criterion{Kind: KindFileNonEmpty, Raw: trimmed, Path: p}
		if p == "" {
			return c, &SyntaxError{
				Raw:      trimmed,
				Kind:     KindFileNonEmpty,
				Reason:   "empty path",
				Expected: "file_nonempty: <path>",
			}
		}
		return c, nil
	case strings.HasPrefix(trimmed, prefixContains):
		rest := strings.TrimPrefix(trimmed, prefixContains)
		c := Criterion{Kind: KindContains, Raw: trimmed}
		parts := strings.SplitN(rest, containsSeparator, 2)
		if len(parts) != 2 {
			return c, &SyntaxError{
				Raw:      trimmed,
				Kind:     KindContains,
				Reason:   "invalid syntax",
				Expected: "contains: <path> :: <text>",
			}
		}
		display := strings.TrimSpace(parts[0])
		needle := parts[1]
		c.Path = display
		c.Text = needle
		if needle == "" {
			return c, &SyntaxError{
				Raw:      trimmed,
				Kind:     KindContains,
				Reason:   "empty search text",
				Expected: "contains: <path> :: <text>",
			}
		}
		if display == "" {
			return c, &SyntaxError{
				Raw:      trimmed,
				Kind:     KindContains,
				Reason:   "empty path",
				Expected: "contains: <path> :: <text>",
			}
		}
		return c, nil
	case strings.HasPrefix(trimmed, prefixCommand):
		rest := strings.TrimPrefix(trimmed, prefixCommand)
		cmd := strings.TrimSpace(rest)
		c := Criterion{Kind: KindCommand, Raw: trimmed, Command: cmd}
		if cmd == "" {
			return c, &SyntaxError{
				Raw:      trimmed,
				Kind:     KindCommand,
				Reason:   "empty command",
				Expected: "command: <command>",
			}
		}
		return c, nil
	default:
		return Criterion{Kind: KindFreeform, Raw: trimmed}, nil
	}
}

// Validate parses raw and returns the first *SyntaxError encountered, or nil.
func Validate(raw string) error {
	for _, pl := range Parse(raw) {
		if pl.Err != nil {
			return pl.Err
		}
	}
	return nil
}
