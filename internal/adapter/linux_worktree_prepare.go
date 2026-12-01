package adapter

import (
	"context"
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// Run both the check and the create inside a worker-side lock. A detached Git
// operation still owns the lock after an SSH disconnect.
func (l *linuxLauncher) prepareLockedWorktree(ctx context.Context, host config.HostConfig, workdir, repo, branch, ref, add string) error {
	if ref == "" {
		ref = "HEAD"
	}
	verifyRef := fmt.Sprintf(`test "$(git -C "$target" rev-parse --verify HEAD)" = "$(git -C "$repo" rev-parse --verify --end-of-options %s)" &&
		test "$(git -C "$target" symbolic-ref -q HEAD; :)" = ""`, shellQuote(ref+"^{commit}"))
	if branch != "" {
		verifyRef = `test "$(git -C "$target" symbolic-ref -q HEAD)" = ` + shellQuote("refs/heads/"+branch)
	}

	verify := `
verify() {
	test -f "$target/.git" && test ! -L "$target/.git" &&
	admin=$(git -C "$target" rev-parse --path-format=absolute --git-dir) &&
	common=$(git -C "$target" rev-parse --path-format=absolute --git-common-dir) &&
	expected=$(git -C "$repo" rev-parse --path-format=absolute --git-common-dir) &&
	test "$common" = "$expected" && test "$admin" != "$common" &&
	test "$(dirname "$admin")" = "$common/worktrees" &&
	test "$(realpath -- "$(cat "$admin/gitdir")")" = "$(realpath -- "$target/.git")" &&
	test -f "$admin/index" && test ! -e "$admin/index.lock" &&
	git -C "$target" rev-parse --verify HEAD >/dev/null &&
	deleted=$(git -C "$target" ls-files --deleted) && test -z "$deleted" &&
	` + verifyRef + `
}
registered() {
	path=$(realpath -m -- "$target") || return 2
	worktrees=$(git -C "$repo" worktree list --porcelain) || return 2
	printf '%s\n' "$worktrees" | grep -Fxq -- "worktree $path"
}
repair() { printf '%s\n' 'worktree metadata, checkout or ref needs inspection' >&2; exit 73; }
`
	// Reserve the exit code for our own integrity check. A failed add with no
	// destination is a definitive command failure. A partial checkout needs repair.
	body := "target=" + shellPath(workdir) + "\nrepo=" + shellPath(repo) + "\n" + verify +
		`if [ -e "$target/.git" ] || [ -L "$target/.git" ]; then verify || repair; exit 0; fi
registered; registration=$?
case "$registration" in 0) repair;; 1) ;; *) exit 1;; esac
if [ -d "$target" ]; then
	entries=$(ls -A -- "$target") || exit 1
	test -z "$entries" || repair
fi
` + "(" + add + `) || {
	registered && repair
	if [ -d "$target" ]; then
		entries=$(ls -A -- "$target") || exit 1
		test -z "$entries" || repair
	fi
	exit 1
}
verify || repair
`
	cmd := `lockdir="$HOME/.cache/quota-fleet"; mkdir -p -- "$lockdir" &&
		flock -x "$lockdir/worktree-prepare.lock" sh -c ` + shellQuote(body)
	res, err := l.transport.Run(ctx, host, cmd)
	switch {
	case err != nil:
		return preparationTransportError("prepare locked worktree", err)
	case res.ExitCode == 73:
		return ErrPreparationRepair
	case res.ExitCode != 0:
		return fmt.Errorf("prepare locked worktree failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	default:
		return nil
	}
}
