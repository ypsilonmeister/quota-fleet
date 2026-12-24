package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/integration"
)

// Predicted paths and their overlaps between chain runs (docs/30, Issue #230). They only
// warn: nothing here holds, orders or rejects a run.

// MetaKeyPathOverlapsRefreshed is the time of the last overlap refresh of the Chain Driver.
const MetaKeyPathOverlapsRefreshed = "path_overlaps_refreshed_at"

// ChainPredictedPaths is one declaration of the files a run touches. Status uses the
// ChainArtifact statuses.
type ChainPredictedPaths struct {
	RunID      string
	Seq        int
	Source     string
	Status     string
	Reason     string
	Paths      []string
	CapturedAt time.Time
}

// PathOverlap is one path two subjects share. A subject is named by its root run ID.
type PathOverlap struct {
	RepoID     string
	SubjectA   string
	SubjectB   string
	Path       string
	DetectedAt time.Time
}

type rowsQueryer interface {
	queryRower
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func upsertPredictedPathsTx(ctx context.Context, conn *sql.Conn, p *ChainPredictedPaths) error {
	if p.CapturedAt.IsZero() {
		p.CapturedAt = time.Now().UTC()
	}
	paths := p.Paths
	if paths == nil {
		paths = []string{}
	}
	raw, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO chain_predicted_paths (run_id, seq, source, status, reason, paths_json, captured_at)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(run_id, seq, source) DO UPDATE SET
		status = excluded.status, reason = excluded.reason, paths_json = excluded.paths_json, captured_at = excluded.captured_at`,
		p.RunID, p.Seq, p.Source, p.Status, truncateBytes(p.Reason, maxHeldErrorBytes), string(raw), formatTime(p.CapturedAt))
	return err
}

// capturePredictedPathsTx saves a design step's declaration and updates the overlaps in
// the completion transaction.
func capturePredictedPathsTx(ctx context.Context, conn *sql.Conn, p *ChainPredictedPaths) error {
	if err := upsertPredictedPathsTx(ctx, conn, p); err != nil {
		return err
	}
	var repoID string
	if err := conn.QueryRowContext(ctx, `SELECT publish_repo_id FROM chain_runs WHERE id = ?`, p.RunID).Scan(&repoID); err != nil {
		return err
	}
	return refreshOverlapsTx(ctx, conn, repoID, formatTime(time.Now().UTC()))
}

// registerPredictedPathsTx saves the definition's declaration of a new run.
func registerPredictedPathsTx(ctx context.Context, conn *sql.Conn, runID, repoID, definitionJSON, nowStr string) error {
	if repoID == "" {
		return nil
	}
	var def struct {
		PredictedPaths []string `json:"predicted_paths"`
	}
	if err := json.Unmarshal([]byte(definitionJSON), &def); err != nil {
		return err
	}
	if len(def.PredictedPaths) > 0 {
		if err := upsertPredictedPathsTx(ctx, conn, &ChainPredictedPaths{RunID: runID, Source: integration.SourceDefinition,
			Status: ChainArtifactCaptured, Paths: def.PredictedPaths}); err != nil {
			return err
		}
	}
	return refreshOverlapsTx(ctx, conn, repoID, nowStr)
}

// SaveActualPaths stores the changed files of a queued pull request.
func (s *Store) SaveActualPaths(ctx context.Context, p ChainPredictedPaths) error {
	p.Seq, p.Source = 0, integration.SourceActual
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error { return capturePredictedPathsTx(ctx, conn, &p) })
}

// ListChainPredictedPaths returns the declarations of a run, ordered by seq.
func (s *Store) ListChainPredictedPaths(ctx context.Context, runID string) ([]ChainPredictedPaths, error) {
	return queryPredictedPaths(ctx, s.readDB, runID)
}

func queryPredictedPaths(ctx context.Context, q rowsQueryer, runID string) ([]ChainPredictedPaths, error) {
	rows, err := q.QueryContext(ctx, `SELECT run_id, seq, source, status, reason, paths_json, captured_at
		FROM chain_predicted_paths WHERE run_id = ? ORDER BY seq, source`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChainPredictedPaths
	for rows.Next() {
		var (
			p       ChainPredictedPaths
			raw, at string
		)
		if err := rows.Scan(&p.RunID, &p.Seq, &p.Source, &p.Status, &p.Reason, &raw, &at); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &p.Paths); err != nil {
			return nil, err
		}
		if p.CapturedAt, err = parseTime(at); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// EffectiveDeclaration picks actual, else the latest captured design declaration, else the
// definition's. stale means a later design revision declared nothing usable.
func EffectiveDeclaration(rows []ChainPredictedPaths) (source string, paths []string, stale bool) {
	var actual, design, definition *ChainPredictedPaths
	lastDesign := -1
	for i := range rows {
		p := &rows[i]
		if p.Source == integration.SourceDesign {
			lastDesign = max(lastDesign, p.Seq)
		}
		if p.Status != ChainArtifactCaptured {
			continue
		}
		switch p.Source {
		case integration.SourceActual:
			actual = p
		case integration.SourceDesign:
			if design == nil || p.Seq > design.Seq {
				design = p
			}
		case integration.SourceDefinition:
			definition = p
		}
	}
	switch {
	case actual != nil:
		return actual.Source, actual.Paths, false
	case design != nil:
		return design.Source, design.Paths, design.Seq < lastDesign
	case definition != nil:
		return definition.Source, definition.Paths, lastDesign >= 0
	}
	return "", nil, false
}

// loadSubjects groups the runs of one repository that are running or queued.
func loadSubjects(ctx context.Context, q rowsQueryer, repoID string) ([]integration.Subject, error) {
	type entry struct {
		pr           int
		origin, last string
		state        string
		id           int64
	}
	var entries []entry
	rows, err := q.QueryContext(ctx, `SELECT id, pr, origin_run_id, last_publish_run_id, state FROM integration_entries WHERE repo_id = ?`, repoID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.pr, &e.origin, &e.last, &e.state); err != nil {
			rows.Close()
			return nil, err
		}
		entries = append(entries, e)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return nil, err
	}
	rows, err = q.QueryContext(ctx, `SELECT r.id, r.created_at, r.status, r.resumed_from_run_id, r.integration_entry_id, COALESCE(t.pr, 0)
		FROM chain_runs r LEFT JOIN chain_publish_targets t ON t.run_id = r.id AND t.status = 'captured'
		WHERE r.publish_repo_id = ? AND r.publish_repo_id != ''`, repoID)
	if err != nil {
		return nil, err
	}
	var runs []integration.Run
	for rows.Next() {
		var (
			r               integration.Run
			created, status string
			entryID         int64
		)
		if err := rows.Scan(&r.ID, &created, &status, &r.Parent, &entryID, &r.PR); err != nil {
			rows.Close()
			return nil, err
		}
		if r.Created, err = parseTime(created); err != nil {
			rows.Close()
			return nil, err
		}
		r.Target = status == string(ChainRunRunning)
		for _, e := range entries {
			if e.id == entryID {
				r.Parent = e.origin
			}
			if e.state != integration.StateDone && ((r.PR > 0 && e.pr == r.PR) || e.origin == r.ID || e.last == r.ID) {
				r.Target = true
			}
		}
		runs = append(runs, r)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return nil, err
	}
	for i := range runs {
		if !runs[i].Target {
			continue
		}
		decl, err := queryPredictedPaths(ctx, q, runs[i].ID)
		if err != nil {
			return nil, err
		}
		runs[i].Source, runs[i].Paths, runs[i].Stale = EffectiveDeclaration(decl)
	}
	return integration.Subjects(runs), nil
}

func queryActiveOverlaps(ctx context.Context, q rowsQueryer, repoID string) ([]PathOverlap, error) {
	query := `SELECT repo_id, subject_a, subject_b, path, detected_at FROM chain_overlaps WHERE cleared_at IS NULL`
	var args []any
	if repoID != "" {
		query += ` AND repo_id = ?`
		args = append(args, repoID)
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY repo_id, path, subject_a, subject_b`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PathOverlap
	for rows.Next() {
		var (
			o  PathOverlap
			at string
		)
		if err := rows.Scan(&o.RepoID, &o.SubjectA, &o.SubjectB, &o.Path, &at); err != nil {
			return nil, err
		}
		if o.DetectedAt, err = parseTime(at); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// overlapChanges compares the current pairs with the active rows.
func overlapChanges(ctx context.Context, q rowsQueryer, repoID string) (added, cleared []integration.Pair, err error) {
	subjects, err := loadSubjects(ctx, q, repoID)
	if err != nil {
		return nil, nil, err
	}
	active, err := queryActiveOverlaps(ctx, q, repoID)
	if err != nil {
		return nil, nil, err
	}
	have := map[integration.Pair]bool{}
	for _, o := range active {
		have[integration.Pair{A: o.SubjectA, B: o.SubjectB, Path: o.Path}] = true
	}
	for _, p := range integration.Overlaps(subjects) {
		if !have[p] {
			added = append(added, p)
		}
		delete(have, p)
	}
	for p := range have {
		cleared = append(cleared, p)
	}
	return added, cleared, nil
}

func refreshOverlapsTx(ctx context.Context, conn *sql.Conn, repoID, nowStr string) error {
	if repoID == "" {
		return nil
	}
	added, cleared, err := overlapChanges(ctx, conn, repoID)
	if err != nil {
		return err
	}
	for _, p := range cleared {
		if _, err := conn.ExecContext(ctx, `UPDATE chain_overlaps SET cleared_at = ? WHERE repo_id = ? AND subject_a = ? AND subject_b = ? AND path = ? AND cleared_at IS NULL`,
			nowStr, repoID, p.A, p.B, p.Path); err != nil {
			return err
		}
	}
	for _, p := range added {
		if _, err := conn.ExecContext(ctx, `INSERT INTO chain_overlaps (repo_id, subject_a, subject_b, path, detected_at) VALUES (?, ?, ?, ?, ?)`,
			repoID, p.A, p.B, p.Path, nowStr); err != nil {
			return err
		}
	}
	return nil
}

// RefreshPathOverlaps picks up what registration and capture do not see: finished runs,
// new publish targets and queue changes.
func (s *Store) RefreshPathOverlaps(ctx context.Context, now time.Time) error {
	rows, err := s.readDB.QueryContext(ctx, `SELECT publish_repo_id FROM chain_runs WHERE status = 'running' AND publish_repo_id != ''
		UNION SELECT repo_id FROM chain_overlaps WHERE cleared_at IS NULL
		UNION SELECT repo_id FROM integration_entries WHERE state != 'done'`)
	if err != nil {
		return err
	}
	var repos []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		repos = append(repos, id)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return err
	}
	for _, repoID := range repos {
		added, cleared, err := overlapChanges(ctx, s.readDB, repoID)
		if err != nil {
			return err
		}
		if len(added)+len(cleared) == 0 {
			continue // no write transaction on an idle sweep
		}
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			return refreshOverlapsTx(ctx, conn, repoID, formatTime(now))
		}); err != nil {
			return err
		}
	}
	return s.SetMeta(ctx, MetaKeyPathOverlapsRefreshed, formatTime(now))
}

// ListPathOverlaps returns the active overlaps of one repository node ID, or of all.
func (s *Store) ListPathOverlaps(ctx context.Context, repoID string) ([]PathOverlap, error) {
	return queryActiveOverlaps(ctx, s.readDB, repoID)
}

// ListPathSubjects returns the compared subjects of one repository node ID.
func (s *Store) ListPathSubjects(ctx context.Context, repoID string) ([]integration.Subject, error) {
	return loadSubjects(ctx, s.readDB, repoID)
}

// ListOverlapRepoIDs returns the repositories that have running or queued work.
func (s *Store) ListOverlapRepoIDs(ctx context.Context) ([]string, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT publish_repo_id FROM chain_runs WHERE status = 'running' AND publish_repo_id != ''
		UNION SELECT repo_id FROM integration_entries WHERE state != 'done' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
