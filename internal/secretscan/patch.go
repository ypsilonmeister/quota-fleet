package secretscan

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

var hunkHeader = regexp.MustCompile(`^@@+ (?:-\d+(?:,\d+)? )+\+(\d+)(?:,(\d+))? @@`)

// ErrPatch marks a patch that is not a complete unified diff.
var ErrPatch = errors.New("invalid patch")

// ParsePatch returns the added and context lines of a unified diff as GitHub returns it
// (hunks only), numbered on the new side.
func ParsePatch(patch string) ([]Line, error) {
	var out []Line
	no, left := 0, 0
	for _, text := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		if m := hunkHeader.FindStringSubmatch(text); m != nil {
			if left != 0 {
				return nil, ErrPatch
			}
			no, _ = strconv.Atoi(m[1])
			left = 1
			if m[2] != "" {
				left, _ = strconv.Atoi(m[2])
			}
			continue
		}
		if no == 0 && left == 0 {
			return nil, ErrPatch
		}
		text = strings.TrimSuffix(text, "\r")
		switch {
		case strings.HasPrefix(text, "+"), strings.HasPrefix(text, " "), text == "":
			if left == 0 {
				return nil, ErrPatch
			}
			context := !strings.HasPrefix(text, "+")
			if text != "" {
				text = text[1:]
			}
			out = append(out, Line{No: no, Text: text, Context: context})
			no++
			left--
		case strings.HasPrefix(text, "-"), strings.HasPrefix(text, `\`):
		default:
			return nil, ErrPatch
		}
	}
	if left != 0 {
		return nil, ErrPatch
	}
	return out, nil
}
