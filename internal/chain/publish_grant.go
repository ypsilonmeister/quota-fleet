package chain

import "context"

// PublishGrantStatus says whether the publish GitHub App reaches a repository.
type PublishGrantStatus int

const (
	PublishGrantOK PublishGrantStatus = iota
	// PublishGrantNotInstalled: the repository list was read and lacks the repository.
	PublishGrantNotInstalled
	// PublishGrantUnavailable: the question could not be answered.
	PublishGrantUnavailable
)

// PublishGrant is the answer of a PublishGrantResolver.
type PublishGrant struct {
	Status PublishGrantStatus
	RepoID string // GraphQL node ID, set only when Status is PublishGrantOK
}

// PublishGrantResolver resolves a lower-case owner/repo against the publish App installation.
type PublishGrantResolver interface {
	ResolvePublishRepo(ctx context.Context, repo string) PublishGrant
}
