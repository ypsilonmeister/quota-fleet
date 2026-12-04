package runtime

import (
	"context"
	"fmt"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// ResumePRReader implements chain.PRReader with a read-only GitHub App installation token
// (pull_requests:read, metadata:read), used by POST /chains/{id}/resume (Issue #104).
type ResumePRReader struct{ client *githubPublishClient }

// NewResumePRReader builds the reader from cfg.Chains.Publish.
func NewResumePRReader(cfg *config.Config) *ResumePRReader {
	return &ResumePRReader{client: newGitHubPublishClient(cfg)}
}

// ReadPR reads one pull request.
func (r *ResumePRReader) ReadPR(ctx context.Context, repo string, pr int) (chain.PRState, error) {
	token := r.client.installationTokenWith(ctx, repo, map[string]string{"pull_requests": "read", "metadata": "read"})
	if token == "" {
		return chain.PRState{}, fmt.Errorf("%w: no installation token", chain.ErrPRUnavailable)
	}
	res, ok := r.client.readPR(ctx, token, repo, pr)
	if !ok || res == nil || res.PR == nil || res.PR.Draft == nil {
		return chain.PRState{}, chain.ErrPRUnavailable
	}
	return chain.PRState{RepoID: res.ID, Number: res.PR.Number, State: res.PR.State, Head: res.PR.Head, Draft: *res.PR.Draft}, nil
}
