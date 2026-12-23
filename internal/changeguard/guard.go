// Package changeguard is the static guard on the range of a job's changes (docs/28,
// Issue #119): the declaration, the glob match, the script that observes the worker's git
// state and the judgement of its output. It depends on neither the DB nor HTTP.
package changeguard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

const (
	maxPatterns     = 64
	maxPatternBytes = 256
	maxTotalBytes   = 4 << 10
)

// ErrInvalid rejects a declaration.
var ErrInvalid = errors.New("invalid change_guard")

// Guard is a declaration. A nil limit is unlimited.
type Guard struct {
	AllowedPaths    []string `json:"allowed_paths,omitempty"`
	ForbiddenPaths  []string `json:"forbidden_paths,omitempty"`
	MaxFilesChanged *int     `json:"max_files_changed,omitempty"`
	MaxDiffLines    *int     `json:"max_diff_lines,omitempty"`
}

// Parse decodes and validates a declaration strictly: unknown or duplicate keys, wrong
// types, null and empty arrays are rejected.
func Parse(raw []byte) (*Guard, error) {
	g := &Guard{}
	if err := g.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return g, nil
}

// UnmarshalJSON applies the rules of Parse wherever a Guard is decoded. Its errors quote no
// part of the input but the defined keys, so a secret sent by mistake is not echoed.
func (g *Guard) UnmarshalJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return fmt.Errorf("%w: it must be an object", ErrInvalid)
	}
	var out Guard
	seen := map[string]bool{}
	total := 0
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return fmt.Errorf("%w: not valid JSON", ErrInvalid)
		}
		key, _ := t.(string)
		if seen[key] {
			return fmt.Errorf("%w: duplicate key", ErrInvalid)
		}
		seen[key] = true
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return fmt.Errorf("%w: not valid JSON", ErrInvalid)
		}
		switch key {
		case "allowed_paths", "forbidden_paths", "max_files_changed", "max_diff_lines":
		default:
			return fmt.Errorf("%w: unknown key (allowed: allowed_paths, forbidden_paths, max_files_changed, max_diff_lines)", ErrInvalid)
		}
		if string(bytes.TrimSpace(v)) == "null" {
			return fmt.Errorf("%w: %s must not be null", ErrInvalid, key)
		}
		switch key {
		case "allowed_paths":
			out.AllowedPaths, err = parsePatterns(key, v, &total)
		case "forbidden_paths":
			out.ForbiddenPaths, err = parsePatterns(key, v, &total)
		case "max_files_changed":
			out.MaxFilesChanged, err = parseLimit(key, v)
		case "max_diff_lines":
			out.MaxDiffLines, err = parseLimit(key, v)
		}
		if err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return fmt.Errorf("%w: not valid JSON", ErrInvalid)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing data", ErrInvalid)
	}
	if len(seen) == 0 {
		return fmt.Errorf("%w: at least one constraint is required", ErrInvalid)
	}
	*g = out
	return nil
}

func parseLimit(key string, raw []byte) (*int, error) {
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n < 0 {
		return nil, fmt.Errorf("%w: %s must be an integer of 0 or more", ErrInvalid, key)
	}
	return &n, nil
}

func parsePatterns(key string, raw []byte, total *int) ([]string, error) {
	var items []*string
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("%w: %s must be an array of strings", ErrInvalid, key)
	}
	if len(items) == 0 || len(items) > maxPatterns {
		return nil, fmt.Errorf("%w: %s needs 1 to %d patterns", ErrInvalid, key, maxPatterns)
	}
	out := make([]string, 0, len(items))
	for i, p := range items {
		if p == nil {
			return nil, fmt.Errorf("%w: %s must be an array of strings", ErrInvalid, key)
		}
		if err := validatePattern(*p); err != nil {
			return nil, fmt.Errorf("%w: %s[%d]: %v", ErrInvalid, key, i, err)
		}
		*total += len(*p)
		out = append(out, *p)
	}
	if *total > maxTotalBytes {
		return nil, fmt.Errorf("%w: the patterns exceed %d bytes in total", ErrInvalid, maxTotalBytes)
	}
	return out, nil
}

func validatePattern(p string) error {
	switch {
	case len(p) > maxPatternBytes:
		return fmt.Errorf("longer than %d bytes", maxPatternBytes)
	case strings.HasPrefix(p, "!"):
		return errors.New("negation is not supported")
	case strings.ContainsAny(p, "\\\x00"):
		return errors.New("backslash and NUL are not allowed")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("leading, trailing or empty segments, \".\" and \"..\" are not allowed (write docs/** for a directory)")
		}
		if _, err := path.Match(seg, ""); err != nil {
			return errors.New("malformed pattern")
		}
	}
	return nil
}

// Canonical is the form compared by resends; "" for no guard.
func (g *Guard) Canonical() string {
	if g == nil {
		return ""
	}
	b, _ := json.Marshal(g)
	return string(b)
}

// Match reports whether the whole path matches pattern. "**" as a whole segment matches
// zero or more segments; every other segment follows path.Match.
func Match(pattern, name string) bool {
	ps, ns := strings.Split(pattern, "/"), strings.Split(name, "/")
	// row[j]: the patterns after the current one match ns[j:].
	row := make([]bool, len(ns)+1)
	row[len(ns)] = true
	for i := len(ps) - 1; i >= 0; i-- {
		next := make([]bool, len(ns)+1)
		if ps[i] == "**" {
			any := false
			for j := len(ns); j >= 0; j-- {
				any = any || row[j]
				next[j] = any
			}
		} else {
			for j := len(ns) - 1; j >= 0; j-- {
				if ok, err := path.Match(ps[i], ns[j]); err == nil && ok {
					next[j] = row[j+1]
				}
			}
		}
		row = next
	}
	return row[0]
}

func firstMatch(patterns []string, name string) string {
	for _, p := range patterns {
		if Match(p, name) {
			return p
		}
	}
	return ""
}
