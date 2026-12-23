package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/runtime"
)

type githubProbeOutcome struct {
	Checks       []Check
	ExternalDate *time.Time
}

func checkGitHubApps(ctx context.Context, cfg *config.Config, opts Options, now time.Time) githubProbeOutcome {
	out := githubProbeOutcome{}
	if cfg == nil {
		return out
	}

	// 1. state_checks
	if !cfg.StateChecks.Enabled {
		out.Checks = append(out.Checks, Check{
			ID:         "github.state_checks",
			Category:   "github",
			Status:     StatusSkip,
			ReasonCode: ReasonFeatureDisabled,
			Message:    "state_checks GitHub App integration is disabled",
		})
	} else {
		scOut := checkOneGitHubApp(ctx, githubAppSpec{
			idPrefix:       "github.state_checks",
			role:           "state_checks",
			appID:          cfg.StateChecks.AppID,
			installationID: cfg.StateChecks.InstallationID,
			keyFile:        cfg.StateChecks.PrivateKeyFile,
			readOnlyApp:    true,
			requiredPerms: map[string]string{
				"pull_requests": "read",
				"contents":      "read",
				"metadata":      "read",
			},
		}, cfg, opts, now)
		out.Checks = append(out.Checks, scOut.Checks...)
		if scOut.ExternalDate != nil && out.ExternalDate == nil {
			out.ExternalDate = scOut.ExternalDate
		}
		out.Checks = append(out.Checks, checkStateChecksTokenGrants(cfg))
	}

	// 2. chains.publish
	if !cfg.Chains.Publish.Enabled {
		out.Checks = append(out.Checks, Check{
			ID:         "github.chains_publish",
			Category:   "github",
			Status:     StatusSkip,
			ReasonCode: ReasonFeatureDisabled,
			Message:    "chains.publish GitHub App integration is disabled",
		})
	} else {
		pubOut := checkOneGitHubApp(ctx, githubAppSpec{
			idPrefix:       "github.chains_publish",
			role:           "chains_publish",
			appID:          cfg.Chains.Publish.AppID,
			installationID: cfg.Chains.Publish.InstallationID,
			keyFile:        cfg.Chains.Publish.PrivateKeyFile,
			readOnlyApp:    false,
			requiredPerms: map[string]string{
				"pull_requests": "write",
				"contents":      "write",
			},
		}, cfg, opts, now)
		out.Checks = append(out.Checks, pubOut.Checks...)
		if pubOut.ExternalDate != nil && out.ExternalDate == nil {
			out.ExternalDate = pubOut.ExternalDate
		}
		out.Checks = append(out.Checks, checkChainsPublishTokenGrants(cfg))
	}

	return out
}

type githubAppSpec struct {
	idPrefix       string
	role           string
	appID          int64
	installationID int64
	keyFile        string
	readOnlyApp    bool
	requiredPerms  map[string]string
}

func checkOneGitHubApp(ctx context.Context, spec githubAppSpec, cfg *config.Config, opts Options, now time.Time) githubProbeOutcome {
	out := githubProbeOutcome{}

	// Local static key validation (no network).
	keyOK, keyChecks := inspectGitHubAppKey(spec.idPrefix, spec.appID, spec.keyFile, now)
	out.Checks = append(out.Checks, keyChecks...)

	if !opts.ProbeGitHub {
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".probe",
			Category:   "github",
			Status:     StatusSkip,
			ReasonCode: ReasonProbeSkipped,
			Message:    "GitHub App API probe skipped in default read-only mode",
			Hint:       "Pass --probe-github to verify GitHub App authentication and installation permissions",
		})
		return out
	}

	if !keyOK {
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".probe",
			Category:   "github",
			Status:     StatusSkip,
			ReasonCode: ReasonGitHubAppKeyInvalid,
			Message:    "GitHub App API probe skipped because the local private key is invalid or unavailable",
		})
		return out
	}

	jwt, err := runtime.SignGitHubAppJWT(spec.appID, spec.keyFile, now)
	if err != nil {
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".key",
			Category:   "github",
			Target:     spec.keyFile,
			Status:     StatusFail,
			ReasonCode: ReasonGitHubAppKeyInvalid,
			Message:    "failed to sign GitHub App JWT with private key",
			Hint:       "Verify that the PEM file contains a valid RSA private key",
		})
		return out
	}

	baseURL := strings.TrimRight(strings.TrimSpace(opts.GitHubAPIBaseURL), "/")
	if baseURL == "" {
		baseURL = runtime.GitHubAPIBaseURL
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	client := opts.GitHubHTTPClient
	if client == nil {
		client = runtime.NewGitHubHTTPClient(timeout)
	} else {
		cp := *client
		cp.Timeout = timeout
		cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &cp
	}

	// GET /app
	appStatus, appDate, appBody, appOK := githubReadOnlyGET(ctx, client, baseURL+"/app", jwt)
	if appDate != nil {
		out.ExternalDate = appDate
	}
	if !appOK {
		status := StatusWarn
		if appStatus == http.StatusUnauthorized || appStatus == http.StatusForbidden || appStatus == http.StatusNotFound {
			status = StatusFail
		}
		detail := map[string]any{"app_id": spec.appID}
		if appStatus > 0 {
			detail["http_status"] = appStatus
		}
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".app",
			Category:   "github",
			Status:     status,
			ReasonCode: ReasonGitHubProbeFailed,
			Message:    "GitHub App GET /app probe did not succeed",
			Hint:       "Verify app_id, private_key_file, clock sync, and network reachability to api.github.com",
			Detail:     detail,
		})
		return out
	}
	var appMeta struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(appBody, &appMeta); err != nil || appMeta.ID <= 0 {
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".app",
			Category:   "github",
			Status:     StatusWarn,
			ReasonCode: ReasonGitHubProbeFailed,
			Message:    "GitHub App GET /app returned an unexpected response",
			Detail:     map[string]any{"http_status": appStatus},
		})
		return out
	}
	out.Checks = append(out.Checks, Check{
		ID:         spec.idPrefix + ".app",
		Category:   "github",
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "GitHub App authentication via GET /app succeeded",
		Detail: map[string]any{
			"app_id":      appMeta.ID,
			"http_status": appStatus,
		},
	})

	// GET /app/installations/{installation_id} (strictly GET; NEVER POST /access_tokens)
	instPath := "/app/installations/" + strconv.FormatInt(spec.installationID, 10)
	instStatus, instDate, instBody, instOK := githubReadOnlyGET(ctx, client, baseURL+instPath, jwt)
	if instDate != nil && out.ExternalDate == nil {
		out.ExternalDate = instDate
	}
	if !instOK {
		status := StatusWarn
		if instStatus == http.StatusUnauthorized || instStatus == http.StatusForbidden || instStatus == http.StatusNotFound {
			status = StatusFail
		}
		detail := map[string]any{"installation_id": spec.installationID}
		if instStatus > 0 {
			detail["http_status"] = instStatus
		}
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".installation",
			Category:   "github",
			Status:     status,
			ReasonCode: ReasonGitHubProbeFailed,
			Message:    "GitHub App GET /app/installations/{id} probe did not succeed",
			Hint:       "Verify installation_id and that the GitHub App is installed",
			Detail:     detail,
		})
		return out
	}

	var instMeta struct {
		ID                  int64             `json:"id"`
		RepositorySelection string            `json:"repository_selection"`
		Permissions         map[string]string `json:"permissions"`
	}
	if err := json.Unmarshal(instBody, &instMeta); err != nil {
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".installation",
			Category:   "github",
			Status:     StatusWarn,
			ReasonCode: ReasonGitHubProbeFailed,
			Message:    "GitHub App installation response could not be parsed",
			Detail:     map[string]any{"http_status": instStatus},
		})
		return out
	}

	// Check repository_selection
	if instMeta.RepositorySelection == "all" {
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".repo_selection",
			Category:   "github",
			Status:     StatusWarn,
			ReasonCode: ReasonGitHubAppBroadRepoSelection,
			Message:    "GitHub App installation grants access to all repositories",
			Hint:       "Restrict the GitHub App installation to only the selected repositories required by quota-fleet",
			Detail: map[string]any{
				"installation_id":      spec.installationID,
				"repository_selection": "all",
			},
		})
	}

	// Check installation permissions
	var missingPerms []string
	var overprivPerms []string
	permSummary := make(map[string]string)
	for perm, required := range spec.requiredPerms {
		got := normalizeGitHubPermLevel(instMeta.Permissions[perm])
		if got != "" {
			permSummary[perm] = got
		}
		if !githubPermSatisfies(got, required) {
			missingPerms = append(missingPerms, perm)
		} else if spec.readOnlyApp && got == "write" {
			overprivPerms = append(overprivPerms, perm)
		}
	}
	slices.Sort(missingPerms)
	slices.Sort(overprivPerms)

	switch {
	case len(missingPerms) > 0:
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".installation",
			Category:   "github",
			Status:     StatusFail,
			ReasonCode: ReasonGitHubAppMissingPermissions,
			Message:    "GitHub App installation is missing required permissions",
			Hint:       "Grant the required repository permissions in the GitHub App settings",
			Detail: map[string]any{
				"installation_id":     spec.installationID,
				"missing_permissions": missingPerms,
				"permissions":         permSummary,
			},
		})
	case len(overprivPerms) > 0:
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".installation",
			Category:   "github",
			Status:     StatusWarn,
			ReasonCode: ReasonGitHubAppOverprivileged,
			Message:    "read-only GitHub App installation has write permissions granted",
			Hint:       "Downgrade state_checks GitHub App permissions to read-only",
			Detail: map[string]any{
				"installation_id":            spec.installationID,
				"overprivileged_permissions": overprivPerms,
				"permissions":                permSummary,
			},
		})
	default:
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".installation",
			Category:   "github",
			Status:     StatusPass,
			ReasonCode: ReasonOK,
			Message:    "GitHub App installation permissions satisfy requirements",
			Detail: map[string]any{
				"installation_id": spec.installationID,
				"permissions":     permSummary,
			},
		})
	}

	// Explicit SKIPs for unconfirmable boundaries (§4.9.2).
	if !spec.readOnlyApp && opts.ProbeGitHubRepos {
		out.Checks = append(out.Checks, checkPublishRepoMembership(ctx, client, baseURL, jwt, spec, cfg))
	} else {
		hint := "read-only --probe-github does not mint installation tokens via POST /access_tokens"
		if !spec.readOnlyApp {
			hint += "; pass --probe-github-repos to list the installation repositories"
		}
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".repo_membership",
			Category:   "github",
			Status:     StatusSkip,
			ReasonCode: ReasonGitHubRepoMembershipUnconfirmed,
			Message:    "per-repository membership and node_id are not verified in read-only mode",
			Hint:       hint,
		})
	}
	if !spec.readOnlyApp {
		out.Checks = append(out.Checks, Check{
			ID:         spec.idPrefix + ".write_eligibility",
			Category:   "github",
			Status:     StatusSkip,
			ReasonCode: ReasonGitHubPublishWriteProbeSkipped,
			Message:    "GraphQL publish write eligibility is not tested in read-only mode",
			Hint:       "read-only mode does not execute GraphQL mutations; runtime write eligibility unconfirmed",
		})
	}

	return out
}

func inspectGitHubAppKey(idPrefix string, appID int64, keyFile string, now time.Time) (bool, []Check) {
	info, err := os.Stat(keyFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, []Check{{
				ID:         idPrefix + ".key",
				Category:   "github",
				Target:     keyFile,
				Status:     StatusFail,
				ReasonCode: ReasonGitHubAppKeyMissing,
				Message:    "GitHub App private key file does not exist",
				Hint:       "Verify private_key_file points to the PEM private key",
			}}
		}
		return false, []Check{{
			ID:         idPrefix + ".key",
			Category:   "github",
			Target:     keyFile,
			Status:     StatusFail,
			ReasonCode: ReasonGitHubAppKeyInvalid,
			Message:    "unable to inspect GitHub App private key file",
			Hint:       "Verify permissions and path of private_key_file",
		}}
	}
	if !info.Mode().IsRegular() {
		return false, []Check{{
			ID:         idPrefix + ".key",
			Category:   "github",
			Target:     keyFile,
			Status:     StatusFail,
			ReasonCode: ReasonGitHubAppKeyInvalid,
			Message:    "GitHub App private key path is not a regular file",
			Hint:       "Point private_key_file to a regular PEM file",
		}}
	}

	var checks []Check
	if info.Mode().Perm()&0o077 != 0 {
		checks = append(checks, Check{
			ID:         idPrefix + ".key_permissions",
			Category:   "github",
			Target:     keyFile,
			Status:     StatusWarn,
			ReasonCode: ReasonGitHubAppKeyPermTooOpen,
			Message:    "GitHub App private key file permissions are too open",
			Hint:       "Restrict permissions with chmod 600 on the private key file",
			Detail:     map[string]any{"mode": fmt.Sprintf("%04o", info.Mode().Perm())},
		})
	}

	if _, err := runtime.SignGitHubAppJWT(appID, keyFile, now); err != nil {
		checks = append(checks, Check{
			ID:         idPrefix + ".key",
			Category:   "github",
			Target:     keyFile,
			Status:     StatusFail,
			ReasonCode: ReasonGitHubAppKeyInvalid,
			Message:    "GitHub App private key is unreadable or not a valid RSA PEM key",
			Hint:       "Ensure private_key_file contains a valid PKCS1 or PKCS8 RSA private key",
		})
		return false, checks
	}

	checks = append(checks, Check{
		ID:         idPrefix + ".key",
		Category:   "github",
		Target:     keyFile,
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "GitHub App private key parsed and test-signed locally",
		Detail:     map[string]any{"mode": fmt.Sprintf("%04o", info.Mode().Perm())},
	})
	return true, checks
}

func checkStateChecksTokenGrants(cfg *config.Config) Check {
	brokenCount := 0
	for _, repo := range cfg.StateChecks.Repositories {
		for _, tokName := range repo.RegisterTokens {
			if !namedTokenHasAllScopes(cfg, tokName, config.ScopeRegister) {
				brokenCount++
			}
		}
		for _, tokName := range repo.EvidenceTokens {
			if !namedTokenHasAllScopes(cfg, tokName, config.ScopeRead) {
				brokenCount++
			}
		}
	}
	if brokenCount > 0 {
		return Check{
			ID:         "github.state_checks.token_grants",
			Category:   "github",
			Status:     StatusFail,
			ReasonCode: ReasonGitHubTokenGrantBroken,
			Message:    "one or more state_checks repository token grants reference missing or under-scoped api.tokens",
			Hint:       "Ensure every register_tokens entry has scope register and every evidence_tokens entry has scope read in api.tokens",
			Detail:     map[string]any{"broken_grant_count": brokenCount},
		}
	}
	return Check{
		ID:         "github.state_checks.token_grants",
		Category:   "github",
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "all state_checks repository token grants match api.tokens scopes",
		Detail:     map[string]any{"repository_count": len(cfg.StateChecks.Repositories)},
	}
}

func checkChainsPublishTokenGrants(cfg *config.Config) Check {
	brokenCount, publishers := 0, 0
	for _, t := range cfg.API.Tokens {
		if !slices.Contains(t.Scopes, config.ScopePublish) {
			continue
		}
		publishers++
		if !cfg.PublishTokenAllowed(strings.TrimSpace(t.Name)) {
			brokenCount++
		}
	}
	if brokenCount > 0 {
		return Check{
			ID:         "github.chains_publish.token_grants",
			Category:   "github",
			Status:     StatusFail,
			ReasonCode: ReasonGitHubTokenGrantBroken,
			Message:    "one or more api.tokens with the publish scope cannot publish",
			Hint:       "Give every publish token a dedicated name and both register and publish scopes",
			Detail:     map[string]any{"broken_grant_count": brokenCount},
		}
	}
	return Check{
		ID:         "github.chains_publish.token_grants",
		Category:   "github",
		Status:     StatusPass,
		ReasonCode: ReasonOK,
		Message:    "all api.tokens with the publish scope can publish",
		Detail:     map[string]any{"publish_token_count": publishers},
	}
}

func namedTokenHasAllScopes(cfg *config.Config, name string, scopes ...string) bool {
	if cfg == nil || strings.TrimSpace(name) == "" {
		return false
	}
	for _, t := range cfg.API.Tokens {
		if strings.TrimSpace(t.Name) == name && strings.TrimSpace(t.Token) != "" {
			for _, sc := range scopes {
				if !slices.Contains(t.Scopes, sc) {
					return false
				}
			}
			return true
		}
	}
	return false
}

func githubReadOnlyGET(ctx context.Context, client *http.Client, targetURL, jwt string) (int, *time.Time, []byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, nil, nil, false
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, false
	}
	defer resp.Body.Close()

	var datePtr *time.Time
	if rawDate := strings.TrimSpace(resp.Header.Get("Date")); rawDate != "" {
		if parsed, perr := http.ParseTime(rawDate); perr == nil {
			u := parsed.UTC()
			datePtr = &u
		}
	}

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, runtime.MaxGitHubResponseBytes))
		return resp.StatusCode, datePtr, nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, runtime.MaxGitHubResponseBytes+1))
	if err != nil || len(body) > runtime.MaxGitHubResponseBytes {
		return resp.StatusCode, datePtr, nil, false
	}
	return resp.StatusCode, datePtr, body, true
}

func normalizeGitHubPermLevel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "read", "write", "admin":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func githubPermSatisfies(got, required string) bool {
	rank := func(p string) int {
		switch p {
		case "read":
			return 1
		case "write":
			return 2
		case "admin":
			return 3
		default:
			return 0
		}
	}
	return rank(got) >= rank(required) && rank(required) > 0
}
