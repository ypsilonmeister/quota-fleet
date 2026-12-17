package doctor

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/runtime"
)

// checkPublishRepoMembership lists the publish App repositories with a temporary
// metadata:read token, revokes it, and compares the ignored legacy list.
func checkPublishRepoMembership(ctx context.Context, client *http.Client, baseURL, jwt string, spec githubAppSpec, cfg *config.Config) Check {
	check := Check{ID: spec.idPrefix + ".repo_membership", Category: "github"}
	fail := func() Check {
		check.Status, check.ReasonCode = StatusFail, ReasonGitHubProbeFailed
		check.Message = "could not list the GitHub App installation repositories"
		check.Hint = "Verify the App credentials and network reachability to api.github.com, then retry"
		return check
	}
	token := mintMetadataToken(ctx, client, baseURL+"/app/installations/"+strconv.FormatInt(spec.installationID, 10)+"/access_tokens", jwt)
	if token == "" {
		return fail()
	}
	repos, err := runtime.ListInstallationRepositories(ctx, client, baseURL, token)
	revoked := revokeInstallationToken(ctx, client, baseURL, token)
	if err != nil {
		return fail()
	}

	names := slices.Sorted(maps.Keys(repos))
	check.Detail = map[string]any{"repository_count": len(names), "repositories": names, "token_revoked": revoked}
	legacy := cfg.Chains.Publish.LegacyRepositories
	problems := map[string]string{}
	for repo, r := range legacy {
		switch id := repos[strings.ToLower(repo)]; {
		case id == "":
			problems[repo] = "not_installed"
		case id != r.NodeID:
			problems[repo] = "node_id_mismatch"
		}
	}
	switch {
	case len(problems) > 0:
		check.Status, check.ReasonCode = StatusFail, ReasonGitHubRepoMembershipMismatch
		check.Message = "legacy chains.publish.repositories entries do not match the App installation"
		check.Hint = "Install the publish App on each listed repository before removing the legacy list"
		check.Detail["mismatched"] = problems
	case len(legacy) > 0:
		check.Status, check.ReasonCode = StatusWarn, ReasonGitHubLegacyRepositoriesIgnored
		check.Message = "chains.publish.repositories matches the App installation and is ignored"
		check.Hint = "Remove chains.publish.repositories from fleet.yaml (keep a copy for rollback)"
	default:
		check.Status, check.ReasonCode = StatusPass, ReasonOK
		check.Message = "listed the GitHub App installation repositories"
	}
	return check
}

func mintMetadataToken(ctx context.Context, client *http.Client, url, jwt string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(`{"permissions":{"metadata":"read"}}`))
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var out struct{ Token string }
	if resp.StatusCode != http.StatusCreated || json.NewDecoder(io.LimitReader(resp.Body, runtime.MaxGitHubResponseBytes)).Decode(&out) != nil {
		return ""
	}
	return out.Token
}

func revokeInstallationToken(ctx context.Context, client *http.Client, baseURL, token string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, baseURL+"/installation/token", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent
}
