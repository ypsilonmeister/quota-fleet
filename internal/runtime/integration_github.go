package runtime

import (
	"context"
	"encoding/json"
	"strings"
)

// GitHub reads and the one mutation of the integration queue (docs/30). readPR and the
// publish step are not touched. There is no merge request anywhere.

const (
	integrationPRQuery = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){id defaultBranchRef{name} pullRequest(number:$number){id number state isDraft headRefOid baseRefName}}}`
	// Only the integration target asks for mergeable: GitHub computes it on demand.
	integrationTargetQuery = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){id defaultBranchRef{name target{oid}} pullRequest(number:$number){id number state isDraft headRefOid baseRefName mergeable}}}`
	integrationFilesQuery  = `query($owner:String!,$name:String!,$number:Int!,$cursor:String){repository(owner:$owner,name:$name){id pullRequest(number:$number){files(first:100,after:$cursor){totalCount pageInfo{hasNextPage endCursor} nodes{path}}}}}`
	convertToDraftMutation = `mutation($id:ID!){convertPullRequestToDraft(input:{pullRequestId:$id}){pullRequest{id}}}`

	maxActualFiles = 3000
)

type queuedRepository struct {
	ID               string
	DefaultBranchRef *struct {
		Name   string
		Target struct{ OID string }
	}
	PR *struct {
		ID        string
		Number    int
		State     string
		IsDraft   *bool
		Head      string `json:"headRefOid"`
		Base      string `json:"baseRefName"`
		Mergeable string
	} `json:"pullRequest"`
}

type prVariables struct {
	Owner  string  `json:"owner"`
	Name   string  `json:"name"`
	Number int     `json:"number"`
	Cursor *string `json:"cursor,omitempty"`
}

func repoVariables(repo string, pr int, cursor *string) prVariables {
	owner, name, _ := strings.Cut(repo, "/")
	return prVariables{owner, name, pr, cursor}
}

// readQueued returns the pull request, or an error code.
func (c *githubPublishClient) readQueued(ctx context.Context, token, query, repo, repoID string, pr int) (*queuedRepository, string) {
	var response graphqlResponse[struct{ Repository *queuedRepository }]
	if outcome := c.post(ctx, "/graphql", token, graphqlRequest[prVariables]{query, repoVariables(repo, pr, nil)}, &response); outcome != githubOK {
		return nil, "github_unavailable"
	}
	r := response.Data.Repository
	switch {
	case len(response.Errors) != 0 || r == nil || r.DefaultBranchRef == nil || r.DefaultBranchRef.Name == "" || r.PR == nil:
		return nil, "invalid_response"
	case r.ID != repoID:
		return nil, "repository_mismatch"
	case r.PR.ID == "" || r.PR.Number != pr || r.PR.IsDraft == nil || !githubHeadPattern.MatchString(r.PR.Head) || r.PR.Base == "" ||
		(r.PR.State != "OPEN" && r.PR.State != "CLOSED" && r.PR.State != "MERGED"):
		return nil, "invalid_response"
	case query == integrationTargetQuery && !githubHeadPattern.MatchString(r.DefaultBranchRef.Target.OID):
		return nil, "invalid_response"
	}
	return r, ""
}

// changedFiles lists the files of a pull request. ok is false when they cannot all be read.
func (c *githubPublishClient) changedFiles(ctx context.Context, token, repo, repoID string, pr int) ([]string, bool) {
	var (
		out    []string
		cursor *string
	)
	for len(out) <= maxActualFiles {
		var response graphqlResponse[struct {
			Repository *struct {
				ID          string
				PullRequest *struct {
					Files *struct {
						TotalCount int
						PageInfo   struct {
							HasNextPage bool
							EndCursor   string
						}
						Nodes []struct{ Path string }
					}
				}
			}
		}]
		if c.postLimit(ctx, "/graphql", token, graphqlRequest[prVariables]{integrationFilesQuery, repoVariables(repo, pr, cursor)}, &response, githubPRReadLimit) != githubOK {
			return nil, false
		}
		r := response.Data.Repository
		if len(response.Errors) != 0 || r == nil || r.ID != repoID || r.PullRequest == nil || r.PullRequest.Files == nil {
			return nil, false
		}
		files := r.PullRequest.Files
		if files.TotalCount > maxActualFiles {
			return nil, false
		}
		for _, n := range files.Nodes {
			out = append(out, n.Path)
		}
		if !files.PageInfo.HasNextPage {
			return out, len(out) == files.TotalCount
		}
		next := files.PageInfo.EndCursor
		if next == "" || (cursor != nil && next == *cursor) {
			return nil, false
		}
		cursor = &next
	}
	return nil, false
}

func (c *githubPublishClient) convertToDraft(ctx context.Context, token, node string) githubOutcome {
	type variables struct {
		ID string `json:"id"`
	}
	var response graphqlResponse[struct {
		ConvertPullRequestToDraft *struct{ PullRequest *struct{ ID string } }
	}]
	result := c.post(ctx, "/graphql", token, graphqlRequest[variables]{convertToDraftMutation, variables{node}}, &response)
	if result != githubOK {
		return result
	}
	if len(response.Errors) != 0 {
		var graphErr struct{ Type string }
		if json.Unmarshal(response.Errors[0], &graphErr) == nil {
			switch graphErr.Type {
			case "FORBIDDEN", "UNPROCESSABLE", "NOT_FOUND":
				return githubRejected
			}
		}
		return githubInvalid
	}
	m := response.Data.ConvertPullRequestToDraft
	if m == nil || m.PullRequest == nil || m.PullRequest.ID != node {
		return githubInvalid
	}
	return githubOK
}
