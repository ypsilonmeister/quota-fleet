package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	// DefaultUsagePluginTimeout caps a single start/end usage plugin execution.
	DefaultUsagePluginTimeout = 10 * time.Second

	maxUsagePluginStdoutBytes    = 64 * 1024
	maxUsagePluginStderrBytes    = 512
	maxUsagePluginAccountFPBytes = 128

	usageBoundaryStart = "start"
	usageBoundaryEnd   = "end"
)

func resolveStartUsagePool(cfg *config.Config, job *store.Job) (pool, pluginCmd string, ok bool) {
	if cfg == nil || job == nil {
		return "", "", false
	}
	pool = strings.TrimSpace(job.Pool)
	if pool == "" {
		pool = quota.ResolvePoolByAppliesTo(cfg.Pools, job.Agent, job.Model)
	}
	if pool == "" {
		return "", "", false
	}
	poolCfg, exists := cfg.Pools[pool]
	if !exists {
		return "", "", false
	}
	pluginCmd = strings.TrimSpace(poolCfg.UsagePlugin)
	if pluginCmd == "" {
		return "", "", false
	}
	return pool, pluginCmd, true
}

func resolveEndUsagePool(cfg *config.Config, current *store.Job) (pool, pluginCmd string, ok bool) {
	if cfg == nil || current == nil || current.UsageStart == nil {
		return "", "", false
	}
	pool = strings.TrimSpace(current.UsageStart.Pool)
	if pool == "" {
		return "", "", false
	}
	poolCfg, exists := cfg.Pools[pool]
	if !exists {
		return "", "", false
	}
	pluginCmd = strings.TrimSpace(poolCfg.UsagePlugin)
	if pluginCmd == "" {
		return "", "", false
	}
	return pool, pluginCmd, true
}

func buildUsagePluginCommand(job *store.Job, pool, boundary, pluginCmd string) string {
	return fmt.Sprintf(
		"export QF_POOL=%s QF_JOB_ID=%s QF_AGENT=%s QF_MODEL=%s QF_HOST=%s QF_BOUNDARY=%s; %s",
		adapter.ShellQuote(pool),
		adapter.ShellQuote(strconv.FormatInt(job.ID, 10)),
		adapter.ShellQuote(job.Agent),
		adapter.ShellQuote(job.Model),
		adapter.ShellQuote(job.Host),
		adapter.ShellQuote(boundary),
		pluginCmd,
	)
}

func runUsagePlugin(
	ctx context.Context,
	hostAccess adapter.HostFileAccessProvider,
	usageMu *sync.Mutex,
	nowFn func() time.Time,
	timeout time.Duration,
	job *store.Job,
	pool string,
	pluginCmd string,
	boundary string,
) (*store.UsageMeasurement, error) {
	if nowFn == nil {
		nowFn = time.Now
	}
	if timeout <= 0 {
		timeout = DefaultUsagePluginTimeout
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if hostAccess == nil {
		return &store.UsageMeasurement{
			Pool:       pool,
			Status:     "error",
			MeasuredAt: nowFn().UTC(),
			Error:      "host_unavailable",
		}, nil
	}

	// Resolve FileAccess before acquiring usageMu to keep lock ordering strictly one-way.
	fa, faErr := hostAccess.FileAccessForHost(job.Host)
	if faErr != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &store.UsageMeasurement{
			Pool:       pool,
			Status:     "error",
			MeasuredAt: nowFn().UTC(),
			Error:      "plugin_exec_error",
			Stderr:     formatUsagePluginStderr(faErr.Error()),
		}, nil
	}

	if usageMu != nil {
		usageMu.Lock()
		defer usageMu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	measuredAt := nowFn().UTC()
	cmd := buildUsagePluginCommand(job, pool, boundary, pluginCmd)
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, runErr := fa.RunCommand(probeCtx, cmd)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if probeCtx.Err() != nil {
		return &store.UsageMeasurement{
			Pool:       pool,
			Status:     "timeout",
			MeasuredAt: measuredAt,
			Error:      "plugin_timeout",
			Stderr:     formatUsagePluginStderr(usageErrDetail(res, runErr)),
		}, nil
	}
	if runErr != nil {
		return &store.UsageMeasurement{
			Pool:       pool,
			Status:     "error",
			MeasuredAt: measuredAt,
			Error:      "plugin_exec_error",
			Stderr:     formatUsagePluginStderr(usageErrDetail(res, runErr)),
		}, nil
	}
	if res.ExitCode == 126 || res.ExitCode == 127 {
		return &store.UsageMeasurement{
			Pool:       pool,
			Status:     "error",
			MeasuredAt: measuredAt,
			Error:      "plugin_exec_error",
			Stderr:     formatUsagePluginStderr(res.Stderr),
		}, nil
	}
	if res.ExitCode != 0 {
		return &store.UsageMeasurement{
			Pool:       pool,
			Status:     "error",
			MeasuredAt: measuredAt,
			Error:      "plugin_exit_nonzero",
			Stderr:     formatUsagePluginStderr(res.Stderr),
		}, nil
	}
	if len(res.Stdout) > maxUsagePluginStdoutBytes {
		return &store.UsageMeasurement{
			Pool:       pool,
			Status:     "error",
			MeasuredAt: measuredAt,
			Error:      "plugin_output_too_large",
			Stderr:     formatUsagePluginStderr(res.Stderr),
		}, nil
	}

	parsed, errCode := parseUsagePluginOutput(res.Stdout)
	if errCode != "" {
		return &store.UsageMeasurement{
			Pool:       pool,
			Status:     "error",
			MeasuredAt: measuredAt,
			Error:      errCode,
			Stderr:     formatUsagePluginStderr(res.Stderr),
		}, nil
	}
	parsed.Pool = pool
	parsed.Status = "ok"
	parsed.MeasuredAt = measuredAt
	return parsed, nil
}

func parseUsagePluginOutput(stdout string) (*store.UsageMeasurement, string) {
	trimmed := strings.TrimSpace(stdout)
	if !strings.HasPrefix(trimmed, "{") {
		return nil, "plugin_invalid_output"
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	var raw map[string]json.RawMessage
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return nil, "plugin_invalid_output"
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, "plugin_invalid_output"
	}

	var err error
	m := &store.UsageMeasurement{}
	if m.WeeklyRemainingPct, err = parseOptionalPct(raw["weekly_remaining_pct"]); err != nil {
		return nil, "plugin_invalid_field"
	}
	if m.ShortRemainingPct, err = parseOptionalPct(raw["short_remaining_pct"]); err != nil {
		return nil, "plugin_invalid_field"
	}
	if m.ResetAt, err = parseOptionalRFC3339(raw["reset_at"]); err != nil {
		return nil, "plugin_invalid_field"
	}
	if m.ShortResetAt, err = parseOptionalRFC3339(raw["short_reset_at"]); err != nil {
		return nil, "plugin_invalid_field"
	}
	if m.AccountFP, err = parseOptionalAccountFP(raw["account_fp"]); err != nil {
		return nil, "plugin_invalid_field"
	}
	if m.Granularity, err = parseOptionalGranularity(raw["granularity"]); err != nil {
		return nil, "plugin_invalid_field"
	}
	if m.WeeklyRemainingPct == nil && m.ShortRemainingPct == nil {
		return nil, "plugin_no_measurement"
	}
	return m, ""
}

func isNullOrAbsent(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	return strings.TrimSpace(string(raw)) == "null"
}

func parseOptionalPct(raw json.RawMessage) (*float64, error) {
	if isNullOrAbsent(raw) {
		return nil, nil
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
		return nil, errors.New("percentage out of range")
	}
	return &v, nil
}

func parseOptionalRFC3339(raw json.RawMessage) (*string, error) {
	if isNullOrAbsent(raw) {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil, err
	}
	norm := t.UTC().Format(time.RFC3339Nano)
	return &norm, nil
}

func parseOptionalAccountFP(raw json.RawMessage) (*string, error) {
	if isNullOrAbsent(raw) {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if s == "" {
		return nil, nil
	}
	if len(s) > maxUsagePluginAccountFPBytes {
		return nil, errors.New("account_fp too long")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return nil, errors.New("account_fp contains control character")
		}
	}
	return &s, nil
}

func parseOptionalGranularity(raw json.RawMessage) (string, error) {
	if isNullOrAbsent(raw) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	switch s {
	case "", "integer_percent", "fractional":
		return s, nil
	default:
		return "", errors.New("invalid granularity")
	}
}

func usageErrDetail(res adapter.ExecResult, runErr error) string {
	if strings.TrimSpace(res.Stderr) != "" {
		return res.Stderr
	}
	if strings.TrimSpace(res.Output) != "" {
		return res.Output
	}
	if runErr != nil {
		return runErr.Error()
	}
	return ""
}

func formatUsagePluginStderr(raw string) string {
	cleaned := strings.ReplaceAll(raw, "\x00", "")
	trimmed := strings.TrimSpace(cleaned)
	if trimmed == "" || len(trimmed) <= maxUsagePluginStderrBytes {
		return trimmed
	}
	// Preserve the tail within maxUsagePluginStderrBytes on a valid UTF-8 rune boundary.
	start := len(trimmed) - maxUsagePluginStderrBytes
	for start < len(trimmed) && !utf8.RuneStart(trimmed[start]) {
		start++
	}
	return strings.TrimSpace(trimmed[start:])
}
