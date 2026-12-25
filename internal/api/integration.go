package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/integration"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// The integration queue and the path overlaps (docs/30). There is no merge route.

// IntegrationEntryDTO is one queued pull request.
type IntegrationEntryDTO struct {
	ID                   int64      `json:"id"`
	PR                   int        `json:"pr"`
	State                string     `json:"state"`
	Reason               string     `json:"reason,omitempty"`
	Revision             int        `json:"revision"`
	Position             int64      `json:"position"`
	OriginRunID          string     `json:"origin_run_id"`
	LastPublishRunID     string     `json:"last_publish_run_id"`
	Attempt              int        `json:"attempt,omitempty"`
	AttemptPhase         string     `json:"attempt_phase,omitempty"`
	AttemptRunID         string     `json:"attempt_run_id,omitempty"`
	AutoAttempts         int        `json:"auto_attempts"`
	HeadSHA              string     `json:"head_sha,omitempty"`
	BaseSHA              string     `json:"base_sha,omitempty"`
	Mergeable            string     `json:"mergeable,omitempty"`
	WorktreeAllocationID string     `json:"worktree_allocation_id,omitempty"`
	CheckedAt            *time.Time `json:"checked_at,omitempty"`
	LastError            string     `json:"last_error,omitempty"`
	// BaseCombination is "unverified": no conflict does not mean the combination works.
	BaseCombination string `json:"base_combination,omitempty"`
}

// IntegrationRepositoryDTO is the queue of one repository.
type IntegrationRepositoryDTO struct {
	Repo    string                 `json:"repo"`
	Enabled bool                   `json:"enabled"`
	Target  *IntegrationEntryDTO   `json:"target"`
	Next    *IntegrationEntryDTO   `json:"next"`
	Waiting []*IntegrationEntryDTO `json:"waiting"`
	Parked  []*IntegrationEntryDTO `json:"parked"`
}

// IntegrationResponse is GET /integration.
type IntegrationResponse struct {
	Repositories []*IntegrationRepositoryDTO `json:"repositories"`
}

// IntegrationChangeRequest is the body of the change routes. before and last are for move.
type IntegrationChangeRequest struct {
	Revision int   `json:"revision"`
	Before   int64 `json:"before,omitempty"`
	Last     bool  `json:"last,omitempty"`
}

// PredictedPathsDTO is the declaration in effect for a run. Source "" means undeclared.
type PredictedPathsDTO struct {
	Source string   `json:"source,omitempty"`
	Paths  []string `json:"paths,omitempty"`
	// Stale: a later design revision declared nothing usable.
	Stale bool `json:"stale,omitempty"`
	// Status and Reason are of the latest design declaration.
	Status string `json:"status,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// PathComparisonDTO compares a declaration with the files of the pull request.
type PathComparisonDTO struct {
	Declared          int `json:"declared"`
	DeclaredChanged   int `json:"declared_changed"`
	UndeclaredChanged int `json:"undeclared_changed"`
}

// PathOverlapDTO is one path shared with another piece of work.
type PathOverlapDTO struct {
	Path   string `json:"path"`
	RunID  string `json:"run_id"`
	PR     int    `json:"pr,omitempty"`
	Source string `json:"source"`
}

// PathMemberDTO is one subject of an overlap group.
type PathMemberDTO struct {
	Subject string `json:"subject"`
	RunID   string `json:"run_id"`
	PR      int    `json:"pr,omitempty"`
	Title   string `json:"title"`
	Source  string `json:"source,omitempty"`
	Stale   bool   `json:"stale,omitempty"`
}

// PathGroupDTO lists everything that touches one shared path.
type PathGroupDTO struct {
	Path    string          `json:"path"`
	Count   int             `json:"count"`
	Members []PathMemberDTO `json:"members"`
}

// PathRepositoryDTO is the overlaps of one repository.
type PathRepositoryDTO struct {
	Repo       string          `json:"repo"`
	Groups     []PathGroupDTO  `json:"groups"`
	Undeclared []PathMemberDTO `json:"undeclared"`
}

// PathOverlapsResponse is GET /path-overlaps.
type PathOverlapsResponse struct {
	RefreshedAt  string              `json:"refreshed_at,omitempty"`
	Repositories []PathRepositoryDTO `json:"repositories"`
}

func (s *Server) integrationEntryDTO(ctx context.Context, e *store.IntegrationEntry) (*IntegrationEntryDTO, error) {
	out := &IntegrationEntryDTO{ID: e.ID, PR: e.PR, State: e.State, Reason: e.Reason, Revision: e.Revision, Position: e.Position,
		OriginRunID: e.OriginRunID, LastPublishRunID: e.LastPublishRunID, AutoAttempts: e.AutoAttempts, HeadSHA: e.HeadSHA,
		BaseSHA: e.BaseSHA, Mergeable: e.Mergeable, WorktreeAllocationID: e.WorktreeAllocationID, LastError: e.LastError}
	if !e.CheckedAt.IsZero() {
		out.CheckedAt = &e.CheckedAt
	}
	if e.State == integration.StateMergeable {
		out.BaseCombination = "unverified"
	}
	a, err := s.store.LatestIntegrationAttempt(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	if a != nil {
		out.Attempt, out.AttemptPhase, out.AttemptRunID = a.Attempt, a.Phase, a.RunID
	}
	return out, nil
}

func (s *Server) handleIntegration(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	filter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("repo")))
	entries, err := s.store.ListIntegrationEntries(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read the integration queue")
		return
	}
	enabled := s.cfg.IntegrationRepositories()
	repos := map[string]*IntegrationRepositoryDTO{}
	repo := func(name string) *IntegrationRepositoryDTO {
		if repos[name] == nil {
			repos[name] = &IntegrationRepositoryDTO{Repo: name, Enabled: slices.Contains(enabled, name),
				Waiting: []*IntegrationEntryDTO{}, Parked: []*IntegrationEntryDTO{}}
		}
		return repos[name]
	}
	for _, name := range enabled {
		repo(name)
	}
	for _, e := range entries {
		dto, err := s.integrationEntryDTO(ctx, e)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not read the integration queue")
			return
		}
		q := repo(e.Repo)
		switch e.State {
		case integration.StateWaiting:
			q.Waiting = append(q.Waiting, dto)
		case integration.StateParked:
			q.Parked = append(q.Parked, dto)
		default:
			q.Target = dto
		}
	}
	out := IntegrationResponse{Repositories: []*IntegrationRepositoryDTO{}}
	for name, q := range repos {
		if filter != "" && filter != name {
			continue
		}
		if len(q.Waiting) > 0 {
			q.Next = q.Waiting[0]
		}
		out.Repositories = append(out.Repositories, q)
	}
	slices.SortFunc(out.Repositories, func(a, b *IntegrationRepositoryDTO) int { return strings.Compare(a.Repo, b.Repo) })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleIntegrationChange(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid entry id")
			return
		}
		var req IntegrationChangeRequest
		if err := decodeJSON(w, r, &req, false); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Revision <= 0 {
			writeError(w, http.StatusBadRequest, "revision is required")
			return
		}
		var e *store.IntegrationEntry
		switch op {
		case "move":
			if (req.Before > 0) == req.Last {
				writeError(w, http.StatusBadRequest, "move needs exactly one of before and last")
				return
			}
			e, err = s.store.MoveIntegrationEntry(ctx, id, req.Revision, req.Before)
		case "park":
			e, err = s.store.ParkIntegrationEntry(ctx, id, req.Revision)
		case "retry":
			e, err = s.store.RetryIntegrationEntry(ctx, id, req.Revision)
		default:
			e, err = s.store.WithdrawIntegrationEntry(ctx, id, req.Revision)
		}
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusNotFound, err.Error())
			return
		case errors.Is(err, store.ErrConflict):
			writeError(w, http.StatusConflict, err.Error())
			return
		case errors.Is(err, store.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, err.Error())
			return
		case err != nil:
			writeError(w, http.StatusInternalServerError, "could not change the integration queue")
			return
		}
		dto, err := s.integrationEntryDTO(ctx, e)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not read the integration queue")
			return
		}
		writeJSON(w, http.StatusOK, dto)
	}
}

func (s *Server) handlePathOverlaps(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	filter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("repo")))
	fail := func() { writeError(w, http.StatusInternalServerError, "could not read path overlaps") }
	out := PathOverlapsResponse{Repositories: []PathRepositoryDTO{}}
	out.RefreshedAt, _ = s.store.GetMeta(ctx, store.MetaKeyPathOverlapsRefreshed)
	repoIDs, err := s.store.ListOverlapRepoIDs(ctx)
	if err != nil {
		fail()
		return
	}
	for _, repoID := range repoIDs {
		subjects, err := s.store.ListPathSubjects(ctx, repoID)
		if err != nil {
			fail()
			return
		}
		rows, err := s.store.ListPathOverlaps(ctx, repoID)
		if err != nil {
			fail()
			return
		}
		repo := PathRepositoryDTO{Groups: []PathGroupDTO{}, Undeclared: []PathMemberDTO{}}
		members := map[string]PathMemberDTO{}
		for _, sub := range subjects {
			run, err := s.store.GetChainRun(ctx, sub.RunID)
			if err != nil {
				fail()
				return
			}
			if def, err := chain.DecodeStored(run.DefinitionJSON); err == nil {
				repo.Repo = def.PublishRepo
			}
			m := PathMemberDTO{Subject: sub.ID, RunID: sub.RunID, PR: sub.PR, Title: run.Title, Source: sub.Source, Stale: sub.Stale}
			members[sub.ID] = m
			if sub.Source == "" {
				repo.Undeclared = append(repo.Undeclared, m)
			}
		}
		if filter != "" && filter != repo.Repo {
			continue
		}
		byPath := map[string][]string{}
		for _, o := range rows {
			byPath[o.Path] = append(byPath[o.Path], o.SubjectA, o.SubjectB)
		}
		paths := make([]string, 0, len(byPath))
		for p := range byPath {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		for _, p := range paths {
			ids := byPath[p]
			slices.Sort(ids)
			g := PathGroupDTO{Path: p, Members: []PathMemberDTO{}}
			for _, id := range slices.Compact(ids) {
				m, ok := members[id]
				if !ok { // cleared at the next refresh
					m = PathMemberDTO{Subject: id, RunID: id}
				}
				g.Members = append(g.Members, m)
			}
			g.Count = len(g.Members)
			repo.Groups = append(repo.Groups, g)
		}
		out.Repositories = append(out.Repositories, repo)
	}
	writeJSON(w, http.StatusOK, out)
}

// addPathPrediction adds the declaration of a run and what it shares with other work.
func (s *Server) addPathPrediction(ctx context.Context, out *ChainDetailResponse, run *store.ChainRun) error {
	if run.PublishRepoID == "" {
		return nil
	}
	subjects, err := s.store.ListPathSubjects(ctx, run.PublishRepoID)
	if err != nil {
		return err
	}
	members := []string{run.ID}
	bySubject := map[string]integration.Subject{}
	own := ""
	for _, sub := range subjects {
		bySubject[sub.ID] = sub
		if slices.Contains(sub.Members, run.ID) {
			own, members = sub.ID, sub.Members
		}
	}
	rows, err := s.store.ListChainPredictedPaths(ctx, run.ID)
	if err != nil {
		return err
	}
	dto := &PredictedPathsDTO{}
	dto.Source, dto.Paths, dto.Stale = store.EffectiveDeclaration(rows)
	for _, p := range rows {
		if p.Source == integration.SourceDesign {
			dto.Status, dto.Reason = p.Status, p.Reason
		}
	}
	out.PredictedPaths = dto
	// What was declared before the pull request existed, against what it changed.
	var declared, actual []string
	for _, id := range members {
		memberRows, err := s.store.ListChainPredictedPaths(ctx, id)
		if err != nil {
			return err
		}
		var planned []store.ChainPredictedPaths
		for _, p := range memberRows {
			if p.Source != integration.SourceActual {
				planned = append(planned, p)
			} else if p.Status == store.ChainArtifactCaptured {
				actual = p.Paths
			}
		}
		if _, paths, _ := store.EffectiveDeclaration(planned); len(paths) > 0 {
			declared = paths
		}
	}
	if len(declared) > 0 && actual != nil {
		hit, undeclared := integration.Compare(declared, actual)
		out.PathComparison = &PathComparisonDTO{Declared: len(declared), DeclaredChanged: hit, UndeclaredChanged: undeclared}
	}
	if own == "" {
		return nil
	}
	overlaps, err := s.store.ListPathOverlaps(ctx, run.PublishRepoID)
	if err != nil {
		return err
	}
	for _, o := range overlaps {
		other := ""
		switch own {
		case o.SubjectA:
			other = o.SubjectB
		case o.SubjectB:
			other = o.SubjectA
		default:
			continue
		}
		sub := bySubject[other]
		out.PathOverlaps = append(out.PathOverlaps, PathOverlapDTO{Path: o.Path, RunID: sub.RunID, PR: sub.PR, Source: sub.Source})
	}
	out.PathOverlapsRefreshed, _ = s.store.GetMeta(ctx, store.MetaKeyPathOverlapsRefreshed)
	return nil
}
