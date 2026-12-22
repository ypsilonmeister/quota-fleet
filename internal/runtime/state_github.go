package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

// maxStateResponseBytes bounds one GitHub response of a state check.
const maxStateResponseBytes = 64 << 10

// stateQueryV1 is fixed: declared values only ever travel as typed variables.
const stateQueryV1 = `query($owner:String!,$name:String!,$number:Int!,$withPR:Boolean!,$ref:String!,$withRef:Boolean!){repository(owner:$owner,name:$name){id pullRequest(number:$number)@include(if:$withPR){number state isDraft headRefOid headRefName mergeable headRepository{id}} ref(qualifiedName:$ref)@include(if:$withRef){name prefix target{__typename oid}}}}`

type stateQueryVariables struct {
	Owner   string `json:"owner"`
	Name    string `json:"name"`
	Number  int    `json:"number"`
	WithPR  bool   `json:"withPR"`
	Ref     string `json:"ref"`
	WithRef bool   `json:"withRef"`
}

// stateGitHub is the read-only client of the state checks (docs/25). It takes only typed
// values: no workspace, git configuration, shell or ambient credential is involved.
type stateGitHub struct {
	http     *http.Client
	settings config.StateChecksConfig
	now      func() time.Time
}

func newStateGitHub(cfg *config.Config) *stateGitHub {
	c := &stateGitHub{
		now:  time.Now,
		http: NewGitHubHTTPClient(0),
	}
	if cfg != nil {
		c.settings = cfg.StateChecks
	}
	return c
}

type stateResponse struct {
	status     int
	header     http.Header
	body       []byte
	failure    statecheck.Reason
	retryAfter time.Duration
}

// retryHint reads the wait GitHub asked for; zero when it gave none.
func (c *stateGitHub) retryHint(h http.Header) time.Duration {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 32); err == nil && n >= 0 {
			return time.Duration(n) * time.Second
		}
		if t, err := http.ParseTime(v); err == nil {
			return max(t.Sub(c.now()), 0)
		}
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if n, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(time.Unix(n, 0).Sub(c.now()), 0)
		}
	}
	return 0
}

func transportFailure(err error) statecheck.Reason {
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return statecheck.ReasonTimeout
	}
	return statecheck.ReasonNetwork
}

func (c *stateGitHub) post(ctx context.Context, path, token string, payload any) stateResponse {
	ctx, cancel := context.WithTimeout(ctx, statecheck.RequestTimeout)
	defer cancel()
	body, err := json.Marshal(payload)
	if err != nil {
		return stateResponse{failure: statecheck.ReasonResponseInvalid}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, githubAPI+path, bytes.NewReader(body))
	if err != nil {
		return stateResponse{failure: statecheck.ReasonResponseInvalid}
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.http.Do(req)
	if err != nil {
		return stateResponse{failure: transportFailure(err)}
	}
	defer resp.Body.Close()
	out := stateResponse{status: resp.StatusCode, header: resp.Header, retryAfter: c.retryHint(resp.Header)}
	limited := resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0"
	switch code := resp.StatusCode; {
	case code == http.StatusTooManyRequests || (code == http.StatusForbidden && limited):
		out.failure = statecheck.ReasonRateLimited
	case code >= 500:
		out.failure = statecheck.ReasonServer
	case code == http.StatusUnauthorized:
		out.failure = statecheck.ReasonAuth
	case code == http.StatusForbidden:
		out.failure = statecheck.ReasonForbidden
	case code == http.StatusNotFound:
		// GitHub hides missing permissions behind 404: never "the target is absent".
		out.failure = statecheck.ReasonRepoUnconfirmed
	case code != http.StatusOK && code != http.StatusCreated:
		out.failure = statecheck.ReasonResponseInvalid
	default:
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxStateResponseBytes+1))
		switch {
		case err != nil:
			out.failure = transportFailure(err)
		case len(raw) > maxStateResponseBytes:
			out.failure = statecheck.ReasonResponseInvalid
		default:
			out.body = raw
		}
	}
	return out
}

// token requests an installation token limited to reading one repository.
func (c *stateGitHub) token(ctx context.Context, repo string) (string, statecheck.Observation) {
	// appWide holds until the failure is known to concern one repository only.
	appWide := true
	fail := func(reason statecheck.Reason, r stateResponse) (string, statecheck.Observation) {
		return "", statecheck.Observation{Failure: reason, HTTPStatus: r.status, RetryAfter: r.retryAfter,
			AppWide: appWide}
	}
	s := c.settings
	_, name, ok := strings.Cut(repo, "/")
	if !ok || s.AppID <= 0 || s.InstallationID <= 0 || !filepath.IsAbs(s.PrivateKeyFile) {
		return fail(statecheck.ReasonAuth, stateResponse{})
	}
	jwt := appJWT(s.AppID, s.PrivateKeyFile)
	if jwt == "" {
		return fail(statecheck.ReasonAuth, stateResponse{})
	}
	r := c.post(ctx, "/app/installations/"+strconv.FormatInt(s.InstallationID, 10)+"/access_tokens", jwt, struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}{[]string{name}, map[string]string{"pull_requests": "read", "contents": "read", "metadata": "read"}})
	if r.failure != "" {
		if r.failure.Retryable() {
			return fail(r.failure, r)
		}
		appWide = r.status == http.StatusUnauthorized
		return fail(statecheck.ReasonAuth, r)
	}
	appWide = false
	var response struct{ Token string }
	if json.Unmarshal(r.body, &response) != nil || response.Token == "" {
		return fail(statecheck.ReasonResponseInvalid, r)
	}
	return response.Token, statecheck.Observation{}
}

// observe runs the fixed query for one repository, optionally reading a PR (number > 0)
// and a branch ref in the same request.
func (c *stateGitHub) observe(ctx context.Context, token, repo string, number int, branch string) statecheck.Observation {
	owner, name, _ := strings.Cut(repo, "/")
	v := stateQueryVariables{Owner: owner, Name: name, Number: max(number, 1), WithPR: number > 0,
		Ref: "refs/heads/" + branch, WithRef: branch != ""}
	r := c.post(ctx, "/graphql", token, graphqlRequest[stateQueryVariables]{stateQueryV1, v})
	if r.failure != "" {
		return statecheck.Observation{Failure: r.failure, HTTPStatus: r.status, RetryAfter: r.retryAfter,
			AppWide: r.failure.Retryable()}
	}
	o := parseStateResponse(r.body, v.WithPR, v.WithRef)
	o.HTTPStatus = r.status
	if o.Failure == statecheck.ReasonRateLimited {
		o.RetryAfter, o.AppWide = r.retryAfter, true
	}
	return o
}

func parseStateResponse(body []byte, withPR, withRef bool) statecheck.Observation {
	invalid := statecheck.Observation{Failure: statecheck.ReasonResponseInvalid}
	var response struct {
		Data *struct {
			Repository *struct {
				ID          string          `json:"id"`
				PullRequest json.RawMessage `json:"pullRequest"`
				Ref         json.RawMessage `json:"ref"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Type string `json:"type"`
			Path []any  `json:"path"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &response) != nil {
		return invalid
	}
	var o statecheck.Observation
	var repo = response.Data
	prNotFound := false
	for _, e := range response.Errors {
		switch {
		case e.Type == "RATE_LIMITED":
			return statecheck.Observation{Failure: statecheck.ReasonRateLimited}
		case e.Type == "FORBIDDEN":
			return statecheck.Observation{Failure: statecheck.ReasonForbidden}
		case e.Type == "NOT_FOUND" && (repo == nil || repo.Repository == nil):
			return statecheck.Observation{Failure: statecheck.ReasonRepoUnconfirmed}
		case e.Type == "NOT_FOUND" && withPR && slices.Equal(e.Path, []any{"repository", "pullRequest"}):
			prNotFound = true
		default:
			return invalid
		}
	}
	if repo == nil || repo.Repository == nil || repo.Repository.ID == "" {
		return invalid
	}
	r := repo.Repository
	o.RepoID, o.Partial = r.ID, len(response.Errors) > 0
	null := func(raw json.RawMessage) bool { return string(raw) == "null" }
	if withPR {
		switch {
		case null(r.PullRequest) && prNotFound:
			o.PRMissing = true
		case len(r.PullRequest) == 0 || null(r.PullRequest) || prNotFound:
			return invalid
		default:
			var p struct {
				Number         int
				State          string
				IsDraft        *bool
				HeadRefOid     string
				HeadRefName    string
				Mergeable      string
				HeadRepository *struct{ ID string }
			}
			if json.Unmarshal(r.PullRequest, &p) != nil || p.Number <= 0 || p.IsDraft == nil ||
				!slices.Contains([]string{"OPEN", "CLOSED", "MERGED"}, p.State) ||
				!slices.Contains([]string{"MERGEABLE", "CONFLICTING", "UNKNOWN"}, p.Mergeable) ||
				!statecheck.ValidSHA(p.HeadRefOid) || len(p.HeadRefName) > 255 {
				return invalid
			}
			o.PR = &statecheck.PullRequest{Number: p.Number, State: p.State, IsDraft: *p.IsDraft,
				HeadSHA: p.HeadRefOid, HeadBranch: p.HeadRefName, Mergeable: p.Mergeable}
			if p.HeadRepository != nil && len(p.HeadRepository.ID) <= 128 {
				o.PR.HeadRepoID = p.HeadRepository.ID
			}
		}
	}
	if withRef {
		switch {
		case len(r.Ref) == 0:
			return invalid
		case null(r.Ref):
			o.RefMissing = true
		default:
			var ref struct {
				Name   string
				Prefix string
				Target *struct {
					Typename string `json:"__typename"`
					Oid      string
				}
			}
			if json.Unmarshal(r.Ref, &ref) != nil || ref.Target == nil || len(ref.Name) > 255 || len(ref.Prefix) > 255 ||
				!slices.Contains([]string{"Commit", "Tag", "Tree", "Blob"}, ref.Target.Typename) || !statecheck.ValidSHA(ref.Target.Oid) {
				return invalid
			}
			o.Ref = &statecheck.Ref{Name: ref.Name, Prefix: ref.Prefix, TargetType: ref.Target.Typename, SHA: ref.Target.Oid}
		}
	}
	return o
}
