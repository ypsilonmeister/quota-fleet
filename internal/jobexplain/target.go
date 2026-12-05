// Package jobexplain defines the public target identifiers for the Explain API.
package jobexplain

import (
	"regexp"
	"strconv"
)

const TargetNotFound = "explain_target_not_found"

var heldID = regexp.MustCompile(`^held-[0-9a-f]{16}$`)

func ValidHeldID(id string) bool {
	return heldID.MatchString(id)
}

func ParseJobID(value string) (int64, bool) {
	id, err := strconv.ParseInt(value, 10, 64)
	return id, err == nil && id > 0 && strconv.FormatInt(id, 10) == value
}
