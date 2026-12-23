package adapter

import (
	"context"

	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
)

// ChangeGuardRunner runs change guard inspections through fa.
func ChangeGuardRunner(fa FileAccess) changeguard.Runner {
	return func(ctx context.Context, script string) (changeguard.Output, error) {
		res, err := fa.RunCommand(ctx, script)
		return changeguard.Output{ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: res.Stderr}, err
	}
}
