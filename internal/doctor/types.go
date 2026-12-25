package doctor

import (
	"context"
	"net/http"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/agentver"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// SchemaVersion is the stable JSON schema version for doctor reports.
const SchemaVersion = 1

// DefaultTimeout is the default per-probe timeout for active probes.
const DefaultTimeout = 10 * time.Second

// Status classifies a single diagnostic check.
type Status string

const (
	StatusPass Status = "PASS"
	StatusWarn Status = "WARN"
	StatusFail Status = "FAIL"
	StatusSkip Status = "SKIP"
)

// Stable reason codes defined by the Issue #106 design contract.
const (
	// Common
	ReasonOK                   = "ok"
	ReasonFeatureDisabled      = "feature_disabled"
	ReasonProbeSkipped         = "probe_skipped"
	ReasonUnsupportedServerOS  = "unsupported_server_os"
	ReasonDiskSpaceCheckUnsupp = "disk_space_check_unsupported"

	// Config
	ReasonConfigNotFound                = "config_not_found"
	ReasonConfigNotRegularFile          = "config_not_regular_file"
	ReasonConfigPermissionsTooOpen      = "config_permissions_too_open"
	ReasonConfigParseError              = "config_parse_error"
	ReasonConfigValidationError         = "config_validation_error"
	ReasonConfigPlaceholderToken        = "config_placeholder_token"
	ReasonConfigExampleInstanceID       = "config_example_instance_id"
	ReasonAPIListenInvalid              = "api_listen_invalid"
	ReasonAPIAuthRequiredWithoutTokens  = "api_auth_required_without_tokens"
	ReasonAPIUnauthenticatedNonLoopback = "api_unauthenticated_non_loopback"
	ReasonAPITokenEmptyScopes           = "api_token_empty_scopes"
	ReasonRequeueInertWithoutEnforce    = "requeue_inert_without_enforce"
	ReasonCooldownInertGateOff          = "cooldown_inert_gate_off"
	ReasonProjectLimitInert             = "project_limit_above_global"

	// Storage / DB
	ReasonStateDirNotInitialized = "state_dir_not_initialized"
	ReasonStateDirUnwritable     = "state_dir_unwritable"
	ReasonDiskSpaceLow           = "disk_space_low"
	ReasonDiskSpaceExhausted     = "disk_space_exhausted"
	ReasonDBNotInitialized       = "db_not_initialized"
	ReasonDBNotRegularFile       = "db_not_regular_file"
	ReasonDBPermissionDenied     = "db_permission_denied"
	ReasonDBCorruptHeader        = "db_corrupt_header"
	ReasonDBContentCheckSkipped  = "db_content_check_skipped"
	ReasonDBUnreadableOrCorrupt  = "db_unreadable_or_corrupt"
	ReasonDBSchemaMissingTables  = "db_schema_missing_tables"
	ReasonDBInstanceIDMismatch   = "db_instance_id_mismatch"
	ReasonDBInstanceIDUnset      = "db_instance_id_unset"
	ReasonArtifactStateUnreadable     = "artifact_state_unreadable"
	ReasonArtifactInventoryUnavail    = "artifact_inventory_unavailable"
	ReasonArtifactInventorySkipped    = "artifact_inventory_skipped"

	// Hosts / Host Gate / Agents
	ReasonRuntimeAdapterMock                 = "runtime_adapter_mock"
	ReasonNoHostsConfigured                  = "no_hosts_configured"
	ReasonHostSSHTargetMissing               = "host_ssh_target_missing"
	ReasonSSHBinaryMissing                   = "ssh_binary_missing"
	ReasonSSHKeyMissing                      = "ssh_key_missing"
	ReasonSSHKeyNotRegularFile               = "ssh_key_not_regular_file"
	ReasonSSHKeyUnreadable                   = "ssh_key_unreadable"
	ReasonSSHKeyPermissionsTooOpen           = "ssh_key_permissions_too_open"
	ReasonSSHKnownHostsMissing               = "ssh_known_hosts_missing"
	ReasonSSHKnownHostsNotInitialized        = "ssh_known_hosts_not_initialized"
	ReasonSSHKnownHostsDirUnwritable         = "ssh_known_hosts_dir_unwritable"
	ReasonSSHHostKeyCheckingDisabled         = "ssh_host_key_checking_disabled"
	ReasonSSHProbeSkippedProxyCommand        = "ssh_probe_skipped_proxy_command"
	ReasonSSHProbeSkippedUntrustedHostKey    = "ssh_probe_skipped_untrusted_host_key"
	ReasonSSHProbeSkippedKnownHostsUninit    = "ssh_probe_skipped_known_hosts_uninitialized"
	ReasonSSHProbeSkippedUnregisteredHostKey = "ssh_probe_skipped_unregistered_host_key"
	ReasonSSHProbeSkippedServerSideUnverif   = "ssh_probe_skipped_server_side_unverified"
	ReasonSSHHostKeyVerificationFailed       = "ssh_host_key_verification_failed"
	ReasonHostRequiredToolMissing            = "host_required_tool_missing"
	ReasonWorkdirRootUnset                   = "workdir_root_unset"
	ReasonWorkdirInvalidFormat               = "workdir_invalid_format"
	ReasonWorkdirDeniedByPolicy              = "workdir_denied_by_policy"
	ReasonWorkdirUnwritable                  = "workdir_unwritable"
	ReasonHostProbeSkipped                   = "host_probe_skipped"
	ReasonHostProbeFailed                    = "host_probe_failed"
	ReasonHostOSMismatch                     = "host_os_mismatch"
	ReasonHostGateNotObservedYet             = "host_gate_not_observed_yet"
	ReasonHostGateRowMissing                 = "host_gate_row_missing"
	ReasonHostGatePaused                     = "host_gate_paused"
	ReasonHostGateIsolated                   = "host_gate_isolated"
	ReasonHostGateUnresponsive               = "host_gate_unresponsive"
	ReasonHostGateStale                      = "host_gate_stale"
	ReasonHostGateAPIUnavailable             = "host_gate_api_unavailable"
	ReasonAgentProbeSkipped                  = "agent_probe_skipped"
	ReasonAgentSSHProbeRequiresProbeHosts    = "agent_ssh_probe_requires_probe_hosts"
	ReasonAgentProbeSkippedSSHUnverified     = "agent_probe_skipped_ssh_unverified"
	ReasonAgentProbeSkippedUnverifiedCLI     = agentver.SkipReasonUnverifiedCLI
	ReasonAgentProbeSkippedCustomCommand     = agentver.SkipReasonCustomCommand
	ReasonAgentProbeSkippedCustomVersionArgs = agentver.SkipReasonCustomVersionArgs
	ReasonAgentProbeSkippedCustomEnv         = agentver.SkipReasonCustomEnv
	ReasonAgentProbeSkippedUntrustedEnv      = agentver.SkipReasonUntrustedEnv
	ReasonAgentProbeSkippedUntrustedTarget   = agentver.SkipReasonUntrustedTarget
	ReasonAgentProbeSkippedUnverifProvenance = agentver.SkipReasonUnverifiedProvenance
	ReasonAgentsAPIUnavailable               = "agents_api_unavailable"
	ReasonAgentVersionUnprobed               = "agent_version_unprobed"
	ReasonAgentCLINotFound                   = "agent_cli_not_found"
	ReasonAgentCLIProbeError                 = "agent_cli_probe_error"
	ReasonAgentVersionPinMismatch            = "agent_version_pin_mismatch"
	ReasonAgentVersionDrift                  = "agent_version_drift"

	// Quota
	ReasonQuotaGateDisabled              = "quota_gate_disabled"
	ReasonQuotaSnapshotNotReqUnmeasured  = "quota_snapshot_not_required_unmeasured"
	ReasonQuotaSnapshotNotRegularFile    = "quota_snapshot_not_regular_file"
	ReasonQuotaUnmappedAgents            = "quota_unmapped_agents"
	ReasonQuotaUnknownDiagnosticSeverity = "quota_unknown_diagnostic_severity"
	ReasonQuotaCooldownsAPIUnavailable   = "quota_cooldowns_api_unavailable"

	// Notifier / Optional
	ReasonWebhookInsecureHTTP            = "webhook_insecure_http"
	ReasonLiveNotificationSendProhibited = "live_notification_send_prohibited"
	ReasonWebPushAuthMissing             = "web_push_auth_missing"
	ReasonWebPushScopeMissing            = "web_push_scope_missing"
	ReasonWebPushPlaceholderSubject      = "web_push_placeholder_subject"
	ReasonWebPushVAPIDNotInitialized     = "web_push_vapid_not_initialized"
	ReasonWebPushVAPIDPermTooOpen        = "web_push_vapid_permissions_too_open"
	ReasonWebPushVAPIDInvalid            = "web_push_vapid_invalid"
	ReasonJobEventsAuthMissing           = "job_events_auth_missing"
	ReasonMCPHTTPAuthMissing             = "mcp_http_auth_missing"
	ReasonEvaluatorAPIKeyMissing         = "evaluator_api_key_missing"
	ReasonEvaluatorAlwaysPass            = "evaluator_always_pass"
	ReasonEvaluatorAPIProbeSkipped       = "evaluator_api_probe_skipped"
	ReasonReviewGateAPIKeyMissing        = "review_gate_api_key_missing"
	ReasonReviewGateOperateTokenMissing  = "review_gate_operate_token_missing"
	ReasonSelectorUnmappedConfig         = "selector_unmapped_config"

	// Clock
	ReasonTimezoneInvalidOrMissingTZData = "timezone_invalid_or_missing_tzdata"
	ReasonTimezoneRuntimeMismatch        = "timezone_runtime_mismatch"
	ReasonClockUnsyncedEpoch             = "clock_unsynced_epoch"
	ReasonClockBuildTimeUnavailable      = "clock_build_time_unavailable"
	ReasonDBNotInitForClockCheck         = "db_not_initialized_for_clock_check"
	ReasonClockDBTimestampsInFuture      = "clock_db_timestamps_in_future"
	ReasonHostClockProbeSkipped          = "host_clock_probe_skipped"
	ReasonHostClockSameHost              = "host_clock_same_host"
	ReasonHostClockSkewMinor             = "host_clock_skew_minor"
	ReasonHostClockSkewMajor             = "host_clock_skew_major"
	ReasonClockSkewExternalHTTP          = "clock_skew_external_http"

	// GitHub / API
	ReasonGitHubAppKeyMissing              = "github_app_key_missing"
	ReasonGitHubAppKeyPermTooOpen          = "github_app_key_permissions_too_open"
	ReasonGitHubAppKeyInvalid              = "github_app_key_invalid"
	ReasonGitHubTokenGrantBroken           = "github_token_grant_broken"
	ReasonGitHubAppBroadRepoSelection      = "github_app_broad_repo_selection"
	ReasonGitHubAppOverprivileged          = "github_app_overprivileged"
	ReasonGitHubAppMissingPermissions      = "github_app_missing_permissions"
	ReasonGitHubRepoMembershipUnconfirmed  = "github_repo_membership_unconfirmed"
	ReasonGitHubLegacyRepositoriesIgnored  = "github_legacy_repositories_ignored"
	ReasonGitHubRepoMembershipMismatch     = "github_repo_membership_mismatch"
	ReasonGitHubPublishWriteProbeSkipped   = "github_publish_write_probe_skipped"
	ReasonGitHubProbeFailed                = "github_probe_failed"
	ReasonAPIProbeSkipped                  = "api_probe_skipped"
	ReasonAPIProbeURLInvalid               = "api_probe_url_invalid"
	ReasonAPIProbeRedirectRejected         = "api_probe_redirect_rejected"
	ReasonAPIProbeAuthSkippedInsecureURL   = "api_probe_auth_skipped_insecure_url"
	ReasonAPIProbeAuthSkippedUntrustedOrig = "api_probe_auth_skipped_untrusted_origin"
	ReasonAPIProbeAuthSkippedUnverifTrans  = "api_probe_auth_skipped_unverified_transport"
	ReasonAPIAuthTokenUnavailableForProbe  = "api_auth_token_unavailable_for_probe"
	ReasonAPIProbeTokenMissingReadScope    = "api_probe_token_missing_read_scope"
	ReasonAPIProbeNoReadTokenConfigured    = "api_probe_no_read_token_configured"
	ReasonAPIProbeUnauthorized             = "api_probe_unauthorized"
	ReasonAPIProbeScopeMismatch            = "api_probe_scope_mismatch"
	ReasonAPIProbeEndpointNotSupported     = "api_probe_endpoint_not_supported"
	ReasonAPIProbeEndpointFailed           = "api_probe_endpoint_failed"
	ReasonAPIProbeUnreachable              = "api_probe_unreachable"
	ReasonAPIProbeConfigMismatch           = "api_probe_config_mismatch"
)

// Mode records which probe flags and strictness were active during a doctor run.
type Mode struct {
	ProbeHosts  bool `json:"probe_hosts"`
	ProbeAgents bool `json:"probe_agents"`
	ProbeAPI    bool `json:"probe_api"`
	ProbeGitHub bool `json:"probe_github"`
	Strict      bool `json:"strict"`
}

// Summary aggregates check counts and the final CLI exit code.
type Summary struct {
	Total    int `json:"total"`
	Pass     int `json:"pass"`
	Warn     int `json:"warn"`
	Fail     int `json:"fail"`
	Skip     int `json:"skip"`
	ExitCode int `json:"exit_code"`
}

// Check is one structured diagnostic entry.
type Check struct {
	ID         string         `json:"id"`
	Category   string         `json:"category"`
	Target     string         `json:"target,omitempty"`
	Status     Status         `json:"status"`
	ReasonCode string         `json:"reason_code"`
	Message    string         `json:"message"`
	Hint       string         `json:"hint"`
	Detail     map[string]any `json:"detail,omitempty"`
}

// Report is the canonical doctor diagnostic output shared by human and JSON renderers.
type Report struct {
	SchemaVersion int     `json:"schema_version"`
	CheckedAt     string  `json:"checked_at"`
	HostOS        string  `json:"host_os"`
	HostArch      string  `json:"host_arch"`
	Mode          Mode    `json:"mode"`
	Summary       Summary `json:"summary"`
	Checks        []Check `json:"checks"`
}

// DiskUsage holds non-destructive filesystem capacity statistics.
type DiskUsage struct {
	TotalBytes     uint64
	AvailableBytes uint64
	FilesTotal     uint64
	FilesFree      uint64
}

// DiskThresholds defines internal disk capacity thresholds (overridable in tests via Options).
type DiskThresholds struct {
	StateDirWarnBytes  uint64
	StateDirFailBytes  uint64
	StateDirWarnInodes uint64
	WorkdirWarnBytes   uint64
	WorkdirFailBytes   uint64
	WorkdirWarnInodes  uint64
	WarnPercent        float64
}

// DefaultDiskThresholds returns the documented capacity thresholds for state_dir and workdir_root.
func DefaultDiskThresholds() DiskThresholds {
	return DiskThresholds{
		StateDirWarnBytes:  512 << 20, // 512 MiB
		StateDirFailBytes:  64 << 20,  // 64 MiB
		StateDirWarnInodes: 1000,
		WorkdirWarnBytes:   2 << 30,   // 2 GiB
		WorkdirFailBytes:   256 << 20, // 256 MiB
		WorkdirWarnInodes:  5000,
		WarnPercent:        5.0,
	}
}

// CooldownRecord is a read-only view of an active pool cooldown.
type CooldownRecord struct {
	Pool  string
	Until time.Time
}

// DBReader is an optional read-only snapshot interface injected ONLY by tests/callers that
// guarantee immutability of the underlying data during inspection. Normal CLI execution never
// opens SQLite directly.
type DBReader interface {
	TableNames(ctx context.Context) ([]string, error)
	InstanceID(ctx context.Context) (string, bool, error)
	HostGateStates(ctx context.Context) ([]store.HostGateState, int64, error)
	AgentVersions(ctx context.Context) ([]*store.AgentVersion, error)
	ActiveCooldowns(ctx context.Context, now time.Time) ([]CooldownRecord, error)
	MaxTimestamp(ctx context.Context) (time.Time, bool, error)
}

// Options configures a doctor diagnostic run.
type Options struct {
	ConfigPath  string
	DBPath      string
	APIURL      string
	ProbeHosts  bool
	ProbeAgents bool
	ProbeAPI    bool
	ProbeGitHub bool
	Strict      bool
	Timeout     time.Duration
	// ProbeGitHubRepos lists the publish App repositories with a temporary token.
	ProbeGitHubRepos bool

	// Test/DI hooks (all optional; nil uses safe production defaults).
	Now                           func() time.Time
	MinClock                      time.Time
	Getenv                        func(string) string
	Environ                       func() []string
	Statfs                        func(path string) (DiskUsage, error)
	Thresholds                    *DiskThresholds
	DBReader                      DBReader
	HostTransport                 adapter.Transport
	HostTransportReadOnlyVerified bool
	ExtraTrustedAgentDirs         []string
	ExpectedAgentOwnerUID         *int
	AgentBinaryVerifier           agentver.BinaryVerifier
	HTTPClient                    *http.Client
	GitHubAPIBaseURL              string
	GitHubHTTPClient              *http.Client
	HostOS                        string
}
