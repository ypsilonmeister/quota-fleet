package changeguard

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	// MaxOutputBytes bounds the observations one inspection sends back to serve.
	MaxOutputBytes = 4 << 20
	headerPrefix   = "qf-guard/1 "
)

// Reasons of an inspection that will not succeed on a retry.
const (
	ReasonDiffTooLarge  = "diff_too_large"
	ReasonBaseMissing   = "base_missing"
	ReasonCommitMissing = "commit_missing"
	ReasonBranchMissing = "branch_missing"
	ReasonRootMissing   = "root_missing"
	ReasonNotRepository = "not_a_repository"
	ReasonNoHead        = "no_head"
	ReasonToplevel      = "toplevel_mismatch"
)

// Unavailable is a definite inability to inspect. Every other error may pass on a retry.
type Unavailable struct{ Reason string }

func (u *Unavailable) Error() string { return "inspection unavailable: " + u.Reason }

// Output is the result of one command on the worker.
type Output struct {
	ExitCode       int
	Stdout, Stderr string
}

// Runner executes a POSIX sh script on the worker, in the job's workdir.
type Runner func(ctx context.Context, script string) (Output, error)

// ErrRun wraps a failure to run the script at all (transport, timeout).
var ErrRun = errors.New("could not run the inspection on the worker")

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// IsSHA reports whether s is a full lowercase SHA-1 object name.
func IsSHA(s string) bool { return shaRe.MatchString(s) }

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const preamble = `set -u
for v in $(env | sed -n 's/^\(GIT_[A-Za-z0-9_]*\)=.*/\1/p'); do unset "$v"; done
GIT_NO_REPLACE_OBJECTS=1
GIT_OPTIONAL_LOCKS=0
export GIT_NO_REPLACE_OBJECTS GIT_OPTIONAL_LOCKS
unavailable() { printf 'qf-guard/1 unavailable %s\n' "$1"; exit 0; }
`

const baseScript = preamble + `
wd=$(pwd -P) || exit 70
top=$(git rev-parse --show-toplevel) || unavailable not_a_repository
top=$(cd "$top" 2>/dev/null && pwd -P) || unavailable toplevel_mismatch
case "${wd%/}/" in "${top%/}"/*) ;; *) unavailable toplevel_mismatch ;; esac
head=$(git rev-parse --verify -q 'HEAD^{commit}') || unavailable no_head
printf 'qf-guard/1 base %s\n%s' "$head" "$top"
`

// Base reads the commit and the top directory a guarded job starts from.
func Base(ctx context.Context, run Runner) (sha, root string, err error) {
	out, err := execute(ctx, run, baseScript)
	if err != nil {
		return "", "", err
	}
	header, rest, ok := strings.Cut(out, "\n")
	if f := strings.Fields(strings.TrimPrefix(header, headerPrefix)); ok && strings.HasPrefix(header, headerPrefix) && len(f) == 2 {
		if f[0] == "unavailable" {
			return "", "", &Unavailable{Reason: f[1]}
		}
		if f[0] == "base" && IsSHA(f[1]) && strings.HasPrefix(rest, "/") {
			return f[1], rest, nil
		}
	}
	return "", "", errors.New("malformed base output")
}

func execute(ctx context.Context, run Runner, script string) (string, error) {
	res, err := run(ctx, script)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrRun, err)
	}
	if res.ExitCode != 0 {
		detail := strings.TrimSpace(res.Stderr)
		if len(detail) > 500 {
			detail = detail[len(detail)-500:]
		}
		return "", fmt.Errorf("inspection exited with %d: %s", res.ExitCode, strings.ToValidUTF8(detail, ""))
	}
	return res.Stdout, nil
}

// Target is what an inspection compares with the base.
type Target struct {
	Base, Root string
	// Branch is the chain's working branch, or "".
	Branch string
	// Commits are commits reported by artifacts.
	Commits []string
}

// inspectScript writes each observation to its own file and checks every exit status
// before anything is printed, so a failure in the middle is never read as no change.
const inspectScript = `
tmp=$(mktemp -d) || exit 70
trap 'rm -rf "$tmp"' EXIT
trap 'exit 70' HUP INT TERM
cd "$root" 2>/dev/null || unavailable root_missing
g() {
	git -c core.fsmonitor=false -c core.sparseCheckout=false -c core.attributesFile=/dev/null \
		-c core.ignoreStat=false -c core.hooksPath=/dev/null --work-tree="$root" "$@"
}
d() { g "$@" --raw --numstat -z --no-renames --no-ext-diff --no-textconv --ignore-submodules=none; }
# The subshell keeps the temporary index from reaching a later command, whatever sh is.
with_index() { (GIT_INDEX_FILE=$1; export GIT_INDEX_FILE; shift; "$@"); }
g rev-parse --git-dir >/dev/null || unavailable not_a_repository
g cat-file -e "$base^{commit}" || unavailable base_missing

head=$(g rev-parse --verify -q 'HEAD^{commit}') || unavailable commit_missing
commits=$head
if [ -n "$branch" ]; then
	tip=$(g rev-parse --verify -q --end-of-options "refs/heads/$branch^{commit}") || unavailable branch_missing
	commits="$commits $tip"
fi
for c in $reported; do
	g cat-file -e "$c^{commit}" || unavailable commit_missing
	commits="$commits $c"
done
seen=" "
: >"$tmp/commits"
: >"$tmp/checked"
for c in $commits; do
	case "$seen" in *" $c "*) continue ;; esac
	seen="$seen$c "
	printf '%s\n' "$c" >>"$tmp/checked"
	d diff-tree -r "$base" "$c" >>"$tmp/commits" || exit 71
done

d diff-index --cached "$base" >"$tmp/index" || exit 72

with_index "$tmp/base.index" g read-tree "$base" || exit 73
with_index "$tmp/base.index" g update-index -q --really-refresh >/dev/null || exit 73
with_index "$tmp/base.index" d diff-files >"$tmp/worktree" || exit 74

with_index "$tmp/base.index" g ls-files -o -z -- . ':(top,exclude).fleet/' ':(top,exclude).qf-chain/' >"$tmp/others" || exit 75
g ls-tree -r -z --full-tree "$base" >"$tmp/tree" || exit 75
LC_ALL=C sed -z -n 's/^100\(644\|755\) blob [0-9a-f]*\t\(\(.*\/\)\{0,1\}\.gitignore\)$/\2/p' "$tmp/tree" >"$tmp/ignorefiles" || exit 75
: >"$tmp/ignored"
if [ -s "$tmp/ignorefiles" ] && [ -s "$tmp/others" ]; then
	objects=$(g rev-parse --path-format=absolute --git-path objects) || exit 76
	mkdir "$tmp/home" || exit 76
	ig() {
		(cd "$tmp/ig" && HOME="$tmp/home" XDG_CONFIG_HOME="$tmp/home" GIT_CONFIG_NOSYSTEM=1 \
			GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null \
			git -c core.excludesFile=/dev/null -c core.attributesFile=/dev/null -c core.hooksPath=/dev/null "$@")
	}
	HOME="$tmp/home" XDG_CONFIG_HOME="$tmp/home" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null \
		git init -q --template= "$tmp/ig" || exit 76
	mkdir -p "$tmp/ig/.git/objects/info" || exit 76
	printf '%s\n' "$objects" >"$tmp/ig/.git/objects/info/alternates" || exit 76
	ig read-tree "$base" || exit 76
	ig checkout-index -f -z --stdin <"$tmp/ignorefiles" || exit 76
	# "./" keeps a path that starts with ":" from being read as pathspec magic.
	LC_ALL=C sed -z 's|^|./|' "$tmp/others" >"$tmp/query" || exit 77
	ig check-ignore --no-index -z --stdin <"$tmp/query" >"$tmp/matched"
	rc=$?
	[ "$rc" -le 1 ] || exit 77
	LC_ALL=C sed -z 's|^\./||' "$tmp/matched" >"$tmp/ignored" || exit 77
fi
LC_ALL=C sort -z "$tmp/others" >"$tmp/others.sorted" || exit 78
LC_ALL=C sort -z "$tmp/ignored" >"$tmp/ignored.sorted" || exit 78
LC_ALL=C comm -z -23 "$tmp/others.sorted" "$tmp/ignored.sorted" >"$tmp/rest" || exit 78
# A nested repository is one added path of unknown size; add -N would fail on an unborn one.
LC_ALL=C sed -z -n 's|/$||p' "$tmp/rest" >"$tmp/nested" || exit 78
LC_ALL=C sed -z -n '/\/$/!p' "$tmp/rest" >"$tmp/files" || exit 78
: >"$tmp/untracked"
if [ -s "$tmp/files" ]; then
	# A second index: adding to the base index could drop the record of a replaced file.
	with_index "$tmp/new.index" g read-tree --empty || exit 79
	with_index "$tmp/new.index" g --literal-pathspecs add -N -f --pathspec-from-file="$tmp/files" --pathspec-file-nul || exit 79
	with_index "$tmp/new.index" d diff-files >"$tmp/untracked" || exit 79
fi

total=0
for name in checked commits index worktree untracked nested; do
	size=$(wc -c <"$tmp/$name") || exit 80
	total=$((total + size))
done
[ "$total" -le "$limit" ] || unavailable diff_too_large
for name in checked commits index worktree untracked nested; do
	size=$(wc -c <"$tmp/$name") || exit 80
	printf 'qf-guard/1 %s %s\n' "$name" "$((size))"
	cat "$tmp/$name" || exit 80
done
printf 'qf-guard/1 end 0\n'
`

var sections = []string{"checked", "commits", "index", "worktree", "untracked", "nested"}

func script(t Target) (string, error) {
	if !IsSHA(t.Base) || !strings.HasPrefix(t.Root, "/") {
		return "", &Unavailable{Reason: ReasonBaseMissing}
	}
	for _, c := range t.Commits {
		if !IsSHA(c) {
			return "", &Unavailable{Reason: ReasonCommitMissing}
		}
	}
	vars := "base=" + quote(t.Base) + "\nroot=" + quote(t.Root) + "\nbranch=" + quote(t.Branch) +
		"\nreported=" + quote(strings.Join(t.Commits, " ")) + "\nlimit=" + strconv.Itoa(MaxOutputBytes) + "\n"
	return preamble + vars + inspectScript, nil
}

// Inspect observes the changes of the worker's checkout against the base.
func Inspect(ctx context.Context, run Runner, t Target) (*Changes, error) {
	sh, err := script(t)
	if err != nil {
		return nil, err
	}
	out, err := execute(ctx, run, sh)
	if err != nil {
		return nil, err
	}
	return parse(out)
}
