// Package redact finds and masks secrets and internal information in free text. It is
// defense in depth: a secret of an unknown form, a short one or a transformed one can
// remain.
package redact

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// Marker replaces a secret.
const Marker = "[REDACTED]"

// minSecret is the shortest known value that is matched; shorter ones hit too much.
const minSecret = 4

// minFragment is the shortest piece of a known value masked where text was cut.
const minFragment = 8

// Finding is one match in a text. It never carries the matched value.
type Finding struct {
	Rule       string
	Start, End int
}

type value struct {
	val, rule, marker string
	// boundary requires that no word character adjoins the value.
	boundary bool
	// noFinal excludes the value from FinalCheck.
	noFinal bool
}

// Redactor holds the values known to be secret or internal. It is not safe for
// concurrent modification.
type Redactor struct {
	values []value
	seen   map[string]bool
	short  map[string]bool
	// Internal also masks e-mail and private IP addresses.
	Internal bool
}

// New returns a Redactor with the pattern rules only.
func New() *Redactor {
	return &Redactor{seen: map[string]bool{}, short: map[string]bool{}}
}

func (r *Redactor) add(v value) {
	if r.seen[v.val] {
		return
	}
	r.seen[v.val] = true
	r.values = append(r.values, v)
	sort.SliceStable(r.values, func(i, j int) bool { return len(r.values[i].val) > len(r.values[j].val) })
}

// AddSecret registers a known secret.
func (r *Redactor) AddSecret(val string) { r.addSecret(val, false) }

// AddEnvSecret registers an environment value of an agent. A short one is masked but left
// out of FinalCheck: a value such as "true" also occurs as a JSON literal.
func (r *Redactor) AddEnvSecret(val string) {
	r.addSecret(val, len(strings.TrimSpace(val)) < 16)
}

func (r *Redactor) addSecret(val string, noFinal bool) {
	val = strings.TrimSpace(val)
	if val == "" {
		return
	}
	if len(val) < minSecret {
		r.short[val] = true
		return
	}
	r.add(value{val: val, rule: "known_secret", marker: Marker, noFinal: noFinal})
}

// AddInternal registers a value that identifies the installation (host, path, repository).
func (r *Redactor) AddInternal(rule, val string) {
	val = strings.TrimSpace(val)
	if len(val) < 3 || strings.Trim(val, "/\\.~") == "" {
		return
	}
	r.add(value{val: val, rule: rule, marker: "[" + strings.ToUpper(rule) + "]", boundary: true, noFinal: true})
}

// ShortSkipped is the number of known secrets too short to be matched.
func (r *Redactor) ShortSkipped() int { return len(r.short) }

type pattern struct {
	rule  string
	re    *regexp.Regexp
	group int // the part that is replaced
}

var patterns = []pattern{
	{"pem", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----[\s\S]*?-----END [A-Z0-9 ]+-----`), 0},
	{"url_userinfo", regexp.MustCompile(`://([^/\s@"']+(?::[^/\s@"']*)?)@`), 1},
	{"authorization", regexp.MustCompile(`(?i)\bauthorization["']?\s*[:=]\s*["']?((?:(?:basic|bearer|token|apikey)\s+)?[A-Za-z0-9._~+/=-]{4,})`), 1},
	{"bearer", regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9._~+/=-]{4,})`), 1},
	{"github_token", regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9_]{10,}|\bgithub_pat_[A-Za-z0-9_]{10,}`), 0},
	{"sk_key", regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`), 0},
	{"aws_key", regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}`), 0},
	{"google_key", regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{35}`), 0},
	{"slack_token", regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`), 0},
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}`), 0},
	{"quoted_assignment", regexp.MustCompile(`(?i)["'][A-Za-z0-9_-]*(?:password|passwd|secret|token|api[_-]?key)["']\s*[:=]\s*"((?:\\.|[^"\\\n])+)"`), 1},
	{"quoted_assignment", regexp.MustCompile(`(?i)["'][A-Za-z0-9_-]*(?:password|passwd|secret|token|api[_-]?key)["']\s*[:=]\s*'([^'\n]+)'`), 1},
	{"assignment", regexp.MustCompile(`(?i)\b(?:password|passwd|secret|token|api_key)\s*[:=]\s*[^\s,;"]+`), 0},
	{"assignment", regexp.MustCompile(`(?i)\b(?:password|passwd|secret|token|api_key)\s*[:=]\s*["']([^"'\n]+)["']`), 1},
}

var (
	rePEMBegin = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----`)
	rePEMEnd   = regexp.MustCompile(`-----END [A-Z0-9 ]+-----`)
	reEmail    = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)
	reIPv4     = regexp.MustCompile(`(?:\d{1,3}\.){3}\d{1,3}`)
	reIPv6     = regexp.MustCompile(`(?i)\b(?:f[cd][0-9a-f]{2}|fe80):[0-9a-f:]+`)
)

type span struct {
	Finding
	marker string
}

func jsonEscaped(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		return s
	}
	return string(raw[1 : len(raw)-1])
}

func forms(s string) []string {
	out := []string{s}
	if esc := jsonEscaped(s); esc != s {
		out = append(out, esc)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(s) == nil {
		if esc := strings.Trim(strings.TrimSuffix(b.String(), "\n"), `"`); esc != s && (len(out) == 1 || esc != out[1]) {
			out = append(out, esc)
		}
	}
	return out
}

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func (r *Redactor) spans(text string) []span {
	var out []span
	add := func(rule, marker string, start, end int) {
		if end > start && !strings.HasPrefix(text[start:end], Marker) {
			out = append(out, span{Finding{rule, start, end}, marker})
		}
	}
	for _, v := range r.values {
		for _, form := range forms(v.val) {
			for from := 0; ; {
				i := strings.Index(text[from:], form)
				if i < 0 {
					break
				}
				start, end := from+i, from+i+len(form)
				if v.boundary && (start > 0 && isWord(text[start-1]) && isWord(form[0]) ||
					end < len(text) && isWord(text[end]) && isWord(form[len(form)-1])) {
					from = start + 1
					continue
				}
				add(v.rule, v.marker, start, end)
				from = end
			}
		}
	}
	for _, p := range patterns {
		for _, m := range p.re.FindAllStringSubmatchIndex(text, -1) {
			start, end := m[2*p.group], m[2*p.group+1]
			if p.rule == "assignment" && strings.Contains(text[start:end], Marker) {
				continue
			}
			add(p.rule, Marker, start, end)
		}
	}
	// A key block cut at either side.
	if end := rePEMEnd.FindStringIndex(text); end != nil {
		if begin := rePEMBegin.FindStringIndex(text); begin == nil || begin[0] > end[0] {
			add("pem", Marker, 0, end[1])
		}
	}
	if begins := rePEMBegin.FindAllStringIndex(text, -1); len(begins) > 0 {
		last := begins[len(begins)-1]
		if !rePEMEnd.MatchString(text[last[1]:]) {
			add("pem", Marker, last[0], len(text))
		}
	}
	if r.Internal {
		for _, m := range reEmail.FindAllStringIndex(text, -1) {
			add("email", "[EMAIL]", m[0], m[1])
		}
		for _, re := range []*regexp.Regexp{reIPv4, reIPv6} {
			for _, m := range re.FindAllStringIndex(text, -1) {
				if ip, err := netip.ParseAddr(text[m[0]:m[1]]); err == nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
					add("private_ip", "[IP]", m[0], m[1])
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Start != out[j].Start {
			return out[i].Start < out[j].Start
		}
		return out[i].End > out[j].End
	})
	merged := out[:0]
	for _, s := range out {
		if n := len(merged); n > 0 && s.Start < merged[n-1].End {
			merged[n-1].End = max(merged[n-1].End, s.End)
			continue
		}
		merged = append(merged, s)
	}
	return merged
}

// Find returns the matches in text, in order and without overlaps.
func (r *Redactor) Find(text string) []Finding {
	var out []Finding
	for _, s := range r.spans(text) {
		out = append(out, s.Finding)
	}
	return out
}

func replace(text string, spans []span, counts map[string]int) string {
	if len(spans) == 0 {
		return text
	}
	var b strings.Builder
	at := 0
	for _, s := range spans {
		b.WriteString(text[at:s.Start])
		b.WriteString(s.marker)
		at = s.End
		if counts != nil {
			counts[s.Rule]++
		}
	}
	b.WriteString(text[at:])
	return b.String()
}

// Mask replaces every match and adds to counts (which may be nil) the number per rule.
func (r *Redactor) Mask(text string, counts map[string]int) string {
	if text == "" {
		return text
	}
	return replace(text, r.spans(text), counts)
}

// MaskCut is Mask for text that may have been cut when it was stored: a piece of a known
// secret at either end, or next to an ellipsis, is masked too.
func (r *Redactor) MaskCut(text string, counts map[string]int) string {
	text = r.Mask(text, counts)
	for _, v := range r.values {
		if v.marker != Marker || len(v.val) <= minFragment {
			continue
		}
		text = maskFragments(text, v.val, counts)
	}
	return text
}

// overlap is the length of the longest piece of val (at least minFragment) that is a
// prefix of text (head false: a suffix of val) or a suffix of text (head true: a prefix).
func overlap(text, val string, head bool) int {
	for n := min(len(val)-1, len(text)); n >= minFragment; n-- {
		if head && strings.HasSuffix(text, val[:n]) || !head && strings.HasPrefix(text, val[len(val)-n:]) {
			return n
		}
	}
	return 0
}

func maskFragments(text, val string, counts map[string]int) string {
	hit := func() {
		if counts != nil {
			counts["known_fragment"]++
		}
	}
	for _, sep := range []string{"...", "…"} {
		parts := strings.Split(text, sep)
		for i := range parts {
			if i > 0 {
				if n := overlap(parts[i], val, false); n > 0 {
					parts[i] = Marker + parts[i][n:]
					hit()
				}
			}
			if i < len(parts)-1 {
				if n := overlap(parts[i], val, true); n > 0 {
					parts[i] = parts[i][:len(parts[i])-n] + Marker
					hit()
				}
			}
		}
		text = strings.Join(parts, sep)
	}
	if n := overlap(text, val, false); n > 0 {
		text = Marker + text[n:]
		hit()
	}
	if n := overlap(text, val, true); n > 0 {
		text = text[:len(text)-n] + Marker
		hit()
	}
	return text
}

// base64Forms are the substrings every base64 encoding of a longer text containing s has,
// one for each alignment.
func base64Forms(s string) []string {
	if len(s) < 8 {
		return nil
	}
	var out []string
	for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
		for offset := range 3 {
			e := enc.EncodeToString(append(make([]byte, offset), s...))
			start := (offset*8 + 5) / 6
			end := (offset + len(s)) * 8 / 6
			out = append(out, e[start:end])
		}
	}
	return out
}

// FinalCheck looks for a known secret in its raw, JSON, URL or base64 form and returns
// the rule name of the first one found, never the value.
func (r *Redactor) FinalCheck(data []byte) (string, bool) {
	for _, v := range r.values {
		if v.noFinal {
			continue
		}
		all := append(forms(v.val), url.QueryEscape(v.val), url.PathEscape(v.val))
		for _, f := range append(all, base64Forms(v.val)...) {
			if bytes.Contains(data, []byte(f)) {
				return v.rule, true
			}
		}
	}
	return "", false
}
