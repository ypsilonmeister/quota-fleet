package adapter

// Inspection and removal of a managed worktree (docs/28). One script does every check and
// the removal under the preparation lock. It never uses --force, rm -rf or worktree prune.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Modes of a cleanup request.
const (
	// WorktreeModeCheck runs every check and changes nothing.
	WorktreeModeCheck = "check"
	// WorktreeModeApply removes the worktree when every check passes.
	WorktreeModeApply = "apply"
	// WorktreeModeRecover settles an interrupted removal without deleting anything more.
	WorktreeModeRecover = "recover"
	// WorktreeModeProbe only reports whether the path or its registration still exists.
	WorktreeModeProbe = "probe"
)

// WorktreeCleanupRequest describes one cleanup step on the worker.
type WorktreeCleanupRequest struct {
	Allocation      *store.WorktreeAllocation
	Mode            string
	Nonces          []string
	OperatorStopped []string
	VerifiedHeads   []string
	Disposable      []string
}

// WorktreeCleaner inspects and removes managed worktrees.
type WorktreeCleaner interface {
	CleanupWorktree(ctx context.Context, req WorktreeCleanupRequest) (store.WorktreeCheck, error)
}

var _ WorktreeCleaner = (*SSHAdapter)(nil)

const worktreeCleanupBody = `
unreadable=0
finish() { printf 'RESULT=%s\nREASON=%s\nUNREADABLE=%s\n' "$1" "$2" "$unreadable"; exit 0; }
fence="$archive.fence"
there() { [ -e "$1" ] || [ -L "$1" ]; }
if ! there "$target"; then
	if registered; then finish incomplete registration_without_directory; fi
	finish removed ''
fi
registered || finish incomplete directory_without_registration
[ "$mode" != probe ] || finish refused still_present
started=
[ ! -d "$archive" ] || started=1
identity() {
	[ "$(realpath -- "$target")" = "$(realpath -m -- "$root")/qf-worktrees/$id" ] && linked && owned
}
if ! identity; then
	[ -z "$started" ] || finish incomplete ownership_mismatch
	finish refused ownership_mismatch
fi
intact() { deleted=$(git -C "$target" ls-files --deleted) && [ -z "$deleted" ]; }
restore() {
	for n in .fleet .qf-chain; do
		if there "$archive/$n"; then
			! there "$target/$n" || return 1
			mv -- "$archive/$n" "$target/$n" || return 1
		fi
	done
	rm -f -- "$archive/HEAD.reflog"
	rmdir -- "$archive" 2>/dev/null
	return 0
}
if [ -n "$started" ] && [ "$mode" != check ]; then
	# An earlier removal was interrupted. Only an intact worktree is taken back.
	intact || finish incomplete interrupted_removal
	restore && mark || finish incomplete restore_failed
fi
if [ "$mode" = recover ]; then
	# A removal that was sent earlier must not run after the state is reverted.
	mkdir -p -- "$(dirname "$fence")" && printf '%s\n' "$generation" > "$fence" || exit 1
	finish refused cleanup_disabled
fi
if [ "$mode" = apply ] && [ -f "$fence" ] && [ "$generation" -le "$(cat "$fence")" ]; then
	finish refused superseded
fi

# Launch attempts: every one must be unable to run the agent again.
never_started=
for x in "$target"/.fleet/runs/*/attempts/*; do
	[ -d "$x" ] || continue
	owner=$(readlink "$x/owner" 2>/dev/null) || owner=
	case "$owner" in
	revoked) ;;
	'') never_started=1 ;;
	run)
		[ -e "$x/done" ] || [ -e "$x/stopped" ] || [ -e "$x/agent.exit" ] ||
			case " $opstopped " in *" ${x##*/} "*) ;; *) finish refused attempt_unconfirmed ;; esac ;;
	*) finish refused attempt_unconfirmed ;;
	esac
done

# Processes left behind. One that cannot be inspected at all does not block (docs/28).
[ -d /proc ] && readlink "/proc/$$/cwd" >/dev/null 2>&1 || finish refused process_check_failed
real=$(realpath -- "$target") || finish refused process_check_failed
patterns=
for n in $nonces; do patterns="$patterns${patterns:+
}QF_LAUNCH_NONCE=$n"; done
for p in /proc/[0-9]*; do
	cwd_read=1; env_read=1
	cwd=$(readlink "$p/cwd" 2>/dev/null) || cwd_read=
	environment=$(tr '\000' '\n' 2>/dev/null < "$p/environ") || env_read=
	case "$cwd" in "$real"|"$real"/*|"$real (deleted)") finish refused process_running ;; esac
	if [ -n "$patterns" ] && [ -n "$environment" ] && printf '%s\n' "$environment" | grep -Fxq -e "$patterns"; then
		finish refused process_running
	fi
	[ -n "$cwd_read$env_read" ] || [ ! -d "$p" ] || unreadable=$((unreadable + 1))
done

for f in MERGE_HEAD CHERRY_PICK_HEAD REVERT_HEAD BISECT_LOG rebase-merge rebase-apply sequencer index.lock; do
	! there "$admin/$f" || finish refused git_operation_in_progress
done
[ "$(git -C "$target" symbolic-ref -q HEAD)" = "refs/heads/$branch" ] || finish refused branch_mismatch

# Tracked run artifact directories cannot be moved aside, nor hidden from the status.
tracked=$(git -C "$target" ls-files -- .fleet .qf-chain) || finish refused status_failed
[ -z "$tracked" ] || finish refused dirty
listing=$(mktemp) || exit 1
trap 'rm -f -- "$listing"' EXIT
git --no-optional-locks -C "$target" status --porcelain=v1 -z --ignored=matching --untracked-files=all \
	--ignore-submodules=none -- . ':(exclude).fleet' ':(exclude).qf-chain' > "$listing" || finish refused status_failed
dirty=; ignored=
while IFS= read -r line; do
	case "$line" in
	'') ;;
	'!! '*)
		entry=${line#'!! '}; entry=${entry%/}; allowed=
		old_ifs=$IFS; IFS='
'; set -f
		for d in $disposable; do
			d=${d%/}
			case "$entry" in "$d"|"$d"/*) allowed=1 ;; esac
		done
		set +f; IFS=$old_ifs
		[ -n "$allowed" ] || ignored=1 ;;
	*) dirty=1 ;;
	esac
done <<QF_STATUS
$(tr '\000\n' '\n\001' < "$listing")
QF_STATUS
[ -z "$dirty" ] || finish refused dirty
[ -z "$ignored" ] || finish refused ignored_files

blocked_dirs=$(find "$target" -type d \( ! -uid "$(id -u)" -o ! -perm -u+w \) -print 2>&1) || blocked_dirs=unreadable
[ -z "$blocked_dirs" ] || finish refused not_removable

[ ! -d "$admin/modules" ] || finish refused submodules
gitlinks=$(git -C "$target" -c core.quotePath=false ls-files -s) || finish refused status_failed
while IFS= read -r line; do
	case "$line" in
	'160000 '*) ! there "$target/${line#*	}/.git" || finish refused submodules ;;
	esac
done <<QF_LINKS
$gitlinks
QF_LINKS

ahead=$(git -C "$target" rev-list HEAD --not --remotes) || finish refused unpushed
if [ -n "$ahead" ]; then
	head=$(git -C "$target" rev-parse HEAD) || finish refused unpushed
	case " $heads " in *" $head "*) ;; *) finish refused unpushed ;; esac
fi
[ "$mode" = apply ] || finish removable ''

# An attempt that never took the start right is revoked for good, as staging does.
if [ -n "$never_started" ]; then
	for x in "$target"/.fleet/runs/*/attempts/*; do
		[ -d "$x" ] && [ ! -L "$x/owner" ] || continue
		ln -s revoked "$x/owner" || finish refused attempt_unconfirmed
	done
fi
mkdir -p -- "$archive" || finish refused archive_failed
for n in .fleet .qf-chain; do
	there "$target/$n" || continue
	! there "$archive/$n" && mv -- "$target/$n" "$archive/$n" || { restore; finish refused archive_failed; }
done
[ ! -f "$admin/logs/HEAD" ] || cp -- "$admin/logs/HEAD" "$archive/HEAD.reflog"
if [ -e "$admin/locked" ]; then
	git -C "$repo" worktree unlock "$target" >&2 || { restore; finish refused remove_failed; }
fi
git -C "$repo" worktree remove "$target" >&2
if ! there "$target" && ! registered; then finish removed ''; fi
if there "$target" && registered && identity && intact && restore && mark; then
	finish refused remove_failed
fi
finish incomplete remove_failed
`

// CleanupWorktree runs one cleanup step for req.Allocation on its host. An error means the
// outcome is unknown.
func (a *SSHAdapter) CleanupWorktree(ctx context.Context, req WorktreeCleanupRequest) (store.WorktreeCheck, error) {
	check := store.WorktreeCheck{CheckedAt: time.Now().UTC()}
	al := req.Allocation
	if al == nil {
		return check, errors.New("adapter: no worktree allocation")
	}
	host, err := a.lookupHost(al.Host)
	if err != nil {
		return check, err
	}
	if isWindowsHost(host) || config.EndpointSnapshot(host) != al.Endpoint {
		return check, fmt.Errorf("adapter: the connection of host %q changed since worktree %s was allocated", al.Host, al.ID)
	}
	archive := al.ArchiveDir()
	for _, p := range []string{al.Path, al.RepoPath, archive} {
		if isPathDenied(p, host.DenyPaths) {
			return check, fmt.Errorf("%w: %q", ErrDeniedPath, p)
		}
	}
	body := shellAssignments("target", al.Path, "repo", al.RepoPath, "id", al.ID, "branch", al.Branch,
		"root", al.Root, "archive", archive, "mode", req.Mode, "generation", strconv.FormatInt(al.Generation, 10),
		"nonces", strings.Join(req.Nonces, " "), "opstopped", strings.Join(req.OperatorStopped, " "),
		"heads", strings.Join(req.VerifiedHeads, " "), "disposable", strings.Join(req.Disposable, "\n")) +
		worktreeOwnershipFuncs + worktreeCleanupBody
	res, err := a.transport.Run(ctx, host, lockedWorktreeCommand(body))
	if err != nil {
		return check, fmt.Errorf("clean up worktree: %w", err)
	}
	if res.ExitCode != 0 {
		return check, fmt.Errorf("clean up worktree failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "RESULT":
			check.Result = value
		case "REASON":
			check.Reason = value
		case "UNREADABLE":
			check.Unreadable, _ = strconv.Atoi(value)
		}
	}
	switch check.Result {
	case store.WorktreeCleanupRemoved, store.WorktreeCleanupRefused, store.WorktreeCleanupIncomplete, store.WorktreeCleanupRemovable:
		return check, nil
	}
	return check, errors.New("clean up worktree: the worker returned no result")
}
