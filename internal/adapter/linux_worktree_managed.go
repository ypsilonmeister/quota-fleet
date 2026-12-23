package adapter

// Preparation of a managed worktree (docs/28). The whole check and create runs under the
// same worker-side lock as other locked worktree preparations.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// PreparationError carries why the preparation of a managed worktree did not succeed.
type PreparationError struct {
	Reason string // one of the store.PrepareReason constants
	Err    error
}

func (e *PreparationError) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *PreparationError) Unwrap() error { return e.Err }

// PreparationReason returns the managed worktree reason of err, or "".
func PreparationReason(err error) string {
	var pe *PreparationError
	if errors.As(err, &pe) {
		return pe.Reason
	}
	return ""
}

const (
	worktreeExitInvalid = 74
	worktreeExitMissing = 75
	worktreeExitSpace   = 76

	worktreeMarkerName = "quota-fleet-allocation"
	worktreeLockPrefix = "quota-fleet:"
)

// worktreeOwnershipFuncs needs $repo, $target and $id. linked sets $admin. owned accepts
// the lock reason and the marker file when at least one names this allocation and neither
// names anything else.
const worktreeOwnershipFuncs = `
lockreason="` + worktreeLockPrefix + `$id"
common_of() { git -C "$1" rev-parse --path-format=absolute --git-common-dir; }
linked() {
	[ -d "$target" ] && [ ! -L "$target" ] && [ -f "$target/.git" ] && [ ! -L "$target/.git" ] &&
	admin=$(git -C "$target" rev-parse --path-format=absolute --git-dir) &&
	common=$(common_of "$target") && expected=$(common_of "$repo") &&
	[ "$common" = "$expected" ] && [ "$admin" != "$common" ] &&
	[ "$(dirname "$admin")" = "$common/worktrees" ] &&
	[ "$(realpath -- "$(cat "$admin/gitdir")")" = "$(realpath -- "$target/.git")" ]
}
owned() {
	marker="$admin/` + worktreeMarkerName + `"
	[ -e "$admin/locked" ] || [ -e "$marker" ] || return 1
	[ ! -e "$admin/locked" ] || [ "$(cat "$admin/locked")" = "$lockreason" ] || return 1
	[ ! -e "$marker" ] || [ "$(cat "$marker")" = "$id" ] || return 1
}
mark() {
	[ -e "$admin/locked" ] || git -C "$repo" worktree lock --reason "$lockreason" "$target" >&2 || return 1
	printf '%s\n' "$id" > "$admin/` + worktreeMarkerName + `"
}
registered() {
	registry=$(git -C "$repo" worktree list --porcelain) || exit 1
	printf '%s\n' "$registry" | grep -Fxq -- "worktree $(realpath -m -- "$target")"
}
nonempty() {
	[ -e "$target" ] || [ -L "$target" ] || return 1
	[ -d "$target" ] && [ ! -L "$target" ] || return 0
	entries=$(ls -A -- "$target") || exit 1
	[ -n "$entries" ]
}
`

const managedPrepareBody = `
invalid() { printf '%s\n' "$1" >&2; exit 74; }
on_branch() {
	[ "$(git -C "$target" symbolic-ref -q HEAD)" = "refs/heads/$branch" ] &&
	git -C "$target" rev-parse --verify -q HEAD >/dev/null &&
	[ -f "$admin/index" ] && [ ! -e "$admin/index.lock" ]
}
# A checkout that was never used must be complete.
complete() { deleted=$(git -C "$target" ls-files --deleted) && [ -z "$deleted" ]; }
adopt() {
	linked || invalid 'not a linked worktree of repo_path'
	owned || invalid 'the worktree does not belong to this allocation'
	on_branch || invalid 'unexpected branch, missing index or index.lock'
	[ "$state" = present ] || complete || invalid 'incomplete checkout'
	mark || invalid 'cannot record ownership'
}
if [ "$state" = present ]; then
	[ -e "$target" ] || [ -L "$target" ] || { printf '%s\n' 'the worktree is gone' >&2; exit 75; }
	adopt
elif nonempty || [ -e "$target/.git" ]; then
	adopt
else
	registered && invalid 'registered in git without a checkout'
	mkdir -p -- "$(dirname "$target")" || exit 1
	if [ "$minfree" -gt 0 ]; then
		available=$(df -Pk -- "$(dirname "$target")" | awk 'NR==2{print $4}') || exit 1
		[ "$((available / 1024))" -ge "$minfree" ] || { printf '%s\n' 'not enough free space' >&2; exit 76; }
	fi
	if git -C "$repo" show-ref --verify --quiet "refs/heads/$branch"; then
		git -C "$repo" worktree add --lock --reason "$lockreason" "$target" "$branch" >&2
	else
		git -C "$repo" worktree add --lock --reason "$lockreason" --no-track -b "$branch" "$target" "$base" >&2
	fi || {
		registered && invalid 'worktree add left a partial worktree'
		nonempty && invalid 'worktree add left files behind'
		exit 1
	}
	adopt
fi
printf 'HEAD=%s\n' "$(git -C "$target" rev-parse HEAD)"
`

// lockedWorktreeCommand runs body under the worker-side preparation lock.
func lockedWorktreeCommand(body string) string {
	return `lockdir="$HOME/.cache/quota-fleet"; mkdir -p -- "$lockdir" &&
		flock -x "$lockdir/worktree-prepare.lock" sh -c ` + shellQuote(body)
}

func shellAssignments(kv ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(kv); i += 2 {
		b.WriteString(kv[i] + "=" + shellQuote(kv[i+1]) + "\n")
	}
	return b.String()
}

func (l *linuxLauncher) prepareManagedWorktree(ctx context.Context, host config.HostConfig, job *store.Job, workdir string) error {
	a := job.Allocation
	if a == nil || a.ID != job.WorktreeAllocationID || a.Path != workdir {
		return fmt.Errorf("prepare managed worktree: the allocation of job %d was not loaded", job.ID)
	}
	if a.State != store.WorktreeReserved && a.State != store.WorktreePresent {
		return &PreparationError{Reason: store.PrepareReasonInvalid, Err: fmt.Errorf("%w: allocation is %s", ErrPreparationRepair, a.State)}
	}
	if a.Endpoint != config.EndpointSnapshot(host) {
		// Never create the worktree again on another machine.
		return &PreparationError{Reason: store.PrepareReasonEndpointChanged, Err: ErrPreparationRepair}
	}
	if isPathDenied(a.RepoPath, host.DenyPaths) {
		return fmt.Errorf("%w: repo_path %q", ErrDeniedPath, a.RepoPath)
	}
	base := a.BaseRef
	if base == "" {
		base = "HEAD"
	}
	body := shellAssignments("target", a.Path, "repo", a.RepoPath, "id", a.ID, "branch", a.Branch,
		"base", base, "state", a.State, "minfree", strconv.Itoa(a.MinFreeMB)) +
		worktreeOwnershipFuncs + managedPrepareBody
	res, err := l.transport.Run(ctx, host, lockedWorktreeCommand(body))
	if err != nil {
		return preparationTransportError("prepare managed worktree", err)
	}
	detail := strings.TrimSpace(res.Stderr)
	switch res.ExitCode {
	case 0:
		for _, line := range strings.Split(res.Stdout, "\n") {
			if sha, ok := strings.CutPrefix(strings.TrimSpace(line), "HEAD="); ok && a.BaseSHA == "" {
				a.BaseSHA = sha
			}
		}
		return nil
	case worktreeExitInvalid:
		return &PreparationError{Reason: store.PrepareReasonInvalid, Err: fmt.Errorf("%w: %s", ErrPreparationRepair, detail)}
	case worktreeExitMissing:
		return &PreparationError{Reason: store.PrepareReasonMissing, Err: fmt.Errorf("%w: %s", ErrPreparationRepair, detail)}
	case worktreeExitSpace:
		return &PreparationError{Reason: store.PrepareReasonSpace, Err: fmt.Errorf("%w: %s", ErrPreparationUnconfirmed, detail)}
	default:
		return fmt.Errorf("prepare managed worktree failed (exit %d): %s", res.ExitCode, detail)
	}
}
