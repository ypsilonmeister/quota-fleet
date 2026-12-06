package agentver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	// DefaultProbeTimeout is the per-(host, agent) command timeout for version probes.
	DefaultProbeTimeout = 15 * time.Second

	maxRawOutputBytes   = 512
	maxErrorDetailBytes = 512
)

// EventHook is invoked after each new AgentVersionEvent is persisted to the store.
type EventHook func(ctx context.Context, ev *store.AgentVersionEvent)

// CheckerOptions configures a Checker.
type CheckerOptions struct {
	Store        *store.Store
	Config       *config.Config
	Provider     adapter.HostFileAccessProvider
	ProbeTimeout time.Duration
	Now          func() time.Time
	OnEvent      EventHook
	Logger       *log.Logger
}

// CheckResult is returned by Checker.Check with the updated matrix and any newly recorded events.
type CheckResult struct {
	Matrix Matrix                     `json:"matrix"`
	Events []*store.AgentVersionEvent `json:"events"`
}

// Checker probes agent versions across configured hosts via FileAccess.RunCommand,
// persists results in agent_versions, detects changes/drift, and records agent_version_events.
type Checker struct {
	store        *store.Store
	cfg          *config.Config
	provider     adapter.HostFileAccessProvider
	probeTimeout time.Duration
	now          func() time.Time
	onEvent      EventHook
	logger       *log.Logger
}

// NewChecker constructs a Checker.
func NewChecker(opts CheckerOptions) (*Checker, error) {
	if opts.Store == nil {
		return nil, errors.New("agentver: Store must not be nil")
	}
	if opts.Config == nil {
		return nil, errors.New("agentver: Config must not be nil")
	}
	if opts.Provider == nil {
		return nil, errors.New("agentver: Provider must not be nil")
	}
	timeout := opts.ProbeTimeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	return &Checker{
		store:        opts.Store,
		cfg:          opts.Config,
		provider:     opts.Provider,
		probeTimeout: timeout,
		now:          nowFn,
		onEvent:      opts.OnEvent,
		logger:       logger,
	}, nil
}

// Check probes every configured host × resolvable agent, atomically persists agent_versions
// and change/drift/failure events in agent_version_events within a single transaction, and
// invokes OnEvent for each event after commit.
func (c *Checker) Check(ctx context.Context) (*CheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	hosts, agents := configuredHostsAndAgents(c.cfg)
	probed := make([]store.AgentVersion, 0, len(hosts)*len(agents))

	for _, hostName := range hosts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hostCfg := c.cfg.Hosts[hostName]
		fa, faErr := c.provider.FileAccessForHost(hostName)

		for _, agentName := range agents {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			now := c.now().UTC()
			var next store.AgentVersion
			if faErr != nil {
				next = store.AgentVersion{
					Host:        hostName,
					Agent:       agentName,
					Status:      store.AgentVersionStatusError,
					ErrorDetail: truncateString(faErr.Error(), maxErrorDetailBytes),
					CheckedAt:   now,
				}
			} else {
				next = c.probeOne(ctx, fa, hostName, hostCfg, agentName, now)
			}
			probed = append(probed, next)
		}
	}

	type pairKey struct {
		host  string
		agent string
	}

	allRows, recorded, err := c.store.ApplyAgentVersionSnapshot(ctx, probed, func(prevRows, nextRows []*store.AgentVersion) ([]store.AgentVersionEvent, error) {
		prevMatrix := BuildMatrix(c.cfg, prevRows)
		nextMatrix := BuildMatrix(c.cfg, nextRows)

		prevByKey := make(map[pairKey]*store.AgentVersion, len(prevRows))
		for _, r := range prevRows {
			prevByKey[pairKey{host: r.Host, agent: r.Agent}] = r
		}

		var newEvents []store.AgentVersionEvent
		for _, next := range probed {
			_, manual := resolvePolicy(c.cfg, next.Host, next.Agent)
			prev := prevByKey[pairKey{host: next.Host, agent: next.Agent}]
			if ev, ok := diffCellEvent(prev, next, manual); ok {
				newEvents = append(newEvents, ev)
			}
		}

		prevSumByAgent := make(map[string]AgentSummary, len(prevMatrix.Summaries))
		for _, s := range prevMatrix.Summaries {
			prevSumByAgent[s.Agent] = s
		}
		eventTime := c.now().UTC()
		for _, nextSum := range nextMatrix.Summaries {
			prevSum := prevSumByAgent[nextSum.Agent]
			if ev, ok := diffDriftEvent(prevSum, nextSum, eventTime); ok {
				newEvents = append(newEvents, ev)
			}
		}
		return newEvents, nil
	})
	if err != nil {
		return nil, err
	}

	nextMatrix := BuildMatrix(c.cfg, allRows)
	for _, rec := range recorded {
		if c.onEvent != nil {
			c.onEvent(ctx, rec)
		}
	}

	return &CheckResult{
		Matrix: nextMatrix,
		Events: recorded,
	}, nil
}

func (c *Checker) probeOne(ctx context.Context, fa adapter.FileAccess, hostName string, hostCfg config.HostConfig, agentName string, now time.Time) store.AgentVersion {
	cmd, targetExe, notFoundMarker, err := buildAgentVersionCommand(c.cfg, hostCfg, agentName)
	if err != nil {
		return store.AgentVersion{
			Host:        hostName,
			Agent:       agentName,
			Status:      store.AgentVersionStatusError,
			ErrorDetail: truncateString(err.Error(), maxErrorDetailBytes),
			CheckedAt:   now,
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, c.probeTimeout)
	defer cancel()

	res, runErr := fa.RunCommand(probeCtx, cmd)
	return classifyProbeResult(hostName, agentName, targetExe, notFoundMarker, res, runErr, now)
}

func buildAgentVersionCommand(cfg *config.Config, hostCfg config.HostConfig, agentName string) (string, string, string, error) {
	driver, err := adapter.ResolveDriver(cfg, hostCfg, agentName)
	if err != nil {
		// Allow agents that only specify a host command override or agent name without a launch template.
		driver = adapter.AgentDriver{Name: agentName}
		if hostCfg.Agents != nil {
			if ov, ok := hostCfg.Agents[agentName]; ok {
				driver.CommandOverride = strings.TrimSpace(ov.Command)
				if len(ov.Env) > 0 {
					driver.Env = make(map[string]string, len(ov.Env))
					for k, v := range ov.Env {
						driver.Env[k] = v
					}
				}
			}
		}
		if cfg != nil {
			if ac, ok := cfg.Agents[agentName]; ok {
				driver.Preflight = strings.TrimSpace(ac.Preflight)
				driver.Launch = strings.TrimSpace(ac.Launch)
			}
		}
	}

	versionArgs := resolveVersionArgs(cfg, hostCfg, agentName)
	isWin := strings.EqualFold(strings.TrimSpace(hostCfg.OS), "windows")
	cmd, notFoundMarker, err := driver.BuildVersionCommand(versionArgs, isWin)
	if err != nil {
		return "", "", "", err
	}
	return cmd, driver.ResolveBaseCommand(), notFoundMarker, nil
}

func resolveVersionArgs(cfg *config.Config, hostCfg config.HostConfig, agentName string) []string {
	if hostCfg.Agents != nil {
		if ov, ok := hostCfg.Agents[agentName]; ok && len(ov.VersionArgs) > 0 {
			return ov.VersionArgs
		}
	}
	if cfg != nil {
		if ac, ok := cfg.Agents[agentName]; ok && len(ac.VersionArgs) > 0 {
			return ac.VersionArgs
		}
	}
	return nil
}

func classifyProbeResult(hostName, agentName, targetExe, notFoundMarker string, res adapter.ExecResult, runErr error, now time.Time) store.AgentVersion {
	if runErr != nil {
		detail := runErr.Error()
		if trimmed := strings.TrimSpace(res.Output); trimmed != "" {
			detail = fmt.Sprintf("%s: %s", detail, trimmed)
		}
		return store.AgentVersion{
			Host:        hostName,
			Agent:       agentName,
			Status:      store.AgentVersionStatusError,
			ErrorDetail: truncateString(detail, maxErrorDetailBytes),
			CheckedAt:   now,
		}
	}

	trimmedOut := strings.TrimSpace(res.Output)
	if res.ExitCode != 0 {
		if detail, ok := detectTargetCommandNotFound(targetExe, notFoundMarker, res.ExitCode, res.Output); ok {
			return store.AgentVersion{
				Host:        hostName,
				Agent:       agentName,
				Status:      store.AgentVersionStatusNotFound,
				ErrorDetail: truncateString(detail, maxErrorDetailBytes),
				CheckedAt:   now,
			}
		}
		detail := fmt.Sprintf("exit code %d", res.ExitCode)
		if trimmedOut != "" {
			detail = fmt.Sprintf("exit code %d: %s", res.ExitCode, trimmedOut)
		}
		return store.AgentVersion{
			Host:        hostName,
			Agent:       agentName,
			Status:      store.AgentVersionStatusError,
			ErrorDetail: truncateString(detail, maxErrorDetailBytes),
			CheckedAt:   now,
		}
	}

	if trimmedOut == "" {
		return store.AgentVersion{
			Host:        hostName,
			Agent:       agentName,
			Status:      store.AgentVersionStatusError,
			ErrorDetail: "empty version output",
			CheckedAt:   now,
		}
	}

	norm := NormalizeVersion(trimmedOut)
	if norm == "" {
		return store.AgentVersion{
			Host:        hostName,
			Agent:       agentName,
			Status:      store.AgentVersionStatusError,
			ErrorDetail: "empty normalized version",
			CheckedAt:   now,
		}
	}

	return store.AgentVersion{
		Host:       hostName,
		Agent:      agentName,
		VersionRaw: truncateString(trimmedOut, maxRawOutputBytes),
		Version:    norm,
		Status:     store.AgentVersionStatusOK,
		CheckedAt:  now,
	}
}

// detectTargetCommandNotFound classifies a probe failure as not_found strictly when
// BuildVersionCommand's pre-check emitted the exact per-probe nonce-bearing marker line
// with exit code 127. Output-text heuristics and static markers are intentionally rejected
// so an existing executable cannot spoof not_found.
func detectTargetCommandNotFound(targetExe, notFoundMarker string, exitCode int, output string) (string, bool) {
	if exitCode != 127 {
		return "", false
	}
	marker := strings.TrimSpace(notFoundMarker)
	if marker == "" {
		return "", false
	}
	target := strings.TrimSpace(targetExe)
	expectedLine := marker
	if target != "" {
		expectedLine = marker + " " + target
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSuffix(line, "\r") == expectedLine {
			if target != "" {
				return fmt.Sprintf("command not found: %s", target), true
			}
			return "command not found (exit 127)", true
		}
	}
	return "", false
}

func diffCellEvent(prev *store.AgentVersion, next store.AgentVersion, manualUpdate bool) (store.AgentVersionEvent, bool) {
	if next.Status == store.AgentVersionStatusOK {
		if prev == nil {
			return store.AgentVersionEvent{}, false
		}
		if prev.Status != store.AgentVersionStatusOK {
			// Recovery from previous probe failure (docs/08 §2: 初回失敗と回復も含む).
			return store.AgentVersionEvent{
				EventType:    store.AgentEventProbeFailed,
				Agent:        next.Agent,
				Host:         next.Host,
				OldVersion:   string(prev.Status),
				NewVersion:   next.Version,
				Detail:       fmt.Sprintf("probe recovered on %s/%s: %s -> ok (%s)", next.Host, next.Agent, prev.Status, next.Version),
				ManualUpdate: manualUpdate,
				CreatedAt:    next.CheckedAt,
			}, true
		}
		if prev.Version != next.Version {
			return store.AgentVersionEvent{
				EventType:    store.AgentEventVersionChanged,
				Agent:        next.Agent,
				Host:         next.Host,
				OldVersion:   prev.Version,
				NewVersion:   next.Version,
				Detail:       fmt.Sprintf("%s on %s changed: %s -> %s", next.Agent, next.Host, prev.Version, next.Version),
				ManualUpdate: manualUpdate,
				CreatedAt:    next.CheckedAt,
			}, true
		}
		return store.AgentVersionEvent{}, false
	}

	// next.Status is not_found or error.
	if prev == nil || prev.Status != next.Status {
		oldVer := ""
		if prev != nil {
			if prev.Status == store.AgentVersionStatusOK {
				oldVer = prev.Version
			} else {
				oldVer = string(prev.Status)
			}
		}
		return store.AgentVersionEvent{
			EventType:    store.AgentEventProbeFailed,
			Agent:        next.Agent,
			Host:         next.Host,
			OldVersion:   oldVer,
			NewVersion:   string(next.Status),
			Detail:       fmt.Sprintf("probe %s on %s/%s: %s", next.Status, next.Host, next.Agent, next.ErrorDetail),
			ManualUpdate: manualUpdate,
			CreatedAt:    next.CheckedAt,
		}, true
	}
	return store.AgentVersionEvent{}, false
}

func diffDriftEvent(prev, next AgentSummary, now time.Time) (store.AgentVersionEvent, bool) {
	if !prev.Drifted && next.Drifted {
		var parts []string
		if next.Comparable && next.MaxVersion != "" {
			parts = append(parts, fmt.Sprintf("drift detected for %s (max=%s, versions=%s)",
				next.Agent, next.MaxVersion, strings.Join(next.Versions, ",")))
			if len(next.LaggingHosts) > 0 {
				parts = append(parts, fmt.Sprintf("lagging=[%s]", strings.Join(next.LaggingHosts, ",")))
			}
		} else {
			parts = append(parts, fmt.Sprintf("drift detected for %s (比較不能/non-semver, versions=%s)",
				next.Agent, strings.Join(next.Versions, ",")))
		}
		manualRequired := len(next.ManualUpdateHosts) > 0
		if manualRequired {
			parts = append(parts, fmt.Sprintf("自動更新不可・手作業が必要 (manual_update: %s)", strings.Join(next.ManualUpdateHosts, ",")))
		}
		return store.AgentVersionEvent{
			EventType:    store.AgentEventDriftStarted,
			Agent:        next.Agent,
			Host:         strings.Join(next.LaggingHosts, ","),
			NewVersion:   next.MaxVersion,
			Detail:       strings.Join(parts, "; "),
			ManualUpdate: manualRequired,
			CreatedAt:    now,
		}, true
	}

	if prev.Drifted && !next.Drifted {
		converged := next.MaxVersion
		if converged == "" && len(next.Versions) == 1 {
			converged = next.Versions[0]
		}
		detail := fmt.Sprintf("drift resolved for %s", next.Agent)
		if converged != "" {
			detail = fmt.Sprintf("drift resolved for %s (version=%s)", next.Agent, converged)
		}
		return store.AgentVersionEvent{
			EventType:  store.AgentEventDriftResolved,
			Agent:      next.Agent,
			OldVersion: prev.MaxVersion,
			NewVersion: converged,
			Detail:     detail,
			CreatedAt:  now,
		}, true
	}

	return store.AgentVersionEvent{}, false
}

func configuredHostsAndAgents(cfg *config.Config) ([]string, []string) {
	if cfg == nil {
		return nil, nil
	}
	hosts := make([]string, 0, len(cfg.Hosts))
	agentSet := make(map[string]struct{})
	for h, hc := range cfg.Hosts {
		if name := strings.TrimSpace(h); name != "" {
			hosts = append(hosts, name)
		}
		for a := range hc.Agents {
			if name := strings.TrimSpace(a); name != "" {
				agentSet[name] = struct{}{}
			}
		}
	}
	for a := range cfg.Agents {
		if name := strings.TrimSpace(a); name != "" {
			agentSet[name] = struct{}{}
		}
	}
	sort.Strings(hosts)

	agents := make([]string, 0, len(agentSet))
	for a := range agentSet {
		agents = append(agents, a)
	}
	sort.Strings(agents)
	return hosts, agents
}

func truncateString(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// Skip reason codes returned by ProbeVerifiedAgentVersion when a safety gate blocks execution.
const (
	SkipReasonUnverifiedCLI        = "agent_probe_skipped_unverified_cli"
	SkipReasonCustomCommand        = "agent_probe_skipped_custom_command"
	SkipReasonCustomVersionArgs    = "agent_probe_skipped_custom_version_args"
	SkipReasonCustomEnv            = "agent_probe_skipped_custom_env"
	SkipReasonUntrustedEnv         = "agent_probe_skipped_untrusted_env"
	SkipReasonUntrustedTarget      = "agent_probe_skipped_untrusted_target"
	SkipReasonUnverifiedProvenance = "agent_probe_skipped_unverified_provenance"
)

var defaultTrustedAgentDirs = []string{
	"/usr/local/bin",
	"/usr/bin",
	"/bin",
	"/usr/local/sbin",
	"/usr/sbin",
	"/sbin",
}

var dangerousProbeEnvVars = map[string]struct{}{
	"LD_PRELOAD":      {},
	"LD_AUDIT":        {},
	"LD_LIBRARY_PATH": {},
	"BASH_ENV":        {},
	"ENV":             {},
	"NODE_OPTIONS":    {},
	"IFS":             {},
}

// BinaryVerifier verifies the provenance and --version read-only contract of a resolved
// native executable before ProbeVerifiedAgentVersion executes it.
type BinaryVerifier func(ctx context.Context, agentName, resolvedRealPath string) (bool, error)

// VerifiedProbeOptions configures ProbeVerifiedAgentVersion.
type VerifiedProbeOptions struct {
	Timeout          time.Duration
	Now              func() time.Time
	ExtraTrustedDirs []string
	ExpectedOwnerUID *int
	Verifier         BinaryVerifier
	Env              []string
	PATH             string
}

// VerifiedProbeResult is returned by ProbeVerifiedAgentVersion.
type VerifiedProbeResult struct {
	Skipped      bool
	SkipReason   string
	NotFound     bool
	ResolvedPath string
	Version      store.AgentVersion
}

// ProbeVerifiedAgentVersion directly executes `<verifiedRealPath> --version` without any
// shell (`sh -c`) only when all 7 safety gates pass:
//  1. Built-in agent family (claude, codex, agy)
//  2. No host command override and base command equals the bare built-in name
//  3. No custom version_args (empty or strictly ["--version"])
//  4. No custom per-host agent env
//  5. No loader/shell/runtime injection variables in parent environment
//  6. Strict PATH resolution to an ELF executable inside a trusted root-owned non-writable directory
//  7. Explicit provenance and --version read-only contract verification via opts.Verifier
func ProbeVerifiedAgentVersion(
	ctx context.Context,
	cfg *config.Config,
	hostName string,
	hostCfg config.HostConfig,
	agentName string,
	opts VerifiedProbeOptions,
) VerifiedProbeResult {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	// Gate 1: built-in CLI family only.
	if !isBuiltinAgentFamily(agentName) {
		return VerifiedProbeResult{Skipped: true, SkipReason: SkipReasonUnverifiedCLI}
	}

	// Gate 2: no custom command override and ResolveBaseCommand must match bare built-in name.
	if hostCfg.Agents != nil {
		if ov, ok := hostCfg.Agents[agentName]; ok && strings.TrimSpace(ov.Command) != "" {
			return VerifiedProbeResult{Skipped: true, SkipReason: SkipReasonCustomCommand}
		}
	}
	driver, err := adapter.ResolveDriver(cfg, hostCfg, agentName)
	if err != nil || driver.ResolveBaseCommand() != agentName {
		return VerifiedProbeResult{Skipped: true, SkipReason: SkipReasonCustomCommand}
	}

	// Gate 3: fixed version_args (empty or strictly ["--version"]).
	if cfg != nil {
		if ac, ok := cfg.Agents[agentName]; ok && !isAllowedVersionArgs(ac.VersionArgs) {
			return VerifiedProbeResult{Skipped: true, SkipReason: SkipReasonCustomVersionArgs}
		}
	}
	if hostCfg.Agents != nil {
		if ov, ok := hostCfg.Agents[agentName]; ok && !isAllowedVersionArgs(ov.VersionArgs) {
			return VerifiedProbeResult{Skipped: true, SkipReason: SkipReasonCustomVersionArgs}
		}
	}

	// Gate 4: no custom per-host agent env.
	if hostCfg.Agents != nil {
		if ov, ok := hostCfg.Agents[agentName]; ok && len(ov.Env) > 0 {
			return VerifiedProbeResult{Skipped: true, SkipReason: SkipReasonCustomEnv}
		}
	}

	// Gate 5: parent process environment harmlessness.
	env := opts.Env
	if env == nil {
		env = os.Environ()
	}
	if hasDangerousProbeEnv(env) {
		return VerifiedProbeResult{Skipped: true, SkipReason: SkipReasonUntrustedEnv}
	}

	// Gate 6: strict PATH lookup + trusted dir / owner / mode / ELF verification.
	pathEnv := opts.PATH
	if pathEnv == "" {
		pathEnv = lookupEnvInSlice(env, "PATH")
	}
	expectedUID := 0
	if opts.ExpectedOwnerUID != nil {
		expectedUID = *opts.ExpectedOwnerUID
	}
	realPath, found, trusted := resolveTrustedELFInPATH(agentName, pathEnv, opts.ExtraTrustedDirs, expectedUID)
	if !found {
		return VerifiedProbeResult{
			NotFound: true,
			Version: store.AgentVersion{
				Host:      hostName,
				Agent:     agentName,
				Status:    store.AgentVersionStatusNotFound,
				CheckedAt: now,
			},
		}
	}
	if !trusted {
		return VerifiedProbeResult{Skipped: true, SkipReason: SkipReasonUntrustedTarget}
	}

	// Gate 7: provenance and --version read-only contract verification.
	if opts.Verifier == nil {
		return VerifiedProbeResult{
			Skipped:      true,
			SkipReason:   SkipReasonUnverifiedProvenance,
			ResolvedPath: realPath,
		}
	}
	verified, verr := opts.Verifier(ctx, agentName, realPath)
	if verr != nil || !verified {
		return VerifiedProbeResult{
			Skipped:      true,
			SkipReason:   SkipReasonUnverifiedProvenance,
			ResolvedPath: realPath,
		}
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, realPath, "--version")
	cmd.Stdin = nil
	cmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LANG=C.UTF-8",
		"LC_ALL=C",
		"TERM=dumb",
	}
	cmd.WaitDelay = 2 * time.Second
	configureVerifiedProbeCmd(cmd)

	var outBuf cappedBuffer
	outBuf.limit = 64 << 10
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf

	runErr := cmd.Run()
	execRes := adapter.ExecResult{Output: outBuf.String()}
	var finalErr error
	if runErr != nil {
		if probeCtx.Err() != nil {
			finalErr = probeCtx.Err()
		} else {
			var exitErr *exec.ExitError
			if errors.As(runErr, &exitErr) {
				execRes.ExitCode = exitErr.ExitCode()
			} else {
				finalErr = runErr
			}
		}
	}
	ver := classifyProbeResult(hostName, agentName, agentName, "", execRes, finalErr, now)
	return VerifiedProbeResult{
		ResolvedPath: realPath,
		Version:      ver,
	}
}

func isBuiltinAgentFamily(name string) bool {
	switch name {
	case "claude", "codex", "agy":
		return true
	default:
		return false
	}
}

func isAllowedVersionArgs(args []string) bool {
	return len(args) == 0 || (len(args) == 1 && args[0] == "--version")
}

func hasDangerousProbeEnv(env []string) bool {
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, dangerous := dangerousProbeEnvVars[k]; dangerous {
			return true
		}
	}
	return false
}

func lookupEnvInSlice(env []string, key string) string {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return kv[len(prefix):]
		}
	}
	return ""
}

func resolveTrustedELFInPATH(binaryName, pathEnv string, extraTrustedDirs []string, expectedUID int) (realPath string, found bool, trusted bool) {
	if pathEnv == "" {
		return "", false, false
	}
	defaultTrusted := make(map[string]struct{}, len(defaultTrustedAgentDirs))
	for _, d := range defaultTrustedAgentDirs {
		defaultTrusted[filepath.Clean(d)] = struct{}{}
		if resolved, err := filepath.EvalSymlinks(d); err == nil {
			defaultTrusted[filepath.Clean(resolved)] = struct{}{}
		}
	}
	extraTrusted := make(map[string]struct{}, len(extraTrustedDirs))
	for _, d := range extraTrustedDirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		clean := filepath.Clean(d)
		extraTrusted[clean] = struct{}{}
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			extraTrusted[filepath.Clean(resolved)] = struct{}{}
		}
	}

	for _, dir := range filepath.SplitList(pathEnv) {
		isRelative := dir == "" || !filepath.IsAbs(dir)
		candidate := filepath.Join(dir, binaryName)
		if dir == "" {
			candidate = binaryName
		}
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		// Found the first executable in PATH; never fall back to later entries.
		if isRelative {
			return "", true, false
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			return "", true, false
		}
		resolved = filepath.Clean(resolved)
		parentDir := filepath.Dir(resolved)
		_, inDefault := defaultTrusted[parentDir]
		_, inExtra := extraTrusted[parentDir]
		if !inDefault && !inExtra {
			return resolved, true, false
		}
		rInfo, err := os.Lstat(resolved)
		if err != nil || !rInfo.Mode().IsRegular() || rInfo.Mode().Perm()&0o111 == 0 {
			return resolved, true, false
		}
		if rInfo.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			return resolved, true, false
		}
		if rInfo.Mode().Perm()&0o022 != 0 {
			return resolved, true, false
		}
		uid, ok := fileOwnerUID(rInfo)
		if !ok || uid != expectedUID {
			return resolved, true, false
		}
		if inExtra && !inDefault {
			// Test-injected trusted dir: verify the trusted dir itself is owned by expectedUID
			// and non-writable by group/other.
			if !dirTrusted(parentDir, expectedUID) {
				return resolved, true, false
			}
		} else {
			// Default system dir: verify every ancestor directory up to "/".
			cur := parentDir
			for {
				if !dirTrusted(cur, expectedUID) {
					return resolved, true, false
				}
				next := filepath.Dir(cur)
				if next == cur {
					break
				}
				cur = next
			}
		}
		if !isELFFile(resolved) {
			return resolved, true, false
		}
		return resolved, true, true
	}
	return "", false, false
}

func dirTrusted(dir string, expectedUID int) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	if info.Mode().Perm()&0o022 != 0 {
		return false
	}
	uid, ok := fileOwnerUID(info)
	return ok && uid == expectedUID
}

func isELFFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return bytes.Equal(magic[:], []byte{0x7f, 'E', 'L', 'F'})
}

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		return len(p), nil
	}
	remain := c.limit - c.buf.Len()
	if remain > 0 {
		if len(p) <= remain {
			_, _ = c.buf.Write(p)
		} else {
			_, _ = c.buf.Write(p[:remain])
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	return c.buf.String()
}
