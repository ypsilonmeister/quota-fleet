package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

const (
	publishGrantFetchTimeout = 20 * time.Second
	publishGrantTTL          = time.Minute
	publishGrantMissRefresh  = 10 * time.Second
	publishGrantFailureHold  = 5 * time.Second
	publishGrantPageSize     = 100
	publishGrantMaxPages     = 10
	publishGrantPageLimit    = 1 << 20
)

var errInstallationRepos = errors.New("GitHub App installation repositories are unavailable")

// PublishInstallationGrants implements chain.PublishGrantResolver from the repositories
// the publish App installation can access. At most one fetch runs at a time.
type PublishInstallationGrants struct {
	client  *githubPublishClient
	enabled bool
	now     func() time.Time
	timeout time.Duration

	mu        sync.Mutex // never held across HTTP
	repos     map[string]string
	fetchedAt time.Time
	failedAt  time.Time
	inflight  *installationFetch
}

type installationFetch struct {
	done  chan struct{}
	repos map[string]string // set before done is closed; nil on failure
}

// NewPublishInstallationGrants builds the resolver from cfg.Chains.Publish.
func NewPublishInstallationGrants(cfg *config.Config) *PublishInstallationGrants {
	return &PublishInstallationGrants{
		client:  newGitHubPublishClient(cfg),
		enabled: cfg != nil && cfg.Chains.Publish.Enabled,
		now:     time.Now,
		timeout: publishGrantFetchTimeout,
	}
}

// ResolvePublishRepo answers from the cached list, fetching it again when needed.
func (g *PublishInstallationGrants) ResolvePublishRepo(ctx context.Context, repo string) chain.PublishGrant {
	unavailable := chain.PublishGrant{Status: chain.PublishGrantUnavailable}
	if !g.enabled || ctx.Err() != nil {
		return unavailable
	}
	repo = strings.ToLower(repo)

	g.mu.Lock()
	now := g.now()
	if g.repos != nil && now.Sub(g.fetchedAt) < publishGrantTTL {
		if id := g.repos[repo]; id != "" || now.Sub(g.fetchedAt) < publishGrantMissRefresh {
			g.mu.Unlock()
			return installationGrant(id)
		}
	}
	fetch := g.inflight
	if fetch == nil {
		if !g.failedAt.IsZero() && now.Sub(g.failedAt) < publishGrantFailureHold {
			g.mu.Unlock()
			return unavailable
		}
		fetch = &installationFetch{done: make(chan struct{})}
		g.inflight = fetch
		// Detached: one caller's cancellation must not fail the other waiters.
		go g.fetch(context.WithoutCancel(ctx), fetch)
	}
	g.mu.Unlock()

	select {
	case <-fetch.done:
	case <-ctx.Done():
		return unavailable
	}
	if fetch.repos == nil {
		return unavailable
	}
	return installationGrant(fetch.repos[repo])
}

func installationGrant(id string) chain.PublishGrant {
	if id == "" {
		return chain.PublishGrant{Status: chain.PublishGrantNotInstalled}
	}
	return chain.PublishGrant{Status: chain.PublishGrantOK, RepoID: id}
}

func (g *PublishInstallationGrants) fetch(parent context.Context, f *installationFetch) {
	ctx, cancel := context.WithTimeout(parent, g.timeout)
	defer cancel()
	var repos map[string]string
	if token := g.client.metadataToken(ctx); token != "" {
		if list, err := ListInstallationRepositories(ctx, g.client.http, githubAPI, token); err == nil {
			repos = list
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if repos == nil {
		// A list still within its TTL keeps answering for the repositories on it.
		g.failedAt = g.now()
	} else {
		g.repos, g.fetchedAt, g.failedAt = repos, g.now(), time.Time{}
	}
	f.repos = repos
	g.inflight = nil
	close(f.done)
}

// metadataToken requests an installation token that can only read repository metadata.
func (c *githubPublishClient) metadataToken(ctx context.Context) string {
	s := c.settings
	if s.AppID <= 0 || s.InstallationID <= 0 || !filepath.IsAbs(s.PrivateKeyFile) {
		return ""
	}
	jwt := appJWT(s.AppID, s.PrivateKeyFile)
	if jwt == "" {
		return ""
	}
	path := "/app/installations/" + strconv.FormatInt(s.InstallationID, 10) + "/access_tokens"
	request := struct {
		Permissions map[string]string `json:"permissions"`
	}{map[string]string{"metadata": "read"}}
	var response struct{ Token string }
	if c.post(ctx, path, jwt, request, &response) != githubOK {
		return ""
	}
	return response.Token
}

// ListInstallationRepositories returns lower-case full_name to node_id for every repository
// an installation token can access. A partial or malformed list is an error.
func ListInstallationRepositories(ctx context.Context, client *http.Client, baseURL, token string) (map[string]string, error) {
	repos := map[string]string{}
	total := -1
	for page := 1; page <= publishGrantMaxPages; page++ {
		var response struct {
			TotalCount   *int `json:"total_count"`
			Repositories []struct {
				FullName string `json:"full_name"`
				NodeID   string `json:"node_id"`
			} `json:"repositories"`
		}
		url := baseURL + "/installation/repositories?per_page=" + strconv.Itoa(publishGrantPageSize) + "&page=" + strconv.Itoa(page)
		if err := getInstallationPage(ctx, client, url, token, &response); err != nil {
			return nil, err
		}
		if response.TotalCount == nil || *response.TotalCount < 0 || (total >= 0 && *response.TotalCount != total) {
			return nil, errInstallationRepos
		}
		total = *response.TotalCount
		if total > publishGrantMaxPages*publishGrantPageSize {
			return nil, errInstallationRepos
		}
		for _, r := range response.Repositories {
			name := strings.ToLower(r.FullName)
			if name == "" || r.NodeID == "" || repos[name] != "" {
				return nil, errInstallationRepos
			}
			repos[name] = r.NodeID
		}
		if len(repos) == total {
			return repos, nil
		}
		if len(repos) > total || len(response.Repositories) == 0 {
			break
		}
	}
	return nil, errInstallationRepos
}

func getInstallationPage(ctx context.Context, client *http.Client, url, token string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, githubTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return errInstallationRepos
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return errInstallationRepos
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errInstallationRepos
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, publishGrantPageLimit+1))
	if err != nil || len(raw) > publishGrantPageLimit || json.Unmarshal(raw, out) != nil {
		return errInstallationRepos
	}
	return nil
}
