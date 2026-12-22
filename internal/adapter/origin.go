package adapter

import (
	"context"
	"errors"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

// ObserveOrigin compares the origin of fa's workdir with repo (docs/28). The URL may
// carry credentials, so only the judgement leaves this function. It detects a wrong
// workdir; it is no defence against a hostile worker.
func ObserveOrigin(ctx context.Context, fa FileAccess, repo string) statecheck.Reason {
	res, err := fa.RunCommand(ctx, "git remote get-url origin")
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return statecheck.ReasonTimeout
	case err != nil:
		return statecheck.ReasonWorkdirUnreadable
	case res.ExitCode != 0:
		return statecheck.ReasonWorkdirUnconfirmed
	}
	out := res.Stdout
	if out == "" {
		out = res.Output
	}
	got, ok := statecheck.OriginRepo(out)
	switch {
	case !ok:
		return statecheck.ReasonWorkdirUnrecognized
	case got != repo:
		return statecheck.ReasonWorkdirRepo
	}
	return statecheck.ReasonOK
}
