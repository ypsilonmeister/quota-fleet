package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/agentver"
	"github.com/ypsilonmeister/quota-fleet/internal/chainselect"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/push"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

var (
	reYAMLLineNumber = regexp.MustCompile(`line (\d+):`)
	reSafeDiagCode   = regexp.MustCompile(`^[a-z0-9_]+$`)
)

var categoryOrder = map[string]int{
	"platform":  1,
	"config":    2,
	"storage":   3,
	"db":        4,
	"hosts":     5,
	"host_gate": 6,
	"agents":    7,
	"quota":     8,
	"notifier":  9,
	"optional":  10,
	"clock":     11,
	"github":    12,
	"api":       13,
}

var legacyPoolNames = map[string]struct{}{
	"claude":     {},
	"codex":      {},
	"agy-gemini": {},
	"agy-3p":     {},
}

// Run executes all read-only diagnostic checks and returns a deterministic Report.
func Run(ctx context.Context, opts Options) Report {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	nowUTC := now.UTC()

	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	environ := opts.Environ
	if environ == nil {
		environ = os.Environ
	}
	hostOS := strings.TrimSpace(opts.HostOS)
	if hostOS == "" {
		hostOS = runtime.GOOS
	}
	isLinux := hostOS == "linux"

	thresholds := DefaultDiskThresholds()
	if opts.Thresholds != nil {
		thresholds = *opts.Thresholds
	}
	statfsFn := opts.Statfs
	if statfsFn == nil {
		statfsFn = statfsPath
	}

	redactor := NewRedactor(nil, getenv)

	rep := Report{
		SchemaVersion: SchemaVersion,
		CheckedAt:     nowUTC.Format(time.RFC3339),
		HostOS:        hostOS,
		HostArch:      runtime.GOARCH,
		Mode: Mode{
			ProbeHosts:  opts.ProbeHosts,
			ProbeAgents: opts.ProbeAgents,
			ProbeAPI:    opts.ProbeAPI,
			ProbeGitHub: opts.ProbeGitHub,
			Strict:      opts.Strict,
		},
	}

	// 1. Platform checks (§4.1)
	rep.Checks = append(rep.Checks, checkPlatform(hostOS, isLinux)...)

	// 2. Config checks (§4.2)
	cfgPath := strings.TrimSpace(opts.ConfigPath)
	if cfgPath == "" {
		if env := strings.TrimSpace(getenv("QUOTA_FLEET_CONFIG")); env != "" {
			cfgPath = env
		} else {
			cfgPath = "fleet.yaml"
		}
	}
	cfg, cfgChecks := checkConfig(cfgPath, redactor, getenv)
	rep.Checks = append(rep.Checks, cfgChecks...)

	// 3. Storage & DB checks (§4.3)
	stateDir := ""
	if cfg != nil {
		stateDir = strings.TrimSpace(cfg.StateDir)
	}
	dbPath := opts.DBPath
	if dbPath == "" && cfg != nil {
		dbPath = cfg.DBPath()
	}

	if cfg != nil {
		rep.Checks = append(rep.Checks, checkStorage(cfg, stateDir, isLinux, statfsFn, thresholds)...)
	}
	dbState := checkDatabase(ctx, dbPath, cfg, isLinux, opts)
	rep.Checks = append(rep.Checks, dbState.Checks...)
	rep.Checks = append(rep.Checks, checkBackup(dbPath))
	rep.Checks = append(rep.Checks, checkArtifacts(cfg, dbPath, isLinux))

	// 4. API probe (§4.10) — run before host_gate / agents / quota.cooldowns so live data is available
	apiRes := runAPIProbe(ctx, cfg, opts, getenv)
	rep.Checks = append(rep.Checks, apiRes.Checks...)

	// 5. Hosts & Host Gate checks (§4.4)
	var hostClockChecks []Check
	if cfg != nil {
		hChecks, hClockChecks := checkHosts(ctx, cfg, hostOS, isLinux, statfsFn, thresholds, opts, nowUTC)
		rep.Checks = append(rep.Checks, hChecks...)
		hostClockChecks = hClockChecks

		rep.Checks = append(rep.Checks, checkHostGate(ctx, cfg, dbState, apiRes, opts, nowUTC)...)
	}

	// 6. Agents checks (§4.5)
	if cfg != nil {
		rep.Checks = append(rep.Checks, checkAgents(ctx, cfg, dbState, apiRes, isLinux, opts, environ)...)
	}

	// 7. Quota & snapshot checks (§4.6)
	if cfg != nil {
		rep.Checks = append(rep.Checks, checkQuota(ctx, cfg, dbState, apiRes, opts, nowUTC)...)
	}

	// 8. Notifier & Optional feature checks (§4.7)
	if cfg != nil {
		rep.Checks = append(rep.Checks, checkNotifierAndOptional(cfg, stateDir, getenv)...)
	}

	// 9. GitHub App checks (§4.9)
	var ghExternalDate *time.Time
	if cfg != nil {
		ghOut := checkGitHubApps(ctx, cfg, opts, nowUTC)
		rep.Checks = append(rep.Checks, ghOut.Checks...)
		ghExternalDate = ghOut.ExternalDate
	}

	// 10. Clock & Timezone checks (§4.8)
	rep.Checks = append(rep.Checks, checkClock(ctx, dbState, opts, getenv, now, nowUTC, hostClockChecks, ghExternalDate)...)

	// Deterministic ordering & defense-in-depth redaction
	sortChecks(rep.Checks)
	redactor.RedactReport(&rep)
	rep.Summary = computeSummary(rep.Checks, opts.Strict)
	return rep
}

func checkPlatform(hostOS string, isLinux bool) []Check {
	detail := map[string]any{
		"os":   hostOS,
		"arch": runtime.GOARCH,
		"uid":  os.Getuid(),
		"gid":  os.Getgid(),
	}
	if !isLinux {
		return []Check{{
			ID:         "platform.os",
			Category:   "platform",
			Target:     hostOS,
			Status:     StatusSkip,
			ReasonCode: ReasonUnsupportedServerOS,
			Message:    "serve and local worker features are supported on Linux only",
			Hint:       "Run quota-fleet serve on Linux (or WSL2); client-side config and --probe-api checks remain available",
			Detail:     detail,
		}}
	}
	if detectWSL() {
		detail["wsl"] = true
	}
	return []Check{{
		ID:         "platform.os",
		Category:   "platform",
		Target:     hostOS,
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "running on supported Linux platform",
		Detail:     detail,
	}}
}

func checkConfig(cfgPath string, redactor *Redactor, getenv func(string) string) (*config.Config, []Check) {
	var checks []Check

	info, err := os.Stat(cfgPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			checks = append(checks, Check{
				ID:         "config.file",
				Category:   "config",
				Target:     cfgPath,
				Status:     StatusFail,
				ReasonCode: ReasonConfigNotFound,
				Message:    "configuration file does not exist",
				Hint:       "Run quota-fleet init or follow INSTALL_FOR_AGENTS.md to create fleet.yaml",
			})
			return nil, checks
		}
		checks = append(checks, Check{
			ID:         "config.file",
			Category:   "config",
			Target:     cfgPath,
			Status:     StatusFail,
			ReasonCode: ReasonConfigNotFound,
			Message:    "unable to inspect configuration file",
			Hint:       "Verify the path and permissions of fleet.yaml",
		})
		return nil, checks
	}

	if !info.Mode().IsRegular() {
		checks = append(checks, Check{
			ID:         "config.file",
			Category:   "config",
			Target:     cfgPath,
			Status:     StatusFail,
			ReasonCode: ReasonConfigNotRegularFile,
			Message:    "configuration path is not a regular file",
			Hint:       "Verify bind-mount paths (Docker creates a directory if the host file did not exist)",
		})
		return nil, checks
	}

	modeStr := fmt.Sprintf("%04o", info.Mode().Perm())
	if info.Mode().Perm()&0o077 != 0 {
		checks = append(checks, Check{
			ID:         "config.permissions",
			Category:   "config",
			Target:     cfgPath,
			Status:     StatusWarn,
			ReasonCode: ReasonConfigPermissionsTooOpen,
			Message:    "configuration file permissions are readable by group or others",
			Hint:       "Restrict permissions with chmod 600 on fleet.yaml",
			Detail:     map[string]any{"mode": modeStr},
		})
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		checks = append(checks, Check{
			ID:         "config.file",
			Category:   "config",
			Target:     cfgPath,
			Status:     StatusFail,
			ReasonCode: ReasonConfigNotFound,
			Message:    "unable to read configuration file",
			Hint:       "Verify read permissions on fleet.yaml",
		})
		return nil, checks
	}

	cfg, err := config.Parse(data)
	if err != nil {
		// §4.2 / §5.1: NEVER output yaml.Unmarshal / yaml.TypeError text; extract only integer line numbers.
		detail := map[string]any{}
		if lines := extractYAMLLineNumbers(err.Error()); len(lines) > 0 {
			detail["lines"] = lines
		}
		checks = append(checks, Check{
			ID:         "config.validate",
			Category:   "config",
			Target:     cfgPath,
			Status:     StatusFail,
			ReasonCode: ReasonConfigParseError,
			Message:    "failed to parse YAML configuration",
			Hint:       "Fix YAML syntax or field types in fleet.yaml and run quota-fleet config check",
			Detail:     detail,
		})
		return nil, checks
	}

	// Register all known secrets immediately after parsing.
	redactor.AddConfig(cfg, getenv)

	if err := errors.Join(cfg.Validate(), chainselect.ValidateConfig(cfg)); err != nil {
		// §4.2 / §5.1: NEVER output cfg.Validate() raw error string or input fragments.
		errCount := countJoinedErrors(err)
		checks = append(checks, Check{
			ID:         "config.validate",
			Category:   "config",
			Target:     cfgPath,
			Status:     StatusFail,
			ReasonCode: ReasonConfigValidationError,
			Message:    "configuration validation failed",
			Hint:       "Run quota-fleet config check to inspect and fix invalid configuration fields",
			Detail:     map[string]any{"error_count": errCount},
		})
		return cfg, checks
	}

	checks = append(checks, Check{
		ID:         "config.file",
		Category:   "config",
		Target:     cfgPath,
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "config parsed and validated",
		Detail: map[string]any{
			"instance_id": strings.TrimSpace(cfg.InstanceID),
			"mode":        modeStr,
		},
	})

	// Placeholders check (§4.2.3)
	if hasPlaceholderTokens(cfg) {
		checks = append(checks, Check{
			ID:         "config.placeholders",
			Category:   "config",
			Target:     cfgPath,
			Status:     StatusFail,
			ReasonCode: ReasonConfigPlaceholderToken,
			Message:    "configuration still contains placeholder API token values",
			Hint:       "Replace placeholder tokens with randomly generated secrets before starting serve",
		})
	} else if strings.TrimSpace(cfg.InstanceID) == "fleet-docker-example" {
		checks = append(checks, Check{
			ID:         "config.placeholders",
			Category:   "config",
			Target:     cfgPath,
			Status:     StatusWarn,
			ReasonCode: ReasonConfigExampleInstanceID,
			Message:    "instance_id is still set to the example value fleet-docker-example",
			Hint:       "Set a unique instance_id in fleet.yaml for this deployment",
		})
	}

	// API / Auth consistency (§4.2.4)
	listen := cfg.API.ListenAddr()
	listenHost, _, listenErr := net.SplitHostPort(listen)
	if listenErr != nil {
		checks = append(checks, Check{
			ID:         "config.api",
			Category:   "config",
			Target:     "api.listen",
			Status:     StatusFail,
			ReasonCode: ReasonAPIListenInvalid,
			Message:    "api.listen is not a valid host:port address",
			Hint:       "Set api.listen to a valid host:port such as 127.0.0.1:8737",
		})
	} else if cfg.API.RequireAuth && !cfg.API.HasAuthTokens() {
		checks = append(checks, Check{
			ID:         "config.api",
			Category:   "config",
			Target:     "api.require_auth",
			Status:     StatusFail,
			ReasonCode: ReasonAPIAuthRequiredWithoutTokens,
			Message:    "api.require_auth is true but no API tokens are configured",
			Hint:       "Configure api.tokens or disable api.require_auth for local-only development",
		})
	} else if !cfg.API.RequireAuth && !cfg.API.HasAuthTokens() && !isLoopbackBindHost(listenHost) {
		checks = append(checks, Check{
			ID:         "config.api",
			Category:   "config",
			Target:     "api.listen",
			Status:     StatusWarn,
			ReasonCode: ReasonAPIUnauthenticatedNonLoopback,
			Message:    "API binds to a non-loopback address without authentication enabled",
			Hint:       "Configure api.tokens and set api.require_auth: true, or bind to 127.0.0.1",
		})
	} else {
		emptyScopeCount := 0
		for _, t := range cfg.API.Tokens {
			if len(t.Scopes) == 0 {
				emptyScopeCount++
			}
		}
		if emptyScopeCount > 0 {
			checks = append(checks, Check{
				ID:         "config.api",
				Category:   "config",
				Target:     "api.tokens",
				Status:     StatusWarn,
				ReasonCode: ReasonAPITokenEmptyScopes,
				Message:    "one or more API tokens have empty scopes and cannot authorize any endpoint",
				Hint:       "Assign at least one scope (for example read) to each token in api.tokens",
				Detail:     map[string]any{"empty_scope_token_count": emptyScopeCount},
			})
		} else {
			checks = append(checks, Check{
				ID:         "config.api",
				Category:   "config",
				Target:     "api",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "API listen and authentication settings are consistent",
				Detail: map[string]any{
					"require_auth": cfg.API.RequireAuth,
					"token_count":  len(cfg.API.Tokens),
				},
			})
		}
	}

	// Cross-setting consistency warnings (§4.2.5)
	if len(cfg.RequeueWarnings()) > 0 {
		checks = append(checks, Check{
			ID:         "config.consistency.requeue",
			Category:   "config",
			Status:     StatusWarn,
			ReasonCode: ReasonRequeueInertWithoutEnforce,
			Message:    "quota.requeue is enabled but quota.gate_mode is not enforce",
			Hint:       "Set quota.gate_mode to enforce to activate automatic rate-limit requeue",
			Detail:     map[string]any{"gate_mode": cfg.Quota.EffectiveGateMode()},
		})
	}
	if cfg.HasCooldown() && cfg.Quota.EffectiveGateMode() == config.GateModeOff {
		checks = append(checks, Check{
			ID:         "config.consistency.cooldown",
			Category:   "config",
			Status:     StatusWarn,
			ReasonCode: ReasonCooldownInertGateOff,
			Message:    "pool cooldown is enabled but quota.gate_mode is off",
			Hint:       "Set quota.gate_mode to enforce (or dry-run) so reactive cooldown takes effect",
		})
	}

	for _, name := range slices.Sorted(maps.Keys(cfg.Scheduling.ProjectLimits.MaxClaimed)) {
		if n := cfg.Scheduling.ProjectLimits.MaxClaimed[name]; n > cfg.Limits.MaxClaimed {
			checks = append(checks, Check{
				ID:         "config.consistency.project_limit",
				Category:   "config",
				Target:     name,
				Status:     StatusWarn,
				ReasonCode: ReasonProjectLimitInert,
				Message:    "project limit is above limits.max_claimed and has no effect",
				Hint:       "Lower scheduling.project_limits.max_claimed or raise limits.max_claimed",
				Detail:     map[string]any{"max_claimed": n, "global_max_claimed": cfg.Limits.MaxClaimed},
			})
		}
	}

	return cfg, checks
}

func extractYAMLLineNumbers(errStr string) []int {
	matches := reYAMLLineNumber.FindAllStringSubmatch(errStr, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(matches))
	var lines []int
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil || n <= 0 {
			continue
		}
		if _, dup := seen[n]; !dup {
			seen[n] = struct{}{}
			lines = append(lines, n)
		}
	}
	sort.Ints(lines)
	return lines
}

func countJoinedErrors(err error) int {
	if err == nil {
		return 0
	}
	type multiUnwrap interface {
		Unwrap() []error
	}
	if mu, ok := err.(multiUnwrap); ok {
		total := 0
		for _, sub := range mu.Unwrap() {
			total += countJoinedErrors(sub)
		}
		if total > 0 {
			return total
		}
	}
	return 1
}

func hasPlaceholderTokens(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	if tok := strings.TrimSpace(cfg.API.Token); tok != "" && isPlaceholderToken(tok) {
		return true
	}
	for _, t := range cfg.API.Tokens {
		if tok := strings.TrimSpace(t.Token); tok != "" && isPlaceholderToken(tok) {
			return true
		}
	}
	return false
}

func isPlaceholderToken(tok string) bool {
	upper := strings.ToUpper(strings.TrimSpace(tok))
	if strings.HasPrefix(upper, "REPLACE_WITH_") {
		return true
	}
	switch upper {
	case "CHANGEME", "CHANGE_ME", "YOUR_TOKEN", "YOUR-TOKEN", "EXAMPLE", "TODO", "XXX", "PLACEHOLDER":
		return true
	}
	return len(strings.TrimSpace(tok)) < 8
}

func isLoopbackBindHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" || host == "0.0.0.0" || host == "::" {
		return false
	}
	return isLoopbackHost(host)
}

func checkStorage(
	cfg *config.Config,
	stateDir string,
	isLinux bool,
	statfsFn func(string) (DiskUsage, error),
	thresholds DiskThresholds,
) []Check {
	var checks []Check

	effStateDir := stateDir
	if effStateDir == "" {
		effStateDir = "."
	}
	checks = append(checks, checkDirWritableNonDestructive("storage.state_dir", "storage", effStateDir, isLinux, ReasonStateDirNotInitialized, ReasonStateDirUnwritable))

	deliveriesDir := cfg.Runtime.EffectiveDeliveriesDir(stateDir)
	checks = append(checks, checkDirWritableNonDestructive("storage.deliveries_dir", "storage", deliveriesDir, isLinux, ReasonStateDirNotInitialized, ReasonStateDirUnwritable))

	// Disk space check for state_dir (or nearest existing ancestor)
	diskTarget := nearestExistingDir(effStateDir)
	checks = append(checks, checkDiskSpace("storage.state_dir_disk", "storage", diskTarget, isLinux, statfsFn,
		thresholds.StateDirWarnBytes, thresholds.StateDirFailBytes, thresholds.StateDirWarnInodes, thresholds.WarnPercent))

	return checks
}

func checkDirWritableNonDestructive(id, category, dir string, isLinux bool, notInitReason, unwritableReason string) Check {
	if !isLinux {
		return Check{
			ID:         id,
			Category:   category,
			Target:     dir,
			Status:     StatusSkip,
			ReasonCode: ReasonUnsupportedServerOS,
			Message:    "POSIX directory permission check is supported on Linux only",
		}
	}
	info, err := os.Stat(dir)
	if err == nil {
		if !info.IsDir() {
			return Check{
				ID:         id,
				Category:   category,
				Target:     dir,
				Status:     StatusFail,
				ReasonCode: unwritableReason,
				Message:    "target path exists but is not a directory",
				Hint:       "Point the configuration to a writable directory",
			}
		}
		ok, aerr := checkAccess(dir, true, true, true)
		if errors.Is(aerr, ErrFSUnsupported) {
			return Check{
				ID:         id,
				Category:   category,
				Target:     dir,
				Status:     StatusSkip,
				ReasonCode: ReasonUnsupportedServerOS,
				Message:    "directory permission check unsupported on this platform",
			}
		}
		if aerr != nil || !ok {
			return Check{
				ID:         id,
				Category:   category,
				Target:     dir,
				Status:     StatusFail,
				ReasonCode: unwritableReason,
				Message:    "directory is not readable, writable, and searchable by current user",
				Hint:       "Ensure the quota-fleet runtime user owns or has rwx permissions on this directory",
			}
		}
		return Check{
			ID:         id,
			Category:   category,
			Target:     dir,
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "directory exists and is accessible",
		}
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return Check{
			ID:         id,
			Category:   category,
			Target:     dir,
			Status:     StatusFail,
			ReasonCode: unwritableReason,
			Message:    "unable to inspect directory path",
			Hint:       "Verify parent directory permissions",
		}
	}

	// Directory does not exist yet: inspect nearest existing ancestor.
	anc := nearestExistingDir(dir)
	if anc == "" {
		return Check{
			ID:         id,
			Category:   category,
			Target:     dir,
			Status:     StatusFail,
			ReasonCode: unwritableReason,
			Message:    "directory does not exist and no writable ancestor directory was found",
			Hint:       "Create the parent directory with writable permissions for the runtime user",
		}
	}
	ok, aerr := checkAccess(anc, true, true, true)
	if errors.Is(aerr, ErrFSUnsupported) {
		return Check{
			ID:         id,
			Category:   category,
			Target:     dir,
			Status:     StatusSkip,
			ReasonCode: ReasonUnsupportedServerOS,
			Message:    "directory permission check unsupported on this platform",
		}
	}
	if aerr != nil || !ok {
		return Check{
			ID:         id,
			Category:   category,
			Target:     dir,
			Status:     StatusFail,
			ReasonCode: unwritableReason,
			Message:    "directory does not exist and nearest ancestor is not writable",
			Hint:       "Create the directory or grant write permission on its parent directory",
			Detail:     map[string]any{"ancestor": anc},
		}
	}
	return Check{
		ID:         id,
		Category:   category,
		Target:     dir,
		Status:     StatusWarn,
		ReasonCode: notInitReason,
		Message:    "directory does not exist yet (parent is writable)",
		Hint:       "The directory will be created on first quota-fleet serve startup",
		Detail:     map[string]any{"ancestor": anc},
	}
}

func nearestExistingDir(path string) string {
	cur := filepath.Clean(path)
	if cur == "" {
		return ""
	}
	for {
		if info, err := os.Stat(cur); err == nil && info.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func checkDiskSpace(
	id, category, path string,
	isLinux bool,
	statfsFn func(string) (DiskUsage, error),
	warnBytes, failBytes, warnInodes uint64,
	warnPct float64,
) Check {
	if !isLinux || path == "" {
		return Check{
			ID:         id,
			Category:   category,
			Target:     path,
			Status:     StatusSkip,
			ReasonCode: ReasonDiskSpaceCheckUnsupp,
			Message:    "filesystem disk space check is not supported on this platform or path",
		}
	}
	usage, err := statfsFn(path)
	if err != nil || usage.TotalBytes == 0 {
		return Check{
			ID:         id,
			Category:   category,
			Target:     path,
			Status:     StatusSkip,
			ReasonCode: ReasonDiskSpaceCheckUnsupp,
			Message:    "filesystem does not report disk space statistics",
		}
	}
	availPct := float64(usage.AvailableBytes) * 100.0 / float64(usage.TotalBytes)
	detail := map[string]any{
		"available_bytes":   usage.AvailableBytes,
		"total_bytes":       usage.TotalBytes,
		"available_percent": float64(int(availPct*10+0.5)) / 10.0,
		"files_free":        usage.FilesFree,
	}

	if usage.AvailableBytes < failBytes || (usage.FilesTotal > 0 && usage.FilesFree == 0) {
		return Check{
			ID:         id,
			Category:   category,
			Target:     path,
			Status:     StatusFail,
			ReasonCode: ReasonDiskSpaceExhausted,
			Message:    "available disk space or inodes are critically exhausted",
			Hint:       "Free disk space or expand the volume before running jobs",
			Detail:     detail,
		}
	}
	if usage.AvailableBytes < warnBytes || availPct < warnPct || (usage.FilesTotal > 0 && usage.FilesFree < warnInodes) {
		return Check{
			ID:         id,
			Category:   category,
			Target:     path,
			Status:     StatusWarn,
			ReasonCode: ReasonDiskSpaceLow,
			Message:    "available disk space or free inodes are low",
			Hint:       "Monitor disk usage and reclaim space to prevent job failures",
			Detail:     detail,
		}
	}
	return Check{
		ID:         id,
		Category:   category,
		Target:     path,
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "sufficient disk space is available",
		Detail:     detail,
	}
}

func checkHosts(
	ctx context.Context,
	cfg *config.Config,
	hostOS string,
	isLinux bool,
	statfsFn func(string) (DiskUsage, error),
	thresholds DiskThresholds,
	opts Options,
	nowUTC time.Time,
) ([]Check, []Check) {
	var checks []Check
	var clockChecks []Check

	adapterName := cfg.Runtime.EffectiveAdapter()
	switch adapterName {
	case config.DefaultRuntimeAdapter:
		checks = append(checks, Check{
			ID:         "hosts.adapter",
			Category:   "hosts",
			Status:     StatusWarn,
			ReasonCode: ReasonRuntimeAdapterMock,
			Message:    "runtime.adapter is mock; jobs will not launch real agents",
			Hint:       "Set runtime.adapter: ssh to run real worker jobs",
			Detail:     map[string]any{"adapter": adapterName},
		})
	case config.RuntimeAdapterSSH:
		if len(cfg.Hosts) == 0 {
			checks = append(checks, Check{
				ID:         "hosts.adapter",
				Category:   "hosts",
				Status:     StatusFail,
				ReasonCode: ReasonNoHostsConfigured,
				Message:    "runtime.adapter is ssh but no hosts are configured",
				Hint:       "Define at least one worker host under hosts in fleet.yaml",
				Detail:     map[string]any{"adapter": adapterName},
			})
		} else {
			checks = append(checks, Check{
				ID:         "hosts.adapter",
				Category:   "hosts",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "runtime adapter and host definitions are configured",
				Detail:     map[string]any{"adapter": adapterName, "host_count": len(cfg.Hosts)},
			})
		}
	default:
		checks = append(checks, Check{
			ID:         "hosts.adapter",
			Category:   "hosts",
			Status:     StatusFail,
			ReasonCode: ReasonConfigValidationError,
			Message:    "runtime.adapter is not a supported value",
			Hint:       "Set runtime.adapter to ssh or mock in fleet.yaml",
		})
	}

	hostNames := mapKeysSorted(cfg.Hosts)
	for _, name := range hostNames {
		h := cfg.Hosts[name]
		isLocal := effectiveHostTransport(h) == "local"
		effOS := effectiveHostOS(h)

		if isLocal {
			checks = append(checks, checkLocalHostTools(name, isLinux))
		} else {
			checks = append(checks, checkSSHHostStatic(name, h, isLinux)...)
		}

		// workdir_root validation (§4.4.3)
		checks = append(checks, checkHostWorkdir(name, h, isLocal, effOS, isLinux, statfsFn, thresholds, opts)...)

		// Explicit --probe-hosts (§4.4.5) and host clock skew (§4.8.4)
		pChecks, cCheck := probeHost(ctx, name, h, isLocal, effOS, hostOS, isLinux, thresholds, opts, nowUTC)
		checks = append(checks, pChecks...)
		if cCheck != nil {
			clockChecks = append(clockChecks, *cCheck)
		}
	}

	return checks, clockChecks
}

func effectiveHostTransport(h config.HostConfig) string {
	t := strings.ToLower(strings.TrimSpace(h.Transport))
	if t == "local" {
		return "local"
	}
	return "ssh"
}

func effectiveHostOS(h config.HostConfig) string {
	o := strings.ToLower(strings.TrimSpace(h.OS))
	if o == "" {
		return "linux"
	}
	return o
}

func checkLocalHostTools(hostName string, isLinux bool) Check {
	id := "hosts." + hostName + ".local_tools"
	if !isLinux {
		return Check{
			ID:         id,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: ReasonUnsupportedServerOS,
			Message:    "local worker tool check is supported on Linux only",
		}
	}
	required := []string{"sh", "git", "flock", "setsid"}
	var missing []string
	for _, tool := range required {
		if _, err := exec.LookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	if len(missing) > 0 {
		return Check{
			ID:         id,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusFail,
			ReasonCode: ReasonHostRequiredToolMissing,
			Message:    "required local worker tools are missing from PATH",
			Hint:       "Install the missing Linux utilities (sh, git, flock, setsid)",
			Detail:     map[string]any{"missing_tools": missing},
		}
	}
	return Check{
		ID:         id,
		Category:   "hosts",
		Target:     hostName,
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "all required local worker tools are available",
		Detail:     map[string]any{"tools": required},
	}
}

func checkSSHHostStatic(hostName string, h config.HostConfig, isLinux bool) []Check {
	var checks []Check
	id := "hosts." + hostName + ".ssh"
	proxyConfigured := h.ProxyCommand != nil && strings.TrimSpace(*h.ProxyCommand) != ""
	detail := map[string]any{
		"proxy_command_configured": proxyConfigured,
	}

	if strings.TrimSpace(h.SSH) == "" {
		checks = append(checks, Check{
			ID:         id,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusFail,
			ReasonCode: ReasonHostSSHTargetMissing,
			Message:    "SSH host target is empty",
			Hint:       "Set hosts.<name>.ssh (for example user@hostname)",
			Detail:     detail,
		})
		return checks
	}

	if _, err := exec.LookPath("ssh"); err != nil {
		checks = append(checks, Check{
			ID:         id,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusFail,
			ReasonCode: ReasonSSHBinaryMissing,
			Message:    "ssh client binary was not found in PATH",
			Hint:       "Install OpenSSH client (ssh) on the serve host",
			Detail:     detail,
		})
		return checks
	}

	hasFail := false

	// KeyFile check
	if kf := strings.TrimSpace(h.KeyFile); kf != "" {
		expanded := expandHomeTilde(kf)
		info, err := os.Stat(expanded)
		switch {
		case err != nil && errors.Is(err, fs.ErrNotExist):
			hasFail = true
			checks = append(checks, Check{
				ID:         "hosts." + hostName + ".ssh_key",
				Category:   "hosts",
				Target:     expanded,
				Status:     StatusFail,
				ReasonCode: ReasonSSHKeyMissing,
				Message:    "SSH private key file does not exist",
				Hint:       "Verify hosts.<name>.key_file points to the mounted SSH private key",
			})
		case err != nil:
			hasFail = true
			checks = append(checks, Check{
				ID:         "hosts." + hostName + ".ssh_key",
				Category:   "hosts",
				Target:     expanded,
				Status:     StatusFail,
				ReasonCode: ReasonSSHKeyUnreadable,
				Message:    "SSH private key file cannot be accessed",
				Hint:       "Verify permissions on the SSH key file and its parent directory",
			})
		case !info.Mode().IsRegular():
			hasFail = true
			checks = append(checks, Check{
				ID:         "hosts." + hostName + ".ssh_key",
				Category:   "hosts",
				Target:     expanded,
				Status:     StatusFail,
				ReasonCode: ReasonSSHKeyNotRegularFile,
				Message:    "SSH private key path is not a regular file",
				Hint:       "Point hosts.<name>.key_file to a regular private key file",
			})
		case info.Mode().Perm()&0o077 != 0:
			hasFail = true
			checks = append(checks, Check{
				ID:         "hosts." + hostName + ".ssh_key",
				Category:   "hosts",
				Target:     expanded,
				Status:     StatusFail,
				ReasonCode: ReasonSSHKeyPermissionsTooOpen,
				Message:    "SSH private key file permissions are too open for OpenSSH",
				Hint:       "Run chmod 600 on the SSH private key file",
				Detail:     map[string]any{"mode": fmt.Sprintf("%04o", info.Mode().Perm())},
			})
		default:
			// Verify readable
			if f, oerr := os.Open(expanded); oerr != nil {
				hasFail = true
				checks = append(checks, Check{
					ID:         "hosts." + hostName + ".ssh_key",
					Category:   "hosts",
					Target:     expanded,
					Status:     StatusFail,
					ReasonCode: ReasonSSHKeyUnreadable,
					Message:    "SSH private key file is not readable by current user",
					Hint:       "Adjust ownership or permissions so the runtime user can read the key file",
				})
			} else {
				_ = f.Close()
			}
		}
	}

	// KnownHostsFile check
	strictMode := strings.TrimSpace(h.StrictHostKeyChecking)
	if kh := strings.TrimSpace(h.KnownHostsFile); kh != "" {
		expanded := expandHomeTilde(kh)
		if _, err := os.Stat(expanded); errors.Is(err, fs.ErrNotExist) {
			switch strictMode {
			case "yes":
				hasFail = true
				checks = append(checks, Check{
					ID:         "hosts." + hostName + ".known_hosts",
					Category:   "hosts",
					Target:     expanded,
					Status:     StatusFail,
					ReasonCode: ReasonSSHKnownHostsMissing,
					Message:    "known_hosts file does not exist while strict_host_key_checking is yes",
					Hint:       "Pre-populate known_hosts with ssh-keyscan or switch strict_host_key_checking to accept-new for initial setup",
				})
			case "accept-new", "":
				parent := filepath.Dir(expanded)
				if isLinux {
					ok, aerr := checkAccess(parent, true, true, true)
					if aerr != nil || !ok {
						hasFail = true
						checks = append(checks, Check{
							ID:         "hosts." + hostName + ".known_hosts",
							Category:   "hosts",
							Target:     expanded,
							Status:     StatusFail,
							ReasonCode: ReasonSSHKnownHostsDirUnwritable,
							Message:    "known_hosts file does not exist and its parent directory is not writable",
							Hint:       "Grant write permissions on the known_hosts parent directory or pre-create known_hosts",
						})
					} else {
						checks = append(checks, Check{
							ID:         "hosts." + hostName + ".known_hosts",
							Category:   "hosts",
							Target:     expanded,
							Status:     StatusWarn,
							ReasonCode: ReasonSSHKnownHostsNotInitialized,
							Message:    "known_hosts file is not initialized yet",
							Hint:       "It will be populated on first worker connection or can be pre-seeded with ssh-keyscan",
						})
					}
				} else {
					checks = append(checks, Check{
						ID:         "hosts." + hostName + ".known_hosts",
						Category:   "hosts",
						Target:     expanded,
						Status:     StatusWarn,
						ReasonCode: ReasonSSHKnownHostsNotInitialized,
						Message:    "known_hosts file is not initialized yet",
					})
				}
			}
		}
	}

	if strictMode == "no" {
		checks = append(checks, Check{
			ID:         "hosts." + hostName + ".strict_host_key",
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusWarn,
			ReasonCode: ReasonSSHHostKeyCheckingDisabled,
			Message:    "strict_host_key_checking is disabled (no)",
			Hint:       "Use strict_host_key_checking: yes or accept-new with a known_hosts_file",
		})
	}

	if !hasFail {
		checks = append(checks, Check{
			ID:         id,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "SSH client prerequisites are valid",
			Detail:     detail,
		})
	}
	return checks
}

func checkHostWorkdir(
	hostName string,
	h config.HostConfig,
	isLocal bool,
	effOS string,
	isLinux bool,
	statfsFn func(string) (DiskUsage, error),
	thresholds DiskThresholds,
	opts Options,
) []Check {
	var checks []Check
	wdID := "hosts." + hostName + ".workdir"
	diskID := "hosts." + hostName + ".workdir_disk"
	root := strings.TrimSpace(h.WorkdirRoot)

	if root == "" {
		return []Check{{
			ID:         wdID,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusWarn,
			ReasonCode: ReasonWorkdirRootUnset,
			Message:    "workdir_root is not configured for this host",
			Hint:       "Set hosts.<name>.workdir_root or pass --workdir explicitly for every job",
		}}
	}

	// OS path format check
	if effOS == "windows" {
		if !isValidWindowsPath(root) {
			return []Check{{
				ID:         wdID,
				Category:   "hosts",
				Target:     root,
				Status:     StatusFail,
				ReasonCode: ReasonWorkdirInvalidFormat,
				Message:    "workdir_root is not a valid Windows drive or UNC path",
				Hint:       "Use an absolute Windows path such as C:\\work or \\\\server\\share",
			}}
		}
	} else if !strings.HasPrefix(root, "/") {
		return []Check{{
			ID:         wdID,
			Category:   "hosts",
			Target:     root,
			Status:     StatusFail,
			ReasonCode: ReasonWorkdirInvalidFormat,
			Message:    "workdir_root must be an absolute Linux path starting with /",
			Hint:       "Set hosts.<name>.workdir_root to an absolute path such as /workspace",
		}}
	}

	// deny_paths collision check
	if workdirDenied(root, h.DenyPaths, effOS) {
		return []Check{{
			ID:         wdID,
			Category:   "hosts",
			Target:     root,
			Status:     StatusFail,
			ReasonCode: ReasonWorkdirDeniedByPolicy,
			Message:    "workdir_root conflicts with host deny_paths policy",
			Hint:       "Choose a workdir_root outside hosts.<name>.deny_paths",
		}}
	}

	if isLocal {
		checks = append(checks, checkDirWritableNonDestructive(wdID, "hosts", root, isLinux, ReasonWorkdirUnwritable, ReasonWorkdirUnwritable))
		diskTarget := nearestExistingDir(root)
		checks = append(checks, checkDiskSpace(diskID, "hosts", diskTarget, isLinux, statfsFn,
			thresholds.WorkdirWarnBytes, thresholds.WorkdirFailBytes, thresholds.WorkdirWarnInodes, thresholds.WarnPercent))
		return checks
	}

	// SSH host: without --probe-hosts, remote workdir_root reachability is SKIP.
	if !opts.ProbeHosts {
		checks = append(checks, Check{
			ID:         wdID,
			Category:   "hosts",
			Target:     root,
			Status:     StatusSkip,
			ReasonCode: ReasonHostProbeSkipped,
			Message:    "remote workdir_root accessibility check skipped in default mode",
			Hint:       "Pass --probe-hosts to check remote reachability and workdir_root",
		})
	}
	return checks
}

func isValidWindowsPath(p string) bool {
	if len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	return strings.HasPrefix(p, `\\`) && len(p) > 2
}

func workdirDenied(root string, denyPaths []string, effOS string) bool {
	if len(denyPaths) == 0 {
		return false
	}
	norm := func(p string) string {
		if effOS == "windows" {
			return strings.ToLower(config.NormalizeWindowsPath(p))
		}
		return filepath.Clean(strings.TrimSpace(p))
	}
	nr := norm(root)
	sep := "/"
	if effOS == "windows" {
		sep = `\`
	}
	for _, dp := range denyPaths {
		nd := norm(dp)
		if nd == "" {
			continue
		}
		if nr == nd || strings.HasPrefix(nr, nd+sep) {
			return true
		}
	}
	return false
}

func sshClientSideSkipReason(h config.HostConfig) string {
	if h.ProxyCommand != nil && strings.TrimSpace(*h.ProxyCommand) != "" {
		return ReasonSSHProbeSkippedProxyCommand
	}
	if strings.TrimSpace(h.StrictHostKeyChecking) == "no" {
		return ReasonSSHProbeSkippedUntrustedHostKey
	}
	if kh := strings.TrimSpace(h.KnownHostsFile); kh != "" {
		if _, err := os.Stat(expandHomeTilde(kh)); errors.Is(err, fs.ErrNotExist) {
			return ReasonSSHProbeSkippedKnownHostsUninit
		}
	}
	return ""
}

func probeHost(
	ctx context.Context,
	hostName string,
	h config.HostConfig,
	isLocal bool,
	effOS string,
	hostOS string,
	isLinux bool,
	thresholds DiskThresholds,
	opts Options,
	nowUTC time.Time,
) ([]Check, *Check) {
	probeID := "hosts." + hostName + ".probe"
	clockID := "clock.host_skew." + hostName

	if !opts.ProbeHosts {
		return nil, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: ReasonHostClockProbeSkipped,
			Message:    "worker host UTC clock comparison skipped in default mode",
			Hint:       "Pass --probe-hosts to compare serve and worker UTC clocks",
		}
	}

	// Path 1: transport: local (NEVER use LocalTransport / sh -c; in-process checks only).
	if isLocal {
		if !isLinux {
			return []Check{{
				ID:         probeID,
				Category:   "hosts",
				Target:     hostName,
				Status:     StatusSkip,
				ReasonCode: ReasonUnsupportedServerOS,
				Message:    "local host probe is supported on Linux only",
			}}, &Check{
				ID:         clockID,
				Category:   "clock",
				Target:     hostName,
				Status:     StatusSkip,
				ReasonCode: ReasonUnsupportedServerOS,
				Message:    "local host clock check is supported on Linux only",
			}
		}
		var checks []Check
		if effOS != hostOS {
			detail := map[string]any{"actual_os": hostOS}
			if isKnownHostOS(effOS) {
				detail["configured_os"] = effOS
			}
			checks = append(checks, Check{
				ID:         probeID,
				Category:   "hosts",
				Target:     hostName,
				Status:     StatusFail,
				ReasonCode: ReasonHostOSMismatch,
				Message:    "configured host OS does not match local OS",
				Detail:     detail,
			})
		} else {
			checks = append(checks, Check{
				ID:         probeID,
				Category:   "hosts",
				Target:     hostName,
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "local host verified in-process without shell execution",
				Detail:     map[string]any{"os": hostOS},
			})
		}
		return checks, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: ReasonHostClockSameHost,
			Message:    "local transport shares serve host clock; shell date command skipped",
		}
	}

	// Path 2: SSH client-side safety gate (A).
	if skipReason := sshClientSideSkipReason(h); skipReason != "" {
		msg := "SSH host probe skipped by client-side read-only safety gate"
		return []Check{{
			ID:         probeID,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: skipReason,
			Message:    msg,
		}}, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: skipReason,
			Message:    msg,
		}
	}

	// Path 3: Server-side read-only structural guarantee gate (B).
	if opts.HostTransport == nil || !opts.HostTransportReadOnlyVerified {
		msg := "remote sshd server-side startup cannot be guaranteed read-only by SSH client"
		hint := "Inspect live host_gate via --probe-api instead"
		return []Check{{
			ID:         probeID,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: ReasonSSHProbeSkippedServerSideUnverif,
			Message:    msg,
			Hint:       hint,
		}}, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: ReasonSSHProbeSkippedServerSideUnverif,
			Message:    msg,
			Hint:       hint,
		}
	}

	// Path 4: Verified read-only test/injected HostTransport.
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return runVerifiedRemoteHostProbe(ctx, hostName, h, effOS, opts.HostTransport, timeout, thresholds, nowUTC)
}

func runVerifiedRemoteHostProbe(
	ctx context.Context,
	hostName string,
	h config.HostConfig,
	effOS string,
	tr adapter.Transport,
	timeout time.Duration,
	thresholds DiskThresholds,
	nowUTC time.Time,
) ([]Check, *Check) {
	var checks []Check
	probeID := "hosts." + hostName + ".probe"
	clockID := "clock.host_skew." + hostName

	runCmd := func(cmd string) (adapter.CommandResult, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return tr.Run(cctx, h, cmd)
	}

	// 1. OS verification
	osCmd := "uname -s"
	if effOS == "windows" {
		osCmd = "powershell -NoProfile -Command \"$env:OS\""
	}
	osRes, osErr := runCmd(osCmd)
	if osErr != nil || osRes.ExitCode != 0 {
		checks = append(checks, Check{
			ID:         probeID,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusFail,
			ReasonCode: ReasonHostProbeFailed,
			Message:    "remote host probe failed",
			Hint:       "Verify SSH connectivity and host availability",
		})
		return checks, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: ReasonHostProbeFailed,
			Message:    "host clock check skipped because host probe failed",
		}
	}
	remoteOSOut := strings.ToLower(strings.TrimSpace(osRes.Stdout))
	osMatches := (effOS == "linux" && strings.Contains(remoteOSOut, "linux")) ||
		(effOS == "windows" && strings.Contains(remoteOSOut, "windows"))
	if !osMatches {
		var detail map[string]any
		if isKnownHostOS(effOS) {
			detail = map[string]any{"configured_os": effOS}
		}
		checks = append(checks, Check{
			ID:         probeID,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusFail,
			ReasonCode: ReasonHostOSMismatch,
			Message:    "remote host OS does not match configured hosts.<name>.os",
			Detail:     detail,
		})
	} else {
		checks = append(checks, Check{
			ID:         probeID,
			Category:   "hosts",
			Target:     hostName,
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "remote host reachable and OS matches configuration",
			Detail:     map[string]any{"os": effOS},
		})
	}

	// 2. Linux required tools
	if effOS == "linux" {
		toolRes, toolErr := runCmd("command -v git flock setsid")
		if toolErr != nil || toolRes.ExitCode != 0 {
			checks = append(checks, Check{
				ID:         "hosts." + hostName + ".tools",
				Category:   "hosts",
				Target:     hostName,
				Status:     StatusFail,
				ReasonCode: ReasonHostRequiredToolMissing,
				Message:    "one or more required Linux worker tools (git, flock, setsid) are missing on remote host",
				Hint:       "Install git and util-linux (flock, setsid) on the remote worker host",
			})
		}
	}

	// 3. Remote workdir_root read-only check
	if root := strings.TrimSpace(h.WorkdirRoot); root != "" && effOS == "linux" {
		wdCmd := fmt.Sprintf("test -d %s && test -r %s && test -w %s && test -x %s", shellQuoteSingle(root), shellQuoteSingle(root), shellQuoteSingle(root), shellQuoteSingle(root))
		wdRes, wdErr := runCmd(wdCmd)
		if wdErr != nil || wdRes.ExitCode != 0 {
			checks = append(checks, Check{
				ID:         "hosts." + hostName + ".workdir",
				Category:   "hosts",
				Target:     root,
				Status:     StatusFail,
				ReasonCode: ReasonWorkdirUnwritable,
				Message:    "remote workdir_root is missing or not accessible",
				Hint:       "Create workdir_root and grant rwx permissions to the SSH worker user",
			})
		} else {
			checks = append(checks, Check{
				ID:         "hosts." + hostName + ".workdir",
				Category:   "hosts",
				Target:     root,
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "remote workdir_root exists and is accessible",
			})
		}

		dfRes, dfErr := runCmd("df -Pk " + shellQuoteSingle(root))
		if dfErr == nil && dfRes.ExitCode == 0 {
			if usage, ok := parseDFOutput(dfRes.Stdout); ok {
				checks = append(checks, checkDiskSpace("hosts."+hostName+".workdir_disk", "hosts", root, true,
					func(string) (DiskUsage, error) { return usage, nil },
					thresholds.WorkdirWarnBytes, thresholds.WorkdirFailBytes, thresholds.WorkdirWarnInodes, thresholds.WarnPercent))
			}
		}
	}

	// 4. Remote UTC clock comparison (§4.8.4)
	dateCmd := "date -u +%s"
	if effOS == "windows" {
		dateCmd = "powershell -NoProfile -Command \"[DateTimeOffset]::UtcNow.ToUnixTimeSeconds()\""
	}
	t0 := time.Now().UTC()
	dRes, dErr := runCmd(dateCmd)
	t1 := time.Now().UTC()
	if dErr != nil || dRes.ExitCode != 0 {
		return checks, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: ReasonHostProbeFailed,
			Message:    "unable to read remote UTC clock",
		}
	}
	remoteSec, perr := strconv.ParseInt(strings.TrimSpace(dRes.Stdout), 10, 64)
	if perr != nil {
		return checks, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusSkip,
			ReasonCode: ReasonHostProbeFailed,
			Message:    "unable to parse remote UTC timestamp",
		}
	}
	// Use injected nowUTC midpoint if nowUTC was pinned far from wall clock, else (t0+t1)/2.
	ref := t0.Add(t1.Sub(t0) / 2)
	if diff := nowUTC.Sub(ref); diff > time.Minute || diff < -time.Minute {
		ref = nowUTC
	}
	rttHalf := t1.Sub(t0) / 2
	rawSkew := time.Duration(remoteSec-ref.Unix()) * time.Second
	absSkew := rawSkew
	if absSkew < 0 {
		absSkew = -absSkew
	}
	if absSkew > rttHalf {
		absSkew -= rttHalf
	} else {
		absSkew = 0
	}
	detail := map[string]any{"skew_seconds": int64(rawSkew / time.Second)}
	switch {
	case absSkew > 5*time.Minute:
		return checks, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusFail,
			ReasonCode: ReasonHostClockSkewMajor,
			Message:    "UTC clock skew between serve and worker exceeds 5 minutes",
			Hint:       "Synchronize NTP/chrony on both serve and worker hosts",
			Detail:     detail,
		}
	case absSkew > 30*time.Second:
		return checks, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusWarn,
			ReasonCode: ReasonHostClockSkewMinor,
			Message:    "UTC clock skew between serve and worker exceeds 30 seconds",
			Hint:       "Check NTP synchronization on serve and worker hosts",
			Detail:     detail,
		}
	default:
		return checks, &Check{
			ID:         clockID,
			Category:   "clock",
			Target:     hostName,
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "serve and worker UTC clocks are synchronized",
			Detail:     detail,
		}
	}
}

func shellQuoteSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func parseDFOutput(out string) (DiskUsage, bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 {
		return DiskUsage{}, false
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 4 {
		return DiskUsage{}, false
	}
	totalKB, err1 := strconv.ParseUint(fields[1], 10, 64)
	availKB, err2 := strconv.ParseUint(fields[3], 10, 64)
	if err1 != nil || err2 != nil || totalKB == 0 {
		return DiskUsage{}, false
	}
	return DiskUsage{
		TotalBytes:     totalKB * 1024,
		AvailableBytes: availKB * 1024,
	}, true
}

func checkHostGate(
	ctx context.Context,
	cfg *config.Config,
	dbState dbFileState,
	apiRes apiProbeResult,
	opts Options,
	nowUTC time.Time,
) []Check {
	hostNames := mapKeysSorted(cfg.Hosts)
	if len(hostNames) == 0 {
		return nil
	}

	var states []store.HostGateState
	var lastSweep int64
	source := ""

	switch {
	case apiRes.HostGate != nil:
		states = apiRes.HostGate.Hosts
		lastSweep = apiRes.HostGate.LastSweep
		source = "api"
	case opts.DBReader != nil:
		var err error
		states, lastSweep, err = opts.DBReader.HostGateStates(ctx)
		if err != nil {
			return []Check{{
				ID:         "host_gate",
				Category:   "host_gate",
				Status:     StatusFail,
				ReasonCode: ReasonDBUnreadableOrCorrupt,
				Message:    "failed to read host_gate state from database snapshot",
			}}
		}
		source = "db_reader"
	case opts.ProbeAPI:
		cause := apiRes.HostGateCause
		if cause == "" {
			cause = ReasonAPIProbeUnreachable
		}
		return []Check{{
			ID:         "host_gate",
			Category:   "host_gate",
			Status:     StatusSkip,
			ReasonCode: ReasonHostGateAPIUnavailable,
			Message:    "live host_gate state could not be retrieved from API",
			Detail:     map[string]any{"cause_reason_code": cause},
		}}
	case !dbState.Exists:
		return []Check{{
			ID:         "host_gate",
			Category:   "host_gate",
			Status:     StatusSkip,
			ReasonCode: ReasonDBNotInitialized,
			Message:    "database not initialized; host_gate state skipped",
		}}
	default:
		return []Check{{
			ID:         "host_gate",
			Category:   "host_gate",
			Status:     StatusSkip,
			ReasonCode: ReasonDBContentCheckSkipped,
			Message:    "direct SQLite read skipped in read-only mode",
			Hint:       "Pass --probe-api to inspect live host_gate state",
		}}
	}

	byHost := make(map[string]store.HostGateState, len(states))
	for _, s := range states {
		s.Diagnostic = "" // §4.4 / §5.1: discard free-text diagnostic unconditionally.
		byHost[s.Host] = s
	}

	var checks []Check
	for _, name := range hostNames {
		hCfg := cfg.Hosts[name]
		id := "host_gate." + name
		st, ok := byHost[name]
		if !ok {
			checks = append(checks, Check{
				ID:         id,
				Category:   "host_gate",
				Target:     name,
				Status:     StatusWarn,
				ReasonCode: ReasonHostGateRowMissing,
				Message:    "host_gate has no recorded row for this configured host",
				Hint:       "Ensure quota-fleet serve has started with the current fleet.yaml",
				Detail:     map[string]any{"source": source},
			})
			continue
		}

		detail := map[string]any{
			"source":                source,
			"paused":                st.PausedAt > 0,
			"isolated":              st.Isolated,
			"probed":                st.Probed,
			"responded":             st.Responded,
			"execution_unknown":     st.Unknown,
			"consecutive_failures":  st.Failures,
			"consecutive_successes": st.Successes,
			"claimed":               st.Claimed,
			"max_claimed":           st.Limit,
		}
		if st.ObservedAt > 0 {
			detail["observed_at"] = st.ObservedAt
			age := nowUTC.Unix() - st.ObservedAt
			if age < 0 {
				age = 0
			}
			detail["age_seconds"] = age
		}
		if st.PausedAt > 0 {
			detail["paused_at"] = st.PausedAt
		}
		if st.BackoffUntil > 0 {
			detail["backoff_until"] = st.BackoffUntil
		}
		if lastSweep > 0 {
			detail["last_sweep"] = lastSweep
		}

		switch {
		case st.Isolated:
			checks = append(checks, Check{
				ID:         id,
				Category:   "host_gate",
				Target:     name,
				Status:     StatusFail,
				ReasonCode: ReasonHostGateIsolated,
				Message:    "host is currently isolated by host_gate",
				Hint:       "Check worker host health and SSH reachability",
				Detail:     detail,
			})
		case st.PausedAt > 0:
			checks = append(checks, Check{
				ID:         id,
				Category:   "host_gate",
				Target:     name,
				Status:     StatusWarn,
				ReasonCode: ReasonHostGatePaused,
				Message:    "host is currently paused in host_gate",
				Hint:       "Resume the host when maintenance is complete",
				Detail:     detail,
			})
		case st.Probed && st.ObservedAt > 0 && !st.Responded:
			checks = append(checks, Check{
				ID:         id,
				Category:   "host_gate",
				Target:     name,
				Status:     StatusWarn,
				ReasonCode: ReasonHostGateUnresponsive,
				Message:    "host did not respond to the latest host_gate probe",
				Hint:       "Verify worker connectivity and SSH availability",
				Detail:     detail,
			})
		case !st.Probed:
			if cfg.HostGate.EffectiveMode() == "enforce" && hCfg.HostGateProbes() {
				checks = append(checks, Check{
					ID:         id,
					Category:   "host_gate",
					Target:     name,
					Status:     StatusWarn,
					ReasonCode: ReasonHostGateNotObservedYet,
					Message:    "host has not been observed by host_gate yet",
					Hint:       "Wait for the next host_gate sweep and re-run doctor",
					Detail:     detail,
				})
			} else {
				checks = append(checks, Check{
					ID:         id,
					Category:   "host_gate",
					Target:     name,
					Status:     StatusPass,
					ReasonCode: ReasonOK,
					Message:    "host_gate probing is not required for this host",
					Detail:     detail,
				})
			}
		case st.ObservedAt == 0:
			checks = append(checks, Check{
				ID:         id,
				Category:   "host_gate",
				Target:     name,
				Status:     StatusWarn,
				ReasonCode: ReasonHostGateNotObservedYet,
				Message:    "host has not been observed by host_gate yet",
				Hint:       "Wait for the initial host_gate sweep and re-run doctor",
				Detail:     detail,
			})
		case nowUTC.Unix()-st.ObservedAt > int64(config.HostGateTTL.Seconds()):
			checks = append(checks, Check{
				ID:         id,
				Category:   "host_gate",
				Target:     name,
				Status:     StatusWarn,
				ReasonCode: ReasonHostGateStale,
				Message:    "host_gate observation is stale (older than 3 minutes)",
				Hint:       "Check whether quota-fleet serve host_gate sweep is running",
				Detail:     detail,
			})
		default:
			checks = append(checks, Check{
				ID:         id,
				Category:   "host_gate",
				Target:     name,
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "host_gate observation is healthy",
				Detail:     detail,
			})
		}
	}
	return checks
}

func checkAgents(
	ctx context.Context,
	cfg *config.Config,
	dbState dbFileState,
	apiRes apiProbeResult,
	isLinux bool,
	opts Options,
	environ func() []string,
) []Check {
	hostNames := mapKeysSorted(cfg.Hosts)
	allAgents := cfg.AllAgents()
	if len(hostNames) == 0 || len(allAgents) == 0 {
		return nil
	}

	var checks []Check

	type pair struct{ host, agent string }
	directVerified := make(map[pair]bool)
	directProbedRows := make([]*store.AgentVersion, 0)

	// 1. Local static presence check (always non-executing) & explicit --probe-agents direct probe.
	for _, hostName := range hostNames {
		h := cfg.Hosts[hostName]
		isLocal := effectiveHostTransport(h) == "local"

		for _, agentName := range allAgents {
			if isLocal {
				if !isLinux {
					checks = append(checks, Check{
						ID:         fmt.Sprintf("agents.%s.%s", hostName, agentName),
						Category:   "agents",
						Target:     hostName + "/" + agentName,
						Status:     StatusSkip,
						ReasonCode: ReasonUnsupportedServerOS,
						Message:    "local agent binary check is supported on Linux only",
					})
					continue
				}

				if opts.ProbeAgents {
					// Static presence check first (non-executing).
					baseCmd := resolveAgentBaseCmd(cfg, h, agentName)
					if baseCmd != "" && !staticBinaryExists(baseCmd) {
						checks = append(checks, Check{
							ID:         fmt.Sprintf("agents.%s.%s", hostName, agentName),
							Category:   "agents",
							Target:     hostName + "/" + agentName,
							Status:     StatusFail,
							ReasonCode: ReasonAgentCLINotFound,
							Message:    "agent CLI executable was not found in PATH",
							Hint:       "Install the agent CLI or configure hosts.<name>.agents.<agent>.command",
						})
						directVerified[pair{hostName, agentName}] = true
						continue
					}

					vRes := agentver.ProbeVerifiedAgentVersion(ctx, cfg, hostName, h, agentName, agentver.VerifiedProbeOptions{
						Timeout:          opts.Timeout,
						Now:              opts.Now,
						ExtraTrustedDirs: opts.ExtraTrustedAgentDirs,
						ExpectedOwnerUID: opts.ExpectedAgentOwnerUID,
						Verifier:         opts.AgentBinaryVerifier,
						Env:              environ(),
					})
					switch {
					case vRes.NotFound:
						checks = append(checks, Check{
							ID:         fmt.Sprintf("agents.%s.%s", hostName, agentName),
							Category:   "agents",
							Target:     hostName + "/" + agentName,
							Status:     StatusFail,
							ReasonCode: ReasonAgentCLINotFound,
							Message:    "agent CLI executable was not found in PATH",
							Hint:       "Install the agent CLI on the local host",
						})
						directVerified[pair{hostName, agentName}] = true
					case vRes.Skipped:
						detail := map[string]any{
							"provenance_verified": false,
							"version_probed":      false,
						}
						msg := agentSkipMessage(vRes.SkipReason)
						hint := ""
						if vRes.SkipReason == ReasonAgentProbeSkippedUnverifProvenance {
							hint = "Use --probe-api to inspect saved agent versions from GET /agents"
						}
						checks = append(checks, Check{
							ID:         fmt.Sprintf("agents.%s.%s", hostName, agentName),
							Category:   "agents",
							Target:     hostName + "/" + agentName,
							Status:     StatusSkip,
							ReasonCode: vRes.SkipReason,
							Message:    msg,
							Hint:       hint,
							Detail:     detail,
						})
					default:
						ver := vRes.Version
						ver.ErrorDetail = ""
						ver.VersionRaw = ""
						directProbedRows = append(directProbedRows, &ver)
						directVerified[pair{hostName, agentName}] = true
					}
					continue
				}

				// Default mode (no --probe-agents) on local Linux host: static presence check only.
				baseCmd := resolveAgentBaseCmd(cfg, h, agentName)
				if baseCmd == "" || !staticBinaryExists(baseCmd) {
					checks = append(checks, Check{
						ID:         fmt.Sprintf("agents.presence.%s.%s", hostName, agentName),
						Category:   "agents",
						Target:     hostName + "/" + agentName,
						Status:     StatusFail,
						ReasonCode: ReasonAgentCLINotFound,
						Message:    "agent CLI executable was not found in PATH",
						Hint:       "Install the agent CLI or verify PATH on the local host",
					})
				} else {
					checks = append(checks, Check{
						ID:         fmt.Sprintf("agents.presence.%s.%s", hostName, agentName),
						Category:   "agents",
						Target:     hostName + "/" + agentName,
						Status:     StatusPass,
						ReasonCode: ReasonOK,
						Message:    "agent CLI executable found via static lookup",
						Detail: map[string]any{
							"provenance_verified": false,
							"version_probed":      false,
						},
					})
				}
				continue
			}

			// SSH host with --probe-agents
			if opts.ProbeAgents {
				if !opts.ProbeHosts {
					checks = append(checks, Check{
						ID:         fmt.Sprintf("agents.%s.%s", hostName, agentName),
						Category:   "agents",
						Target:     hostName + "/" + agentName,
						Status:     StatusSkip,
						ReasonCode: ReasonAgentSSHProbeRequiresProbeHosts,
						Message:    "remote agent CLI probe requires --probe-hosts",
						Hint:       "Pass --probe-hosts --probe-agents (or --probe-api to inspect saved versions)",
					})
					continue
				}
				if skipReason := sshClientSideSkipReason(h); skipReason != "" {
					checks = append(checks, Check{
						ID:         fmt.Sprintf("agents.%s.%s", hostName, agentName),
						Category:   "agents",
						Target:     hostName + "/" + agentName,
						Status:     StatusSkip,
						ReasonCode: skipReason,
						Message:    "remote agent CLI probe skipped by SSH client-side safety gate",
					})
					continue
				}
				if opts.HostTransport == nil || !opts.HostTransportReadOnlyVerified {
					checks = append(checks, Check{
						ID:         fmt.Sprintf("agents.%s.%s", hostName, agentName),
						Category:   "agents",
						Target:     hostName + "/" + agentName,
						Status:     StatusSkip,
						ReasonCode: ReasonAgentProbeSkippedSSHUnverified,
						Message:    "remote SSH agent version probe skipped because server-side read-only execution cannot be verified",
						Hint:       "Use --probe-api to inspect saved agent versions from GET /agents",
					})
					continue
				}
			}
		}
	}

	// Evaluate direct verified probe results through agentver.BuildMatrix.
	if len(directProbedRows) > 0 {
		mat := agentver.BuildMatrix(cfg, directProbedRows)
		for _, cell := range mat.Entries {
			if !directVerified[pair{cell.Host, cell.Agent}] {
				continue
			}
			checks = append(checks, evalAgentCellCheck(fmt.Sprintf("agents.%s.%s", cell.Host, cell.Agent), cell, "direct"))
		}
		for _, sum := range mat.Summaries {
			if sum.Drifted {
				checks = append(checks, Check{
					ID:         "agents.drift." + sum.Agent,
					Category:   "agents",
					Target:     sum.Agent,
					Status:     StatusWarn,
					ReasonCode: ReasonAgentVersionDrift,
					Message:    "agent CLI versions differ across hosts",
					Hint:       "Align agent CLI versions across worker hosts",
					Detail: map[string]any{
						"versions":      sum.Versions,
						"lagging_hosts": sum.LaggingHosts,
					},
				})
			}
		}
	}

	// 2. Live GET /agents matrix or injected DBReader matrix.
	var matrix *agentver.Matrix
	source := ""
	switch {
	case apiRes.Agents != nil:
		matrix = apiRes.Agents
		source = "api"
	case opts.DBReader != nil:
		rows, err := opts.DBReader.AgentVersions(ctx)
		if err != nil {
			checks = append(checks, Check{
				ID:         "agents.matrix",
				Category:   "agents",
				Status:     StatusFail,
				ReasonCode: ReasonDBUnreadableOrCorrupt,
				Message:    "failed to read agent_versions from database snapshot",
			})
			return checks
		}
		m := agentver.BuildMatrix(cfg, rows)
		matrix = sanitizeAgentMatrix(&m)
		source = "db_reader"
	case opts.ProbeAPI:
		cause := apiRes.AgentsCause
		if cause == "" {
			cause = ReasonAPIProbeUnreachable
		}
		checks = append(checks, Check{
			ID:         "agents.matrix",
			Category:   "agents",
			Status:     StatusSkip,
			ReasonCode: ReasonAgentsAPIUnavailable,
			Message:    "live agent version matrix could not be retrieved from API",
			Detail:     map[string]any{"cause_reason_code": cause},
		})
		return checks
	default:
		if !opts.ProbeAgents {
			if !dbState.Exists {
				checks = append(checks, Check{
					ID:         "agents.matrix",
					Category:   "agents",
					Status:     StatusSkip,
					ReasonCode: ReasonDBNotInitialized,
					Message:    "database not initialized; saved agent version matrix skipped",
				})
			} else {
				checks = append(checks, Check{
					ID:         "agents.matrix",
					Category:   "agents",
					Status:     StatusSkip,
					ReasonCode: ReasonAgentProbeSkipped,
					Message:    "saved agent version matrix skipped in default mode",
					Hint:       "Pass --probe-api to inspect live agent versions from GET /agents",
					Detail:     map[string]any{"cause_reason_code": ReasonDBContentCheckSkipped},
				})
			}
		}
		return checks
	}

	if matrix != nil {
		idPrefix := "agents."
		if opts.ProbeAgents {
			idPrefix = "agents.live."
		}
		for _, cell := range matrix.Entries {
			// When --probe-agents obtained a direct verified result for this cell, keep it without double-reporting.
			if directVerified[pair{cell.Host, cell.Agent}] {
				continue
			}
			checks = append(checks, evalAgentCellCheck(fmt.Sprintf("%s%s.%s", idPrefix, cell.Host, cell.Agent), cell, source))
		}
		for _, sum := range matrix.Summaries {
			if sum.Drifted {
				checks = append(checks, Check{
					ID:         "agents.drift." + sum.Agent,
					Category:   "agents",
					Target:     sum.Agent,
					Status:     StatusWarn,
					ReasonCode: ReasonAgentVersionDrift,
					Message:    "agent CLI versions differ across hosts",
					Hint:       "Align agent CLI versions across worker hosts",
					Detail: map[string]any{
						"source":        source,
						"versions":      sum.Versions,
						"lagging_hosts": sum.LaggingHosts,
					},
				})
			}
		}
	}

	return checks
}

func evalAgentCellCheck(id string, cell agentver.Cell, source string) Check {
	// §4.5 / §5.1: NEVER output ErrorDetail or VersionRaw.
	detail := map[string]any{
		"source":        source,
		"host":          cell.Host,
		"agent":         cell.Agent,
		"status":        string(cell.Status),
		"pinned":        cell.Pinned,
		"pin_mismatch":  cell.PinMismatch,
		"manual_update": cell.ManualUpdate,
		"behind":        cell.Behind,
		"comparable":    cell.Comparable,
	}
	if cell.Version != "" {
		detail["version"] = cell.Version
	}
	if cell.Pin != "" {
		detail["pin"] = cell.Pin
	}
	if cell.CheckedAt != nil {
		detail["checked_at"] = cell.CheckedAt.UTC().Format(time.RFC3339)
	}

	target := cell.Host + "/" + cell.Agent
	switch cell.Status {
	case "":
		return Check{
			ID:         id,
			Category:   "agents",
			Target:     target,
			Status:     StatusWarn,
			ReasonCode: ReasonAgentVersionUnprobed,
			Message:    "agent CLI version has not been observed yet",
			Hint:       "Wait for the periodic agent version check or run quota-fleet agents check",
			Detail:     detail,
		}
	case store.AgentVersionStatusNotFound:
		return Check{
			ID:         id,
			Category:   "agents",
			Target:     target,
			Status:     StatusFail,
			ReasonCode: ReasonAgentCLINotFound,
			Message:    "agent CLI was not found on host",
			Hint:       "Install the agent CLI on the target host",
			Detail:     detail,
		}
	case store.AgentVersionStatusError:
		return Check{
			ID:         id,
			Category:   "agents",
			Target:     target,
			Status:     StatusFail,
			ReasonCode: ReasonAgentCLIProbeError,
			Message:    "agent CLI version probe reported an error",
			Hint:       "Verify the agent CLI installation and permissions on the target host",
			Detail:     detail,
		}
	default:
		if cell.PinMismatch {
			return Check{
				ID:         id,
				Category:   "agents",
				Target:     target,
				Status:     StatusWarn,
				ReasonCode: ReasonAgentVersionPinMismatch,
				Message:    "observed agent CLI version does not match configured pin",
				Hint:       "Update the installed CLI or adjust the pin in fleet.yaml",
				Detail:     detail,
			}
		}
		return Check{
			ID:         id,
			Category:   "agents",
			Target:     target,
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "agent CLI version observed",
			Detail:     detail,
		}
	}
}

func resolveAgentBaseCmd(cfg *config.Config, h config.HostConfig, agentName string) string {
	driver, err := adapter.ResolveDriver(cfg, h, agentName)
	if err == nil {
		if base := strings.TrimSpace(driver.ResolveBaseCommand()); base != "" {
			return base
		}
	}
	if h.Agents != nil {
		if ov, ok := h.Agents[agentName]; ok && strings.TrimSpace(ov.Command) != "" {
			fields := strings.Fields(ov.Command)
			if len(fields) > 0 {
				return fields[0]
			}
		}
	}
	return agentName
}

func staticBinaryExists(cmd string) bool {
	if strings.Contains(cmd, "/") {
		info, err := os.Stat(cmd)
		return err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0
	}
	_, err := exec.LookPath(cmd)
	return err == nil
}

func agentSkipMessage(reason string) string {
	switch reason {
	case ReasonAgentProbeSkippedUnverifiedCLI:
		return "direct agent version probe skipped for custom/unverified CLI name"
	case ReasonAgentProbeSkippedCustomCommand:
		return "direct agent version probe skipped because a custom command is configured"
	case ReasonAgentProbeSkippedCustomVersionArgs:
		return "direct agent version probe skipped because custom version_args are configured"
	case ReasonAgentProbeSkippedCustomEnv:
		return "direct agent version probe skipped because custom agent environment variables are configured"
	case ReasonAgentProbeSkippedUntrustedEnv:
		return "direct agent version probe skipped due to untrusted parent environment variables"
	case ReasonAgentProbeSkippedUntrustedTarget:
		return "direct agent version probe skipped because resolved executable is outside trusted root-owned native ELF binaries"
	case ReasonAgentProbeSkippedUnverifProvenance:
		return "agent binary provenance and --version read-only contract cannot be verified in v1; using static presence check and GET /agents instead"
	default:
		return "direct agent version probe skipped by safety gate"
	}
}

func checkQuota(
	ctx context.Context,
	cfg *config.Config,
	dbState dbFileState,
	apiRes apiProbeResult,
	opts Options,
	nowUTC time.Time,
) []Check {
	var checks []Check
	gateMode := cfg.Quota.EffectiveGateMode()
	usageFile := strings.TrimSpace(cfg.Quota.UsageFile)
	hasMeasured := cfg.HasMeasuredPools()

	if !isKnownQuotaGateMode(gateMode) {
		checks = append(checks, Check{
			ID:         "quota.gate",
			Category:   "quota",
			Status:     StatusFail,
			ReasonCode: ReasonConfigValidationError,
			Message:    "quota.gate_mode is not a supported value",
			Hint:       "Set quota.gate_mode to off, dry-run, or enforce in fleet.yaml",
		})
		gateMode = ""
	}

	if gateMode == config.GateModeOff && usageFile == "" && !hasMeasured {
		checks = append(checks, Check{
			ID:         "quota.gate",
			Category:   "quota",
			Status:     StatusSkip,
			ReasonCode: ReasonQuotaGateDisabled,
			Message:    "quota gate is disabled and no measured pools or usage_file are configured",
		})
		return checks
	}

	if !hasMeasured && usageFile == "" {
		checks = append(checks, Check{
			ID:         "quota.snapshot",
			Category:   "quota",
			Status:     StatusSkip,
			ReasonCode: ReasonQuotaSnapshotNotReqUnmeasured,
			Message:    "usage snapshot is not required because all pools are unmeasured",
		})
		if unmapped := cfg.UnmappedAgents(); len(unmapped) > 0 && gateMode == config.GateModeEnforce {
			checks = append(checks, Check{
				ID:         "quota.unmapped_agents",
				Category:   "quota",
				Status:     StatusWarn,
				ReasonCode: ReasonQuotaUnmappedAgents,
				Message:    "configured agents are not mapped to any quota pool",
				Hint:       "Add applies_to entries under pools in fleet.yaml for all configured agents",
				Detail:     map[string]any{"unmapped_agents": unmapped},
			})
		}
	} else if usageFile != "" && isNonRegularExistingFile(expandHomeTilde(usageFile)) {
		// Reject directories, FIFOs, sockets, and device nodes BEFORE calling quota.ValidateUsageFile
		// so os.ReadFile never blocks on a FIFO with no writer.
		checks = append(checks, Check{
			ID:         "quota.snapshot",
			Category:   "quota",
			Target:     usageFile,
			Status:     StatusFail,
			ReasonCode: ReasonQuotaSnapshotNotRegularFile,
			Message:    "usage snapshot path is not a regular file",
			Hint:       "Point quota.usage_file to a regular JSON file (not a directory, FIFO, socket, or device)",
		})
	} else {
		// Reuse quota.ValidateUsageFile; NEVER copy d.Message, res.LegacyDiffs, or unverified keys (§4.6 / §5.1).
		valRes := quota.ValidateUsageFile(quota.ValidateOptions{
			File:   usageFile,
			Config: cfg,
			Now:    nowUTC,
		})
		checks = append(checks, mapQuotaValidationResult(cfg, valRes, gateMode)...)
	}

	// Active cooldowns check (§4.6.2)
	if cfg.HasCooldown() {
		checks = append(checks, checkQuotaCooldowns(ctx, cfg, dbState, apiRes, opts, nowUTC))
	}

	return checks
}

func mapQuotaValidationResult(cfg *config.Config, res quota.ValidationResult, gateMode string) []Check {
	var checks []Check
	var infoDiags []map[string]any

	format := ""
	if res.Format == quota.FormatV1 || res.Format == quota.FormatLegacy {
		format = res.Format
	}

	for i, d := range res.Diagnostics {
		code := sanitizeDiagCode(d.Code)
		poolName, poolInConfig := allowedQuotaPoolName(cfg, d.Pool)
		msg, hint := quotaDiagTemplate(code)

		if d.Severity == quota.SeverityInfo {
			entry := map[string]any{
				"code":           code,
				"pool_in_config": poolInConfig,
				"message":        msg,
			}
			if poolInConfig && poolName != "" {
				entry["pool"] = poolName
			}
			infoDiags = append(infoDiags, entry)
			continue
		}

		detail := map[string]any{
			"pool_in_config": poolInConfig,
		}
		if isKnownQuotaGateMode(gateMode) {
			detail["gate_mode"] = gateMode
		}
		if format != "" {
			detail["format"] = format
		}
		if res.AgeSeconds != nil {
			detail["age_seconds"] = *res.AgeSeconds
		}
		if poolInConfig && poolName != "" {
			detail["pool"] = poolName
		}

		var status Status
		reasonCode := "quota_" + code
		switch d.Severity {
		case quota.SeverityError:
			status = StatusFail
		case quota.SeverityDegraded:
			if gateMode == config.GateModeEnforce {
				status = StatusFail
			} else {
				status = StatusWarn
			}
		case quota.SeverityWarning:
			status = StatusWarn
		default:
			status = StatusWarn
			reasonCode = ReasonQuotaUnknownDiagnosticSeverity
			msg = "usage snapshot reported a diagnostic with unknown severity"
		}

		target := res.File
		if poolInConfig && poolName != "" {
			target = poolName
		}
		checks = append(checks, Check{
			ID:         fmt.Sprintf("quota.snapshot.%02d.%s", i+1, code),
			Category:   "quota",
			Target:     target,
			Status:     status,
			ReasonCode: reasonCode,
			Message:    msg,
			Hint:       hint,
			Detail:     detail,
		})
	}

	if len(checks) == 0 {
		detail := map[string]any{}
		if isKnownQuotaGateMode(gateMode) {
			detail["gate_mode"] = gateMode
		}
		if format != "" {
			detail["format"] = format
		}
		if res.AgeSeconds != nil {
			detail["age_seconds"] = *res.AgeSeconds
		}
		if res.SHA256 != "" {
			detail["sha256"] = res.SHA256
		}
		if res.GeneratedAt != nil {
			detail["generated_at"] = res.GeneratedAt.UTC().Format(time.RFC3339)
		}
		if len(res.LegacyDiffs) > 0 {
			detail["legacy_diff_count"] = len(res.LegacyDiffs)
		}
		if len(infoDiags) > 0 {
			detail["info_diagnostics"] = infoDiags
		}
		checks = append(checks, Check{
			ID:         "quota.snapshot",
			Category:   "quota",
			Target:     res.File,
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "usage snapshot is valid and fresh",
			Detail:     detail,
		})
	}

	return checks
}

func sanitizeDiagCode(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" || !reSafeDiagCode.MatchString(code) {
		return "unknown"
	}
	return code
}

func allowedQuotaPoolName(cfg *config.Config, pool string) (string, bool) {
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return "", false
	}
	if cfg != nil {
		if _, ok := cfg.Pools[pool]; ok {
			return pool, true
		}
	}
	if _, ok := legacyPoolNames[pool]; ok {
		return pool, true
	}
	return "", false
}

func quotaDiagTemplate(code string) (msg, hint string) {
	switch code {
	case "invalid_format":
		return "configured usage_format is invalid", "Set quota.usage_format to v1 or legacy"
	case "read_error":
		return "usage snapshot file could not be read", "Verify quota.usage_file exists and is readable"
	case "invalid_json":
		return "usage snapshot is not valid JSON", "Check the usage snapshot collector output"
	case "duplicate_key", "legacy_duplicate_key":
		return "usage snapshot contains duplicate JSON keys", "Ensure the collector emits unique JSON object keys"
	case "schema_violation":
		return "usage snapshot violates Schema v1 specification", "Run quota-fleet usage validate to inspect the snapshot schema"
	case "format_mismatch":
		return "usage snapshot format does not match configured usage_format", "Align quota.usage_format with the collector output format"
	case "timestamp_future":
		return "usage snapshot timestamp is in the future", "Check clock synchronization between collector and serve hosts"
	case "timestamp_inconsistent":
		return "usage snapshot timestamps are inconsistent", "Check collector timestamp generation"
	case "pool_not_found":
		return "configured pool was not found in usage snapshot", "Verify pool names in fleet.yaml match the usage snapshot"
	case "short_window_mismatch":
		return "pool short-window configuration mismatches usage snapshot", "Align pool short_window settings with the collector"
	case "snapshot_stale":
		return "usage snapshot is stale", "Verify the usage snapshot collector is running on schedule"
	case "pool_stale":
		return "pool measurement in usage snapshot is stale", "Check the collector for the affected pool"
	case "collector_error":
		return "usage collector reported an error for a pool", "Inspect the usage collector logs"
	case "short_window_missing":
		return "short rolling window data is missing in usage snapshot", "Verify collector short-window reporting or disable short_window on the pool"
	case "unmapped_agents":
		return "configured agents are not mapped by any pool applies_to rule", "Add applies_to entries for all configured agents"
	case "legacy_format_deprecated":
		return "legacy usage snapshot format is deprecated", "Migrate collector output to Schema v1"
	case "short_weekly_ratio_ignored":
		return "short_weekly_ratio_percent is ignored for this pool", ""
	case "short_window_present_but_disabled":
		return "short-window data is present in snapshot while disabled in config", ""
	case "short_normalized_to_null":
		return "short-window value was normalized to null", ""
	case "short_window_missing_while_weekly_exhausted":
		return "short-window data is missing while weekly quota is exhausted", ""
	case "short_applicable_unverified":
		return "short-window applicability could not be verified", ""
	default:
		return "usage snapshot diagnostic reported", "Run quota-fleet usage validate for details"
	}
}

func checkQuotaCooldowns(
	ctx context.Context,
	cfg *config.Config,
	dbState dbFileState,
	apiRes apiProbeResult,
	opts Options,
	nowUTC time.Time,
) Check {
	switch {
	case apiRes.Meta != nil:
		var active []map[string]any
		for _, ps := range apiRes.Meta.PoolSummaries {
			if ps.Cooldown != nil && ps.Cooldown.Active {
				poolName, ok := allowedQuotaPoolName(cfg, ps.Pool)
				if !ok {
					continue
				}
				active = append(active, map[string]any{
					"pool":  poolName,
					"until": ps.Cooldown.Until.UTC().Format(time.RFC3339),
				})
			}
		}
		return Check{
			ID:         "quota.cooldowns",
			Category:   "quota",
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "live pool cooldown state retrieved",
			Detail: map[string]any{
				"source":       "api",
				"active_count": len(active),
				"active":       active,
			},
		}
	case opts.DBReader != nil:
		cds, err := opts.DBReader.ActiveCooldowns(ctx, nowUTC)
		if err != nil {
			return Check{
				ID:         "quota.cooldowns",
				Category:   "quota",
				Status:     StatusFail,
				ReasonCode: ReasonDBUnreadableOrCorrupt,
				Message:    "failed to read pool cooldowns from database snapshot",
			}
		}
		var active []map[string]any
		for _, c := range cds {
			poolName, ok := allowedQuotaPoolName(cfg, c.Pool)
			if !ok {
				continue
			}
			active = append(active, map[string]any{
				"pool":  poolName,
				"until": c.Until.UTC().Format(time.RFC3339),
			})
		}
		return Check{
			ID:         "quota.cooldowns",
			Category:   "quota",
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "pool cooldown state retrieved from database snapshot",
			Detail: map[string]any{
				"source":       "db_reader",
				"active_count": len(active),
				"active":       active,
			},
		}
	case opts.ProbeAPI:
		cause := apiRes.MetaCause
		if cause == "" {
			cause = ReasonAPIProbeUnreachable
		}
		return Check{
			ID:         "quota.cooldowns",
			Category:   "quota",
			Status:     StatusSkip,
			ReasonCode: ReasonQuotaCooldownsAPIUnavailable,
			Message:    "live pool cooldown state could not be retrieved from API",
			Detail:     map[string]any{"cause_reason_code": cause},
		}
	case !dbState.Exists:
		return Check{
			ID:         "quota.cooldowns",
			Category:   "quota",
			Status:     StatusSkip,
			ReasonCode: ReasonDBNotInitialized,
			Message:    "database not initialized; pool cooldown check skipped",
		}
	default:
		return Check{
			ID:         "quota.cooldowns",
			Category:   "quota",
			Status:     StatusSkip,
			ReasonCode: ReasonDBContentCheckSkipped,
			Message:    "direct SQLite read skipped in read-only mode",
			Hint:       "Pass --probe-api to inspect live active pool cooldowns",
		}
	}
}

func checkNotifierAndOptional(cfg *config.Config, stateDir string, getenv func(string) string) []Check {
	var checks []Check

	// notifier.webhook
	wh := cfg.Notifier.EffectiveWebhookURL()
	if wh == "" {
		checks = append(checks, Check{
			ID:         "notifier.webhook",
			Category:   "notifier",
			Status:     StatusSkip,
			ReasonCode: ReasonFeatureDisabled,
			Message:    "webhook notifications are disabled",
		})
	} else {
		redacted, ok := RedactWebhookURL(wh)
		if !ok {
			checks = append(checks, Check{
				ID:         "notifier.webhook",
				Category:   "notifier",
				Status:     StatusFail,
				ReasonCode: ReasonConfigValidationError,
				Message:    "notifier.webhook_url is not a valid http or https URL",
				Hint:       "Configure a valid https:// webhook URL in fleet.yaml",
			})
		} else if strings.HasPrefix(redacted, "http://") && !isLoopbackHost(strings.Split(strings.TrimPrefix(redacted, "http://"), ":")[0]) {
			checks = append(checks, Check{
				ID:         "notifier.webhook",
				Category:   "notifier",
				Target:     redacted,
				Status:     StatusWarn,
				ReasonCode: ReasonWebhookInsecureHTTP,
				Message:    "webhook URL uses plaintext HTTP to a non-loopback host",
				Hint:       "Use https:// for remote webhook destinations",
				Detail:     map[string]any{"endpoint": redacted},
			})
		} else {
			checks = append(checks, Check{
				ID:         "notifier.webhook",
				Category:   "notifier",
				Target:     redacted,
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "webhook URL configuration is valid",
				Detail:     map[string]any{"endpoint": redacted},
			})
		}
		checks = append(checks, Check{
			ID:         "notifier.webhook_send",
			Category:   "notifier",
			Status:     StatusSkip,
			ReasonCode: ReasonLiveNotificationSendProhibited,
			Message:    "live webhook test delivery is prohibited in read-only mode",
		})
	}

	// api.web_push
	if !cfg.API.WebPush {
		checks = append(checks, Check{
			ID:         "optional.web_push",
			Category:   "optional",
			Status:     StatusSkip,
			ReasonCode: ReasonFeatureDisabled,
			Message:    "Web Push is disabled",
		})
	} else {
		checks = append(checks, checkWebPush(cfg, stateDir)...)
	}

	// api.job_events
	if !cfg.API.JobEvents {
		checks = append(checks, Check{
			ID:         "optional.job_events",
			Category:   "optional",
			Status:     StatusSkip,
			ReasonCode: ReasonFeatureDisabled,
			Message:    "job_events SSE endpoint is disabled",
		})
	} else if !cfg.API.HasAuthTokens() {
		checks = append(checks, Check{
			ID:         "optional.job_events",
			Category:   "optional",
			Status:     StatusFail,
			ReasonCode: ReasonJobEventsAuthMissing,
			Message:    "api.job_events requires API authentication tokens",
			Hint:       "Configure api.tokens in fleet.yaml",
		})
	} else {
		checks = append(checks, Check{
			ID:         "optional.job_events",
			Category:   "optional",
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "api.job_events configuration is valid",
		})
	}

	// api.mcp_http
	if !cfg.API.MCPHTTP {
		checks = append(checks, Check{
			ID:         "optional.mcp_http",
			Category:   "optional",
			Status:     StatusSkip,
			ReasonCode: ReasonFeatureDisabled,
			Message:    "Streamable HTTP MCP endpoint is disabled",
		})
	} else if !cfg.API.HasAuthTokens() {
		checks = append(checks, Check{
			ID:         "optional.mcp_http",
			Category:   "optional",
			Status:     StatusFail,
			ReasonCode: ReasonMCPHTTPAuthMissing,
			Message:    "api.mcp_http requires API authentication tokens",
			Hint:       "Configure api.tokens in fleet.yaml",
		})
	} else {
		checks = append(checks, Check{
			ID:         "optional.mcp_http",
			Category:   "optional",
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "api.mcp_http configuration is valid",
			Detail:     map[string]any{"allowed_origin_host_count": len(cfg.API.MCPAllowedOriginHosts)},
		})
	}

	// evaluator
	evalMode := cfg.Evaluator.EffectiveMode()
	switch evalMode {
	case config.EvaluatorModeTypedOnly:
		checks = append(checks, Check{
			ID:         "optional.evaluator",
			Category:   "optional",
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "evaluator is configured in deterministic typed-only mode",
			Detail:     map[string]any{"mode": evalMode},
		})
	case config.EvaluatorModeAlwaysPass:
		checks = append(checks, Check{
			ID:         "optional.evaluator",
			Category:   "optional",
			Status:     StatusWarn,
			ReasonCode: ReasonEvaluatorAlwaysPass,
			Message:    "evaluator mode is always-pass; acceptance criteria are not verified",
			Hint:       "Use typed-only or typed+decision in production",
			Detail:     map[string]any{"mode": evalMode},
		})
	case config.EvaluatorModeTypedDecision:
		key := cfg.Evaluator.ResolveAPIKey(getenv)
		if key == "" {
			checks = append(checks, Check{
				ID:         "optional.evaluator",
				Category:   "optional",
				Status:     StatusWarn,
				ReasonCode: ReasonEvaluatorAPIKeyMissing,
				Message:    "evaluator mode typed+decision has no Gemini API key configured",
				Hint:       "Set GEMINI_API_KEY (or evaluator.api_key_env) or switch evaluator.mode to typed-only",
				Detail:     map[string]any{"mode": evalMode},
			})
		} else {
			checks = append(checks, Check{
				ID:         "optional.evaluator",
				Category:   "optional",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "evaluator API key is configured",
				Detail:     map[string]any{"mode": evalMode, "key_configured": true},
			})
		}
		checks = append(checks, Check{
			ID:         "optional.evaluator_probe",
			Category:   "optional",
			Status:     StatusSkip,
			ReasonCode: ReasonEvaluatorAPIProbeSkipped,
			Message:    "live Gemini Decision API probe is prohibited in read-only mode",
		})
	default:
		checks = append(checks, Check{
			ID:         "optional.evaluator",
			Category:   "optional",
			Status:     StatusFail,
			ReasonCode: ReasonConfigValidationError,
			Message:    "evaluator.mode is not a supported value",
			Hint:       "Set evaluator.mode to typed-only, typed+decision, or always-pass in fleet.yaml",
		})
	}

	// review_gate
	if !cfg.ReviewGate.Enabled {
		checks = append(checks, Check{
			ID:         "optional.review_gate",
			Category:   "optional",
			Status:     StatusSkip,
			ReasonCode: ReasonFeatureDisabled,
			Message:    "review_gate is disabled",
		})
	} else {
		if cfg.Evaluator.ResolveAPIKey(getenv) == "" {
			checks = append(checks, Check{
				ID:         "optional.review_gate",
				Category:   "optional",
				Status:     StatusFail,
				ReasonCode: ReasonReviewGateAPIKeyMissing,
				Message:    "review_gate is enabled but no Gemini API key is configured",
				Hint:       "Set GEMINI_API_KEY or evaluator.api_key",
			})
		} else if !hasTokenWithScopes(cfg, config.ScopeOperate) {
			checks = append(checks, Check{
				ID:         "optional.review_gate",
				Category:   "optional",
				Status:     StatusWarn,
				ReasonCode: ReasonReviewGateOperateTokenMissing,
				Message:    "review_gate is enabled but no API token has the operate scope",
				Hint:       "Grant the operate scope to a token in api.tokens",
			})
		} else {
			checks = append(checks, Check{
				ID:         "optional.review_gate",
				Category:   "optional",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "review_gate configuration is valid",
			})
		}
	}

	// selector
	selMode := cfg.Selector.EffectiveMode()
	switch selMode {
	case config.SelectorModeOff:
		checks = append(checks, Check{
			ID:         "optional.selector",
			Category:   "optional",
			Status:     StatusSkip,
			ReasonCode: ReasonFeatureDisabled,
			Message:    "automatic selector is disabled",
		})
	case config.SelectorModeRecord, config.SelectorModeApply:
		if len(cfg.Pools) == 0 || len(cfg.UnmappedAgents()) > 0 {
			checks = append(checks, Check{
				ID:         "optional.selector",
				Category:   "optional",
				Status:     StatusWarn,
				ReasonCode: ReasonSelectorUnmappedConfig,
				Message:    "selector is enabled but some agents or pools are unmapped",
				Hint:       "Ensure pools and applies_to cover all configured agents",
				Detail:     map[string]any{"mode": selMode, "unmapped_agents": cfg.UnmappedAgents()},
			})
		} else {
			checks = append(checks, Check{
				ID:         "optional.selector",
				Category:   "optional",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "selector configuration is valid",
				Detail:     map[string]any{"mode": selMode},
			})
		}
	default:
		checks = append(checks, Check{
			ID:         "optional.selector",
			Category:   "optional",
			Status:     StatusFail,
			ReasonCode: ReasonConfigValidationError,
			Message:    "selector.mode is not a supported value",
			Hint:       "Set selector.mode to off, record, or apply in fleet.yaml",
		})
	}

	return checks
}

func checkWebPush(cfg *config.Config, stateDir string) []Check {
	var checks []Check
	if !cfg.API.HasAuthTokens() {
		checks = append(checks, Check{
			ID:         "optional.web_push",
			Category:   "optional",
			Status:     StatusFail,
			ReasonCode: ReasonWebPushAuthMissing,
			Message:    "api.web_push requires API authentication tokens",
			Hint:       "Configure api.tokens in fleet.yaml",
		})
	} else if !hasTokenWithScopes(cfg, config.ScopeRead, config.ScopeOperate) {
		checks = append(checks, Check{
			ID:         "optional.web_push",
			Category:   "optional",
			Status:     StatusWarn,
			ReasonCode: ReasonWebPushScopeMissing,
			Message:    "no API token has both read and operate scopes for Web Push management",
			Hint:       "Ensure a token has both read and operate scopes in api.tokens",
		})
	} else if cfg.API.EffectiveWebPushSubject() == config.DefaultWebPushSubject {
		checks = append(checks, Check{
			ID:         "optional.web_push",
			Category:   "optional",
			Status:     StatusWarn,
			ReasonCode: ReasonWebPushPlaceholderSubject,
			Message:    "api.web_push_subject is still set to the default placeholder URL",
			Hint:       "Set api.web_push_subject to your own https: URL or mailto: contact",
		})
	} else {
		checks = append(checks, Check{
			ID:         "optional.web_push",
			Category:   "optional",
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "Web Push API settings are valid",
		})
	}

	vapidPath := filepath.Join(stateDir, push.KeyFileName)
	if stateDir == "" {
		vapidPath = push.KeyFileName
	}
	insp := push.InspectVAPIDKeys(vapidPath)
	switch {
	case !insp.Exists:
		checks = append(checks, Check{
			ID:         "optional.web_push_vapid",
			Category:   "optional",
			Target:     vapidPath,
			Status:     StatusWarn,
			ReasonCode: ReasonWebPushVAPIDNotInitialized,
			Message:    "VAPID key file does not exist yet",
			Hint:       "It will be generated on first quota-fleet serve startup with web_push enabled",
		})
	case !insp.IsRegular || insp.ReadError || !insp.Valid:
		checks = append(checks, Check{
			ID:         "optional.web_push_vapid",
			Category:   "optional",
			Target:     vapidPath,
			Status:     StatusFail,
			ReasonCode: ReasonWebPushVAPIDInvalid,
			Message:    "VAPID key file is unreadable or invalid",
			Hint:       "Inspect or replace the corrupted vapid.json file",
		})
	case insp.PermTooOpen:
		checks = append(checks, Check{
			ID:         "optional.web_push_vapid",
			Category:   "optional",
			Target:     vapidPath,
			Status:     StatusWarn,
			ReasonCode: ReasonWebPushVAPIDPermTooOpen,
			Message:    "VAPID key file permissions are too open",
			Hint:       "Run chmod 600 on vapid.json",
			Detail:     map[string]any{"mode": fmt.Sprintf("%04o", insp.Mode)},
		})
	default:
		checks = append(checks, Check{
			ID:         "optional.web_push_vapid",
			Category:   "optional",
			Target:     vapidPath,
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "VAPID key pair is valid",
			Detail:     map[string]any{"mode": fmt.Sprintf("%04o", insp.Mode)},
		})
	}

	checks = append(checks, Check{
		ID:         "optional.web_push_send",
		Category:   "optional",
		Status:     StatusSkip,
		ReasonCode: ReasonLiveNotificationSendProhibited,
		Message:    "live Web Push delivery test is prohibited in read-only mode",
	})
	return checks
}

func hasTokenWithScopes(cfg *config.Config, required ...string) bool {
	if cfg == nil {
		return false
	}
	if strings.TrimSpace(cfg.API.Token) != "" {
		// Legacy token has DefaultAPIScopes (includes read, operate, register, worker, agents).
		allInDefault := true
		for _, sc := range required {
			if !slices.Contains(config.DefaultAPIScopes, sc) {
				allInDefault = false
				break
			}
		}
		if allInDefault {
			return true
		}
	}
	for _, t := range cfg.API.Tokens {
		if strings.TrimSpace(t.Token) == "" {
			continue
		}
		ok := true
		for _, sc := range required {
			if !slices.Contains(t.Scopes, sc) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func checkClock(
	ctx context.Context,
	dbState dbFileState,
	opts Options,
	getenv func(string) string,
	nowLocal time.Time,
	nowUTC time.Time,
	hostClockChecks []Check,
	externalDate *time.Time,
) []Check {
	var checks []Check

	// 1. Timezone / tzdata (§4.8.1)
	rawTZ := getenv("TZ")
	localZone, offsetSec := nowLocal.Zone()
	localLocName := nowLocal.Location().String()
	tzDetail := map[string]any{
		"offset_seconds": offsetSec,
	}
	if isAllowedLocationDetail(localLocName) {
		tzDetail["location"] = localLocName
	}
	if rawTZ != "" {
		if !isKnownIANATimezone(rawTZ) {
			checks = append(checks, Check{
				ID:         "clock.timezone",
				Category:   "clock",
				Status:     StatusWarn,
				ReasonCode: ReasonTimezoneInvalidOrMissingTZData,
				Message:    "TZ environment variable is invalid or tzdata is missing",
				Hint:       "Set a valid IANA timezone in TZ and ensure tzdata is installed",
				Detail:     tzDetail,
			})
		} else if loc, err := time.LoadLocation(rawTZ); err != nil {
			checks = append(checks, Check{
				ID:         "clock.timezone",
				Category:   "clock",
				Status:     StatusWarn,
				ReasonCode: ReasonTimezoneInvalidOrMissingTZData,
				Message:    "TZ environment variable is invalid or tzdata is missing",
				Hint:       "Set a valid IANA timezone in TZ and ensure tzdata is installed",
				Detail:     tzDetail,
			})
		} else {
			expectedLocName := loc.String()
			if isKnownIANATimezone(expectedLocName) {
				tzDetail["tz_env"] = expectedLocName
			}
			expectedZone, expectedOffset := nowLocal.In(loc).Zone()
			if localLocName != expectedLocName || localZone != expectedZone || offsetSec != expectedOffset {
				checks = append(checks, Check{
					ID:         "clock.timezone",
					Category:   "clock",
					Status:     StatusWarn,
					ReasonCode: ReasonTimezoneRuntimeMismatch,
					Message:    "TZ environment variable does not match active runtime local timezone",
					Hint:       "Ensure TZ is set to a valid IANA timezone before process startup and tzdata is installed",
					Detail:     tzDetail,
				})
			} else {
				checks = append(checks, Check{
					ID:         "clock.timezone",
					Category:   "clock",
					Status:     StatusPass,
					ReasonCode: ReasonOK,
					Message:    "timezone configuration is valid",
					Detail:     tzDetail,
				})
			}
		}
	} else {
		checks = append(checks, Check{
			ID:         "clock.timezone",
			Category:   "clock",
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "local timezone is available",
			Detail:     tzDetail,
		})
	}

	// 2. Local wall clock lower-bound sanity (§4.8.2)
	if !opts.MinClock.IsZero() {
		if nowUTC.Before(opts.MinClock.UTC()) {
			checks = append(checks, Check{
				ID:         "clock.local",
				Category:   "clock",
				Status:     StatusFail,
				ReasonCode: ReasonClockUnsyncedEpoch,
				Message:    "local wall clock is earlier than expected minimum time",
				Hint:       "Synchronize the system clock via NTP/chrony",
				Detail:     map[string]any{"now_utc": nowUTC.Format(time.RFC3339)},
			})
		} else {
			checks = append(checks, Check{
				ID:         "clock.local",
				Category:   "clock",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "local wall clock is within expected lower bound",
				Detail:     map[string]any{"now_utc": nowUTC.Format(time.RFC3339)},
			})
		}
	} else if vcsTime, ok := readBuildVCSTime(); ok {
		minClock := vcsTime.Add(-24 * time.Hour)
		if nowUTC.Before(minClock) {
			checks = append(checks, Check{
				ID:         "clock.local",
				Category:   "clock",
				Status:     StatusFail,
				ReasonCode: ReasonClockUnsyncedEpoch,
				Message:    "local wall clock is earlier than binary build timestamp",
				Hint:       "Synchronize the system clock via NTP/chrony",
				Detail:     map[string]any{"now_utc": nowUTC.Format(time.RFC3339)},
			})
		} else {
			checks = append(checks, Check{
				ID:         "clock.local",
				Category:   "clock",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "local wall clock is consistent with binary build timestamp",
				Detail:     map[string]any{"now_utc": nowUTC.Format(time.RFC3339)},
			})
		}
	} else {
		if nowUTC.Year() < 2020 {
			checks = append(checks, Check{
				ID:         "clock.local",
				Category:   "clock",
				Status:     StatusFail,
				ReasonCode: ReasonClockUnsyncedEpoch,
				Message:    "local wall clock appears unsynchronized (year before 2020)",
				Hint:       "Synchronize the system clock via NTP/chrony",
				Detail:     map[string]any{"now_utc": nowUTC.Format(time.RFC3339)},
			})
		} else {
			checks = append(checks, Check{
				ID:         "clock.local",
				Category:   "clock",
				Status:     StatusSkip,
				ReasonCode: ReasonClockBuildTimeUnavailable,
				Message:    "build VCS timestamp unavailable; lower-bound clock check skipped",
				Detail:     map[string]any{"now_utc": nowUTC.Format(time.RFC3339)},
			})
		}
	}

	// 3. DB persisted timestamps future check (§4.8.3)
	switch {
	case opts.DBReader != nil:
		maxTS, hasTS, err := opts.DBReader.MaxTimestamp(ctx)
		if err != nil {
			checks = append(checks, Check{
				ID:         "clock.db_timestamps",
				Category:   "clock",
				Status:     StatusFail,
				ReasonCode: ReasonDBUnreadableOrCorrupt,
				Message:    "failed to inspect database timestamps",
			})
		} else if !hasTS {
			checks = append(checks, Check{
				ID:         "clock.db_timestamps",
				Category:   "clock",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "no future timestamps found in database snapshot",
			})
		} else if maxTS.UTC().After(nowUTC.Add(quota.FutureSkewTolerance)) {
			checks = append(checks, Check{
				ID:         "clock.db_timestamps",
				Category:   "clock",
				Status:     StatusFail,
				ReasonCode: ReasonClockDBTimestampsInFuture,
				Message:    "database contains timestamps more than 5 minutes in the future",
				Hint:       "Check NTP clock synchronization on the serve host",
				Detail: map[string]any{
					"max_db_timestamp": maxTS.UTC().Format(time.RFC3339),
					"now_utc":          nowUTC.Format(time.RFC3339),
				},
			})
		} else {
			checks = append(checks, Check{
				ID:         "clock.db_timestamps",
				Category:   "clock",
				Status:     StatusPass,
				ReasonCode: ReasonOK,
				Message:    "database timestamps are consistent with local clock",
			})
		}
	case !dbState.Exists:
		checks = append(checks, Check{
			ID:         "clock.db_timestamps",
			Category:   "clock",
			Status:     StatusSkip,
			ReasonCode: ReasonDBNotInitForClockCheck,
			Message:    "database not initialized; timestamp consistency check skipped",
		})
	default:
		checks = append(checks, Check{
			ID:         "clock.db_timestamps",
			Category:   "clock",
			Status:     StatusSkip,
			ReasonCode: ReasonDBContentCheckSkipped,
			Message:    "direct SQLite read skipped in read-only mode",
		})
	}

	// 4. Host clock skew checks (§4.8.4)
	checks = append(checks, hostClockChecks...)

	// 5. External HTTP Date header reference comparison (§4.8.5)
	if externalDate != nil {
		skew := externalDate.UTC().Sub(nowUTC)
		if skew < 0 {
			skew = -skew
		}
		if skew > 60*time.Second {
			checks = append(checks, Check{
				ID:         "clock.external_http",
				Category:   "clock",
				Status:     StatusWarn,
				ReasonCode: ReasonClockSkewExternalHTTP,
				Message:    "local UTC clock differs from external HTTPS Date header by more than 60 seconds",
				Hint:       "Verify NTP synchronization on the serve host",
				Detail: map[string]any{
					"skew_seconds": int64(skew / time.Second),
				},
			})
		}
	}

	return checks
}

func readBuildVCSTime() (time.Time, bool) {
	bi, ok := debug.ReadBuildInfo()
	if !ok || bi == nil {
		return time.Time{}, false
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.time" && strings.TrimSpace(s.Value) != "" {
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(s.Value)); err == nil {
				return t.UTC(), true
			}
		}
	}
	return time.Time{}, false
}

func expandHomeTilde(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func isNonRegularExistingFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return !info.Mode().IsRegular()
}

func isKnownHostOS(osName string) bool {
	switch osName {
	case "linux", "darwin", "windows":
		return true
	default:
		return false
	}
}

func isKnownQuotaGateMode(mode string) bool {
	switch mode {
	case config.GateModeOff, config.GateModeDryRun, config.GateModeEnforce:
		return true
	default:
		return false
	}
}

func sortChecks(checks []Check) {
	sort.SliceStable(checks, func(i, j int) bool {
		ci := categoryOrder[checks[i].Category]
		cj := categoryOrder[checks[j].Category]
		if ci != cj {
			return ci < cj
		}
		if checks[i].ID != checks[j].ID {
			return checks[i].ID < checks[j].ID
		}
		return checks[i].Target < checks[j].Target
	})
}

func computeSummary(checks []Check, strict bool) Summary {
	s := Summary{Total: len(checks)}
	for _, c := range checks {
		switch c.Status {
		case StatusPass:
			s.Pass++
		case StatusWarn:
			s.Warn++
		case StatusFail:
			s.Fail++
		case StatusSkip:
			s.Skip++
		}
	}
	switch {
	case s.Fail > 0:
		s.ExitCode = 1
	case strict && s.Warn > 0:
		s.ExitCode = 2
	default:
		s.ExitCode = 0
	}
	return s
}
