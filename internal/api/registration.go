package api

import (
	"context"
	"errors"
	"fmt"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// redactableError is implemented by validation errors that can omit raw user input when
// secret scanning did not complete cleanly with zero findings.
type redactableError interface {
	error
	RedactedError() string
}

// callerName returns the authenticated principal name for registration audit fields, or "".
func callerName(ctx context.Context) string {
	if p, ok := authPrincipalFromContext(ctx); ok {
		return p.name
	}
	return ""
}

// formatCriteriaError returns err's redacted message when withhold is true and err
// implements redactableError, or err.Error() otherwise.
func formatCriteriaError(err error, withhold bool) string {
	var re redactableError
	if withhold && errors.As(err, &re) {
		return re.RedactedError()
	}
	return err.Error()
}

// validateRegistrationWorkdir resolves the target host's OS and validates workdir unless
// skipManaged is true (used by managed chain worktrees). Returned errors have no API-specific
// prefix so callers preserve their endpoint error contracts.
func (s *Server) validateRegistrationWorkdir(host, workdir string, skipManaged bool) (store.WorkdirOS, error) {
	hostOS := store.WorkdirOSForHost(s.cfg, host)
	if skipManaged {
		return hostOS, nil
	}
	if err := store.ValidateWorkdir(hostOS, workdir); err != nil {
		return hostOS, err
	}
	return hostOS, nil
}

// validateChangeGuardHost rejects change_guard on Windows hosts with an unprefixed error so
// callers preserve their respective endpoint error contracts.
func validateChangeGuardHost(hostOS store.WorkdirOS, hasGuard bool) error {
	if hasGuard && hostOS == store.WorkdirOSWindows {
		return errors.New(changeGuardWindowsMessage)
	}
	return nil
}

// validateRegistrationProject checks that project is declared when checkAllowed is true and
// project is non-empty. POST /jobs passes checkAllowed = explicitProject so a project
// inherited from parent_id stays allowed even after removal from fleet.yaml.
func (s *Server) validateRegistrationProject(project string, checkAllowed bool) error {
	if checkAllowed && project != "" && !s.store.ProjectAllowed(project) {
		return fmt.Errorf("unknown project %q (declare it in projects)", project)
	}
	return nil
}
