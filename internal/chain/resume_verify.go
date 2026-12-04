package chain

import (
	"context"
	"errors"
)

// PRState is the GitHub state of a pull request a resume verifies (read only).
type PRState struct {
	RepoID string
	Number int
	State  string // OPEN, CLOSED, MERGED
	Head   string // 40-hex head commit
	Draft  bool
}

// ErrPRUnavailable marks a transient or unusable GitHub read (the API answers 503).
var ErrPRUnavailable = errors.New("github pull request state is unavailable")

// PRReader reads a pull request with a read-only credential. A missing repository or
// pull request is reported as ErrPRUnavailable as well: nothing is written in that case.
type PRReader interface {
	ReadPR(ctx context.Context, repo string, pr int) (PRState, error)
}
