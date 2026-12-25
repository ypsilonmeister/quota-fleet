// Package integration holds the deterministic parts of the path overlap prediction and
// the integration queue (docs/30, Issue #230). It performs no I/O.
package integration

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Limits of a declared path list.
const (
	MaxPaths     = 200
	MaxPathBytes = 256
)

// ValidatePaths checks declared paths: a root-relative file path or "dir/**".
func ValidatePaths(paths []string) error {
	if len(paths) > MaxPaths {
		return fmt.Errorf("at most %d paths are allowed", MaxPaths)
	}
	for i, p := range paths {
		if err := validatePath(p); err != nil {
			return fmt.Errorf("path %d: %w", i, err)
		}
	}
	return nil
}

func validatePath(p string) error {
	switch {
	case p == "" || len(p) > MaxPathBytes:
		return fmt.Errorf("must be 1 to %d bytes", MaxPathBytes)
	case !utf8.ValidString(p) || strings.IndexFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0:
		return errors.New("must be printable UTF-8")
	case strings.Contains(p, `\`):
		return errors.New(`must not contain "\"`)
	case strings.HasPrefix(p, "/"):
		return errors.New("must be relative to the repository root")
	}
	file := strings.TrimSuffix(p, "/**")
	if strings.Contains(file, "*") {
		return errors.New(`only a trailing "/**" wildcard is allowed`)
	}
	for _, part := range strings.Split(file, "/") {
		if part == "" || part == "." || part == ".." {
			return errors.New(`must not contain empty, "." or ".." elements`)
		}
	}
	return nil
}

// covers reports whether the declaration a includes b.
func covers(a, b string) bool {
	if a == b {
		return true
	}
	dir, ok := strings.CutSuffix(a, "**")
	return ok && strings.HasSuffix(dir, "/") && strings.HasPrefix(b, dir)
}

// Shared returns the paths two declarations have in common, each as the more specific of
// the two entries, sorted and without duplicates.
func Shared(a, b []string) []string {
	var out []string
	for _, x := range a {
		for _, y := range b {
			switch {
			case covers(x, y):
				out = append(out, y)
			case covers(y, x):
				out = append(out, x)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Compare counts the declared entries that were actually changed and the changed files no
// entry declared.
func Compare(declared, actual []string) (hit, undeclared int) {
	for _, d := range declared {
		if slices.ContainsFunc(actual, func(f string) bool { return covers(d, f) }) {
			hit++
		}
	}
	for _, f := range actual {
		if !slices.ContainsFunc(declared, func(d string) bool { return covers(d, f) }) {
			undeclared++
		}
	}
	return hit, undeclared
}
