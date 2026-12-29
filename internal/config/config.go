package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultAPIListen is the default listen address for quota-fleet serve.
	DefaultAPIListen = "127.0.0.1:8737"
	// DefaultWebPushSubject is a placeholder contact; operators should set their own (docs/16).
	DefaultWebPushSubject = "https://example.com/quota-fleet"
	// DefaultRuntimeAdapter is the default adapter ("mock").
	DefaultRuntimeAdapter = "mock"
	// RuntimeAdapterSSH selects the real SSH/local host adapter.
	RuntimeAdapterSSH             = "ssh"
	DefaultDispatchInterval       = 1 * time.Second
	DefaultShepherdInterval       = 5 * time.Second
	DefaultReconcileInterval      = 30 * time.Second
	DefaultStaleClaimedAfter      = 15 * time.Minute
	DefaultSignalMaxBytes         = int64(1 << 20) // 1 MiB
	DefaultQuotaStaleAfter        = 45 * time.Minute
	DefaultQuotaGateCheckInterval = 1 * time.Minute
	DefaultQuotaHistoryRetention  = 90 * 24 * time.Hour
	DefaultAgentsCheckInterval    = 6 * time.Hour
	DefaultModelsCheckInterval    = 24 * time.Hour

	// GateModeOff disables Quota Gate checks on job registration.
	GateModeOff = "off"
	// GateModeDryRun evaluates Quota Gate on job registration and records decisions without holding jobs.
	GateModeDryRun = "dry-run"
	// GateModeEnforce evaluates Quota Gate, holds jobs when pools are exhausted/stale, and releases them when recovered.
	GateModeEnforce = "enforce"

	// UsageFormatLegacy reads the legacy muse-widget usage.json format with legacy gate compatibility.
	UsageFormatLegacy = "legacy"
	// UsageFormatV1 reads the normalized Schema v1 usage snapshot format (docs/23-usage-snapshot.md) with fail-closed gate rules.
	UsageFormatV1 = "v1"

	// PromptStyleStdin passes prompt.txt to the agent via stdin redirection (`< prompt.txt`).
	PromptStyleStdin = "stdin"
	// PromptStyleArgument passes prompt.txt contents as a command-line argument (`"$(cat prompt.txt)"`).
	PromptStyleArgument = "argument"

	// EvaluatorModeTypedOnly runs deterministic typed checks without calling Decision 1.
	EvaluatorModeTypedOnly = "typed-only"
	// EvaluatorModeTypedDecision runs deterministic typed checks plus Gemini Decision 1 for free-form criteria.
	EvaluatorModeTypedDecision = "typed+decision"
	// EvaluatorModeAlwaysPass marks all acceptance criteria as PASS without running checks or calling Decision 1.
	EvaluatorModeAlwaysPass = "always-pass"
	// DefaultEvaluatorMode is the default evaluator mode ("typed+decision").
	DefaultEvaluatorMode = EvaluatorModeTypedDecision
	// DefaultEvaluatorAPIKeyEnv is the default environment variable holding the Gemini API key.
	DefaultEvaluatorAPIKeyEnv = "GEMINI_API_KEY"
	// DefaultEvaluatorDecisionThreshold is the default minimum noul probability required to pass.
	DefaultEvaluatorDecisionThreshold = 0.5
	// DefaultEvaluatorMaxEvalRetries is the default number of consecutive evaluation errors before failing a job.
	DefaultEvaluatorMaxEvalRetries = 3

	// DefaultWebhookTimeout is the default per-attempt HTTP timeout for webhook deliveries.
	DefaultWebhookTimeout = 5 * time.Second
	// DefaultWebhookRetries is the default number of retries after the initial webhook attempt (total 3 attempts).
	DefaultWebhookRetries = 2

	// DefaultMaxClaimed is the default maximum number of concurrently claimed jobs.
	DefaultMaxClaimed = 3
	// DefaultAttemptsCap is the default maximum number of launch attempts per job.
	DefaultAttemptsCap = 3

	// API token scopes (see docs/12-api-tokens.md).
	ScopeRead     = "read"
	ScopeRegister = "register"
	ScopeOperate  = "operate"
	ScopeWorker   = "worker"
	ScopeAgents   = "agents"
	ScopePublish  = "publish"
	// ScopeApprove decides chain approval steps. It is never implied by operate and is not
	// a default scope: agents may hold operate tokens.
	ScopeApprove = "approve"

	// LegacyTokenName is the audit name assigned to the legacy single api.token.
	LegacyTokenName = "legacy"
)

// DefaultAPIScopes are used by legacy authentication and generated coordinator tokens.
var DefaultAPIScopes = []string{
	ScopeRead,
	ScopeRegister,
	ScopeOperate,
	ScopeWorker,
	ScopeAgents,
}

// AllAPIScopes lists all valid API token scopes in canonical order.
var AllAPIScopes = append(append([]string(nil), DefaultAPIScopes...), ScopePublish, ScopeApprove)

// ValidAPIScope reports whether s is a supported API token scope name.
func ValidAPIScope(s string) bool {
	switch s {
	case ScopeRead, ScopeRegister, ScopeOperate, ScopeWorker, ScopeAgents, ScopePublish, ScopeApprove:
		return true
	default:
		return false
	}
}

// Config represents the quota-fleet configuration loaded from fleet.yaml.
type Config struct {
	HostGate            HostGateConfig         `yaml:"host_gate"`
	InstanceID          string                 `yaml:"instance_id"`
	StateDir            string                 `yaml:"state_dir"`
	AgentsCheckInterval string                 `yaml:"agents_check_interval"`
	ModelsCheckInterval string                 `yaml:"models_check_interval"`
	API                 APIConfig              `yaml:"api"`
	Runtime             RuntimeConfig          `yaml:"runtime"`
	Limits              LimitsConfig           `yaml:"limits"`
	Hosts               map[string]HostConfig  `yaml:"hosts"`
	Agents              map[string]AgentConfig `yaml:"agents"`
	Pools               map[string]PoolConfig  `yaml:"pools"`
	Quota               QuotaConfig            `yaml:"quota"`
	Evaluator           EvaluatorConfig        `yaml:"evaluator"`
	ReviewGate          ReviewGateConfig       `yaml:"review_gate"`
	Notifier            NotifierConfig         `yaml:"notifier"`
	Selector            SelectorConfig         `yaml:"selector"`
	Chains              ChainsConfig           `yaml:"chains"`
	StateChecks         StateChecksConfig      `yaml:"state_checks"`
	Scheduling          SchedulingConfig       `yaml:"scheduling"`
	SecretScan          SecretScanConfig       `yaml:"secret_scan"`
	Worktrees           WorktreesConfig        `yaml:"worktrees"`
	Artifacts           ArtifactsConfig        `yaml:"artifacts"`
	RoughTasks          RoughTasksConfig       `yaml:"rough_tasks"`
	// Projects are the names quota consumption can be attributed to (docs/29).
	Projects map[string]ProjectConfig `yaml:"projects"`
}

// Chain run defaults (docs/22).
const (
	// DefaultChainStallAfter is how long a step may wait before chain_stalled is reported
	// (reported only; the run is not stopped).
	DefaultChainStallAfter = 24 * time.Hour
	// DefaultChainFixHeadSettle is how long after a fix finished an unchanged head is
	// accepted; DefaultChainFixHeadTimeout ends a head observation that keeps failing.
	DefaultChainFixHeadSettle  = 60 * time.Second
	DefaultChainFixHeadTimeout = 10 * time.Minute
	// DefaultChainMaxRoundsCap is the server cap on max_rounds.
	DefaultChainMaxRoundsCap = 10
	// MaxChainMaxRoundsCap bounds chains.max_rounds_cap itself.
	MaxChainMaxRoundsCap = 100
)

// ChainsConfig configures chain runs and the Chain Driver (docs/22).
type ChainsConfig struct {
	Publish ChainPublishConfig `yaml:"publish"`
	// Outcomes reads the final state of reviewed pull requests (docs/29).
	Outcomes ReviewOutcomesConfig `yaml:"outcomes"`
	// Integration queues Ready pull requests per repository (docs/30).
	Integration IntegrationConfig `yaml:"integration"`
	// SweepInterval is the Chain Driver period; empty uses runtime.shepherd_interval.
	SweepInterval string `yaml:"sweep_interval"`
	// StallAfter reports a step that has not finished for this long (default 24h).
	StallAfter string `yaml:"stall_after"`
	// FixHeadSettle / FixHeadTimeout time the head observation after a fix (default 60s, 10m).
	FixHeadSettle  string `yaml:"fix_head_settle"`
	FixHeadTimeout string `yaml:"fix_head_timeout"`
	// MaxRoundsCap rejects max_rounds above it (default 10).
	MaxRoundsCap int `yaml:"max_rounds_cap"`
	// ModelSelection chooses the models of unspecified v2 steps at registration (docs/28).
	ModelSelection ModelSelectionConfig `yaml:"model_selection"`
}

// EffectiveChainSweepInterval returns chains.sweep_interval or the Shepherd interval.
func (c *Config) EffectiveChainSweepInterval() time.Duration {
	if c == nil {
		return DefaultShepherdInterval
	}
	return parseDurationOrDefault(c.Chains.SweepInterval, c.Runtime.EffectiveShepherdInterval())
}

// EffectiveStallAfter returns chains.stall_after or DefaultChainStallAfter.
func (c ChainsConfig) EffectiveStallAfter() time.Duration {
	return parseDurationOrDefault(c.StallAfter, DefaultChainStallAfter)
}

// EffectiveFixHeadSettle returns chains.fix_head_settle or its default.
func (c ChainsConfig) EffectiveFixHeadSettle() time.Duration {
	return parseDurationOrDefault(c.FixHeadSettle, DefaultChainFixHeadSettle)
}

// EffectiveFixHeadTimeout returns chains.fix_head_timeout or its default.
func (c ChainsConfig) EffectiveFixHeadTimeout() time.Duration {
	return parseDurationOrDefault(c.FixHeadTimeout, DefaultChainFixHeadTimeout)
}

// EffectiveMaxRoundsCap returns chains.max_rounds_cap or DefaultChainMaxRoundsCap.
func (c ChainsConfig) EffectiveMaxRoundsCap() int {
	if c.MaxRoundsCap <= 0 {
		return DefaultChainMaxRoundsCap
	}
	return c.MaxRoundsCap
}

// EffectiveAgentsCheckInterval returns the configured periodic agent version probe interval.
// It checks runtime.agents_check_interval first, then top-level agents_check_interval.
// When omitted, it defaults to DefaultAgentsCheckInterval (6h).
// When explicitly set to "0" (or "0s"), it returns 0 (disabled).
func (c *Config) EffectiveAgentsCheckInterval() time.Duration {
	if c == nil {
		return DefaultAgentsCheckInterval
	}
	raw := strings.TrimSpace(c.Runtime.AgentsCheckInterval)
	if raw == "" {
		raw = strings.TrimSpace(c.AgentsCheckInterval)
	}
	return parseNonNegativeDurationOrDefault(raw, DefaultAgentsCheckInterval)
}

// EffectiveModelsCheckInterval returns the configured periodic model catalog probe interval.
// It checks runtime.models_check_interval first, then top-level models_check_interval.
// When omitted, it defaults to DefaultModelsCheckInterval (24h).
// When explicitly set to "0" (or "0s"), it returns 0 (disabled).
func (c *Config) EffectiveModelsCheckInterval() time.Duration {
	if c == nil {
		return DefaultModelsCheckInterval
	}
	raw := strings.TrimSpace(c.Runtime.ModelsCheckInterval)
	if raw == "" {
		raw = strings.TrimSpace(c.ModelsCheckInterval)
	}
	return parseNonNegativeDurationOrDefault(raw, DefaultModelsCheckInterval)
}

// AllAgents returns the sorted union of top-level agents keys and all per-host agents keys.
func (c *Config) AllAgents() []string {
	if c == nil {
		return nil
	}
	seen := make(map[string]struct{})
	for a := range c.Agents {
		if name := strings.TrimSpace(a); name != "" {
			seen[name] = struct{}{}
		}
	}
	for _, hc := range c.Hosts {
		for a := range hc.Agents {
			if name := strings.TrimSpace(a); name != "" {
				seen[name] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// HostAgentsMap returns a map from each configured host name to the sorted list of
// agent names explicitly configured under hosts.<host>.agents.
func (c *Config) HostAgentsMap() map[string][]string {
	if c == nil || len(c.Hosts) == 0 {
		return nil
	}
	out := make(map[string][]string, len(c.Hosts))
	for h, hc := range c.Hosts {
		hName := strings.TrimSpace(h)
		if hName == "" {
			continue
		}
		agents := make([]string, 0, len(hc.Agents))
		for a := range hc.Agents {
			if aName := strings.TrimSpace(a); aName != "" {
				agents = append(agents, aName)
			}
		}
		sort.Strings(agents)
		out[hName] = agents
	}
	return out
}

// NotifierConfig holds delivery and report notification settings.
type NotifierConfig struct {
	WebhookURL     string `yaml:"webhook_url"`
	WebhookTimeout string `yaml:"webhook_timeout"`
	WebhookRetries *int   `yaml:"webhook_retries"`
}

// EffectiveWebhookURL returns the trimmed webhook URL, or empty when disabled.
func (n NotifierConfig) EffectiveWebhookURL() string {
	return strings.TrimSpace(n.WebhookURL)
}

// EffectiveWebhookTimeout returns the configured per-attempt webhook timeout or DefaultWebhookTimeout (5s).
func (n NotifierConfig) EffectiveWebhookTimeout() time.Duration {
	return parseDurationOrDefault(n.WebhookTimeout, DefaultWebhookTimeout)
}

// EffectiveWebhookRetries returns the configured webhook retry count after the initial attempt,
// defaulting to DefaultWebhookRetries (2) when unset or negative.
func (n NotifierConfig) EffectiveWebhookRetries() int {
	if n.WebhookRetries == nil || *n.WebhookRetries < 0 {
		return DefaultWebhookRetries
	}
	return *n.WebhookRetries
}

// EvaluatorConfig holds acceptance criteria evaluator settings.
type EvaluatorConfig struct {
	Mode      string `yaml:"mode"`
	APIKeyEnv string `yaml:"api_key_env"`
	// APIKey is the Gemini API key itself (optional). When set it takes precedence over the
	// APIKeyEnv environment variable. It is a secret: never log it or return it (docs/18).
	APIKey            string   `yaml:"api_key"`
	DecisionThreshold *float64 `yaml:"decision_threshold"`
	MaxEvalRetries    *int     `yaml:"max_eval_retries"`
}

// EffectiveMode returns the configured evaluator mode, defaulting to "typed+decision".
func (e EvaluatorConfig) EffectiveMode() string {
	v := strings.TrimSpace(e.Mode)
	if v == "" {
		return DefaultEvaluatorMode
	}
	return v
}

// EffectiveAPIKeyEnv returns the configured environment variable name for the API key,
// defaulting to "GEMINI_API_KEY".
func (e EvaluatorConfig) EffectiveAPIKeyEnv() string {
	v := strings.TrimSpace(e.APIKeyEnv)
	if v == "" {
		return DefaultEvaluatorAPIKeyEnv
	}
	return v
}

// ResolveAPIKey returns the Decision 1 API key: api_key when set, otherwise the value of
// the environment variable named by EffectiveAPIKeyEnv. It returns "" when neither is set.
// A nil getenv means os.Getenv. The result is a secret.
func (e EvaluatorConfig) ResolveAPIKey(getenv func(string) string) string {
	if v := strings.TrimSpace(e.APIKey); v != "" {
		return v
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	return strings.TrimSpace(getenv(e.EffectiveAPIKeyEnv()))
}

// ReviewGateConfig holds the review verdict gate settings (docs/18). The gate uses the
// Decision 1 client and API key configured under evaluator.
type ReviewGateConfig struct {
	// Enabled turns on POST /decision/review-verdict. Default false.
	Enabled bool `yaml:"enabled"`
}

// EffectiveDecisionThreshold returns the configured Decision 1 noul probability threshold,
// defaulting to 0.5.
func (e EvaluatorConfig) EffectiveDecisionThreshold() float64 {
	if e.DecisionThreshold == nil {
		return DefaultEvaluatorDecisionThreshold
	}
	return *e.DecisionThreshold
}

// EffectiveMaxEvalRetries returns the configured consecutive evaluation error limit,
// defaulting to 3.
func (e EvaluatorConfig) EffectiveMaxEvalRetries() int {
	if e.MaxEvalRetries == nil || *e.MaxEvalRetries <= 0 {
		return DefaultEvaluatorMaxEvalRetries
	}
	return *e.MaxEvalRetries
}

// Selector modes (docs/10, docs/19).
const (
	// SelectorModeOff keeps the legacy behavior: no automatic selection.
	SelectorModeOff = "off"
	// SelectorModeRecord computes and records a selection but executes with the documented defaults (S1).
	SelectorModeRecord = "record"
	// SelectorModeApply executes jobs with the selection for unspecified fields (S2).
	SelectorModeApply = "apply"
)

// SelectorConfig holds the Selector settings (docs/19).
type SelectorConfig struct {
	Mode string `yaml:"mode"`
}

// EffectiveMode returns the configured selector mode, defaulting to "off".
func (s SelectorConfig) EffectiveMode() string {
	v := strings.TrimSpace(s.Mode)
	if v == "" {
		return SelectorModeOff
	}
	return v
}

// QuotaConfig holds Quota Gate and usage snapshot settings.
type QuotaConfig struct {
	Pace              PaceConfig     `yaml:"pace"`
	Cooldown          CooldownConfig `yaml:"cooldown"`
	Requeue           RequeueConfig  `yaml:"requeue"`
	UsageFile         string         `yaml:"usage_file"`
	UsageFormat       string         `yaml:"usage_format"`
	StaleAfter        string         `yaml:"stale_after"`
	GateMode          string         `yaml:"gate_mode"`
	GateCheckInterval string         `yaml:"gate_check_interval"`
	// ProjectBudget enables the per-project weekly caps (docs/29).
	ProjectBudget ProjectBudgetConfig `yaml:"project_budget"`
	History       HistoryConfig       `yaml:"history"`
}

// HistoryConfig controls the input history kept for replay (docs/29).
type HistoryConfig struct {
	// Enabled defaults to true.
	Enabled   *bool  `yaml:"enabled"`
	Retention string `yaml:"retention"`
}

// IsEnabled reports whether the history is recorded.
func (h HistoryConfig) IsEnabled() bool { return h.Enabled == nil || *h.Enabled }

// EffectiveRetention returns the configured retention or DefaultQuotaHistoryRetention (90 days).
func (h HistoryConfig) EffectiveRetention() time.Duration {
	return parseDurationOrDefault(h.Retention, DefaultQuotaHistoryRetention)
}

// EffectiveUsageFormat returns the configured usage snapshot format, defaulting to "legacy".
func (q QuotaConfig) EffectiveUsageFormat() string {
	v := strings.TrimSpace(q.UsageFormat)
	if v == "" {
		return UsageFormatLegacy
	}
	return v
}

// EffectiveStaleAfter returns the configured staleness threshold or DefaultQuotaStaleAfter (45m).
func (q QuotaConfig) EffectiveStaleAfter() time.Duration {
	return parseDurationOrDefault(q.StaleAfter, DefaultQuotaStaleAfter)
}

// EffectiveGateCheckInterval returns the configured periodic Gate check interval or DefaultQuotaGateCheckInterval (1m).
func (q QuotaConfig) EffectiveGateCheckInterval() time.Duration {
	return parseDurationOrDefault(q.GateCheckInterval, DefaultQuotaGateCheckInterval)
}

// EffectiveGateMode returns the configured gate mode, defaulting to "off".
func (q QuotaConfig) EffectiveGateMode() string {
	v := strings.TrimSpace(q.GateMode)
	if v == "" {
		return GateModeOff
	}
	return v
}

// RuntimeConfig holds settings for resident runtime components (Dispatcher,
// Launcher, Shepherd, Reconciler).
type RuntimeConfig struct {
	// Adapter selects the host/agent adapter ("mock" or "ssh").
	Adapter             string `yaml:"adapter"`
	DispatchInterval    string `yaml:"dispatch_interval"`
	ShepherdInterval    string `yaml:"shepherd_interval"`
	ReconcileInterval   string `yaml:"reconcile_interval"`
	StaleClaimedAfter   string `yaml:"stale_claimed_after"`
	AgentsCheckInterval string `yaml:"agents_check_interval"`
	ModelsCheckInterval string `yaml:"models_check_interval"`
	SignalMaxBytes      int64  `yaml:"signal_max_bytes"`
	DeliveriesDir       string `yaml:"deliveries_dir"`
}

// EffectiveAdapter returns the configured adapter name, defaulting to "mock".
func (r RuntimeConfig) EffectiveAdapter() string {
	v := strings.TrimSpace(r.Adapter)
	if v == "" {
		return DefaultRuntimeAdapter
	}
	return v
}

// EffectiveDispatchInterval returns the Dispatcher poll interval or DefaultDispatchInterval.
func (r RuntimeConfig) EffectiveDispatchInterval() time.Duration {
	return parseDurationOrDefault(r.DispatchInterval, DefaultDispatchInterval)
}

// EffectiveShepherdInterval returns the Shepherd poll interval or DefaultShepherdInterval.
func (r RuntimeConfig) EffectiveShepherdInterval() time.Duration {
	return parseDurationOrDefault(r.ShepherdInterval, DefaultShepherdInterval)
}

// EffectiveReconcileInterval returns the Reconciler poll interval or DefaultReconcileInterval.
func (r RuntimeConfig) EffectiveReconcileInterval() time.Duration {
	return parseDurationOrDefault(r.ReconcileInterval, DefaultReconcileInterval)
}

// EffectiveStaleClaimedAfter returns the Reconciler stale claimed threshold or DefaultStaleClaimedAfter.
func (r RuntimeConfig) EffectiveStaleClaimedAfter() time.Duration {
	return parseDurationOrDefault(r.StaleClaimedAfter, DefaultStaleClaimedAfter)
}

// EffectiveSignalMaxBytes returns the signal.jsonl rotation threshold or DefaultSignalMaxBytes.
func (r RuntimeConfig) EffectiveSignalMaxBytes() int64 {
	if r.SignalMaxBytes <= 0 {
		return DefaultSignalMaxBytes
	}
	return r.SignalMaxBytes
}

// EffectiveDeliveriesDir returns the directory for file-based delivery outputs,
// resolved relative to stateDir when DeliveriesDir is empty or relative.
func (r RuntimeConfig) EffectiveDeliveriesDir(stateDir string) string {
	dir := strings.TrimSpace(r.DeliveriesDir)
	sd := strings.TrimSpace(stateDir)
	if dir == "" {
		if sd == "" {
			return "deliveries"
		}
		return filepath.Join(sd, "deliveries")
	}
	if filepath.IsAbs(dir) || sd == "" {
		return dir
	}
	return filepath.Join(sd, dir)
}

func parseDurationOrDefault(raw string, def time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

func parseNonNegativeDurationOrDefault(raw string, def time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	if raw == "0" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return def
	}
	return d
}

// StringList unmarshals either a YAML sequence of strings or a single whitespace-delimited string.
type StringList []string

// UnmarshalYAML decodes a scalar string (split by whitespace) or a sequence of strings.
func (s *StringList) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		if value.Tag == "!!null" {
			*s = nil
			return nil
		}
		var str string
		if err := value.Decode(&str); err != nil {
			return err
		}
		*s = strings.Fields(str)
		return nil
	}
	var list []string
	if err := value.Decode(&list); err != nil {
		return err
	}
	*s = list
	return nil
}

// APITokenConfig defines a named bearer token with an explicit set of scopes.
type APITokenConfig struct {
	Name   string   `yaml:"name"`
	Token  string   `yaml:"token"`
	Scopes []string `yaml:"scopes"`
}

// APIConfig holds HTTP API server settings.
type APIConfig struct {
	Listen      string           `yaml:"listen"`
	Token       string           `yaml:"token"`
	Tokens      []APITokenConfig `yaml:"tokens"`
	RequireAuth bool             `yaml:"require_auth"`
	// MCPHTTP enables the Streamable HTTP MCP endpoint at /mcp (docs/13). Default false.
	MCPHTTP bool `yaml:"mcp_http"`
	// MCPAllowedOriginHosts lists host names (no scheme or port), in addition to loopback,
	// whose Origin header /mcp accepts, e.g. the server's tailnet host name.
	MCPAllowedOriginHosts []string `yaml:"mcp_allowed_origin_hosts"`
	// JobEvents enables the job status SSE endpoint at GET /events (docs/14). Default false.
	JobEvents bool `yaml:"job_events"`
	// WebPush enables Web Push on job completion and the /push endpoints (docs/16). Default false.
	WebPush bool `yaml:"web_push"`
	// WebPushSubject is the contact given to push services in the VAPID token: an https: or
	// mailto: URL. Empty means DefaultWebPushSubject.
	WebPushSubject string `yaml:"web_push_subject"`
}

// EffectiveWebPushSubject returns the configured VAPID subject or DefaultWebPushSubject.
func (a APIConfig) EffectiveWebPushSubject() string {
	if v := strings.TrimSpace(a.WebPushSubject); v != "" {
		return v
	}
	return DefaultWebPushSubject
}

func validWebPushSubject(raw string) bool {
	if strings.ContainsAny(raw, " \t\r\n<>") {
		return false
	}
	if address, ok := strings.CutPrefix(raw, "mailto:"); ok {
		local, domain, found := strings.Cut(address, "@")
		return found && local != "" && domain != ""
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != ""
}

// HasAuthTokens reports whether any legacy or named API token is configured.
func (a APIConfig) HasAuthTokens() bool {
	return strings.TrimSpace(a.Token) != "" || len(a.Tokens) > 0
}

// ListenAddr returns the configured listen address or DefaultAPIListen if empty.
func (a APIConfig) ListenAddr() string {
	if strings.TrimSpace(a.Listen) == "" {
		return DefaultAPIListen
	}
	return strings.TrimSpace(a.Listen)
}

// LimitsConfig holds concurrency and retry limits.
type LimitsConfig struct {
	MaxClaimed  int `yaml:"max_claimed"`
	AttemptsCap int `yaml:"attempts_cap"`
}

// EffectiveMaxClaimed returns the configured max_claimed limit or DefaultMaxClaimed (3) when unset.
func (l LimitsConfig) EffectiveMaxClaimed() int {
	if l.MaxClaimed <= 0 {
		return DefaultMaxClaimed
	}
	return l.MaxClaimed
}

// EffectiveAttemptsCap returns the configured attempts_cap limit or DefaultAttemptsCap (3) when unset.
func (l LimitsConfig) EffectiveAttemptsCap() int {
	if l.AttemptsCap <= 0 {
		return DefaultAttemptsCap
	}
	return l.AttemptsCap
}

// UnmarshalYAML preserves default values for omitted fields while allowing explicit zero/negative values
// to be caught by Validate().
func (l *LimitsConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
		return nil
	}
	type rawLimits struct {
		MaxClaimed  *int `yaml:"max_claimed"`
		AttemptsCap *int `yaml:"attempts_cap"`
	}
	var raw rawLimits
	if err := value.Decode(&raw); err != nil {
		return err
	}
	if raw.MaxClaimed != nil {
		l.MaxClaimed = *raw.MaxClaimed
	}
	if raw.AttemptsCap != nil {
		l.AttemptsCap = *raw.AttemptsCap
	}
	return nil
}

// HostConfig defines a worker host and optional per-host agent overrides.
type HostConfig struct {
	// MaxClaimed bounds claimed attempts on this host, including isolated attempts.
	// With enforce and stable limits, physical concurrency can reach the global
	// limits.max_claimed plus the sum of max_claimed for isolated hosts. Claims
	// already above a lowered limit are retained until they finish.
	MaxClaimed            int                          `yaml:"max_claimed"`
	Transport             string                       `yaml:"transport"`
	SSH                   string                       `yaml:"ssh"`
	OS                    string                       `yaml:"os"`
	ProxyCommand          *string                      `yaml:"proxy_command"`
	KeyFile               string                       `yaml:"key_file"`
	KnownHostsFile        string                       `yaml:"known_hosts_file"`
	StrictHostKeyChecking string                       `yaml:"strict_host_key_checking"`
	WorkdirRoot           string                       `yaml:"workdir_root"`
	OwnerFixup            bool                         `yaml:"owner_fixup"`
	OwnerFixupUser        string                       `yaml:"owner_fixup_user"`
	DenyPaths             []string                     `yaml:"deny_paths"`
	Agents                map[string]HostAgentOverride `yaml:"agents"`
}

// HostAgentOverride overrides agent execution settings on a specific host.
type HostAgentOverride struct {
	Command      string            `yaml:"command"`
	Env          map[string]string `yaml:"env"`
	VersionArgs  StringList        `yaml:"version_args"`
	Pin          string            `yaml:"pin"`
	ManualUpdate bool              `yaml:"manual_update"`
}

// ModelConfig defines a static model catalog entry under agents.<name>.models in fleet.yaml.
// Each YAML item may be either a plain model ID string or a mapping with id and display_name.
type ModelConfig struct {
	ID          string `yaml:"id" json:"id"`
	DisplayName string `yaml:"display_name,omitempty" json:"display_name,omitempty"`
}

// UnmarshalYAML decodes either a scalar model ID string or a mapping {id, display_name}.
func (m *ModelConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		if value.Tag == "!!null" {
			*m = ModelConfig{}
			return nil
		}
		var id string
		if err := value.Decode(&id); err != nil {
			return err
		}
		m.ID = strings.TrimSpace(id)
		m.DisplayName = ""
		return nil
	}
	type rawModel struct {
		ID          string `yaml:"id"`
		DisplayName string `yaml:"display_name"`
		Name        string `yaml:"name"`
	}
	var raw rawModel
	if err := value.Decode(&raw); err != nil {
		return err
	}
	m.ID = strings.TrimSpace(raw.ID)
	m.DisplayName = strings.TrimSpace(raw.DisplayName)
	if m.DisplayName == "" {
		m.DisplayName = strings.TrimSpace(raw.Name)
	}
	return nil
}

// AgentConfig defines an agent driver configuration.
type AgentConfig struct {
	RateLimitPatterns  []string `yaml:"rate_limit_patterns"`
	RateLimitExitCodes []int    `yaml:"rate_limit_exit_codes"`
	Preflight          string   `yaml:"preflight"`
	Launch             string   `yaml:"launch"`
	Resume             string   `yaml:"resume"`
	ResumeRejectPrefix string   `yaml:"resume_reject_prefix"`
	// ResumeRejectScanLines is how many trailing non-empty log lines are checked for
	// resume_reject_prefix (1-5; 0 = driver default).
	ResumeRejectScanLines int           `yaml:"resume_reject_scan_lines"`
	SessionLogGlob        string        `yaml:"session_log_glob"`
	SandboxFlag           string        `yaml:"sandbox_flag"`
	PromptStyle           string        `yaml:"prompt_style"`
	VersionArgs           StringList    `yaml:"version_args"`
	ManualUpdate          bool          `yaml:"manual_update"`
	Models                []ModelConfig `yaml:"models"`
}

// ValidSessionLogGlob reports whether g can be expanded unquoted by run.sh.
func ValidSessionLogGlob(g string) bool {
	return sessionLogGlobRe.MatchString(g)
}

var sessionLogGlobRe = regexp.MustCompile(`^[A-Za-z0-9/._*?~-]+$`)

// PoolConfig defines a quota pool.
type PoolConfig struct {
	WeeklyHours             float64        `yaml:"weekly_hours"`
	ReservePercent          float64        `yaml:"reserve_percent"`
	Schedule                *PoolSchedule  `yaml:"schedule,omitempty"`
	Cooldown                CooldownConfig `yaml:"cooldown"`
	Requeue                 RequeueConfig  `yaml:"requeue"`
	Provider                string         `yaml:"provider"`
	Unmeasured              bool           `yaml:"unmeasured"`
	ShortWindow             *bool          `yaml:"short_window"`
	ShortWeeklyRatioPercent *float64       `yaml:"short_weekly_ratio_percent,omitempty"`
	UsagePlugin             string         `yaml:"usage_plugin,omitempty"`
	AppliesTo               []PoolTarget   `yaml:"applies_to"`
}

// EffectiveShortWindow reports whether this pool enforces a short rolling window check (defaults to true).
func (p PoolConfig) EffectiveShortWindow() bool {
	if p.ShortWindow == nil {
		return true
	}
	return *p.ShortWindow
}

// HasMeasuredPools reports whether at least one configured pool is measured (unmeasured: false).
func (c *Config) HasMeasuredPools() bool {
	if c == nil {
		return false
	}
	for _, p := range c.Pools {
		if !p.Unmeasured {
			return true
		}
	}
	return false
}

// UnmappedAgents returns the sorted list of configured agents that are not referenced by any
// pool's applies_to rules.
func (c *Config) UnmappedAgents() []string {
	if c == nil {
		return nil
	}
	all := c.AllAgents()
	if len(all) == 0 {
		return nil
	}
	mapped := make(map[string]struct{})
	for _, p := range c.Pools {
		for _, target := range p.AppliesTo {
			if a := strings.ToLower(strings.TrimSpace(target.Agent)); a != "" {
				mapped[a] = struct{}{}
			}
		}
	}
	var unmapped []string
	for _, a := range all {
		if _, ok := mapped[strings.ToLower(a)]; !ok {
			unmapped = append(unmapped, a)
		}
	}
	return unmapped
}

// PoolTarget maps an agent and model family to a quota pool.
type PoolTarget struct {
	Agent       string `yaml:"agent"`
	ModelFamily string `yaml:"model_family"`
}

// Load reads, parses, and validates a fleet.yaml file from path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config %q: %w", path, err)
	}
	return cfg, nil
}

// Parse unmarshals YAML bytes into Config. Unknown keys are ignored leniently.
// Omitted limits fields default to DefaultMaxClaimed and DefaultAttemptsCap.
func Parse(data []byte) (*Config, error) {
	cfg := Config{
		Limits: LimitsConfig{
			MaxClaimed:  DefaultMaxClaimed,
			AttemptsCap: DefaultAttemptsCap,
		},
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks required configuration fields and basic invariants.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is nil")
	}

	var errs []error
	if err := c.validateScheduling(); err != nil {
		errs = append(errs, err)
	}
	switch c.HostGate.EffectiveMode() {
	case "report-only", "enforce":
	default:
		errs = append(errs, errors.New("host_gate.mode must be report-only or enforce"))
	}
	for name, host := range c.Hosts {
		if host.MaxClaimed < 0 {
			errs = append(errs, fmt.Errorf("hosts.%s.max_claimed must be >= 0", name))
		} else if host.MaxClaimed == 0 && c.HostGate.EffectiveMode() == "enforce" && host.HostGateProbes() {
			errs = append(errs, fmt.Errorf("hosts.%s.max_claimed must be > 0 for probed hosts in host_gate.mode enforce", name))
		}
	}

	if err := c.Worktrees.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := c.Artifacts.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := c.RoughTasks.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateCooldown(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateChainPublish(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateIntegration(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateReviewOutcomes(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateStateChecks(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateSecretScan(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateRequeue(); err != nil {
		errs = append(errs, err)
	}

	if strings.TrimSpace(c.InstanceID) == "" {
		errs = append(errs, errors.New("instance_id must not be empty"))
	}
	if c.Limits.MaxClaimed <= 0 {
		errs = append(errs, fmt.Errorf("limits.max_claimed must be > 0 (got %d)", c.Limits.MaxClaimed))
	}
	if c.Limits.AttemptsCap <= 0 {
		errs = append(errs, fmt.Errorf("limits.attempts_cap must be > 0 (got %d)", c.Limits.AttemptsCap))
	}

	for name, h := range c.Hosts {
		if h.Transport != "" && h.Transport != "ssh" && h.Transport != "local" {
			errs = append(errs, fmt.Errorf("hosts.%s.transport must be \"ssh\" or \"local\" (got %q)", name, h.Transport))
		}
		if h.OS != "" && h.OS != "linux" && h.OS != "windows" {
			errs = append(errs, fmt.Errorf("hosts.%s.os must be \"linux\" or \"windows\" (got %q)", name, h.OS))
		}
		if sk := strings.TrimSpace(h.StrictHostKeyChecking); sk != "" && sk != "yes" && sk != "accept-new" && sk != "no" {
			errs = append(errs, fmt.Errorf("hosts.%s.strict_host_key_checking must be \"yes\", \"accept-new\", or \"no\" (got %q)", name, h.StrictHostKeyChecking))
		}
		if owner := strings.TrimSpace(h.OwnerFixupUser); owner != "" {
			if h.OS != "" && h.OS != "windows" {
				errs = append(errs, fmt.Errorf("hosts.%s.owner_fixup_user is only supported on windows hosts (os=%q)", name, h.OS))
			}
			if strings.ContainsAny(owner, "\r\n\"'`$;|&<>") {
				errs = append(errs, fmt.Errorf("hosts.%s.owner_fixup_user contains disallowed characters (got %q)", name, h.OwnerFixupUser))
			}
		}
	}

	for name, a := range c.Agents {
		if ps := strings.TrimSpace(a.PromptStyle); ps != "" && ps != PromptStyleStdin && ps != PromptStyleArgument {
			errs = append(errs, fmt.Errorf("agents.%s.prompt_style must be %q or %q (got %q)", name, PromptStyleStdin, PromptStyleArgument, a.PromptStyle))
		}
		if a.ResumeRejectScanLines != 0 && (a.ResumeRejectScanLines < 1 || a.ResumeRejectScanLines > 5) {
			errs = append(errs, fmt.Errorf("agents.%s.resume_reject_scan_lines must be between 1 and 5 (got %d)", name, a.ResumeRejectScanLines))
		}
		if g := strings.TrimSpace(a.SessionLogGlob); g != "" && !ValidSessionLogGlob(g) {
			errs = append(errs, fmt.Errorf("agents.%s.session_log_glob may contain only ASCII letters, digits and /._-*?~ (got %q)", name, g))
		}
	}

	if adapter := strings.TrimSpace(c.Runtime.Adapter); adapter != "" && adapter != DefaultRuntimeAdapter && adapter != RuntimeAdapterSSH {
		errs = append(errs, fmt.Errorf("runtime.adapter %q is not supported (allowed: %q, %q)", adapter, DefaultRuntimeAdapter, RuntimeAdapterSSH))
	}
	if err := validatePositiveDuration("runtime.dispatch_interval", c.Runtime.DispatchInterval); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("runtime.shepherd_interval", c.Runtime.ShepherdInterval); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("runtime.reconcile_interval", c.Runtime.ReconcileInterval); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("runtime.stale_claimed_after", c.Runtime.StaleClaimedAfter); err != nil {
		errs = append(errs, err)
	}
	if err := validateNonNegativeDuration("runtime.agents_check_interval", c.Runtime.AgentsCheckInterval); err != nil {
		errs = append(errs, err)
	}
	if err := validateNonNegativeDuration("agents_check_interval", c.AgentsCheckInterval); err != nil {
		errs = append(errs, err)
	}
	if err := validateNonNegativeDuration("runtime.models_check_interval", c.Runtime.ModelsCheckInterval); err != nil {
		errs = append(errs, err)
	}
	if err := validateNonNegativeDuration("models_check_interval", c.ModelsCheckInterval); err != nil {
		errs = append(errs, err)
	}
	if c.Runtime.SignalMaxBytes < 0 {
		errs = append(errs, fmt.Errorf("runtime.signal_max_bytes must be >= 0 (got %d)", c.Runtime.SignalMaxBytes))
	}

	if err := c.Chains.ModelSelection.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("chains.sweep_interval", c.Chains.SweepInterval); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("chains.stall_after", c.Chains.StallAfter); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("chains.fix_head_settle", c.Chains.FixHeadSettle); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("chains.fix_head_timeout", c.Chains.FixHeadTimeout); err != nil {
		errs = append(errs, err)
	}
	if settle, timeout := c.Chains.EffectiveFixHeadSettle(), c.Chains.EffectiveFixHeadTimeout(); settle >= timeout {
		errs = append(errs, fmt.Errorf("chains.fix_head_settle (%s) must be shorter than chains.fix_head_timeout (%s)", settle, timeout))
	}
	if c.Chains.MaxRoundsCap < 0 || c.Chains.MaxRoundsCap > MaxChainMaxRoundsCap {
		errs = append(errs, fmt.Errorf("chains.max_rounds_cap must be between 1 and %d (got %d)", MaxChainMaxRoundsCap, c.Chains.MaxRoundsCap))
	}

	if err := validatePositiveDuration("quota.stale_after", c.Quota.StaleAfter); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("quota.gate_check_interval", c.Quota.GateCheckInterval); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("quota.history.retention", c.Quota.History.Retention); err != nil {
		errs = append(errs, err)
	}
	if mode := strings.TrimSpace(c.Quota.GateMode); mode != "" && mode != GateModeOff && mode != GateModeDryRun && mode != GateModeEnforce {
		errs = append(errs, fmt.Errorf("quota.gate_mode %q is not supported (allowed: %q, %q, %q)", mode, GateModeOff, GateModeDryRun, GateModeEnforce))
	}
	errs = append(errs, c.validateProjects()...)
	if format := strings.TrimSpace(c.Quota.UsageFormat); format != "" && format != UsageFormatLegacy && format != UsageFormatV1 {
		errs = append(errs, fmt.Errorf("quota.usage_format %q is not supported (allowed: %q, %q)", format, UsageFormatLegacy, UsageFormatV1))
	}
	if c.Quota.EffectiveUsageFormat() == UsageFormatV1 {
		gateMode := c.Quota.EffectiveGateMode()
		if (gateMode == GateModeDryRun || gateMode == GateModeEnforce) && c.HasMeasuredPools() && strings.TrimSpace(c.Quota.UsageFile) == "" {
			errs = append(errs, fmt.Errorf("quota.usage_file must not be empty when quota.usage_format is %q and quota.gate_mode is %q with measured pools", UsageFormatV1, gateMode))
		}
	}

	if mode := strings.TrimSpace(c.Quota.Pace.Mode); mode != "" && mode != "off" && mode != "shadow" {
		errs = append(errs, fmt.Errorf("quota.pace.mode %q is not supported (allowed: off, shadow)", mode))
	}
	if v := c.Quota.Pace.EffectiveUrgentPace(); math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		errs = append(errs, fmt.Errorf("quota.pace.urgent_pace must be finite and non-negative (got %v)", v))
	}
	if v := c.Quota.Pace.EffectiveTie(); math.IsNaN(v) || v < 0 || v > 1 {
		errs = append(errs, fmt.Errorf("quota.pace.tie must be between 0 and 1 (got %v)", v))
	}
	for name, pool := range c.Pools {
		if v := pool.EffectiveWeeklyHours(); math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			errs = append(errs, fmt.Errorf("pools.%s.weekly_hours must be finite and positive (got %v)", name, v))
		}
		if v := pool.ShortWeeklyRatioPercent; v != nil && (math.IsNaN(*v) || *v <= 0 || *v > 100) {
			errs = append(errs, fmt.Errorf("pools.%s.short_weekly_ratio_percent must be a number in (0, 100] (got %v)", name, *v))
		}
		if v := pool.ReservePercent; math.IsNaN(v) || v < 0 || v > 100 {
			errs = append(errs, fmt.Errorf("pools.%s.reserve_percent must be between 0 and 100 (got %v)", name, v))
		}
		if pool.Schedule != nil {
			errs = append(errs, pool.Schedule.validate("pools."+name+".schedule")...)
		}
		if strings.ContainsAny(pool.UsagePlugin, "\x00\r\n") {
			errs = append(errs, fmt.Errorf("pools.%s.usage_plugin must not contain NUL or newline characters", name))
		}
	}

	if mode := strings.TrimSpace(c.Selector.Mode); mode != "" && mode != SelectorModeOff && mode != SelectorModeRecord && mode != SelectorModeApply {
		errs = append(errs, fmt.Errorf("selector.mode %q is not supported (allowed: %q, %q, %q)", mode, SelectorModeOff, SelectorModeRecord, SelectorModeApply))
	}

	if mode := strings.TrimSpace(c.Evaluator.Mode); mode != "" && mode != EvaluatorModeTypedOnly && mode != EvaluatorModeTypedDecision && mode != EvaluatorModeAlwaysPass {
		errs = append(errs, fmt.Errorf("evaluator.mode %q is not supported (allowed: %q, %q, %q)", mode, EvaluatorModeTypedOnly, EvaluatorModeTypedDecision, EvaluatorModeAlwaysPass))
	}
	if c.Evaluator.DecisionThreshold != nil {
		th := *c.Evaluator.DecisionThreshold
		if math.IsNaN(th) || math.IsInf(th, 0) || th < 0 || th > 1 {
			errs = append(errs, fmt.Errorf("evaluator.decision_threshold must be between 0 and 1 (got %v)", th))
		}
	}
	if c.Evaluator.MaxEvalRetries != nil && *c.Evaluator.MaxEvalRetries <= 0 {
		errs = append(errs, fmt.Errorf("evaluator.max_eval_retries must be > 0 (got %d)", *c.Evaluator.MaxEvalRetries))
	}

	if rawURL := strings.TrimSpace(c.Notifier.WebhookURL); rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			errs = append(errs, fmt.Errorf("notifier.webhook_url must be a valid http or https URL (got %q)", c.Notifier.WebhookURL))
		}
	}
	if err := validatePositiveDuration("notifier.webhook_timeout", c.Notifier.WebhookTimeout); err != nil {
		errs = append(errs, err)
	}
	if c.Notifier.WebhookRetries != nil && *c.Notifier.WebhookRetries < 0 {
		errs = append(errs, fmt.Errorf("notifier.webhook_retries must be >= 0 (got %d)", *c.Notifier.WebhookRetries))
	}

	for i, host := range c.API.MCPAllowedOriginHosts {
		// A colon is only valid inside an IPv6 literal; anything URL-like would never match.
		if host == "" || strings.ContainsAny(host, "/@*?#[] \t") ||
			(strings.Contains(host, ":") && net.ParseIP(host) == nil) {
			errs = append(errs, fmt.Errorf("api.mcp_allowed_origin_hosts[%d] %q must be a bare host name or IP address (no scheme, port or wildcard)", i, host))
		}
	}

	if v := strings.TrimSpace(c.API.WebPushSubject); v != "" && !validWebPushSubject(v) {
		errs = append(errs, fmt.Errorf("api.web_push_subject %q must be an https: URL or a mailto: address", c.API.WebPushSubject))
	}

	if len(c.API.Tokens) > 0 {
		seenNames := make(map[string]int, len(c.API.Tokens))
		seenTokens := make(map[string]int, len(c.API.Tokens))
		hasLegacy := strings.TrimSpace(c.API.Token) != ""
		for i, tok := range c.API.Tokens {
			name := strings.TrimSpace(tok.Name)
			if name == "" {
				errs = append(errs, fmt.Errorf("api.tokens[%d].name must not be empty", i))
			} else {
				if hasLegacy && name == LegacyTokenName {
					errs = append(errs, fmt.Errorf("api.tokens[%d].name %q conflicts with legacy api.token", i, name))
				}
				if prevIdx, dup := seenNames[name]; dup {
					errs = append(errs, fmt.Errorf("api.tokens[%d].name %q is duplicated (already defined at api.tokens[%d])", i, name, prevIdx))
				} else {
					seenNames[name] = i
				}
			}
			if strings.TrimSpace(tok.Token) == "" {
				errs = append(errs, fmt.Errorf("api.tokens[%d].token must not be empty", i))
			} else {
				if hasLegacy && tok.Token == c.API.Token {
					errs = append(errs, fmt.Errorf("api.tokens[%d].token conflicts with legacy api.token", i))
				}
				if prevIdx, dup := seenTokens[tok.Token]; dup {
					errs = append(errs, fmt.Errorf("api.tokens[%d].token is duplicated (already defined at api.tokens[%d])", i, prevIdx))
				} else {
					seenTokens[tok.Token] = i
				}
			}
			for j, sc := range tok.Scopes {
				if !ValidAPIScope(sc) {
					errs = append(errs, fmt.Errorf("api.tokens[%d].scopes[%d] %q is not a valid scope (allowed: %s)", i, j, sc, strings.Join(AllAPIScopes, ", ")))
				}
			}
		}
	}

	return errors.Join(errs...)
}

func validatePositiveDuration(field, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("%s is not a valid duration (%q): %w", field, raw, err)
	}
	if d <= 0 {
		return fmt.Errorf("%s must be > 0 (got %q)", field, raw)
	}
	return nil
}

func validateNonNegativeDuration(field, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" {
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("%s is not a valid duration (%q): %w", field, raw, err)
	}
	if d < 0 {
		return fmt.Errorf("%s must be >= 0 (got %q)", field, raw)
	}
	return nil
}

// DBPath returns the SQLite database file path derived from StateDir.
func (c *Config) DBPath() string {
	if c == nil || strings.TrimSpace(c.StateDir) == "" {
		return "fleet.db"
	}
	return filepath.Join(c.StateDir, "fleet.db")
}
