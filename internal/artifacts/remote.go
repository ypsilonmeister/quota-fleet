package artifacts

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

const remoteStartTimeFunc = `qf_stt() { qf_s=$(cat "/proc/$1/stat" 2>/dev/null) || return 1; qf_s=${qf_s##*) }; set -- $qf_s; [ "$#" -ge 20 ] || return 1; shift 19; printf '%s' "$1"; }`

func applyRemoteJobTarget(
	ctx context.Context,
	tr adapter.Transport,
	target JobTarget,
	jobID int64,
	action Action,
	enforce bool,
	dbNonces []string,
	operatorStopped []string,
) targetOutcome {
	if tr == nil {
		return targetOutcome{Skipped: true, SkipReason: "no_transport"}
	}
	if err := ctx.Err(); err != nil {
		return targetOutcome{Err: err}
	}
	cmd := buildRemoteActionScript(target, jobID, action, enforce, dbNonces, operatorStopped)
	res, err := tr.Run(ctx, target.Host, cmd)
	if err != nil {
		return targetOutcome{Err: fmt.Errorf("remote artifact %s job %d: %w", action, jobID, err)}
	}
	if res.ExitCode != 0 {
		return targetOutcome{Err: fmt.Errorf("remote artifact %s job %d failed (exit %d): %s", action, jobID, res.ExitCode, strings.TrimSpace(res.Stderr))}
	}
	return parseRemoteActionOutput(res.Stdout)
}

func buildRemoteActionScript(
	target JobTarget,
	jobID int64,
	action Action,
	enforce bool,
	dbNonces []string,
	operatorStopped []string,
) string {
	jobIDStr := strconv.FormatInt(jobID, 10)
	enforceFlag := "0"
	if enforce {
		enforceFlag = "1"
	}
	actionStr := string(action)

	var b strings.Builder
	line := func(format string, args ...any) {
		if len(args) == 0 {
			b.WriteString(format)
			b.WriteByte('\n')
			return
		}
		fmt.Fprintf(&b, format+"\n", args...)
	}
	line("%s", remoteStartTimeFunc)
	line("base=%s", adapter.ShellPath(target.BaseDir))
	line("job_id=%s", adapter.ShellQuote(jobIDStr))
	line("action=%s", adapter.ShellQuote(actionStr))
	line("enforce=%s", adapter.ShellQuote(enforceFlag))
	line("nonces=%s", adapter.ShellQuote(strings.Join(dbNonces, " ")))
	line("opstopped=%s", adapter.ShellQuote(" "+strings.Join(operatorStopped, " ")+" "))
	line(`tmp=`)
	line(`trap 'rm -f -- "$tmp"' EXIT`)
	line(`[ -d /proc ] && [ -r /proc/self/stat ] && readlink "/proc/$$/cwd" >/dev/null 2>&1 || { printf 'SKIP:process_check_failed\n'; exit 0; }`)
	line(`fleet_dir="$base/.fleet"`)
	line(`runs_dir="$fleet_dir/runs"`)
	line(`job_dir="$runs_dir/$job_id"`)
	line(`for d in "$base" "$fleet_dir" "$runs_dir" "$job_dir"; do`)
	line(`  if [ ! -e "$d" ] && [ ! -L "$d" ]; then printf 'RESULT=noop\n'; exit 0; fi`)
	line(`  if [ -L "$d" ] || [ ! -d "$d" ]; then printf 'SKIP:symlink\n'; exit 0; fi`)
	line(`done`)

	line(`all_nonces="$nonces"`)
	line(`never_started=`)
	line(`att_root="$job_dir/attempts"`)
	line(`if [ -e "$att_root" ] || [ -L "$att_root" ]; then`)
	line(`  if [ -L "$att_root" ] || [ ! -d "$att_root" ]; then printf 'SKIP:symlink\n'; exit 0; fi`)
	line(`  for x in "$att_root"/*; do`)
	line(`    [ -e "$x" ] || [ -L "$x" ] || continue`)
	line(`    if [ -L "$x" ]; then printf 'SKIP:symlink\n'; exit 0; fi`)
	line(`    [ -d "$x" ] || continue`)
	line(`    n=${x##*/}`)
	line(`    all_nonces="$all_nonces $n"`)
	line(`    if [ ! -e "$x/owner" ] && [ ! -L "$x/owner" ]; then`)
	line(`      never_started=1`)
	line(`      continue`)
	line(`    fi`)
	line(`    if [ ! -L "$x/owner" ]; then printf 'SKIP:unreadable_owner\n'; exit 0; fi`)
	line(`    o=$(readlink "$x/owner" 2>/dev/null) || o=`)
	line(`    case "$o" in`)
	line(`      revoked) ;;`)
	line(`      run)`)
	line(`        if [ -e "$x/done" ] || [ -e "$x/stopped" ] || [ -e "$x/agent.exit" ]; then :;`)
	line(`        else case "$opstopped" in *" $n "*) ;; *) printf 'SKIP:attempt_unconfirmed\n'; exit 0 ;; esac; fi ;;`)
	line(`      *) printf 'SKIP:unreadable_owner\n'; exit 0 ;;`)
	line(`    esac`)
	line(`  done`)
	line(`fi`)

	line(`for x in "$job_dir"/attempt-*; do`)
	line(`  [ -e "$x" ] || [ -L "$x" ] || continue`)
	line(`  if [ -L "$x" ]; then printf 'SKIP:symlink\n'; exit 0; fi`)
	line(`  [ -d "$x" ] || continue`)
	line(`  n=${x#"$job_dir/attempt-"}`)
	line(`  [ -n "$n" ] && all_nonces="$all_nonces $n"`)
	line(`done`)

	// PID file checks with <starttime> verification via qf_stt.
	line(`check_pid_dir() {`)
	line(`  pd="$1"; pn="$2"`)
	line(`  [ -e "$pd/agent.pid" ] || [ -L "$pd/agent.pid" ] || return 0`)
	line(`  if [ -L "$pd/agent.pid" ] || [ ! -f "$pd/agent.pid" ]; then printf 'SKIP:process_check_failed\n'; exit 0; fi`)
	line(`  p=; st=`)
	line(`  read -r p st 2>/dev/null < "$pd/agent.pid" || { printf 'SKIP:process_check_failed\n'; exit 0; }`)
	line(`  case "$p" in ''|0*|*[!0-9]*) [ -e "$pd/agent.exit" ] && return 0; printf 'SKIP:process_check_failed\n'; exit 0 ;; esac`)
	line(`  if [ -n "$st" ]; then`)
	line(`    case "$st" in *[!0-9]*) [ -e "$pd/agent.exit" ] && return 0; printf 'SKIP:process_check_failed\n'; exit 0 ;; esac`)
	line(`    if cur=$(qf_stt "$p"); then`)
	line(`      if [ "$cur" = "$st" ]; then`)
	line(`        if [ -n "$pn" ] && env_out=$(LC_ALL=C tr '\000' '\n' 2>/dev/null < "/proc/$p/environ"); then`)
	line(`          if printf '%s\n' "$env_out" | grep -Fxq -e "QF_LAUNCH_NONCE=$pn"; then printf 'SKIP:process_running\n'; exit 0; fi`)
	line(`        else`)
	line(`          printf 'SKIP:process_running\n'; exit 0`)
	line(`        fi`)
	line(`      fi`)
	line(`    elif [ -d "/proc/$p" ] || [ ! -r /proc/self/stat ]; then`)
	line(`      printf 'SKIP:process_check_failed\n'; exit 0`)
	line(`    fi`)
	line(`  else`)
	line(`    [ -e "$pd/agent.exit" ] && return 0`)
	line(`    if kill -0 "$p" 2>/dev/null; then printf 'SKIP:process_running\n'; exit 0; fi`)
	line(`  fi`)
	line(`}`)
	line(`check_pid_dir "$job_dir" ""`)
	line(`if [ -d "$att_root" ]; then`)
	line(`  for x in "$att_root"/*; do [ -d "$x" ] && check_pid_dir "$x" "${x##*/}"; done`)
	line(`fi`)
	line(`for x in "$job_dir"/attempt-*; do [ -d "$x" ] && check_pid_dir "$x" ""; done`)

	// Scan /proc/[0-9]*/environ for any known nonce.
	line(`patterns=`)
	line(`for n in $all_nonces; do`)
	line(`  [ -n "$n" ] || continue`)
	line(`  patterns="$patterns${patterns:+`)
	line(`}QF_LAUNCH_NONCE=$n"`)
	line(`done`)
	line(`if [ -n "$patterns" ]; then`)
	line(`  for p in /proc/[0-9]*; do`)
	line(`    [ -r "$p/environ" ] || continue`)
	line(`    env_out=$(LC_ALL=C tr '\000' '\n' 2>/dev/null < "$p/environ") || continue`)
	line(`    if printf '%s\n' "$env_out" | grep -Fxq -e "$patterns"; then printf 'SKIP:process_running\n'; exit 0; fi`)
	line(`  done`)
	line(`fi`)

	// Pass 1 for compress: validate all allowlist files and existing .gz files before any mutation.
	line(`validate_compress_dir() {`)
	line(`  vd_dir="$1"`)
	line(`  for f in "$vd_dir"/agent.log "$vd_dir"/agent.err.log "$vd_dir"/agent.resume-rejected.log "$vd_dir"/prompt.txt "$vd_dir"/agent.retry-?*.log; do`)
	line(`    [ -e "$f" ] || [ -L "$f" ] || continue`)
	line(`    if [ -L "$f" ] || [ ! -f "$f" ]; then printf 'SKIP:symlink\n'; exit 0; fi`)
	line(`    if [ -e "$f.gz" ] || [ -L "$f.gz" ]; then`)
	line(`      if [ -L "$f.gz" ] || [ ! -f "$f.gz" ]; then printf 'SKIP:symlink\n'; exit 0; fi`)
	line(`    fi`)
	line(`  done`)
	line(`}`)
	line(`if [ "$action" = "compress" ]; then`)
	line(`  validate_compress_dir "$job_dir"`)
	line(`  if [ -d "$att_root" ]; then for x in "$att_root"/*; do [ -d "$x" ] && validate_compress_dir "$x"; done; fi`)
	line(`  for x in "$job_dir"/attempt-*; do [ -d "$x" ] && validate_compress_dir "$x"; done`)
	line(`fi`)

	// Revoke ownerless attempts only after all read-only safety checks and pre-validation passed.
	line(`if [ "$enforce" = "1" ] && [ -n "$never_started" ] && [ -d "$att_root" ]; then`)
	line(`  for x in "$att_root"/*; do`)
	line(`    [ -d "$x" ] || continue`)
	line(`    if [ -e "$x/owner" ] || [ -L "$x/owner" ]; then continue; fi`)
	line(`    if ln -s revoked "$x/owner" 2>/dev/null; then`)
	line(`      if [ "$action" = "compress" ]; then : > "$x/stopped" 2>/dev/null || true; fi`)
	line(`      continue`)
	line(`    fi`)
	line(`    if [ ! -L "$x/owner" ]; then printf 'SKIP:attempt_unconfirmed\n'; exit 0; fi`)
	line(`    n=${x##*/}`)
	line(`    o=$(readlink "$x/owner" 2>/dev/null) || o=`)
	line(`    case "$o" in`)
	line(`      revoked) ;;`)
	line(`      run)`)
	line(`        if [ -e "$x/done" ] || [ -e "$x/stopped" ] || [ -e "$x/agent.exit" ]; then :;`)
	line(`        else case "$opstopped" in *" $n "*) ;; *) printf 'SKIP:attempt_unconfirmed\n'; exit 0 ;; esac; fi ;;`)
	line(`      *) printf 'SKIP:attempt_unconfirmed\n'; exit 0 ;;`)
	line(`    esac`)
	line(`  done`)
	line(`fi`)

	// Action: compress (Pass 2)
	line(`if [ "$action" = "compress" ]; then`)
	line(`  comp_files=0; reclaimed=0`)
	line(`  compress_dir() {`)
	line(`    cd_dir="$1"`)
	line(`    for f in "$cd_dir"/agent.log "$cd_dir"/agent.err.log "$cd_dir"/agent.resume-rejected.log "$cd_dir"/prompt.txt "$cd_dir"/agent.retry-?*.log; do`)
	line(`      [ -e "$f" ] || [ -L "$f" ] || continue`)
	line(`      if [ -L "$f" ] || [ ! -f "$f" ]; then printf 'SKIP:symlink\n'; exit 0; fi`)
	line(`      if [ -e "$f.gz" ] || [ -L "$f.gz" ]; then`)
	line(`        if [ -L "$f.gz" ] || [ ! -f "$f.gz" ]; then printf 'SKIP:symlink\n'; exit 0; fi`)
	line(`      fi`)
	line(`      if [ "$enforce" != "1" ]; then comp_files=$((comp_files + 1)); continue; fi`)
	line(`      src_sz=$(wc -c < "$f" 2>/dev/null || printf 0)`)
	line(`      old_gz=0; [ -f "$f.gz" ] && old_gz=$(wc -c < "$f.gz" 2>/dev/null || printf 0)`)
	line(`      tmp=$(mktemp "$cd_dir/.qf-compress.XXXXXX") || exit 1`)
	line(`      gzip -c < "$f" > "$tmp" || exit 1`)
	line(`      touch -r "$f" "$tmp" 2>/dev/null || true`)
	line(`      new_gz=$(wc -c < "$tmp" 2>/dev/null || printf 0)`)
	line(`      mv -f -- "$tmp" "$f.gz" || exit 1`)
	line(`      tmp=`)
	line(`      rm -f -- "$f" || exit 1`)
	line(`      comp_files=$((comp_files + 1))`)
	line(`      diff=$((src_sz + old_gz - new_gz))`)
	line(`      [ "$diff" -gt 0 ] && reclaimed=$((reclaimed + diff))`)
	line(`    done`)
	line(`  }`)
	line(`  compress_dir "$job_dir"`)
	line(`  if [ -d "$att_root" ]; then for x in "$att_root"/*; do [ -d "$x" ] && compress_dir "$x"; done; fi`)
	line(`  for x in "$job_dir"/attempt-*; do [ -d "$x" ] && compress_dir "$x"; done`)
	line(`  printf 'RESULT=ok\nCOMPRESSED=%s\nRECLAIMED=%s\n' "$comp_files" "$reclaimed"`)
	line(`  exit 0`)
	line(`fi`)

	// Action: delete
	line(`if [ "$action" = "delete" ]; then`)
	line(`  total_bytes=$(find "$job_dir" -type f -exec stat -c '%s' {} + 2>/dev/null | awk '{s+=$1} END {print s+0}')`)
	line(`  [ -n "$total_bytes" ] || total_bytes=0`)
	line(`  if [ "$enforce" = "1" ]; then rm -rf -- "$job_dir" || exit 1; fi`)
	line(`  printf 'RESULT=deleted\nRECLAIMED=%s\n' "$total_bytes"`)
	line(`  exit 0`)
	line(`fi`)
	line(`printf 'RESULT=noop\n'`)

	body := b.String()
	if target.RequiresWorktreeLock {
		wrapper := fmt.Sprintf(
			`lockdir="$HOME/.cache/quota-fleet"; mkdir -p -- "$lockdir" || exit 1; { flock -n 9 || { printf 'SKIP:worktree_busy\n'; exit 0; }; sh -c %s; } 9>"$lockdir/worktree-prepare.lock"`,
			adapter.ShellQuote(body),
		)
		return "sh -c " + adapter.ShellQuote(wrapper)
	}
	return "sh -c " + adapter.ShellQuote(body)
}

func parseRemoteActionOutput(stdout string) targetOutcome {
	var out targetOutcome
	gotResult := false
	for _, raw := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if reason, ok := strings.CutPrefix(line, "SKIP:"); ok {
			return targetOutcome{Skipped: true, SkipReason: reason}
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "RESULT":
			switch v {
			case "ok", "noop":
				gotResult = true
			case "deleted":
				gotResult = true
				out.Deleted = true
			}
		case "COMPRESSED":
			out.CompressedFiles, _ = strconv.Atoi(v)
		case "RECLAIMED":
			out.ReclaimedBytes, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	if !gotResult {
		return targetOutcome{Err: fmt.Errorf("remote artifact script returned no result")}
	}
	return out
}

func scanRemoteInventory(ctx context.Context, tr adapter.Transport, host config.HostConfig, extraWorkdirs []string) (InventoryStats, error) {
	var stats InventoryStats
	root := strings.TrimSpace(host.WorkdirRoot)
	scanRoot := root != "" && !config.PathDenied(root, host.DenyPaths)

	seenExtra := make(map[string]struct{}, len(extraWorkdirs))
	var extras []string
	for _, wd := range extraWorkdirs {
		wd = strings.TrimSpace(wd)
		if wd == "" || config.PathDenied(wd, host.DenyPaths) {
			continue
		}
		if config.PathDenied(path.Join(wd, ".fleet", "runs"), host.DenyPaths) {
			continue
		}
		norm := config.NormalizeRemotePath(wd)
		if norm == "" {
			norm = wd
		}
		if _, dup := seenExtra[norm]; dup {
			continue
		}
		seenExtra[norm] = struct{}{}
		extras = append(extras, adapter.ShellPath(wd))
	}

	if !scanRoot && len(extras) == 0 {
		stats.HostsSkipped = 1
		return stats, nil
	}

	var b strings.Builder
	if scanRoot {
		fmt.Fprintf(&b, "root=%s\n", adapter.ShellPath(root))
	} else {
		fmt.Fprintf(&b, "root=''\n")
	}
	fmt.Fprintf(&b, `
bytes=0; files=0; jobs=0; gz=0
nl=$(printf '\nx'); nl=${nl%%x}
seen_runs="$nl"
scan_runs() {
  r="$1/.fleet/runs"
  [ ! -L "$1" ] && [ -d "$1" ] || return 0
  [ ! -L "$1/.fleet" ] && [ -d "$1/.fleet" ] || return 0
  [ ! -L "$r" ] && [ -d "$r" ] || return 0
  real_r=$(cd -P -- "$r" 2>/dev/null && pwd -P) || return 0
  case "$seen_runs" in
    *"$nl$real_r$nl"*) return 0 ;;
  esac
  seen_runs="$seen_runs$real_r$nl"
  for jd in "$r"/*; do
    [ ! -L "$jd" ] && [ -d "$jd" ] || continue
    jobs=$((jobs + 1))
    out=$(find "$jd" -type f -exec stat -c '%%s %%n' {} + 2>/dev/null) || continue
    while IFS= read -r line; do
      [ -n "$line" ] || continue
      sz=${line%%%% *}
      nm=${line#* }
      case "$sz" in ''|*[!0-9]*) continue ;; esac
      bytes=$((bytes + sz))
      files=$((files + 1))
      bn=${nm##*/}
      case "$bn" in
        agent.log.gz|agent.err.log.gz|agent.resume-rejected.log.gz|prompt.txt.gz|agent.retry-?*.log.gz) gz=$((gz + 1)) ;;
      esac
    done <<QF_FILES
$out
QF_FILES
  done
}
if [ -n "$root" ] && [ ! -L "$root" ] && [ -d "$root" ]; then
  for d in "$root"/*; do
    [ ! -L "$d" ] && [ -d "$d" ] || continue
    bn=${d##*/}
    if [ "$bn" = "%s" ] || [ "$bn" = "%s" ]; then
      for sd in "$d"/*; do
        [ ! -L "$sd" ] && [ -d "$sd" ] || continue
        scan_runs "$sd"
      done
    else
      scan_runs "$d"
    fi
  done
fi
`, config.ManagedWorktreeDir, config.ManagedArchiveDir)
	for _, ex := range extras {
		fmt.Fprintf(&b, "scan_runs %s\n", ex)
	}
	fmt.Fprintf(&b, `printf 'BYTES=%%s\nFILES=%%s\nJOBS=%%s\nGZ=%%s\n' "$bytes" "$files" "$jobs" "$gz"`)

	res, err := tr.Run(ctx, host, "sh -c "+adapter.ShellQuote(b.String()))
	if err != nil {
		return InventoryStats{HostsSkipped: 1}, err
	}
	if res.ExitCode != 0 {
		return InventoryStats{HostsSkipped: 1}, fmt.Errorf("remote inventory failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	stats.HostsScanned = 1
	for _, raw := range strings.Split(res.Stdout, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(raw), "=")
		if !ok {
			continue
		}
		n, _ := strconv.ParseInt(v, 10, 64)
		switch k {
		case "BYTES":
			stats.TotalBytes = n
		case "FILES":
			stats.FileCount = n
		case "JOBS":
			stats.JobDirCount = n
		case "GZ":
			stats.CompressedFileCount = n
		}
	}
	return stats, nil
}
