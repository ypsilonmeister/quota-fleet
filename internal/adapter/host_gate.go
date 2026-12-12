package adapter

import (
	"errors"
	"fmt"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

var ErrPreparationUnconfirmed = errors.New("preparation outcome unknown")

// ErrStagingBlocked wraps ErrPreparationUnconfirmed: another attempt of the job may still run,
// so nothing was staged. It is always held and retried, whatever host_gate.prepare_retry says.
var ErrStagingBlocked = errors.New("staging blocked by another attempt")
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
	return store.ClaimNonce(job.ClaimedBy)
}
