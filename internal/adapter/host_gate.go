package adapter

import (
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

var ErrPreparationUnconfirmed = errors.New("preparation outcome unknown")
var ErrPreparationRepair = errors.New("worktree requires inspection")
var ErrLaunchOutcomeUnknown = errors.New("launch outcome unknown")

func preparationTransportError(operation string, err error) error {
	return fmt.Errorf("%s: %w: %w", operation, ErrPreparationUnconfirmed, err)
}

func launchOutcomeUnknown(operation string, err error) error {
	return fmt.Errorf("%s: %w: %w", operation, ErrLaunchOutcomeUnknown, err)
}

func attemptDirName(job *store.Job) string {
	return "attempt-" + claimDigest(job)
}

// claimDigest identifies an attempt by its claim token without writing the token itself.
func claimDigest(job *store.Job) string {
	digest := sha256.Sum256([]byte(job.ClaimedBy))
	return fmt.Sprintf("%x", digest[:16])
}
