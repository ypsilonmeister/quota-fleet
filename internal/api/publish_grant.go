package api

import (
	"context"
	"net/http"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
)

const (
	publishDisabledMessage = "publish is not enabled on this server"
	publishTokenMessage    = "publish requires a named token with register and publish scopes"
)

// publishRefusal returns the local reason the named token cannot publish, or "".
func (s *Server) publishRefusal(owner string) string {
	switch {
	case s.cfg == nil || !s.cfg.Chains.Publish.Enabled || s.publishGrants == nil:
		return publishDisabledMessage
	case !s.cfg.PublishTokenAllowed(owner):
		return publishTokenMessage
	}
	return ""
}

// resolvePublishGrant asks GitHub for the node ID of repo. A non-zero status refuses.
// Callers check publishRefusal first.
func (s *Server) resolvePublishGrant(ctx context.Context, repo string) (repoID string, status int, msg string) {
	grant := s.publishGrants.ResolvePublishRepo(ctx, repo)
	switch {
	case grant.Status == chain.PublishGrantOK && grant.RepoID != "":
		return grant.RepoID, 0, ""
	case grant.Status == chain.PublishGrantNotInstalled:
		return "", http.StatusForbidden, "publish is not authorized for this repository: the publish GitHub App is not installed on " + repo
	}
	return "", http.StatusServiceUnavailable, "publish authorization could not be verified: GitHub App installation repositories are unavailable; retry later"
}
