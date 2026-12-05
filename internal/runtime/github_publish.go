package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

const githubAPI = "https://api.github.com"
const githubTimeout = 10 * time.Second

type githubPublishClient struct {
	http     *http.Client
	settings config.ChainPublishConfig
}

func newGitHubPublishClient(cfg *config.Config) *githubPublishClient {
	// Keep the destination independent of the environment and reject redirects.
	c := &githubPublishClient{http: NewGitHubHTTPClient(0)}
	if cfg != nil {
		c.settings = cfg.Chains.Publish
	}
	return c
}

type githubOutcome int

const (
	githubOK githubOutcome = iota
	githubRetryable
	githubInvalid
	githubRejected
)

func (c *githubPublishClient) post(ctx context.Context, path, token string, payload, out any) githubOutcome {
	ctx, cancel := context.WithTimeout(ctx, githubTimeout)
	defer cancel()
	body, err := json.Marshal(payload)
	if err != nil {
		return githubInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, githubAPI+path, bytes.NewReader(body))
	if err != nil {
		return githubInvalid
	}
	// A non-rewindable body suppresses the transport's stale-connection retry.
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.http.Do(req)
	if err != nil {
		return githubRetryable
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 429 || resp.StatusCode >= 500:
		return githubRetryable
	case resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 || resp.StatusCode == 422:
		return githubRejected
	case resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated:
		return githubInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil {
		return githubRetryable
	}
	if len(raw) > 65536 || json.Unmarshal(raw, out) != nil {
		return githubInvalid
	}
	return githubOK
}

func (c *githubPublishClient) installationToken(ctx context.Context, repo string) string {
	return c.installationTokenWith(ctx, repo, map[string]string{"pull_requests": "write", "contents": "write"})
}

// appJWT signs a short-lived GitHub App token; "" when the key cannot be used.
func appJWT(appID int64, keyFile string) string {
	jwt, err := SignGitHubAppJWT(appID, keyFile, time.Now())
	if err != nil {
		return ""
	}
	return jwt
}

// installationTokenWith requests an installation token limited to permissions
// (a resume reads with pull_requests/metadata read only).
func (c *githubPublishClient) installationTokenWith(ctx context.Context, repo string, permissions map[string]string) string {
	s := c.settings
	if s.AppID <= 0 || s.InstallationID <= 0 || !filepath.IsAbs(s.PrivateKeyFile) {
		return ""
	}
	jwt := appJWT(s.AppID, s.PrivateKeyFile)
	if jwt == "" {
		return ""
	}
	var response struct{ Token string }
	_, name, ok := strings.Cut(repo, "/")
	if !ok {
		return ""
	}
	path := "/app/installations/" + strconv.FormatInt(s.InstallationID, 10) + "/access_tokens"
	request := struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}{[]string{name}, permissions}
	if c.post(ctx, path, jwt, request, &response) != githubOK {
		return ""
	}
	return response.Token
}

type githubPR struct {
	ID     string
	Number int
	State  string
	Head   string `json:"headRefOid"`
	Draft  *bool  `json:"isDraft"`
}

type githubRepository struct {
	ID string
	PR *githubPR `json:"pullRequest"`
}

type graphqlRequest[T any] struct {
	Query     string `json:"query"`
	Variables T      `json:"variables"`
}

type graphqlResponse[T any] struct {
	Data   T                 `json:"data"`
	Errors []json.RawMessage `json:"errors"`
}

var githubHeadPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (c *githubPublishClient) readPR(ctx context.Context, token, repo string, pr int) (*githubRepository, bool) {
	owner, name, _ := strings.Cut(repo, "/")
	variables := struct {
		Owner  string `json:"owner"`
		Name   string `json:"name"`
		Number int    `json:"number"`
	}{owner, name, pr}
	request := graphqlRequest[struct {
		Owner  string `json:"owner"`
		Name   string `json:"name"`
		Number int    `json:"number"`
	}]{`query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){id pullRequest(number:$number){id number state headRefOid isDraft}}}`, variables}
	for i := 0; i < 3; i++ {
		var response graphqlResponse[struct{ Repository *githubRepository }]
		outcome := c.post(ctx, "/graphql", token, request, &response)
		if outcome == githubOK && len(response.Errors) == 0 {
			r := response.Data.Repository
			if r == nil || r.ID == "" {
				return nil, false
			}
			if p := r.PR; p == nil || p.ID == "" || p.Number <= 0 || p.State == "" || !githubHeadPattern.MatchString(p.Head) || p.Draft == nil {
				return nil, false
			}
			return r, true
		}
		if outcome != githubRetryable || i == 2 {
			break
		}
		timer := time.NewTimer(time.Duration(i+1) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false
		case <-timer.C:
		}
	}
	return nil, false
}

func (c *githubPublishClient) markReady(ctx context.Context, token, node string) githubOutcome {
	type variables struct {
		ID string `json:"id"`
	}
	var response graphqlResponse[struct {
		MarkPullRequestReadyForReview *struct{ PullRequest *struct{ ID string } }
	}]
	result := c.post(ctx, "/graphql", token, graphqlRequest[variables]{
		`mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{id}}}`,
		variables{node},
	}, &response)
	if result != githubOK {
		return result
	}
	if len(response.Errors) != 0 {
		if response.Data.MarkPullRequestReadyForReview == nil {
			var graphErr struct{ Type string }
			if json.Unmarshal(response.Errors[0], &graphErr) == nil {
				switch graphErr.Type {
				case "FORBIDDEN", "UNPROCESSABLE", "NOT_FOUND":
					return githubRejected
				}
			}
		}
		return githubInvalid
	}
	m := response.Data.MarkPullRequestReadyForReview
	if m == nil || m.PullRequest == nil || m.PullRequest.ID != node {
		return githubInvalid
	}
	return githubOK
}
