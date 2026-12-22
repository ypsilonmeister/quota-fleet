// Package secretscan finds secrets in registration input and in the changes of a pull
// request without any model (docs/28). It performs no I/O, and no type it returns holds a
// matched value, so a caller cannot record one by mistake.
package secretscan

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode/utf8"
)

// Phase is where a scan runs; some rules apply to one phase only.
type Phase string

const (
	PhaseRegister Phase = "register"
	PhasePublish  Phase = "publish"
)

// Sources of an Input.
const (
	SourceField         = "field"
	SourceDiff          = "diff"
	SourceCommitDiff    = "commit_diff"
	SourceCommitMessage = "commit_message"
	SourceFileName      = "file_name"
	SourcePRTitle       = "pr_title"
	SourcePRBody        = "pr_body"
)

// Built-in rule names.
const (
	RulePrivateKey   = "private-key"
	RuleAssignment   = "secret-assignment"
	RuleURL          = "url-credentials"
	RuleKnownValue   = "known-value"
	RuleInternalHost = "internal-host"
	RuleEnvFile      = "env-file"
	// RuleIncomplete names the allowance of a range that could not be scanned.
	RuleIncomplete = "scan-incomplete"
)

const (
	// Withheld replaces a name that itself matches a rule.
	Withheld = "[withheld]"
	// MaxBlocked bounds the findings a Result keeps; BlockedTotal counts all of them.
	MaxBlocked = 100
	// MinKnownValue keeps short known values from matching by chance.
	MinKnownValue = 12
)

// Input is one piece of text. Name is a field path or a file path.
type Input struct {
	Source string
	Name   string
	Commit string
	// Repo is set on file changes, so that an env file is reported and allowed per
	// repository.
	Repo  string
	Lines []Line
}

// Line is one line. A Context line of a diff is not reported on its own.
type Line struct {
	No      int
	Text    string
	Context bool
}

// TextInput splits text into the lines of one input.
func TextInput(source, name, text string) Input {
	in := Input{Source: source, Name: name}
	for i, line := range strings.Split(text, "\n") {
		in.Lines = append(in.Lines, Line{No: i + 1, Text: strings.TrimSuffix(line, "\r")})
	}
	return in
}

// Finding locates a match. It holds no part of the matched text.
type Finding struct {
	Rule        string `json:"rule"`
	Source      string `json:"source"`
	Name        string `json:"name"`
	Commit      string `json:"commit,omitempty"`
	Line        int    `json:"line"`
	Column      int    `json:"column"`
	Fingerprint string `json:"fingerprint"`
	// path tells files apart when Name is withheld.
	path string
}

// Path is the unredacted name. It is for comparing findings and must not be recorded.
func (f Finding) Path() string { return f.path }

// Result is the outcome of a scan.
type Result struct {
	Blocked      []Finding // the first MaxBlocked findings that are not allowed
	BlockedTotal int
	AllowedTotal int
}

// Rule is a custom rule from the configuration. Empty Phases means both.
type Rule struct {
	ID      string
	Pattern string
	Phases  []string
}

// Options configures a Scanner.
type Options struct {
	// Key is the HMAC key of fingerprints.
	Key           []byte
	KnownValues   []string
	InternalHosts []string
	Rules         []Rule
}

// Scanner matches the built-in and configured rules.
type Scanner struct {
	key    []byte
	known  []string
	hosts  []*regexp.Regexp
	custom []customRule
}

type customRule struct {
	id       string
	re       *regexp.Regexp
	register bool
	publish  bool
}

type builtin struct {
	name string
	// hints are literals of which one must occur (in the lower-cased line).
	hints []string
	// re captures the value in its first group.
	re *regexp.Regexp
}

const before = `(?:^|[^A-Za-z0-9])`

var builtins = []builtin{
	{"github-token", []string{"gh", "github_pat_"}, regexp.MustCompile(before + `(gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,})`)},
	{"anthropic-key", []string{"sk-ant-"}, regexp.MustCompile(before + `(sk-ant-[A-Za-z0-9_-]{20,})`)},
	{"openai-key", []string{"sk-"}, regexp.MustCompile(before + `(sk-(?:(?:proj|svcacct|admin)-[A-Za-z0-9_-]{32,}|[A-Za-z0-9]{32,}))`)},
	{"google-api-key", []string{"aiza"}, regexp.MustCompile(before + `(AIza[A-Za-z0-9_-]{35})`)},
	{"aws-access-key", []string{"akia", "asia"}, regexp.MustCompile(before + `((?:AKIA|ASIA)[0-9A-Z]{16})(?:$|[^0-9A-Z])`)},
	{"slack-token", []string{"xox"}, regexp.MustCompile(before + `(xox[abprs]-[A-Za-z0-9-]{10,})`)},
	{"slack-webhook", []string{"hooks.slack.com/"}, regexp.MustCompile(`(hooks\.slack\.com/services/[A-Za-z0-9_/]{20,})`)},
}

var (
	urlPattern = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^\s/:@"'<>]*:([^\s/@"']+)@[^\s/"']+)`)
	// The name ends in a secret word; the value is quoted or a run without separators.
	assignPattern = regexp.MustCompile(`(?i)(?:token|secret|password|passwd|api[_-]?key|access[_-]?key|secret[_-]?key)` +
		`["']?[ \t]*(?::=|=|:)[ \t]*(?:"([^"]{16,})"|'([^']{16,})'|([^\s"',;]{16,}))`)
	assignHints = []string{"token", "secret", "passw", "key"}
	// An unquoted value like these is code, not a literal.
	selectorPattern = regexp.MustCompile(`^[&*!]?[A-Za-z_]+(?:\.[A-Za-z_]+)+$`)

	keyBegin = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	keyEnd   = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)

	ruleID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

func reserved(id string) bool {
	switch id {
	case RulePrivateKey, RuleAssignment, RuleURL, RuleKnownValue, RuleInternalHost, RuleEnvFile, RuleIncomplete:
		return true
	}
	return slices.ContainsFunc(builtins, func(b builtin) bool { return b.name == id })
}

// ValidateRules checks custom rules. Errors never quote a pattern.
func ValidateRules(rules []Rule) error {
	_, err := compileRules(rules)
	return err
}

func compileRules(rules []Rule) ([]customRule, error) {
	var out []customRule
	seen := map[string]bool{}
	for i, r := range rules {
		if !ruleID.MatchString(r.ID) || reserved(r.ID) || seen[r.ID] {
			return nil, fmt.Errorf("rules[%d].id must be a unique name that is not a built-in rule", i)
		}
		seen[r.ID] = true
		parsed, err := syntax.Parse(r.Pattern, syntax.Perl)
		if err != nil || r.Pattern == "" {
			return nil, fmt.Errorf("rules[%d].pattern is not a valid regular expression", i)
		}
		if matchesNewline(parsed) {
			return nil, fmt.Errorf("rules[%d].pattern must not match a newline", i)
		}
		c := customRule{id: r.ID, re: regexp.MustCompile(r.Pattern), register: len(r.Phases) == 0, publish: len(r.Phases) == 0}
		for _, p := range r.Phases {
			switch Phase(p) {
			case PhaseRegister:
				c.register = true
			case PhasePublish:
				c.publish = true
			default:
				return nil, fmt.Errorf("rules[%d].phases must be register or publish", i)
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func matchesNewline(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpLiteral:
		if slices.Contains(re.Rune, '\n') {
			return true
		}
	case syntax.OpCharClass:
		for i := 0; i+1 < len(re.Rune); i += 2 {
			if re.Rune[i] <= '\n' && '\n' <= re.Rune[i+1] {
				return true
			}
		}
	case syntax.OpAnyChar:
		return true
	}
	return slices.ContainsFunc(re.Sub, matchesNewline)
}

// New builds a scanner.
func New(o Options) (*Scanner, error) {
	if len(o.Key) == 0 {
		return nil, errors.New("secretscan: a fingerprint key is required")
	}
	custom, err := compileRules(o.Rules)
	if err != nil {
		return nil, err
	}
	s := &Scanner{key: slices.Clone(o.Key), custom: custom}
	for _, v := range o.KnownValues {
		if len(v) >= MinKnownValue && !slices.Contains(s.known, v) {
			s.known = append(s.known, v)
		}
	}
	for _, h := range o.InternalHosts {
		if h = strings.TrimSpace(h); h != "" {
			s.hosts = append(s.hosts, regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9.-])(`+regexp.QuoteMeta(h)+`)(?:$|\.$|\.[^A-Za-z0-9-]|[^A-Za-z0-9.-])`))
		}
	}
	return s, nil
}

// Fingerprint identifies a value under a rule.
func (s *Scanner) Fingerprint(rule, value string) string {
	return Fingerprint(s.key, rule, value)
}

// Fingerprint is HMAC-SHA256(key, rule || 0x00 || value), truncated to 16 bytes.
func Fingerprint(key []byte, rule, value string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(rule))
	m.Write([]byte{0})
	m.Write([]byte(value))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

type match struct {
	rule, value string
	line, col   int
}

// Walk passes every match to emit, one at a time and without omission. It knows neither
// allowances nor limits. An error comes from ctx or emit only, and then what was emitted
// must not be used for a decision.
func (s *Scanner) Walk(ctx context.Context, p Phase, emit func(Finding) error, in ...Input) error {
	for _, input := range in {
		matches, err := s.matchInput(ctx, p, input)
		if err != nil {
			return err
		}
		name := input.Name
		if name != "" {
			named, err := s.matchInput(ctx, p, Input{Source: SourceFileName, Lines: []Line{{No: 1, Text: name}}})
			if err != nil {
				return err
			}
			if len(named) > 0 {
				name = Withheld
			}
		}
		if p == PhasePublish && input.Repo != "" && (input.Source == SourceDiff || input.Source == SourceCommitDiff) && IsEnvFile(input.Name) {
			matches = append(matches, match{rule: RuleEnvFile, value: strings.ToLower(input.Repo) + "\x00" + input.Name})
		}
		slices.SortStableFunc(matches, func(a, b match) int {
			if a.line != b.line {
				return a.line - b.line
			}
			if a.col != b.col {
				return a.col - b.col
			}
			return strings.Compare(a.rule, b.rule)
		})
		for _, m := range matches {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(Finding{Rule: m.rule, Source: input.Source, Name: name, Commit: input.Commit,
				Line: m.line, Column: m.col, Fingerprint: s.Fingerprint(m.rule, m.value), path: input.Name}); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func (s *Scanner) matchInput(ctx context.Context, p Phase, in Input) ([]match, error) {
	var out []match
	for i, line := range in.Lines {
		if i%64 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if !line.Context {
			out = s.matchLine(out, p, line)
		}
	}
	keys, err := privateKeys(ctx, in.Lines)
	return append(out, keys...), err
}

func (s *Scanner) matchLine(out []match, p Phase, line Line) []match {
	text := line.Text
	lower := strings.ToLower(text)
	// add records group of every match of re. Matching restarts at the end of the value, so
	// a delimiter shared by two values does not hide the second.
	add := func(rule string, re *regexp.Regexp, accept func(value string, group int) bool) {
		for from := 0; from <= len(text); {
			loc := re.FindStringSubmatchIndex(text[from:])
			if loc == nil {
				return
			}
			group := 0
			if len(loc) > 2 {
				for group = 1; 2*group < len(loc) && loc[2*group] < 0; group++ {
				}
				if 2*group >= len(loc) {
					group = 0
				}
			}
			start, end := from+loc[2*group], from+loc[2*group+1]
			value := text[start:end]
			if accept == nil || accept(value, group) {
				out = append(out, match{rule, value, line.No, utf8.RuneCountInString(text[:start]) + 1})
			}
			if end <= from {
				end = from + 1
			}
			from = end
		}
	}
	for _, b := range builtins {
		if containsAny(lower, b.hints) {
			add(b.name, b.re, nil)
		}
	}
	if strings.Contains(text, "://") {
		for _, m := range urlPattern.FindAllStringSubmatchIndex(text, -1) {
			if !excluded(text[m[4]:m[5]]) {
				out = append(out, match{RuleURL, text[m[2]:m[3]], line.No, utf8.RuneCountInString(text[:m[2]]) + 1})
			}
		}
	}
	if containsAny(lower, assignHints) {
		add(RuleAssignment, assignPattern, func(value string, group int) bool {
			if group == 3 && (strings.ContainsAny(value, "()[]{}") && !strings.HasPrefix(value, "{{") && !strings.HasPrefix(value, "${") ||
				selectorPattern.MatchString(value)) {
				return false
			}
			// A literal has no spaces; quoted prose is not a secret.
			return !excluded(value) && !strings.ContainsAny(value, " \t")
		})
	}
	for _, v := range s.known {
		for from := 0; ; {
			i := strings.Index(text[from:], v)
			if i < 0 {
				break
			}
			out = append(out, match{RuleKnownValue, v, line.No, utf8.RuneCountInString(text[:from+i]) + 1})
			from += i + len(v)
		}
	}
	if p == PhasePublish {
		for _, re := range s.hosts {
			add(RuleInternalHost, re, nil)
		}
	}
	for _, c := range s.custom {
		if p == PhaseRegister && !c.register || p == PhasePublish && !c.publish {
			continue
		}
		for _, m := range c.re.FindAllStringIndex(text, -1) {
			if m[1] > m[0] {
				out = append(out, match{c.id, text[m[0]:m[1]], line.No, utf8.RuneCountInString(text[:m[0]]) + 1})
			}
		}
	}
	return out
}

func containsAny(s string, hints []string) bool {
	return slices.ContainsFunc(hints, func(h string) bool { return strings.Contains(s, h) })
}

// excluded reports a placeholder. It applies to secret-assignment and url-credentials
// only: a key of a specific format is reported whatever words it contains.
func excluded(v string) bool {
	if v == "" || strings.Count(v, v[:1]) == len(v) {
		return true
	}
	if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") || strings.HasPrefix(v, "{{") && strings.HasSuffix(v, "}}") ||
		strings.HasPrefix(v, "<") && strings.HasSuffix(v, ">") || envReference.MatchString(v) {
		return true
	}
	return containsAny(strings.ToLower(v), []string{"example", "changeme", "placeholder", "dummy"})
}

var envReference = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*$`)

// privateKeys reports each block from its BEGIN line to its END line, or to the end of the
// input, when the block holds a line that is not diff context. The value is the whole
// block, because the header is the same for every key.
func privateKeys(ctx context.Context, lines []Line) ([]match, error) {
	var out []match
	for i := 0; i < len(lines); i++ {
		if i%64 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		text := lines[i].Text
		for from := 0; ; {
			loc := keyBegin.FindStringIndex(text[from:])
			if loc == nil {
				break
			}
			start := from + loc[0]
			var block strings.Builder
			added := !lines[i].Context
			rest := text[start:]
			j := i
			endAt := -1
			for {
				if m := keyEnd.FindStringIndex(rest); m != nil {
					block.WriteString(strings.TrimSpace(rest[:m[1]]))
					endAt = m[1]
					break
				}
				block.WriteString(strings.TrimSpace(rest))
				block.WriteByte('\n')
				// A PEM embedded in one line with literal \n ends at the end of the line.
				if strings.Contains(rest, `\n`) || j+1 >= len(lines) {
					break
				}
				j++
				rest = lines[j].Text
				added = added || !lines[j].Context
			}
			if added {
				out = append(out, match{RulePrivateKey, block.String(), lines[i].No, utf8.RuneCountInString(text[:start]) + 1})
			}
			if j == i && endAt >= 0 {
				from = start + endAt
				continue
			}
			// Lines inside a block that ended are not searched for another header.
			if endAt >= 0 {
				i = j - 1
			} else if !strings.Contains(rest, `\n`) {
				i = len(lines)
			} else {
				i = j
			}
			break
		}
	}
	return out, nil
}

// IsEnvFile reports a .env file that is not a template.
func IsEnvFile(path string) bool {
	base := strings.ToLower(path[strings.LastIndexByte(path, '/')+1:])
	if base != ".env" && !strings.HasPrefix(base, ".env.") {
		return false
	}
	for _, s := range []string{".example", ".sample", ".template"} {
		if strings.HasSuffix(base, s) {
			return false
		}
	}
	return true
}

// Collector judges findings against allowances and keeps the first MaxBlocked. It is the
// only place findings are counted and cut off, so it runs last.
type Collector struct {
	allowed func(rule, fingerprint string) bool
	result  Result
	inDiff  map[[3]string]bool
}

// NewCollector returns a collector; a nil allowed allows nothing.
func NewCollector(allowed func(rule, fingerprint string) bool) *Collector {
	return &Collector{allowed: allowed, inDiff: map[[3]string]bool{}}
}

// Add judges one finding. A commit_diff finding repeating one of the pull request diff
// (same rule, value and path) is merged into it, so the diff has to be added first.
func (c *Collector) Add(f Finding) error {
	if c.allowed != nil && c.allowed(f.Rule, f.Fingerprint) {
		c.result.AllowedTotal++
		return nil
	}
	key := [3]string{f.Rule, f.Fingerprint, f.path}
	switch f.Source {
	case SourceDiff:
		c.inDiff[key] = true
	case SourceCommitDiff:
		if c.inDiff[key] {
			return nil
		}
	}
	c.result.BlockedTotal++
	if len(c.result.Blocked) < MaxBlocked {
		c.result.Blocked = append(c.result.Blocked, f)
	}
	return nil
}

// Result returns what was collected.
func (c *Collector) Result() Result { return c.result }

// Scan is Walk into a Collector.
func (s *Scanner) Scan(ctx context.Context, p Phase, allowed func(rule, fingerprint string) bool, in ...Input) (Result, error) {
	c := NewCollector(allowed)
	err := s.Walk(ctx, p, c.Add, in...)
	return c.Result(), err
}
