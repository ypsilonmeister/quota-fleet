#!/usr/bin/env bash
# install-worker.sh — set up a quota-fleet worker host (Linux / WSL2 only).
#
# Installs pinned versions of gh and the agent CLIs (codex / claude / agy) into
# the user's home (no sudo), prepares the work directory and a baseline agent
# instruction file, then verifies everything and lists the manual steps left.
#
# Logins are NEVER automated. No secret values are printed.
#
# Usage: scripts/install-worker.sh [--dry-run] [--agents codex,claude[,agy]]
#                                  [--workdir DIR] [--skip-auth-check] [--help]
#
# Exit codes: 0 all verified / 1 verification or install failure / 2 prerequisites not met
set -euo pipefail

# ---------------------------------------------------------------------------
# Pinned versions — the ONLY place to change them. Never use "latest".
# ---------------------------------------------------------------------------
GH_VERSION="2.46.0"           # GitHub CLI release tag v${GH_VERSION}
CODEX_VERSION="0.169.1"       # npm: @openai/codex
CLAUDE_VERSION="2.1.331"      # npm: @anthropic-ai/claude-code
AGY_VERSION="1.0.0"           # Antigravity CLI; see AGY_URL_TEMPLATE
# agy has no verified public package channel. Set a pinned download URL
# template (tar.gz containing an `agy` binary; @VERSION@ and @ARCH@ are
# substituted, @ARCH@ = amd64|arm64). Empty => agy is reported as a manual step.
AGY_URL_TEMPLATE=""
AGY_SHA256_AMD64=""           # required when AGY_URL_TEMPLATE is set
AGY_SHA256_ARM64=""

PREFIX="${QF_PREFIX:-$HOME/.local}"     # binaries land in $PREFIX/bin
WORKDIR="${QF_WORKDIR:-$HOME/agent-work}"
AGENTS=""   # default decided after option parsing (agy only if AGY_URL_TEMPLATE is set)
DRY_RUN=0
SKIP_AUTH_CHECK=0
NET_PROBES=("https://registry.npmjs.org/" "https://github.com/")

# ---------------------------------------------------------------------------
log()  { printf '%s\n' "$*"; }
info() { printf '[info] %s\n' "$*"; }
ok()   { printf '[ ok ] %s\n' "$*"; }
warn() { printf '[warn] %s\n' "$*" >&2; }
die()  { printf '[FAIL] %s\n' "$1" >&2; exit "${2:-1}"; }
plan() { printf '[plan] %s\n' "$*"; }

FAILS=()
MANUAL=()
fail_item() { FAILS+=("$1"); printf '[FAIL] %s\n' "$1" >&2; }

usage() { sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; }

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY_RUN=1 ;;
    --skip-auth-check) SKIP_AUTH_CHECK=1 ;;
    --agents) [ -n "${2:-}" ] || die "--agents needs a value" 2; AGENTS="$2"; shift ;;
    --workdir) [ -n "${2:-}" ] || die "--workdir needs a value" 2; WORKDIR="$2"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown option: $1 (see --help)" 2 ;;
  esac
  shift
done

if [ -z "$AGENTS" ]; then
  AGENTS="codex,claude"
  [ -z "$AGY_URL_TEMPLATE" ] || AGENTS="agy,$AGENTS"
fi
want_agent() { case ",$AGENTS," in *",$1,"*) return 0 ;; *) return 1 ;; esac; }
for a in ${AGENTS//,/ }; do
  case "$a" in agy|codex|claude) ;; *) die "unknown agent: $a" 2 ;; esac
done

export PATH="$PREFIX/bin:$PATH"
[ "$DRY_RUN" = 1 ] && info "DRY-RUN: nothing will be changed on this host"

# run a mutating command, or only print it in dry-run
run() {
  if [ "$DRY_RUN" = 1 ]; then plan "$*"; else "$@"; fi
}

# ---------------------------------------------------------------------------
# 1. Prerequisites
# ---------------------------------------------------------------------------
check_prereqs() {
  local problems=() os arch
  os="$(uname -s)"
  [ "$os" = "Linux" ] || problems+=("unsupported OS '$os' (Linux / WSL2 only)")
  arch="$(uname -m)"
  case "$arch" in x86_64|aarch64|arm64) ;; *) problems+=("unsupported architecture '$arch'") ;; esac
  if [ "$os" = "Linux" ] && grep -qi microsoft /proc/version 2>/dev/null; then
    info "WSL2/WSL detected"
  fi
  [ "${BASH_VERSINFO[0]}" -ge 4 ] || problems+=("bash >= 4 required")
  [ "$(id -u)" -ne 0 ] || problems+=("do not run as root (installs into \$HOME)")

  local t
  for t in git curl tar sha256sum uname diff; do
    command -v "$t" >/dev/null 2>&1 || problems+=("required tool missing: $t (install with your package manager, e.g. apt-get install $t)")
  done
  if want_agent codex || want_agent claude; then
    command -v node >/dev/null 2>&1 && command -v npm >/dev/null 2>&1 \
      || problems+=("node and npm are required for codex/claude (install Node.js LTS first)")
  fi
  if command -v curl >/dev/null 2>&1; then
    local u
    for u in "${NET_PROBES[@]}"; do
      curl -fsSI --max-time 15 -o /dev/null "$u" 2>/dev/null \
        || problems+=("network: cannot reach $u (check proxy / DNS / firewall)")
    done
  fi
  if [ "${#problems[@]}" -gt 0 ]; then
    printf '[FAIL] prerequisites not met:\n' >&2
    printf '  - %s\n' "${problems[@]}" >&2
    exit 2
  fi
  ok "prerequisites (Linux, $arch, git/curl/tar/sha256sum$(want_agent codex || want_agent claude && echo ', node/npm'), network)"
}

deb_arch() { case "$(uname -m)" in x86_64) echo amd64 ;; *) echo arm64 ;; esac; }

# version string of a tool, empty if absent/unparseable
ver_of() { "$@" 2>/dev/null | head -n1 | grep -Eo '[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.]+)?' | head -n1 || true; }

# ---------------------------------------------------------------------------
# 2. Install
# ---------------------------------------------------------------------------
TMPD=""
cleanup() { [ -n "$TMPD" ] && rm -rf "$TMPD"; return 0; }
trap cleanup EXIT

install_tarball() { # name url sha256-or-"" binary-path-in-tar ; returns 1 on failure (already recorded)
  local name="$1" url="$2" sum="$3" binpath="$4" rc=0
  TMPD="$(mktemp -d)"
  _install_tarball_in "$name" "$url" "$sum" "$binpath" || rc=1
  rm -rf "$TMPD"; TMPD=""
  return "$rc"
}

_install_tarball_in() {
  local name="$1" url="$2" sum="$3" binpath="$4"
  curl -fsSL --max-time 300 -o "$TMPD/pkg.tgz" "$url" || { fail_item "$name: download failed ($url)"; return 1; }
  if [ -n "$sum" ]; then
    printf '%s  %s\n' "$sum" "$TMPD/pkg.tgz" | sha256sum -c --quiet - \
      || { fail_item "$name: checksum mismatch"; return 1; }
  fi
  tar -xzf "$TMPD/pkg.tgz" -C "$TMPD" || { fail_item "$name: extract failed"; return 1; }
  mkdir -p "$PREFIX/bin"
  install -m 0755 "$TMPD/$binpath" "$PREFIX/bin/$name" || { fail_item "$name: install into $PREFIX/bin failed"; return 1; }
}

install_gh() {
  local cur; cur="$(ver_of gh --version)"
  if [ "$cur" = "$GH_VERSION" ]; then ok "gh $cur already installed"; return; fi
  if [ -n "$cur" ]; then
    info "gh $cur found (pinned: $GH_VERSION); keeping existing install, not replacing"
    return
  fi
  local arch base sum
  arch="$(deb_arch)"
  base="https://github.com/cli/cli/releases/download/v${GH_VERSION}"
  if [ "$DRY_RUN" = 1 ]; then
    plan "download ${base}/gh_${GH_VERSION}_linux_${arch}.tar.gz, verify sha256 from checksums.txt, install to $PREFIX/bin/gh"
    return
  fi
  sum="$(curl -fsSL --max-time 60 "${base}/gh_${GH_VERSION}_checksums.txt" \
        | awk -v f="gh_${GH_VERSION}_linux_${arch}.tar.gz" '$2==f{print $1}')"
  [ -n "$sum" ] || { fail_item "gh: checksum not found for linux_${arch}"; return; }
  if install_tarball gh "${base}/gh_${GH_VERSION}_linux_${arch}.tar.gz" "$sum" \
    "gh_${GH_VERSION}_linux_${arch}/bin/gh"; then ok "gh ${GH_VERSION} installed"; fi
}

install_npm() { # agent-name bin pkg version
  local name="$1" bin="$2" pkg="$3" want="$4" cur
  cur="$(ver_of "$bin" --version)"
  if [ "$cur" = "$want" ]; then ok "$name $cur already installed"; return; fi
  if [ -n "$cur" ]; then
    info "$name $cur found (pinned: $want); keeping existing install, not replacing"
    return
  fi
  if [ "$DRY_RUN" = 1 ]; then plan "npm install -g --prefix $PREFIX ${pkg}@${want}"; return; fi
  npm install -g --prefix "$PREFIX" "${pkg}@${want}" >/dev/null 2>&1 \
    && ok "$name ${want} installed" || fail_item "$name: npm install ${pkg}@${want} failed (run it manually to see the error)"
}

install_agy() {
  local cur; cur="$(ver_of agy --version)"
  if [ -n "$cur" ]; then
    [ "$cur" = "$AGY_VERSION" ] && ok "agy $cur already installed" \
      || info "agy $cur found (pinned: $AGY_VERSION); keeping existing install, not replacing"
    return
  fi
  if [ -z "$AGY_URL_TEMPLATE" ]; then
    MANUAL+=("agy を手動で導入する（固定版 ${AGY_VERSION}）。スクリプト冒頭の AGY_URL_TEMPLATE に配布 URL と SHA256 を設定すれば自動導入できる")
    warn "agy: no install channel configured (AGY_URL_TEMPLATE empty); treated as manual step"
    return
  fi
  local arch url sum
  arch="$(deb_arch)"
  url="${AGY_URL_TEMPLATE//@VERSION@/$AGY_VERSION}"; url="${url//@ARCH@/$arch}"
  if [ "$arch" = amd64 ]; then sum="$AGY_SHA256_AMD64"; else sum="$AGY_SHA256_ARM64"; fi
  [ -n "$sum" ] || { fail_item "agy: AGY_SHA256_* not set for $arch"; return; }
  if [ "$DRY_RUN" = 1 ]; then plan "download $url, verify sha256, install to $PREFIX/bin/agy"; return; fi
  if install_tarball agy "$url" "$sum" agy; then ok "agy ${AGY_VERSION} installed"; fi
}

# ---------------------------------------------------------------------------
# 3. Work directory + baseline config (never overwrite)
# ---------------------------------------------------------------------------
BASELINE_FILE_CONTENT='# quota-fleet worker baseline (managed by scripts/install-worker.sh)

- Work only inside the job work directory you were started in.
- Do not print, log, or commit tokens, passwords, or other secrets.
- Do not push to the default branch or force-push; push to your own branch only.
- Run the project tests before pushing; report failures verbatim.
- When blocked or when a limit is hit, stop and say so instead of retrying silently.
'

place_file() { # path content
  local path="$1" content="$2"
  if [ ! -e "$path" ]; then
    if [ "$DRY_RUN" = 1 ]; then plan "create $path"; else printf '%s' "$content" >"$path"; ok "created $path"; fi
    return
  fi
  if [ "$(cat "$path")" = "$(printf '%s' "$content")" ]; then ok "$path already up to date"; return; fi
  # Differs: leave the existing file untouched (no backup: re-runs must have zero
  # side effects) and report only the size of the diff (the diff text itself is
  # not echoed — an existing file might hold sensitive content).
  local diffn
  diffn="$(diff <(printf '%s' "$content") "$path" | grep -c '^[<>]' || true)"
  if [ "$DRY_RUN" = 1 ]; then
    plan "$path exists and differs ($diffn lines); would leave it untouched"
  else
    warn "$path exists and differs from baseline ($diffn differing lines); NOT overwritten"
  fi
  MANUAL+=("$path が基準設定と異なる。確認: diff <(baseline) $path（上書きはしていない）")
}

setup_workdir() {
  if [ -d "$WORKDIR" ]; then ok "work dir $WORKDIR exists"; else run mkdir -p "$WORKDIR"; [ "$DRY_RUN" = 1 ] || ok "created $WORKDIR"; fi
  case ":$PATH_ORIG:" in *":$PREFIX/bin:"*) ;; *)
    MANUAL+=("PATH に $PREFIX/bin を追加する（例: ~/.profile に export PATH=\"$PREFIX/bin:\$PATH\"）") ;; esac
  if [ "$DRY_RUN" = 1 ] && [ ! -d "$WORKDIR" ]; then
    plan "create $WORKDIR/AGENTS.md and $WORKDIR/CLAUDE.md (baseline)"
    return
  fi
  place_file "$WORKDIR/AGENTS.md" "$BASELINE_FILE_CONTENT"
  place_file "$WORKDIR/CLAUDE.md" "$BASELINE_FILE_CONTENT"
}

# ---------------------------------------------------------------------------
# 5. Verification
# ---------------------------------------------------------------------------
VERIFY_LINES=()
GH_LOGGED_IN=0
verify_cli() { # name bin pinned
  local name="$1" bin="$2" pinned="$3" v
  if ! command -v "$bin" >/dev/null 2>&1; then
    if [ "$bin" = agy ] && [ -z "$AGY_URL_TEMPLATE" ]; then
      # same text in dry-run and real run: this script cannot install it
      fail_item "$name: not installed and no install channel configured (manual install required)"
      VERIFY_LINES+=("$name: MISSING (manual install required; AGY_URL_TEMPLATE empty)"); return
    fi
    if [ "$DRY_RUN" = 1 ]; then VERIFY_LINES+=("$name: (dry-run) not installed yet"); return; fi
    fail_item "$name: command not found"; VERIFY_LINES+=("$name: MISSING"); return
  fi
  v="$(ver_of "$bin" --version)"
  if [ -z "$v" ]; then fail_item "$name: --version returned nothing parseable"; VERIFY_LINES+=("$name: FAIL"); return; fi
  # harmless probe: help text must render
  if ! "$bin" --help >/dev/null 2>&1; then fail_item "$name: --help probe failed"; VERIFY_LINES+=("$name $v: probe FAIL"); return; fi
  if [ "$v" != "$pinned" ]; then
    VERIFY_LINES+=("$name $v (pinned $pinned: version differs, existing install kept)")
  else
    VERIFY_LINES+=("$name $v OK")
  fi
}

verify_all() {
  verify_cli git git "$(ver_of git --version)"
  verify_cli gh gh "$GH_VERSION"
  want_agent codex  && verify_cli codex codex "$CODEX_VERSION"
  want_agent claude && verify_cli claude claude "$CLAUDE_VERSION"
  want_agent agy    && verify_cli agy agy "$AGY_VERSION"

  if [ "$SKIP_AUTH_CHECK" = 1 ]; then
    VERIFY_LINES+=("gh auth: skipped (--skip-auth-check)")
  elif command -v gh >/dev/null 2>&1; then
    # output is captured and never echoed: it may contain token fragments
    local out acct
    if out="$(gh auth status 2>&1)"; then
      acct="$(printf '%s\n' "$out" | grep -Eo 'account [^ ]+' | head -n1 || true)"
      VERIFY_LINES+=("gh auth: logged in ${acct:+($acct)}")
      GH_LOGGED_IN=1
    else
      fail_item "gh auth status: not logged in (run: gh auth login)"
      VERIFY_LINES+=("gh auth: NOT LOGGED IN")
    fi
  elif [ "$DRY_RUN" = 1 ]; then
    VERIFY_LINES+=("gh auth: (dry-run) skipped, gh not installed")
  fi
}

# ---------------------------------------------------------------------------
main() {
  PATH_ORIG="${PATH#"$PREFIX/bin:"}"
  check_prereqs
  install_gh
  want_agent codex  && install_npm codex codex "@openai/codex" "$CODEX_VERSION"
  want_agent claude && install_npm claude claude "@anthropic-ai/claude-code" "$CLAUDE_VERSION"
  want_agent agy    && install_agy
  setup_workdir

  # 4. Manual steps (logins are never automated)
  want_agent claude && MANUAL+=("claude にログイン: claude を起動して認証（または claude auth login）")
  want_agent codex  && MANUAL+=("codex にログイン: codex login")
  want_agent agy    && MANUAL+=("agy にログイン: agy を起動して認証")
  MANUAL+=("fleet.yaml にこのホストを登録する（workdir_root: $WORKDIR を絶対パスで）")

  log ""; log "== 検証 =="
  verify_all
  printf '  - %s\n' "${VERIFY_LINES[@]}"
  # gh login is a manual step unless it was verified (not when skipped / not checkable)
  [ "$GH_LOGGED_IN" = 1 ] || MANUAL+=("gh にログイン: gh auth login（トークンはこの script では扱わない）")

  log ""; log "== 残りの手作業 =="
  local i=1 m
  for m in "${MANUAL[@]}"; do printf '  %d. %s\n' "$i" "$m"; i=$((i+1)); done

  log ""
  if [ "${#FAILS[@]}" -gt 0 ]; then
    printf '[FAIL] %d item(s) failed:\n' "${#FAILS[@]}" >&2
    printf '  - %s\n' "${FAILS[@]}" >&2
    exit 1
  fi
  [ "$DRY_RUN" = 1 ] && ok "dry-run finished (no changes made)" || ok "all checks passed"
}

main
