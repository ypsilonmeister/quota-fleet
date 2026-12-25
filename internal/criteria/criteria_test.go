package criteria

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestValidateValidInputs(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace only", "   \n\t\r\n  "},
		{"freeform", "Tests pass and summary is accurate"},
		{"case sensitive prefix is freeform", "Contains: summary.md:: no spaces\nFile_exists:\nCommand:"},
		{"file_exists", "file_exists: summary.md"},
		{"file_exists no space after colon", "file_exists:summary.md"},
		{"file_nonempty", "file_nonempty: docs/out.md"},
		{"contains", "contains: summary.md :: #issuecomment"},
		{"contains no space after colon", "contains:a.txt :: ok"},
		{"contains multiple separators", "contains: a.txt :: foo :: bar"},
		{"contains leading spaces in text", "contains: a.txt ::   leading"},
		{"command", "command: go test ./..."},
		{"command no space after colon", "command:echo ok"},
		{"CRLF and blank lines", "\r\nfile_exists: a.txt\r\n\r\ncontains: a.txt :: ok\r\nfreeform line\r\n"},
		{"chain placeholder templates", "file_nonempty: {{verdict.path}}\ncontains: .qf-chain/{{run.id}}/design.md :: https://example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate(tc.raw); err != nil {
				t.Fatalf("Validate(%q) unexpected error: %v", tc.raw, err)
			}
		})
	}
}

func TestParseContainsPreservesUntrimmedText(t *testing.T) {
	parsed := Parse("contains: a.txt ::   leading :: inner")
	if len(parsed) != 1 || parsed[0].Err != nil {
		t.Fatalf("unexpected parse result: %+v", parsed)
	}
	c := parsed[0].Criterion
	if c.Kind != KindContains || c.Path != "a.txt" || c.Text != "  leading :: inner" {
		t.Fatalf("unexpected criterion: %+v", c)
	}
}

func TestValidateInvalidInputsAndEvidence(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantLine int
		wantKind Kind
		wantExp  string
		wantEv   string
		wantRaw  string
	}{
		{
			name:     "contains missing space before separator",
			raw:      "contains: summary.md:: #issuecomment",
			wantLine: 1,
			wantKind: KindContains,
			wantExp:  "contains: <path> :: <text>",
			wantEv:   "typed contains: invalid syntax (expected '<path> :: <text>')",
			wantRaw:  "contains: summary.md:: #issuecomment",
		},
		{
			name:     "contains missing space after separator",
			raw:      "contains: summary.md ::#issuecomment",
			wantLine: 1,
			wantKind: KindContains,
			wantExp:  "contains: <path> :: <text>",
			wantEv:   "typed contains: invalid syntax (expected '<path> :: <text>')",
			wantRaw:  "contains: summary.md ::#issuecomment",
		},
		{
			name:     "contains missing both spaces",
			raw:      "contains: summary.md::#issuecomment",
			wantLine: 1,
			wantKind: KindContains,
			wantExp:  "contains: <path> :: <text>",
			wantEv:   "typed contains: invalid syntax (expected '<path> :: <text>')",
			wantRaw:  "contains: summary.md::#issuecomment",
		},
		{
			name:     "contains missing separator",
			raw:      "contains: summary.md text",
			wantLine: 1,
			wantKind: KindContains,
			wantExp:  "contains: <path> :: <text>",
			wantEv:   "typed contains: invalid syntax (expected '<path> :: <text>')",
			wantRaw:  "contains: summary.md text",
		},
		{
			name:     "contains trailing separator",
			raw:      "contains: summary.md ::   ",
			wantLine: 1,
			wantKind: KindContains,
			wantExp:  "contains: <path> :: <text>",
			wantEv:   "typed contains: invalid syntax (expected '<path> :: <text>')",
			wantRaw:  "contains: summary.md ::",
		},
		{
			name:     "contains empty path",
			raw:      "contains:  :: text",
			wantLine: 1,
			wantKind: KindContains,
			wantExp:  "contains: <path> :: <text>",
			wantEv:   "typed contains: empty path",
			wantRaw:  "contains:  :: text",
		},
		{
			name:     "file_exists empty",
			raw:      "file_exists:",
			wantLine: 1,
			wantKind: KindFileExists,
			wantExp:  "file_exists: <path>",
			wantEv:   "typed file_exists: empty path",
			wantRaw:  "file_exists:",
		},
		{
			name:     "file_exists whitespace",
			raw:      "file_exists:   ",
			wantLine: 1,
			wantKind: KindFileExists,
			wantExp:  "file_exists: <path>",
			wantEv:   "typed file_exists: empty path",
			wantRaw:  "file_exists:",
		},
		{
			name:     "file_nonempty empty",
			raw:      "file_nonempty:",
			wantLine: 1,
			wantKind: KindFileNonEmpty,
			wantExp:  "file_nonempty: <path>",
			wantEv:   "typed file_nonempty: empty path",
			wantRaw:  "file_nonempty:",
		},
		{
			name:     "file_nonempty whitespace",
			raw:      "file_nonempty:   ",
			wantLine: 1,
			wantKind: KindFileNonEmpty,
			wantExp:  "file_nonempty: <path>",
			wantEv:   "typed file_nonempty: empty path",
			wantRaw:  "file_nonempty:",
		},
		{
			name:     "command empty",
			raw:      "command:",
			wantLine: 1,
			wantKind: KindCommand,
			wantExp:  "command: <command>",
			wantEv:   "typed command: empty command",
			wantRaw:  "command:",
		},
		{
			name:     "command whitespace",
			raw:      "command:   ",
			wantLine: 1,
			wantKind: KindCommand,
			wantExp:  "command: <command>",
			wantEv:   "typed command: empty command",
			wantRaw:  "command:",
		},
		{
			name:     "line number preserved across blank lines and CRLF",
			raw:      "file_exists: ok.txt\r\n\r\nfreeform\r\ncontains: summary.md:: #issuecomment\r\n",
			wantLine: 4,
			wantKind: KindContains,
			wantExp:  "contains: <path> :: <text>",
			wantEv:   "typed contains: invalid syntax (expected '<path> :: <text>')",
			wantRaw:  "contains: summary.md:: #issuecomment",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.raw)
			if err == nil {
				t.Fatalf("Validate(%q) = nil, want error", tc.raw)
			}
			var se *SyntaxError
			if !errors.As(err, &se) {
				t.Fatalf("error type = %T, want *SyntaxError", err)
			}
			if se.Line != tc.wantLine || se.Kind != tc.wantKind || se.Expected != tc.wantExp || se.Raw != tc.wantRaw {
				t.Fatalf("got %+v, want line=%d kind=%s expected=%q raw=%q", se, tc.wantLine, tc.wantKind, tc.wantExp, tc.wantRaw)
			}
			if ev := se.EvaluatorEvidence(); ev != tc.wantEv {
				t.Fatalf("EvaluatorEvidence() = %q, want %q", ev, tc.wantEv)
			}
			msg := se.Error()
			if !strings.Contains(msg, tc.wantRaw) || !strings.Contains(msg, tc.wantExp) {
				t.Fatalf("Error() = %q, missing raw or expected", msg)
			}
			redacted := se.RedactedError()
			if strings.Contains(redacted, tc.wantRaw) && tc.wantRaw != tc.wantKind.String()+":" {
				// Raw with payload must not appear in redacted error.
				t.Fatalf("RedactedError() = %q unexpectedly contains raw %q", redacted, tc.wantRaw)
			}
			if !strings.Contains(redacted, tc.wantExp) {
				t.Fatalf("RedactedError() = %q missing expected %q", redacted, tc.wantExp)
			}
		})
	}
}

func (k Kind) String() string { return string(k) }

func TestErrorSanitizationAndTruncation(t *testing.T) {
	// Bare CR and control characters become spaces; message remains strictly single-line.
	se := &SyntaxError{
		Line:     2,
		Raw:      "contains: a\rb\x00c\x1fd\x7fe",
		Kind:     KindContains,
		Reason:   "invalid syntax",
		Expected: "contains: <path> :: <text>",
	}
	msg := se.Error()
	if strings.ContainsAny(msg, "\r\n\x00\x1f\x7f") {
		t.Fatalf("Error() contains control chars: %q", msg)
	}
	if !strings.Contains(msg, "contains: a b c d e") {
		t.Fatalf("Error() did not sanitize control chars to spaces: %q", msg)
	}

	// Overlong multi-byte UTF-8 input is truncated on a rune boundary.
	longRaw := "contains: " + strings.Repeat("あ", 100)
	longSE := &SyntaxError{
		Line:     1,
		Raw:      longRaw,
		Kind:     KindContains,
		Reason:   "invalid syntax",
		Expected: "contains: <path> :: <text>",
	}
	longMsg := longSE.Error()
	if !utf8.ValidString(longMsg) {
		t.Fatalf("truncated Error() is not valid UTF-8: %q", longMsg)
	}
	if !strings.Contains(longMsg, "...") {
		t.Fatalf("expected truncation ellipsis in %q", longMsg)
	}

	// RedactedError never quotes raw payload.
	secret := "super-secret-value-12345"
	redSE := &SyntaxError{
		Line:     3,
		Raw:      "contains: " + secret,
		Kind:     KindContains,
		Reason:   "invalid syntax",
		Expected: "contains: <path> :: <text>",
	}
	if got := redSE.RedactedError(); strings.Contains(got, secret) || !strings.Contains(got, "line 3") || !strings.Contains(got, "contains: <path> :: <text>") {
		t.Fatalf("unexpected RedactedError(): %q", got)
	}
}
