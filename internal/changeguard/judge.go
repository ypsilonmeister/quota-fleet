package changeguard

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	// EvidenceSchema names the saved form of one judgement.
	EvidenceSchema  = "qf.change-guard/1"
	maxViolations   = 100
	maxSummaryLines = 20
)

// Rules of a violation.
const (
	RuleForbidden    = "forbidden_path"
	RuleNotAllowed   = "not_allowed_path"
	RuleMaxFiles     = "max_files_changed"
	RuleMaxLines     = "max_diff_lines"
	RuleUnmeasurable = "lines_unmeasurable"
)

// File is one changed path, merged over the observations.
type File struct {
	Path string
	// Kind is the git status letter of the first observation that saw the path.
	Kind string
	// Lines is the largest added plus deleted count of the observations.
	Lines        int
	Unmeasurable bool
	Observations []string
}

// Changes is the parsed result of an inspection.
type Changes struct {
	Commits []string
	Files   map[string]*File
}

// Violation is one broken constraint. Path is quoted with strconv.Quote when it is not
// plain text.
type Violation struct {
	Path        string `json:"path,omitempty"`
	Rule        string `json:"rule"`
	Pattern     string `json:"pattern,omitempty"`
	Change      string `json:"change,omitempty"`
	Observation string `json:"observation,omitempty"`
}

// Evidence is the saved record of one judgement. It holds no file content.
type Evidence struct {
	Schema          string      `json:"schema"`
	BaseSHA         string      `json:"base_sha,omitempty"`
	Commits         []string    `json:"commits,omitempty"`
	Files           int         `json:"files"`
	Lines           int         `json:"lines"`
	ViolationsTotal int         `json:"violations_total"`
	Violations      []Violation `json:"violations,omitempty"`
	// Code and Reason describe an inspection that could not judge.
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
}

var errMalformed = errors.New("malformed inspection output")

func parse(out string) (*Changes, error) {
	c := &Changes{Files: map[string]*File{}}
	next := 0
	for {
		header, rest, ok := strings.Cut(out, "\n")
		if !ok || !strings.HasPrefix(header, headerPrefix) {
			return nil, errMalformed
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(header, headerPrefix), " ")
		if !ok {
			return nil, errMalformed
		}
		if name == "unavailable" && next == 0 {
			return nil, &Unavailable{Reason: value}
		}
		size, err := strconv.Atoi(value)
		if err != nil || size < 0 || size > len(rest) {
			return nil, errMalformed
		}
		if name == "end" {
			if next != len(sections) || size != 0 || rest != "" {
				return nil, errMalformed
			}
			return c, nil
		}
		if next >= len(sections) || name != sections[next] {
			return nil, errMalformed
		}
		next++
		body := rest[:size]
		out = rest[size:]
		switch name {
		case "checked":
			c.Commits = strings.Fields(body)
		case "nested":
			items, err := records(body)
			if err != nil {
				return nil, err
			}
			for _, p := range items {
				f := c.file(p, "A", "untracked")
				f.Unmeasurable = true
			}
		default:
			if err := c.addDiff(body, name); err != nil {
				return nil, err
			}
		}
	}
}

func records(body string) ([]string, error) {
	if body == "" {
		return nil, nil
	}
	if !strings.HasSuffix(body, "\x00") {
		return nil, errMalformed
	}
	return strings.Split(strings.TrimSuffix(body, "\x00"), "\x00"), nil
}

func (c *Changes) file(p, kind, observation string) *File {
	f := c.Files[p]
	if f == nil {
		f = &File{Path: p, Kind: kind}
		c.Files[p] = f
	}
	if !slices.Contains(f.Observations, observation) {
		f.Observations = append(f.Observations, observation)
	}
	return f
}

// addDiff reads "--raw --numstat -z --no-renames" output: ":meta\0path\0" records and
// "added\tdeleted\tpath\0" records.
func (c *Changes) addDiff(body, observation string) error {
	items, err := records(body)
	if err != nil {
		return err
	}
	for i := 0; i < len(items); i++ {
		item := items[i]
		switch {
		case item == "":
		case strings.HasPrefix(item, ":"):
			meta := strings.Fields(item)
			if len(meta) != 5 || i+1 >= len(items) || items[i+1] == "" {
				return errMalformed
			}
			i++
			c.file(items[i], meta[4][:1], observation)
		default:
			parts := strings.SplitN(item, "\t", 3)
			if len(parts) != 3 || parts[2] == "" {
				return errMalformed
			}
			f := c.file(parts[2], "M", observation)
			if parts[0] == "-" && parts[1] == "-" {
				f.Unmeasurable = true
				continue
			}
			added, err1 := strconv.Atoi(parts[0])
			deleted, err2 := strconv.Atoi(parts[1])
			if err1 != nil || err2 != nil || added < 0 || deleted < 0 {
				return errMalformed
			}
			f.Lines = max(f.Lines, added+deleted)
		}
	}
	return nil
}

// displayPath keeps plain paths readable and quotes the rest.
func displayPath(p string) string {
	q := strconv.Quote(p)
	if q[1:len(q)-1] == p && !strings.Contains(p, " ") {
		return p
	}
	return q
}

// Judge applies the declaration to the changes.
func Judge(g *Guard, base string, c *Changes) *Evidence {
	ev := &Evidence{Schema: EvidenceSchema, BaseSHA: base, Commits: c.Commits, Files: len(c.Files)}
	paths := make([]string, 0, len(c.Files))
	for p := range c.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var found []Violation
	for _, p := range paths {
		f := c.Files[p]
		ev.Lines += f.Lines
		add := func(rule, pattern string) {
			found = append(found, Violation{Path: displayPath(p), Rule: rule, Pattern: pattern,
				Change: f.Kind, Observation: strings.Join(f.Observations, ",")})
		}
		if pattern := firstMatch(g.ForbiddenPaths, p); pattern != "" {
			add(RuleForbidden, pattern)
		} else if len(g.AllowedPaths) > 0 && firstMatch(g.AllowedPaths, p) == "" {
			add(RuleNotAllowed, "")
		}
		if g.MaxDiffLines != nil && f.Unmeasurable {
			add(RuleUnmeasurable, "")
		}
	}
	if g.MaxFilesChanged != nil && ev.Files > *g.MaxFilesChanged {
		found = append(found, Violation{Rule: RuleMaxFiles})
	}
	if g.MaxDiffLines != nil && ev.Lines > *g.MaxDiffLines {
		found = append(found, Violation{Rule: RuleMaxLines})
	}
	ev.ViolationsTotal = len(found)
	ev.Violations = found[:min(len(found), maxViolations)]
	return ev
}

// Passed reports a judgement without violations.
func (e *Evidence) Passed() bool { return e.Code == "" && e.ViolationsTotal == 0 }

// Summary is the one line that leads last_error.
func (e *Evidence) Summary() string {
	if e.ViolationsTotal == 0 {
		return ""
	}
	v := e.Violations[0]
	s := "rule=" + v.Rule
	if v.Path != "" {
		s += " path=" + v.Path
	}
	return fmt.Sprintf("%s (%d violations)", s, e.ViolationsTotal)
}

// Text is the report for result_text.
func (e *Evidence) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "base: %s\nfiles: %d\nlines: %d\nviolations: %d", e.BaseSHA, e.Files, e.Lines, e.ViolationsTotal)
	for i, v := range e.Violations {
		if i == maxSummaryLines {
			fmt.Fprintf(&b, "\n... %d more", e.ViolationsTotal-i)
			break
		}
		fmt.Fprintf(&b, "\n- rule=%s", v.Rule)
		if v.Path != "" {
			fmt.Fprintf(&b, " path=%s change=%s observed=%s", v.Path, v.Change, v.Observation)
		}
		if v.Pattern != "" {
			fmt.Fprintf(&b, " pattern=%s", v.Pattern)
		}
	}
	return b.String()
}
