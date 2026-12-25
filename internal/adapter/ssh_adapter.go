package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// SSHAdapterOptions configures SSHAdapter.
type SSHAdapterOptions struct {
	// Transport executes commands on target hosts. Defaults to RoutingTransport(SSH, Local).
	Transport Transport
	// ArtifactFiles overrides DefaultArtifactFiles checked during CollectEvidence.
	ArtifactFiles []string
	// LogTailLines sets how many lines of agent.log to collect into Evidence.FinalReport.
	LogTailLines int
	// LogMaxBytes caps Evidence.FinalReport byte length.
	LogMaxBytes int
	// WindowsLauncher optionally overrides the default Windows WMI launcher.
	WindowsLauncher OSLauncher
}

// SSHAdapter is the real Host/Agent Adapter backed by a Transport (SSH or Local)
// and OS-specific launchers (Linux setsid/nohup and Windows WMI Win32_Process.Create).
type SSHAdapter struct {
	cfg       *config.Config
	transport Transport
	linux     OSLauncher
	windows   OSLauncher
	// bindings reads the execution-target snapshot of an attempt (nil: none).
	bindings atomic.Pointer[LaunchBindingSource]
}

// LaunchBindingSource returns the nonce and the binding snapshot (launch_attempts.binding_json)
// of the newest attempt of a job, or empty strings when there is none. The adapter never
// reads the database itself: the caller supplies this function (Issue #177).
type LaunchBindingSource func(ctx context.Context, jobID int64) (nonce, bindingJSON string, err error)

// ArtifactTransportProvider exposes the underlying Transport for artifact retention sweeps.
type ArtifactTransportProvider interface {
	Transport() Transport
}

var _ ArtifactTransportProvider = (*SSHAdapter)(nil)

// Transport returns the underlying Transport configured on this SSHAdapter.
func (a *SSHAdapter) Transport() Transport {
	return a.transport
}

// SetLaunchBindingSource installs the snapshot reader. Until it is called every operation
// resolves the host from the current configuration.
func (a *SSHAdapter) SetLaunchBindingSource(src LaunchBindingSource) {
	if src == nil {
		a.bindings.Store(nil)
		return
	}
	a.bindings.Store(&src)
}

// NewSSHAdapter constructs an SSHAdapter from cfg and opts.
func NewSSHAdapter(cfg *config.Config, opts SSHAdapterOptions) *SSHAdapter {
	tr := opts.Transport
	if tr == nil {
		tr = NewRoutingTransport(
			NewSSHTransport(SSHTransportOptions{}),
			NewLocalTransport(LocalTransportOptions{}),
		)
	}
	win := opts.WindowsLauncher
	if win == nil {
		win = newWindowsLauncher(tr, opts.ArtifactFiles, opts.LogTailLines, opts.LogMaxBytes)
	}
	return &SSHAdapter{
		cfg:       cfg,
		transport: tr,
		linux:     newLinuxLauncher(tr, opts.ArtifactFiles, opts.LogTailLines, opts.LogMaxBytes),
		windows:   win,
	}
}

// PrepareWorkdir ensures the job's workdir exists (or creates/reuses a git worktree when WorktreeSpec is set).
func (a *SSHAdapter) PrepareWorkdir(ctx context.Context, job *store.Job) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	host, launcher, workdir, err := a.resolveTarget(ctx, job)
	if err != nil {
		return err
	}
	if err := checkDeniedPaths(host, job, workdir); err != nil {
		return err
	}
	return launcher.PrepareWorkdir(ctx, host, job, workdir)
}

// launchTarget resolves what PlanLaunch and Launch share for job.
func (a *SSHAdapter) launchTarget(ctx context.Context, job *store.Job) (config.HostConfig, OSLauncher, string, LaunchSpec, bool, string, error) {
	host, launcher, workdir, err := a.resolveTarget(ctx, job)
	if err != nil {
		return host, nil, "", LaunchSpec{}, false, "", err
	}
	if err := checkDeniedPaths(host, job, workdir); err != nil {
		return host, nil, "", LaunchSpec{}, false, "", err
	}
	driver, err := ResolveDriver(a.cfg, host, job.Agent)
	if err != nil {
		return host, nil, "", LaunchSpec{}, false, "", err
	}
	allowSandbox, reason := SandboxDecision(host, job, workdir)
	return host, launcher, workdir, LaunchSpec{Driver: driver, AllowSandbox: allowSandbox}, allowSandbox, reason, nil
}

// PlanLaunch decides the invocation, fallback and recorded metadata of the job's attempt.
func (a *SSHAdapter) PlanLaunch(ctx context.Context, job *store.Job) (LaunchPlan, error) {
	if err := ctx.Err(); err != nil {
		return LaunchPlan{}, err
	}
	host, launcher, workdir, spec, _, _, err := a.launchTarget(ctx, job)
	if err != nil {
		return LaunchPlan{}, err
	}
	plan, err := launcher.PlanLaunch(ctx, host, job, workdir, spec)
	if err != nil {
		return LaunchPlan{}, err
	}
	plan.Fenced = launcher.SupportsLaunchFencing()
	return plan, nil
}

// SupportsLaunchFencing reports whether the launcher of job's host implements launch fencing.
func (a *SSHAdapter) SupportsLaunchFencing(job *store.Job) bool {
	_, launcher, _, err := a.resolveTarget(context.Background(), job)
	return err == nil && launcher.SupportsLaunchFencing()
}

// Launch writes prompt.txt and run.sh, then detaches the configured agent process on the worker host.
func (a *SSHAdapter) Launch(ctx context.Context, job *store.Job, plan *LaunchPlan) (LaunchInfo, error) {
	if err := ctx.Err(); err != nil {
		return LaunchInfo{}, err
	}
	host, launcher, workdir, spec, allowSandbox, reason, err := a.launchTarget(ctx, job)
	if err != nil {
		return LaunchInfo{}, err
	}
	var p LaunchPlan
	if plan != nil {
		p = *plan
	} else if p, err = launcher.PlanLaunch(ctx, host, job, workdir, spec); err != nil {
		return LaunchInfo{}, err
	} else {
		p.Fenced = launcher.SupportsLaunchFencing()
	}
	driver := spec.Driver
	info, err := launcher.Launch(ctx, host, job, workdir, spec, p)
	if err != nil {
		return info, err
	}
	if driver.launchPinsModel(job, isWindowsHost(host)) {
		if info.Meta == nil {
			info.Meta = map[string]string{}
		}
		info.Meta[LaunchMetaPinnedModel] = strings.TrimSpace(job.Model)
	}
	// Issue #34: when the agent has a sandbox_flag that the policy withholds, say why, so
	// the launcher can log it instead of the run silently losing permissions.
	if !allowSandbox && strings.TrimSpace(driver.SandboxFlag) != "" {
		if info.Meta == nil {
			info.Meta = map[string]string{}
		}
		info.Meta[LaunchMetaSandboxNote] = "sandbox_flag not attached: " + reason
	}
	return info, nil
}

// LaunchMetaSandboxNote is the LaunchInfo.Meta key that explains why a configured
// sandbox_flag was not attached to the launch command (Issue #34).
const LaunchMetaSandboxNote = "sandbox_note"

// LaunchMetaPinnedModel is the LaunchInfo.Meta key recording the model explicitly
// passed to the agent CLI on launch (Issue #61).
const LaunchMetaPinnedModel = "pinned_model"

// Status inspects agent.pid liveness and agent.exit to classify the run as Running, Exited, or Missing.
func (a *SSHAdapter) Status(ctx context.Context, job *store.Job) (RunState, error) {
	if err := ctx.Err(); err != nil {
		return RunState{}, err
	}
	host, launcher, workdir, err := a.resolveTarget(ctx, job)
	if err != nil {
		return RunState{}, err
	}
	if err := checkDeniedPaths(host, job, workdir); err != nil {
		return RunState{}, err
	}
	return launcher.Status(ctx, host, job, workdir)
}

// CollectEvidence collects git diff status, artifact presence, agent.log tail, and exit code.
func (a *SSHAdapter) CollectEvidence(ctx context.Context, job *store.Job) (Evidence, error) {
	if err := ctx.Err(); err != nil {
		return Evidence{}, err
	}
	host, launcher, workdir, err := a.resolveTarget(ctx, job)
	if err != nil {
		return Evidence{}, err
	}
	if err := checkDeniedPaths(host, job, workdir); err != nil {
		return Evidence{}, err
	}
	return launcher.CollectEvidence(ctx, host, job, workdir)
}

// FileAccessFor returns a host-appropriate FileAccess scoped to the job's resolved workdir.
// Hosts routed via the local transport use LocalFileAccess directly; remote hosts use a
// Transport-backed implementation matching host.OS (Linux POSIX sh or Windows PowerShell).
func (a *SSHAdapter) FileAccessFor(job *store.Job) (FileAccess, error) {
	host, _, workdir, err := a.resolveTarget(context.Background(), job)
	if err != nil {
		return nil, err
	}
	if err := checkDeniedPaths(host, job, workdir); err != nil {
		return nil, err
	}
	if isLocalTarget(a.transport, host) {
		return newLocalFileAccess(workdir, host.DenyPaths), nil
	}
	return NewRemoteFileAccess(a.transport, host, workdir)
}

// FileAccessForHost returns a host-appropriate FileAccess for hostName without requiring a job workdir.
// It reuses the exact same LocalFileAccess / NewRemoteFileAccess paths as FileAccessFor.
func (a *SSHAdapter) FileAccessForHost(hostName string) (FileAccess, error) {
	host, err := a.lookupHost(hostName)
	if err != nil {
		return nil, err
	}
	if isLocalTarget(a.transport, host) {
		return newLocalFileAccess("", host.DenyPaths), nil
	}
	return NewRemoteFileAccess(a.transport, host, "")
}

// Preflight runs the configured agent preflight command on hostName via the adapter's Transport.
func (a *SSHAdapter) Preflight(ctx context.Context, hostName, agentName string) (CommandResult, error) {
	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	host, err := a.lookupHost(hostName)
	if err != nil {
		return CommandResult{}, err
	}
	if _, err := a.launcherForOS(host.OS); err != nil {
		return CommandResult{}, err
	}
	driver, err := ResolveDriver(a.cfg, host, agentName)
	if err != nil {
		return CommandResult{}, err
	}
	var cmd string
	if isWindowsHost(host) {
		cmd, err = driver.BuildWindowsPreflightCommand()
	} else {
		cmd, err = driver.BuildPreflightCommand()
	}
	if err != nil {
		return CommandResult{}, err
	}
	return a.transport.Run(ctx, host, cmd)
}

func (a *SSHAdapter) resolveTarget(ctx context.Context, job *store.Job) (config.HostConfig, OSLauncher, string, error) {
	if job == nil {
		return config.HostConfig{}, nil, "", ErrNilJob
	}
	host, err := a.lookupHost(job.Host)
	if err != nil {
		return config.HostConfig{}, nil, "", err
	}
	bound, workdir, err := a.applyBinding(ctx, host, job)
	if err != nil {
		return config.HostConfig{}, nil, "", err
	}
	host = bound
	launcher, err := a.launcherForOS(host.OS)
	if err != nil {
		return config.HostConfig{}, nil, "", err
	}
	if workdir == "" {
		if workdir, err = resolveWorkdir(host, job); err != nil {
			return config.HostConfig{}, nil, "", err
		}
	}
	return host, launcher, workdir, nil
}

// applyBinding replaces the endpoint fields of host (transport, ssh, os) and the workdir by
// the snapshot the job's attempt was launched with, so that an attempt keeps being observed
// where it runs after the configuration changed. Credentials (key file, known_hosts, proxy,
// ...) always come from the current configuration. The snapshot applies only to Linux hosts,
// and, while the job is claimed, only to the attempt of that claim: a claim that has not
// recorded its own attempt yet (workdir preparation and planning) uses the current setting.
func (a *SSHAdapter) applyBinding(ctx context.Context, host config.HostConfig, job *store.Job) (config.HostConfig, string, error) {
	src := a.bindings.Load()
	if src == nil || isWindowsHost(host) || job.ID <= 0 {
		return host, "", nil
	}
	nonce, raw, err := (*src)(ctx, job.ID)
	if err != nil {
		return host, "", fmt.Errorf("adapter: read launch binding of job %d: %w", job.ID, err)
	}
	if raw == "" || (job.ClaimedBy != "" && nonce != claimDigest(job)) {
		return host, "", nil
	}
	var b launchBinding
	if json.Unmarshal([]byte(raw), &b) != nil || b.Transport == "" && b.SSH == "" {
		return host, "", nil
	}
	if os := strings.ToLower(strings.TrimSpace(b.OS)); os != "" && os != "linux" {
		return host, "", nil
	}
	host.Transport, host.SSH, host.OS = b.Transport, b.SSH, b.OS
	return host, b.Workdir, nil
}

// CurrentEndpointFP is the endpoint fingerprint of job according to the current configuration
// (the snapshot of its attempt is deliberately not used).
func (a *SSHAdapter) CurrentEndpointFP(job *store.Job) (string, error) {
	if job == nil {
		return "", ErrNilJob
	}
	host, err := a.lookupHost(job.Host)
	if err != nil {
		return "", err
	}
	workdir, err := resolveWorkdir(host, job)
	if err != nil {
		return "", err
	}
	return endpointFingerprint(host, workdir), nil
}

func (a *SSHAdapter) lookupHost(name string) (config.HostConfig, error) {
	if a.cfg == nil {
		return config.HostConfig{}, errors.New("adapter: config must not be nil")
	}
	hostName := strings.TrimSpace(name)
	if hostName == "" {
		return config.HostConfig{}, errors.New("adapter: job host must not be empty")
	}
	host, ok := a.cfg.Hosts[hostName]
	if !ok {
		return config.HostConfig{}, fmt.Errorf("adapter: unknown host %q", hostName)
	}
	return host, nil
}

func (a *SSHAdapter) launcherForOS(osName string) (OSLauncher, error) {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case "", "linux":
		return a.linux, nil
	case "windows":
		return a.windows, nil
	default:
		return nil, fmt.Errorf("%w: unsupported host os %q", ErrUnsupportedOS, osName)
	}
}

func resolveWorkdir(host config.HostConfig, job *store.Job) (string, error) {
	if job.LaunchWorkdir != "" {
		return job.LaunchWorkdir, nil
	}
	return config.ResolveWorkdir(host, job.Workdir, job.ID)
}

func checkDeniedPaths(host config.HostConfig, job *store.Job, workdir string) error {
	if isPathDenied(workdir, host.DenyPaths) {
		return fmt.Errorf("%w: workdir %q", ErrDeniedPath, workdir)
	}
	if job.WorktreeSpec != nil && strings.TrimSpace(job.WorktreeSpec.RepoPath) != "" {
		if isPathDenied(job.WorktreeSpec.RepoPath, host.DenyPaths) {
			return fmt.Errorf("%w: repo_path %q", ErrDeniedPath, job.WorktreeSpec.RepoPath)
		}
	}
	return nil
}
