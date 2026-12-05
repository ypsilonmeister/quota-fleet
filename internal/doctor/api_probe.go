package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/agentver"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	maxAPISingleResponseBytes = int64(16) << 20 // 16 MiB
	maxAPIErrorResponseBytes  = int64(64) << 10 // 64 KiB
)

type liveHostGateResult struct {
	Mode      string
	LastSweep int64
	Hosts     []store.HostGateState // Diagnostic stripped
}

type apiProbeResult struct {
	Attempted     bool
	Checks        []Check
	Meta          *api.MetaResponse // Free-text Reason / LastPattern stripped
	MetaCause     string
	HostGate      *liveHostGateResult
	HostGateCause string
	Agents        *agentver.Matrix // ErrorDetail / VersionRaw stripped
	AgentsCause   string
}

func runAPIProbe(ctx context.Context, cfg *config.Config, opts Options, getenv func(string) string) apiProbeResult {
	res := apiProbeResult{}
	if !opts.ProbeAPI {
		res.Checks = append(res.Checks, Check{
			ID:         "api.probe",
			Category:   "api",
			Status:     StatusSkip,
			ReasonCode: ReasonAPIProbeSkipped,
			Message:    "live API probe skipped in default read-only mode",
			Hint:       "Pass --probe-api to inspect a running quota-fleet serve instance",
		})
		return res
	}
	res.Attempted = true

	rawURL, targetDisplay := resolveAPIProbeURL(cfg, opts, getenv)
	parsedURL, valid := parseAndValidateAPIURL(rawURL)
	if !valid {
		res.Checks = append(res.Checks, Check{
			ID:         "api.probe",
			Category:   "api",
			Status:     StatusFail,
			ReasonCode: ReasonAPIProbeURLInvalid,
			Message:    "API probe URL is invalid",
			Hint:       "Provide a valid http:// or https:// base URL without userinfo, query, or fragment",
		})
		res.MetaCause = ReasonAPIProbeURLInvalid
		res.HostGateCause = ReasonAPIProbeURLInvalid
		res.AgentsCause = ReasonAPIProbeURLInvalid
		return res
	}

	targetOrigin := normalizedOrigin(parsedURL)
	cfgOrigin := configuredAPIOrigin(cfg)
	isHTTPS := strings.EqualFold(parsedURL.Scheme, "https")
	isLoopback := isLoopbackHost(parsedURL.Hostname())
	preferIPv6 := strings.Contains(cfgOrigin, "[::1]")

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	httpClient, plainHTTPVerified := buildAPIProbeHTTPClient(opts.HTTPClient, timeout, isHTTPS, preferIPv6)

	// Step 1: GET /ui/ (unauthenticated reachability check).
	uiStatus, uiCause := probeUIEndpoint(ctx, httpClient, parsedURL, isHTTPS, plainHTTPVerified, preferIPv6)
	switch uiCause {
	case "":
		res.Checks = append(res.Checks, Check{
			ID:         "api.ui",
			Category:   "api",
			Target:     targetOrigin,
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "API UI endpoint is reachable",
			Detail: map[string]any{
				"http_status": uiStatus,
				"origin":      targetOrigin,
			},
		})
	case ReasonAPIProbeRedirectRejected:
		res.Checks = append(res.Checks, Check{
			ID:         "api.ui",
			Category:   "api",
			Target:     targetOrigin,
			Status:     StatusFail,
			ReasonCode: ReasonAPIProbeRedirectRejected,
			Message:    "API probe rejected an HTTP redirect response",
			Hint:       "Point --url directly to the final quota-fleet serve origin without redirects",
			Detail: map[string]any{
				"http_status": uiStatus,
				"origin":      targetOrigin,
			},
		})
		res.MetaCause = ReasonAPIProbeRedirectRejected
		res.HostGateCause = ReasonAPIProbeRedirectRejected
		res.AgentsCause = ReasonAPIProbeRedirectRejected
		return res
	default:
		detail := map[string]any{"origin": targetOrigin}
		if uiStatus > 0 {
			detail["http_status"] = uiStatus
		}
		res.Checks = append(res.Checks, Check{
			ID:         "api.ui",
			Category:   "api",
			Target:     targetOrigin,
			Status:     StatusFail,
			ReasonCode: ReasonAPIProbeUnreachable,
			Message:    "API UI endpoint is unreachable",
			Hint:       "Verify quota-fleet serve is running and reachable at the configured listen address or --url",
			Detail:     detail,
		})
		res.MetaCause = ReasonAPIProbeUnreachable
		res.HostGateCause = ReasonAPIProbeUnreachable
		res.AgentsCause = ReasonAPIProbeUnreachable
		return res
	}

	// Step 2: Pre-gate for authenticated read-only endpoints (channel, transport, origin binding, token selection).
	token, tokenFromConfigRead, anonymous, preGateCheck, preGateCause := selectAPIProbeAuth(
		cfg, targetOrigin, cfgOrigin, isHTTPS, isLoopback, plainHTTPVerified, getenv, targetDisplay,
	)
	if preGateCheck != nil {
		res.Checks = append(res.Checks, *preGateCheck)
	}
	if preGateCause != "" {
		res.MetaCause = preGateCause
		res.HostGateCause = preGateCause
		res.AgentsCause = preGateCause
		return res
	}

	// Step 3: Sequential read-only endpoints: /meta/readonly -> /host-gate -> /agents.
	// Abort subsequent endpoints on 3xx / 401 / 403 / unreachable / timeout.
	// Continue subsequent independent endpoints on 404 / 5xx / invalid JSON.
	aborted := false
	abortCause := ""

	// 3a. GET /meta/readonly
	{
		var meta api.MetaResponse
		status, cause, fatal := probeJSONEndpoint(ctx, httpClient, parsedURL, "/meta/readonly", token, anonymous, isHTTPS, preferIPv6, &meta)
		if cause == "" {
			sanitized := sanitizeMetaResponse(&meta)
			res.Meta = sanitized
			res.Checks = append(res.Checks, evaluateMetaAgainstConfig(cfg, sanitized, targetOrigin, status))
		} else {
			res.MetaCause = cause
			res.Checks = append(res.Checks, endpointErrorCheck("api.meta_readonly", targetOrigin, "/meta/readonly", status, cause, tokenFromConfigRead))
			if fatal {
				aborted = true
				abortCause = cause
			}
		}
	}

	// 3b. GET /host-gate (only if hosts configured or host_gate active/prepare_retry)
	needHostGate := cfg == nil || len(cfg.Hosts) > 0 || cfg.HostGate.EffectiveMode() != "off" || cfg.HostGate.PrepareRetry
	if needHostGate {
		if aborted {
			res.HostGateCause = abortCause
		} else {
			var rawHG struct {
				Mode      string          `json:"mode"`
				Hosts     json.RawMessage `json:"hosts"`
				LastSweep json.RawMessage `json:"last_sweep"`
			}
			status, cause, fatal := probeJSONEndpoint(ctx, httpClient, parsedURL, "/host-gate", token, anonymous, isHTTPS, preferIPv6, &rawHG)
			if cause == "" {
				parsedHosts, parseOK := decodeHostGateHosts(rawHG.Hosts)
				if !parseOK {
					res.HostGateCause = ReasonAPIProbeEndpointFailed
					res.Checks = append(res.Checks, endpointErrorCheck("api.host_gate", targetOrigin, "/host-gate", status, ReasonAPIProbeEndpointFailed, tokenFromConfigRead))
				} else {
					res.HostGate = &liveHostGateResult{
						Mode:      rawHG.Mode,
						LastSweep: parseLastSweep(rawHG.LastSweep),
						Hosts:     parsedHosts,
					}
					res.Checks = append(res.Checks, Check{
						ID:         "api.host_gate",
						Category:   "api",
						Target:     targetOrigin,
						Status:     StatusPass,
						ReasonCode: ReasonOK,
						Message:    "live host_gate state retrieved",
						Detail: map[string]any{
							"http_status": status,
							"host_count":  len(parsedHosts),
						},
					})
				}
			} else {
				res.HostGateCause = cause
				res.Checks = append(res.Checks, endpointErrorCheck("api.host_gate", targetOrigin, "/host-gate", status, cause, tokenFromConfigRead))
				if fatal {
					aborted = true
					abortCause = cause
				}
			}
		}
	}

	// 3c. GET /agents (always attempted when hosts and agents are configured, even with --probe-agents)
	needAgents := cfg != nil && len(cfg.Hosts) > 0 && len(cfg.AllAgents()) > 0
	if needAgents {
		if aborted {
			res.AgentsCause = abortCause
		} else {
			var agentsResp api.AgentsResponse
			status, cause, _ := probeJSONEndpoint(ctx, httpClient, parsedURL, "/agents", token, anonymous, isHTTPS, preferIPv6, &agentsResp)
			if cause == "" {
				sanitized := sanitizeAgentMatrix(&agentsResp.Matrix)
				res.Agents = sanitized
				res.Checks = append(res.Checks, Check{
					ID:         "api.agents",
					Category:   "api",
					Target:     targetOrigin,
					Status:     StatusPass,
					ReasonCode: ReasonOK,
					Message:    "live agent version matrix retrieved",
					Detail: map[string]any{
						"http_status": status,
						"entry_count": len(sanitized.Entries),
					},
				})
			} else {
				res.AgentsCause = cause
				res.Checks = append(res.Checks, endpointErrorCheck("api.agents", targetOrigin, "/agents", status, cause, tokenFromConfigRead))
			}
		}
	}

	return res
}

func resolveAPIProbeURL(cfg *config.Config, opts Options, getenv func(string) string) (string, string) {
	if u := strings.TrimSpace(opts.APIURL); u != "" {
		return u, "flag"
	}
	if getenv != nil {
		if u := strings.TrimSpace(getenv("QUOTA_FLEET_API_URL")); u != "" {
			return u, "env"
		}
	}
	if cfg != nil {
		if origin := configuredAPIOrigin(cfg); origin != "" {
			return origin, "config"
		}
	}
	return "http://127.0.0.1:8737", "default"
}

func parseAndValidateAPIURL(raw string) (*url.URL, bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return nil, false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, false
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, false
	}
	if u.User != nil || u.Opaque != "" {
		return nil, false
	}
	if u.RawQuery != "" || u.ForceQuery {
		return nil, false
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return nil, false
	}
	return u, true
}

func normalizedOrigin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := normalizeOriginHost(u.Hostname())
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func configuredAPIOrigin(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	listen := cfg.API.ListenAddr()
	host, port, err := net.SplitHostPort(listen)
	if err != nil || strings.TrimSpace(port) == "" {
		return ""
	}
	host = strings.TrimSpace(host)
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	host = normalizeOriginHost(host)
	return "http://" + net.JoinHostPort(host, strings.TrimSpace(port))
}

func normalizeOriginHost(host string) string {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return "localhost"
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String()
	}
	return strings.ToLower(host)
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback() && addr.Zone() == ""
}

func buildAPIProbeHTTPClient(injected *http.Client, timeout time.Duration, isHTTPS bool, preferIPv6 bool) (*http.Client, bool) {
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	if isHTTPS {
		var tr http.RoundTripper
		if injected != nil && injected.Transport != nil {
			if httpTr, ok := injected.Transport.(*http.Transport); ok {
				cloned := httpTr.Clone()
				cloned.Proxy = nil
				tr = cloned
			} else {
				tr = injected.Transport
			}
		} else {
			cloned := http.DefaultTransport.(*http.Transport).Clone()
			cloned.Proxy = nil
			tr = cloned
		}
		return &http.Client{
			Transport:     tr,
			Timeout:       timeout,
			CheckRedirect: noRedirect,
		}, true
	}

	// Plain HTTP: verify we can control Proxy=nil and loopback-only DialContext.
	var baseTr *http.Transport
	switch {
	case injected == nil || injected.Transport == nil:
		baseTr = http.DefaultTransport.(*http.Transport).Clone()
	default:
		httpTr, ok := injected.Transport.(*http.Transport)
		if !ok || httpTr.DialContext != nil || httpTr.Dial != nil {
			// Cannot guarantee Proxy=nil and loopback-only direct dialing.
			return &http.Client{
				Transport:     injected.Transport,
				Timeout:       timeout,
				CheckRedirect: noRedirect,
			}, false
		}
		baseTr = httpTr.Clone()
	}

	baseTr.Proxy = nil
	baseTr.DialContext = loopbackOnlyDialContext(preferIPv6)
	return &http.Client{
		Transport:     baseTr,
		Timeout:       timeout,
		CheckRedirect: noRedirect,
	}, true
}

func loopbackOnlyDialContext(preferIPv6 bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, errors.New("invalid dial address")
		}
		if strings.EqualFold(host, "localhost") {
			candidates := []string{"127.0.0.1", "::1"}
			if preferIPv6 {
				candidates = []string{"::1", "127.0.0.1"}
			}
			var lastErr error
			for _, ip := range candidates {
				conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ip, port))
				if derr == nil {
					return conn, nil
				}
				lastErr = derr
			}
			return nil, lastErr
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.IsLoopback() || ip.Zone() != "" {
			return nil, errors.New("non-loopback dial blocked")
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
}

func buildProbeRequest(ctx context.Context, base *url.URL, path string, isHTTPS bool, preferIPv6 bool) (*http.Request, error) {
	u := *base
	u.Path = strings.TrimRight(base.Path, "/") + path
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""

	reqHost := ""
	if !isHTTPS && strings.EqualFold(u.Hostname(), "localhost") {
		port := u.Port()
		if port == "" {
			port = "80"
		}
		reqHost = "localhost:" + port
		literal := "127.0.0.1"
		if preferIPv6 {
			literal = "::1"
		}
		u.Host = net.JoinHostPort(literal, port)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if reqHost != "" {
		req.Host = reqHost
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func probeUIEndpoint(ctx context.Context, client *http.Client, base *url.URL, isHTTPS, plainHTTPVerified, preferIPv6 bool) (int, string) {
	// If plain HTTP and non-loopback, we must still allow unauthenticated GET /ui/ only if not blocked by loopbackOnlyDialContext.
	// Wait: for non-loopback plain HTTP, loopbackOnlyDialContext blocks dialing! That's only for loopback-bound plain HTTP;
	// for non-loopback plain HTTP, GET /ui/ has NO auth header, so we use a separate Proxy=nil client without loopback restriction.
	uiClient := client
	if !isHTTPS && !isLoopbackHost(base.Hostname()) && plainHTTPVerified {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		uiClient = &http.Client{
			Transport:     tr,
			Timeout:       client.Timeout,
			CheckRedirect: client.CheckRedirect,
		}
	}
	req, err := buildProbeRequest(ctx, base, "/ui/", isHTTPS, preferIPv6)
	if err != nil {
		return 0, ReasonAPIProbeUnreachable
	}
	req.Header.Set("Accept", "text/html")
	resp, err := uiClient.Do(req)
	if err != nil {
		return 0, ReasonAPIProbeUnreachable
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAPIErrorResponseBytes))

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resp.StatusCode, ReasonAPIProbeRedirectRejected
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, ReasonAPIProbeUnreachable
	}
	return resp.StatusCode, ""
}

func selectAPIProbeAuth(
	cfg *config.Config,
	targetOrigin, cfgOrigin string,
	isHTTPS, isLoopback, plainHTTPVerified bool,
	getenv func(string) string,
	_ string,
) (token string, tokenFromConfigRead bool, anonymous bool, check *Check, cause string) {
	explicitToken := ""
	if getenv != nil {
		explicitToken = strings.TrimSpace(getenv("QUOTA_FLEET_TOKEN"))
	}

	isAnonymousCfg := explicitToken == "" && cfg != nil && !cfg.API.HasAuthTokens() && !cfg.API.RequireAuth

	// Channel condition: HTTPS or loopback HTTP.
	if !isHTTPS && !isLoopback {
		if isAnonymousCfg {
			return "", false, true, nil, ""
		}
		return "", false, false, &Check{
			ID:         "api.auth",
			Category:   "api",
			Target:     targetOrigin,
			Status:     StatusSkip,
			ReasonCode: ReasonAPIProbeAuthSkippedInsecureURL,
			Message:    "authenticated API probe skipped for non-loopback plaintext HTTP URL",
			Hint:       "Use https:// or a loopback http:// URL for authenticated API probes",
			Detail:     map[string]any{"origin": targetOrigin},
		}, ReasonAPIProbeAuthSkippedInsecureURL
	}

	// Plain HTTP transport verification gate.
	if !isHTTPS && !plainHTTPVerified {
		if isAnonymousCfg {
			return "", false, true, nil, ""
		}
		return "", false, false, &Check{
			ID:         "api.auth",
			Category:   "api",
			Target:     targetOrigin,
			Status:     StatusSkip,
			ReasonCode: ReasonAPIProbeAuthSkippedUnverifTrans,
			Message:    "authenticated API probe skipped because plaintext HTTP transport cannot guarantee proxy-free loopback delivery",
			Hint:       "Use the default HTTP transport or an https:// URL",
			Detail:     map[string]any{"origin": targetOrigin},
		}, ReasonAPIProbeAuthSkippedUnverifTrans
	}

	// Explicit QUOTA_FLEET_TOKEN.
	if explicitToken != "" {
		if cfg != nil {
			for _, t := range cfg.API.Tokens {
				if t.Token == explicitToken {
					if !slices.Contains(t.Scopes, config.ScopeRead) {
						return "", false, false, &Check{
							ID:         "api.auth",
							Category:   "api",
							Target:     targetOrigin,
							Status:     StatusWarn,
							ReasonCode: ReasonAPIProbeTokenMissingReadScope,
							Message:    "QUOTA_FLEET_TOKEN does not have the required read scope",
							Hint:       "Use a token with the read scope (for example the watch token)",
							Detail:     map[string]any{"origin": targetOrigin},
						}, ReasonAPIProbeTokenMissingReadScope
					}
					return explicitToken, true, false, nil, ""
				}
			}
			if strings.TrimSpace(cfg.API.Token) != "" && cfg.API.Token == explicitToken {
				return explicitToken, true, false, nil, ""
			}
		}
		return explicitToken, false, false, nil, ""
	}

	// Anonymous configuration (no tokens configured and require_auth is false).
	if isAnonymousCfg {
		return "", false, true, nil, ""
	}

	// Implicit YAML token selection is strictly bound to configured api.listen origin.
	if cfgOrigin == "" || targetOrigin != cfgOrigin {
		return "", false, false, &Check{
			ID:         "api.auth",
			Category:   "api",
			Target:     targetOrigin,
			Status:     StatusSkip,
			ReasonCode: ReasonAPIProbeAuthSkippedUntrustedOrig,
			Message:    "authenticated API probe skipped because target origin differs from configured api.listen",
			Hint:       "Implicit fleet.yaml tokens are bound to configured api.listen origin; set QUOTA_FLEET_TOKEN explicitly when probing an overridden origin",
			Detail:     map[string]any{"origin": targetOrigin},
		}, ReasonAPIProbeAuthSkippedUntrustedOrig
	}

	// Pick least-privilege read token from cfg.API.Tokens (fewest scopes, YAML order on ties).
	bestToken := ""
	bestScopeCount := -1
	hasAnyValidToken := false
	for _, t := range cfg.API.Tokens {
		tok := strings.TrimSpace(t.Token)
		if tok == "" || isPlaceholderToken(tok) {
			continue
		}
		hasAnyValidToken = true
		if !slices.Contains(t.Scopes, config.ScopeRead) {
			continue
		}
		if bestScopeCount < 0 || len(t.Scopes) < bestScopeCount {
			bestToken = tok
			bestScopeCount = len(t.Scopes)
		}
	}
	if bestToken != "" {
		return bestToken, true, false, nil, ""
	}

	// Fallback to legacy single api.token (always includes read scope).
	if leg := strings.TrimSpace(cfg.API.Token); leg != "" && !isPlaceholderToken(leg) {
		return leg, true, false, nil, ""
	}

	if hasAnyValidToken {
		return "", false, false, &Check{
			ID:         "api.auth",
			Category:   "api",
			Target:     targetOrigin,
			Status:     StatusSkip,
			ReasonCode: ReasonAPIProbeNoReadTokenConfigured,
			Message:    "no configured API token has the read scope for probing",
			Hint:       "Configure a read-scoped token or set QUOTA_FLEET_TOKEN",
			Detail:     map[string]any{"origin": targetOrigin},
		}, ReasonAPIProbeNoReadTokenConfigured
	}

	return "", false, false, &Check{
		ID:         "api.auth",
		Category:   "api",
		Target:     targetOrigin,
		Status:     StatusSkip,
		ReasonCode: ReasonAPIAuthTokenUnavailableForProbe,
		Message:    "no usable API token available for authenticated probe",
		Hint:       "Configure an API token in fleet.yaml or set QUOTA_FLEET_TOKEN",
		Detail:     map[string]any{"origin": targetOrigin},
	}, ReasonAPIAuthTokenUnavailableForProbe
}

func probeJSONEndpoint(
	ctx context.Context,
	client *http.Client,
	base *url.URL,
	path string,
	token string,
	anonymous bool,
	isHTTPS bool,
	preferIPv6 bool,
	dst any,
) (status int, cause string, fatal bool) {
	req, err := buildProbeRequest(ctx, base, path, isHTTPS, preferIPv6)
	if err != nil {
		return 0, ReasonAPIProbeUnreachable, true
	}
	if !anonymous && token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, ReasonAPIProbeUnreachable, true
	}
	defer resp.Body.Close()
	status = resp.StatusCode

	if status >= 300 && status < 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAPIErrorResponseBytes))
		return status, ReasonAPIProbeRedirectRejected, true
	}
	if status == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAPIErrorResponseBytes))
		return status, ReasonAPIProbeUnauthorized, true
	}
	if status == http.StatusForbidden {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIErrorResponseBytes))
		var forb api.ForbiddenResponse
		if json.Unmarshal(rawErr, &forb) == nil && forb.RequiredScope == config.ScopeRead {
			return status, ReasonAPIProbeTokenMissingReadScope, true
		}
		return status, ReasonAPIProbeScopeMismatch, true
	}
	if status == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAPIErrorResponseBytes))
		return status, ReasonAPIProbeEndpointNotSupported, false
	}
	if status != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAPIErrorResponseBytes))
		return status, ReasonAPIProbeEndpointFailed, false
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPISingleResponseBytes+1))
	if err != nil || int64(len(raw)) > maxAPISingleResponseBytes {
		return status, ReasonAPIProbeEndpointFailed, false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return status, ReasonAPIProbeEndpointFailed, false
	}
	return status, "", false
}

func endpointErrorCheck(id, origin, endpoint string, status int, cause string, tokenFromConfigRead bool) Check {
	detail := map[string]any{
		"endpoint": endpoint,
		"origin":   origin,
	}
	if status > 0 {
		detail["http_status"] = status
	}
	// If config declared the token as having read scope but server returned 403, treat as scope mismatch FAIL.
	if cause == ReasonAPIProbeTokenMissingReadScope && tokenFromConfigRead {
		cause = ReasonAPIProbeScopeMismatch
	}

	switch cause {
	case ReasonAPIProbeRedirectRejected:
		return Check{
			ID:         id,
			Category:   "api",
			Target:     origin,
			Status:     StatusFail,
			ReasonCode: ReasonAPIProbeRedirectRejected,
			Message:    "API endpoint returned an HTTP redirect which is rejected",
			Hint:       "Point --url directly to the final quota-fleet serve origin",
			Detail:     detail,
		}
	case ReasonAPIProbeUnauthorized:
		return Check{
			ID:         id,
			Category:   "api",
			Target:     origin,
			Status:     StatusFail,
			ReasonCode: ReasonAPIProbeUnauthorized,
			Message:    "API endpoint rejected authentication credentials (HTTP 401)",
			Hint:       "Verify that fleet.yaml tokens or QUOTA_FLEET_TOKEN match the running serve instance",
			Detail:     detail,
		}
	case ReasonAPIProbeTokenMissingReadScope:
		return Check{
			ID:         id,
			Category:   "api",
			Target:     origin,
			Status:     StatusWarn,
			ReasonCode: ReasonAPIProbeTokenMissingReadScope,
			Message:    "API token lacks the read scope required by this endpoint (HTTP 403)",
			Hint:       "Use a token with the read scope",
			Detail:     detail,
		}
	case ReasonAPIProbeScopeMismatch:
		return Check{
			ID:         id,
			Category:   "api",
			Target:     origin,
			Status:     StatusFail,
			ReasonCode: ReasonAPIProbeScopeMismatch,
			Message:    "API endpoint denied access due to token scope mismatch (HTTP 403)",
			Hint:       "Verify that the running serve instance loaded the same fleet.yaml token scopes",
			Detail:     detail,
		}
	case ReasonAPIProbeEndpointNotSupported:
		return Check{
			ID:         id,
			Category:   "api",
			Target:     origin,
			Status:     StatusWarn,
			ReasonCode: ReasonAPIProbeEndpointNotSupported,
			Message:    "API endpoint is not supported by the running server (HTTP 404)",
			Hint:       "Upgrade quota-fleet serve to a version that supports read-only diagnostic endpoints",
			Detail:     detail,
		}
	case ReasonAPIProbeUnreachable:
		return Check{
			ID:         id,
			Category:   "api",
			Target:     origin,
			Status:     StatusFail,
			ReasonCode: ReasonAPIProbeUnreachable,
			Message:    "API endpoint could not be reached or timed out",
			Hint:       "Check server availability and --timeout",
			Detail:     detail,
		}
	default:
		return Check{
			ID:         id,
			Category:   "api",
			Target:     origin,
			Status:     StatusFail,
			ReasonCode: ReasonAPIProbeEndpointFailed,
			Message:    "API endpoint returned an unexpected status or invalid JSON response",
			Hint:       "Inspect quota-fleet serve logs for errors",
			Detail:     detail,
		}
	}
}

func sanitizeMetaResponse(in *api.MetaResponse) *api.MetaResponse {
	if in == nil {
		return nil
	}
	cp := *in
	cp.PoolSummaries = make([]api.PoolSummaryDTO, len(in.PoolSummaries))
	for i, ps := range in.PoolSummaries {
		ps.Reason = "" // Strip free-text field (§5.1).
		if ps.Cooldown != nil {
			cd := *ps.Cooldown
			cd.LastPattern = "" // Strip free-text field (§5.1).
			ps.Cooldown = &cd
		}
		cp.PoolSummaries[i] = ps
	}
	return &cp
}

func sanitizeAgentMatrix(in *agentver.Matrix) *agentver.Matrix {
	if in == nil {
		return nil
	}
	cp := *in
	cp.Entries = make([]agentver.Cell, len(in.Entries))
	for i, c := range in.Entries {
		c.ErrorDetail = "" // Strip free-text field (§5.1).
		c.VersionRaw = ""  // Strip free-text field (§5.1).
		cp.Entries[i] = c
	}
	return &cp
}

func evaluateMetaAgainstConfig(cfg *config.Config, meta *api.MetaResponse, origin string, status int) Check {
	detail := map[string]any{
		"http_status":      status,
		"gate_mode":        meta.GateMode,
		"selector_mode":    meta.SelectorMode,
		"evaluator_mode":   meta.EvaluatorMode,
		"cooldown_enabled": meta.CooldownEnabled,
		"host_count":       len(meta.Hosts),
		"agent_count":      len(meta.Agents),
		"pool_count":       len(meta.Pools),
	}
	if cfg == nil {
		return Check{
			ID:         "api.meta_readonly",
			Category:   "api",
			Target:     origin,
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "live read-only metadata retrieved",
			Detail:     detail,
		}
	}

	var diffs []string
	if meta.GateMode != cfg.Quota.EffectiveGateMode() {
		diffs = append(diffs, "gate_mode")
	}
	if meta.SelectorMode != cfg.Selector.EffectiveMode() {
		diffs = append(diffs, "selector_mode")
	}
	if meta.EvaluatorMode != cfg.Evaluator.EffectiveMode() {
		diffs = append(diffs, "evaluator_mode")
	}
	if meta.CooldownEnabled != cfg.HasCooldown() {
		diffs = append(diffs, "cooldown_enabled")
	}
	if meta.ReviewGate.Enabled != cfg.ReviewGate.Enabled {
		diffs = append(diffs, "review_gate")
	}
	if !sortedStringSlicesEqual(meta.Hosts, mapKeysSorted(cfg.Hosts)) {
		diffs = append(diffs, "hosts")
	}
	if !sortedStringSlicesEqual(meta.Agents, cfg.AllAgents()) {
		diffs = append(diffs, "agents")
	}
	if !sortedStringSlicesEqual(meta.Pools, mapKeysSorted(cfg.Pools)) {
		diffs = append(diffs, "pools")
	}

	if len(diffs) > 0 {
		detail["mismatched_fields"] = diffs
		return Check{
			ID:         "api.meta_readonly",
			Category:   "api",
			Target:     origin,
			Status:     StatusWarn,
			ReasonCode: ReasonAPIProbeConfigMismatch,
			Message:    "running serve metadata differs from local fleet.yaml",
			Hint:       "Reload or restart quota-fleet serve if fleet.yaml was edited",
			Detail:     detail,
		}
	}
	return Check{
		ID:         "api.meta_readonly",
		Category:   "api",
		Target:     origin,
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "running serve metadata matches local fleet.yaml",
		Detail:     detail,
	}
}

func sortedStringSlicesEqual(a, b []string) bool {
	ca := append([]string(nil), a...)
	cb := append([]string(nil), b...)
	sort.Strings(ca)
	sort.Strings(cb)
	return slices.Equal(ca, cb)
}

func mapKeysSorted[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if t := strings.TrimSpace(k); t != "" {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func decodeHostGateHosts(raw json.RawMessage) ([]store.HostGateState, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, true
	}
	if strings.HasPrefix(trimmed, "{") {
		var byName map[string]store.HostGateState
		if err := json.Unmarshal(raw, &byName); err != nil {
			return nil, false
		}
		out := make([]store.HostGateState, 0, len(byName))
		for name, h := range byName {
			if h.Host == "" {
				h.Host = name
			}
			h.Diagnostic = "" // §4.4 / §5.1: discard free-text diagnostic unconditionally.
			out = append(out, h)
		}
		return out, true
	}
	var list []store.HostGateState
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, false
	}
	for i := range list {
		list[i].Diagnostic = "" // §4.4 / §5.1: discard free-text diagnostic unconditionally.
	}
	return list, true
}

func parseLastSweep(raw json.RawMessage) int64 {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return parsed
		}
		if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(s)); err == nil {
			return ts.Unix()
		}
	}
	return 0
}
