package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/integration"
)

// Persistence of the integration queue (docs/30, Issue #230). The database holds one
// integration target per repository; nothing here merges a pull request.

const integrationSchema = `
CREATE TABLE IF NOT EXISTS chain_predicted_paths (
    run_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    source TEXT NOT NULL CHECK(source IN ('definition','design','actual')),
    status TEXT NOT NULL CHECK(status IN ('captured','missing','invalid','unavailable')),
    reason TEXT NOT NULL DEFAULT '',
    paths_json TEXT NOT NULL,
    captured_at TEXT NOT NULL,
    PRIMARY KEY (run_id, seq, source)
);
CREATE TABLE IF NOT EXISTS chain_overlaps (
    id INTEGER PRIMARY KEY,
    repo_id TEXT NOT NULL,
    subject_a TEXT NOT NULL,
    subject_b TEXT NOT NULL,
    path TEXT NOT NULL,
    detected_at TEXT NOT NULL,
    cleared_at TEXT NULL,
    CHECK(subject_a < subject_b)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chain_overlaps_active
    ON chain_overlaps(repo_id, subject_a, subject_b, path) WHERE cleared_at IS NULL;
CREATE TABLE IF NOT EXISTS integration_entries (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo_id TEXT NOT NULL,
    repo TEXT NOT NULL,
    pr INTEGER NOT NULL,
    origin_run_id TEXT NOT NULL,
    last_publish_run_id TEXT NOT NULL,
    last_publish_seq INTEGER NOT NULL,
    worktree_allocation_id TEXT NOT NULL DEFAULT '',
    protected INTEGER NOT NULL DEFAULT 1,
    position INTEGER NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('waiting','checking','mergeable','resolving','parked','done')),
    reason TEXT NOT NULL DEFAULT '',
    draft_seen INTEGER NOT NULL DEFAULT 0,
    fleet_draft INTEGER NOT NULL DEFAULT 0,
    auto_attempts INTEGER NOT NULL DEFAULT 0,
    head_sha TEXT NOT NULL DEFAULT '',
    base_sha TEXT NOT NULL DEFAULT '',
    mergeable TEXT NOT NULL DEFAULT '',
    conflict_reads INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL DEFAULT 1,
    checked_at TEXT NOT NULL DEFAULT '',
    next_check_at TEXT NOT NULL DEFAULT '',
    failures INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_integration_target
    ON integration_entries(repo_id) WHERE state IN ('checking','mergeable','resolving');
CREATE UNIQUE INDEX IF NOT EXISTS idx_integration_pr
    ON integration_entries(repo_id, pr) WHERE state != 'done';
CREATE TABLE IF NOT EXISTS integration_publishes (
    run_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    entry_id INTEGER NOT NULL DEFAULT 0,
    outcome TEXT NOT NULL,
    consumed_at TEXT NOT NULL,
    PRIMARY KEY (run_id, seq)
);
CREATE TABLE IF NOT EXISTS integration_attempts (
    entry_id INTEGER NOT NULL REFERENCES integration_entries(id),
    attempt INTEGER NOT NULL,
    head_sha TEXT NOT NULL,
    base_sha TEXT NOT NULL,
    phase TEXT NOT NULL CHECK(phase IN ('verifying','draft_intent','drafted','run_created','succeeded','failed','abandoned')),
    reason TEXT NOT NULL DEFAULT '',
    pr_node TEXT NOT NULL DEFAULT '',
    run_id TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    intent_at TEXT NOT NULL DEFAULT '',
    finished_at TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (entry_id, attempt)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_integration_attempt_active
    ON integration_attempts(entry_id) WHERE phase IN ('verifying','draft_intent','drafted','run_created');
`

func migrateIntegration(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, integrationSchema); err != nil {
		return fmt.Errorf("create integration tables: %w", err)
	}
	return ensureTableColumn(ctx, db, "chain_runs", "integration_entry_id",
		`ALTER TABLE chain_runs ADD COLUMN integration_entry_id INTEGER NOT NULL DEFAULT 0`)
}

// Errors of CreateIntegrationRun a caller treats apart.
var (
	ErrIntegrationRequestIDTaken = errors.New("integration request_id is already used")
	ErrIntegrationWorkspaceBusy  = errors.New("integration workspace is in use")
)

// IntegrationEntry is one queued pull request.
type IntegrationEntry struct {
	ID                   int64
	RepoID               string
	Repo                 string
	PR                   int
	OriginRunID          string
	LastPublishRunID     string
	LastPublishSeq       int
	WorktreeAllocationID string
	Position             int64
	State                string
	Reason               string
	DraftSeen            bool
	FleetDraft           bool
	AutoAttempts         int
	HeadSHA              string
	BaseSHA              string
	Mergeable            string
	ConflictReads        int
	Revision             int
	CheckedAt            time.Time
	NextCheckAt          time.Time
	Failures             int
	LastError            string
}

// IntegrationAttempt is one automatic conflict resolution of an entry.
type IntegrationAttempt struct {
	EntryID    int64
	Attempt    int
	HeadSHA    string
	BaseSHA    string
	Phase      string
	Reason     string
	PRNode     string
	RunID      string
	CreatedAt  time.Time
	IntentAt   string
	FinishedAt string
}

const integrationEntryColumns = `id, repo_id, repo, pr, origin_run_id, last_publish_run_id, last_publish_seq,
	worktree_allocation_id, position, state, reason, draft_seen, fleet_draft, auto_attempts, head_sha, base_sha,
	mergeable, conflict_reads, revision, checked_at, next_check_at, failures, last_error`

func scanIntegrationEntry(row rowScanner) (*IntegrationEntry, error) {
	var (
		e             IntegrationEntry
		checked, next string
	)
	if err := row.Scan(&e.ID, &e.RepoID, &e.Repo, &e.PR, &e.OriginRunID, &e.LastPublishRunID, &e.LastPublishSeq,
		&e.WorktreeAllocationID, &e.Position, &e.State, &e.Reason, &e.DraftSeen, &e.FleetDraft, &e.AutoAttempts, &e.HeadSHA, &e.BaseSHA,
		&e.Mergeable, &e.ConflictReads, &e.Revision, &checked, &next, &e.Failures, &e.LastError); err != nil {
		return nil, err
	}
	var err error
	if checked != "" {
		if e.CheckedAt, err = parseTime(checked); err != nil {
			return nil, err
		}
	}
	if next != "" {
		if e.NextCheckAt, err = parseTime(next); err != nil {
			return nil, err
		}
	}
	return &e, nil
}

func optionalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return formatTime(t)
}

func queryIntegrationEntry(ctx context.Context, q queryRower, id int64) (*IntegrationEntry, error) {
	e, err := scanIntegrationEntry(q.QueryRowContext(ctx, `SELECT `+integrationEntryColumns+` FROM integration_entries WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: integration entry %d", ErrNotFound, id)
	}
	return e, err
}

// GetIntegrationEntry returns one entry.
func (s *Store) GetIntegrationEntry(ctx context.Context, id int64) (*IntegrationEntry, error) {
	return queryIntegrationEntry(ctx, s.readDB, id)
}

// ListIntegrationEntries returns the entries that are not done, by repository and order.
func (s *Store) ListIntegrationEntries(ctx context.Context) ([]*IntegrationEntry, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+integrationEntryColumns+` FROM integration_entries WHERE state != 'done' ORDER BY repo, position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*IntegrationEntry
	for rows.Next() {
		e, err := scanIntegrationEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

const integrationAttemptColumns = `entry_id, attempt, head_sha, base_sha, phase, reason, pr_node, run_id, created_at, intent_at, finished_at`

func queryLatestAttempt(ctx context.Context, q queryRower, entryID int64) (*IntegrationAttempt, error) {
	var (
		a       IntegrationAttempt
		created string
	)
	err := q.QueryRowContext(ctx, `SELECT `+integrationAttemptColumns+` FROM integration_attempts WHERE entry_id = ? ORDER BY attempt DESC LIMIT 1`, entryID).
		Scan(&a.EntryID, &a.Attempt, &a.HeadSHA, &a.BaseSHA, &a.Phase, &a.Reason, &a.PRNode, &a.RunID, &created, &a.IntentAt, &a.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.CreatedAt, err = parseTime(created)
	return &a, err
}

// LatestIntegrationAttempt returns the newest attempt of an entry, or nil.
func (s *Store) LatestIntegrationAttempt(ctx context.Context, entryID int64) (*IntegrationAttempt, error) {
	return queryLatestAttempt(ctx, s.readDB, entryID)
}

// SaveIntegrationAttempt moves an in-progress attempt from phase "from" to a.Phase.
func (s *Store) SaveIntegrationAttempt(ctx context.Context, a IntegrationAttempt, from string) error {
	finished := ""
	if !integration.InProgress(a.Phase) {
		finished = formatTime(time.Now().UTC())
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE integration_attempts SET phase = ?, reason = ?, pr_node = ?, intent_at = ?, finished_at = ?
			WHERE entry_id = ? AND attempt = ? AND phase = ?`, a.Phase, a.Reason, a.PRNode, a.IntentAt, finished, a.EntryID, a.Attempt, from)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, fmt.Errorf("%w: integration attempt moved on", ErrConflict))
		}
		return nil
	})
}

// finishAttemptTx ends the in-progress attempt of an entry, if any.
func finishAttemptTx(ctx context.Context, conn *sql.Conn, entryID int64, phase, reason, nowStr string) error {
	_, err := conn.ExecContext(ctx, `UPDATE integration_attempts SET phase = ?, reason = ?, finished_at = ?
		WHERE entry_id = ? AND phase IN ('verifying','draft_intent','drafted','run_created')`, phase, reason, nowStr, entryID)
	return err
}

// promoteTx makes the first waiting entry the target when the repository has none.
func promoteTx(ctx context.Context, conn *sql.Conn, repoID string) error {
	_, err := conn.ExecContext(ctx, `UPDATE integration_entries SET state = 'checking', reason = '', revision = revision + 1,
			conflict_reads = 0, next_check_at = ''
		WHERE id = (SELECT id FROM integration_entries WHERE repo_id = ? AND state = 'waiting' ORDER BY position, id LIMIT 1)
		AND NOT EXISTS (SELECT 1 FROM integration_entries WHERE repo_id = ? AND state IN ('checking','mergeable','resolving'))`,
		repoID, repoID)
	return err
}

// saveEntryTx writes e over old. A person's revision only goes stale when something they
// could act on changed. Leaving the target ends the attempt and promotes the next entry.
func saveEntryTx(ctx context.Context, conn *sql.Conn, old, e *IntegrationEntry, nowStr string) error {
	e.Revision = old.Revision
	if e.State != old.State || e.Reason != old.Reason || e.Position != old.Position || e.FleetDraft != old.FleetDraft ||
		e.HeadSHA != old.HeadSHA || e.LastPublishRunID != old.LastPublishRunID {
		e.Revision++
	}
	if _, err := conn.ExecContext(ctx, `UPDATE integration_entries SET last_publish_run_id = ?, last_publish_seq = ?,
		worktree_allocation_id = ?, position = ?, state = ?, reason = ?, draft_seen = ?, fleet_draft = ?, auto_attempts = ?,
		head_sha = ?, base_sha = ?, mergeable = ?, conflict_reads = ?, revision = ?, checked_at = ?, next_check_at = ?,
		failures = ?, last_error = ? WHERE id = ?`,
		e.LastPublishRunID, e.LastPublishSeq, e.WorktreeAllocationID, e.Position, e.State, e.Reason, e.DraftSeen, e.FleetDraft,
		e.AutoAttempts, e.HeadSHA, e.BaseSHA, e.Mergeable, e.ConflictReads, e.Revision, optionalTime(e.CheckedAt),
		optionalTime(e.NextCheckAt), e.Failures, e.LastError, e.ID); err != nil {
		return err
	}
	switch e.State {
	case integration.StateParked, integration.StateDone:
		phase := integration.PhaseAbandoned
		if err := finishAttemptTx(ctx, conn, e.ID, phase, e.Reason, nowStr); err != nil {
			return err
		}
	}
	if !integration.Active(e.State) {
		return promoteTx(ctx, conn, e.RepoID)
	}
	return nil
}

// UpdateIntegrationEntry changes one entry that is still at revision.
func (s *Store) UpdateIntegrationEntry(ctx context.Context, id int64, revision int, change func(*IntegrationEntry) error) (*IntegrationEntry, error) {
	var out *IntegrationEntry
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		old, err := queryIntegrationEntry(ctx, conn, id)
		if err != nil {
			return err
		}
		if old.Revision != revision || old.State == integration.StateDone {
			return fmt.Errorf("%w: integration entry %d is %s at revision %d", ErrConflict, id, old.State, old.Revision)
		}
		e := *old
		if err := change(&e); err != nil {
			return err
		}
		if err := saveEntryTx(ctx, conn, old, &e, formatTime(time.Now().UTC())); err != nil {
			return err
		}
		out, err = queryIntegrationEntry(ctx, conn, id)
		return err
	})
	return out, err
}

// ParkIntegrationEntry is the person's "park".
func (s *Store) ParkIntegrationEntry(ctx context.Context, id int64, revision int) (*IntegrationEntry, error) {
	return s.UpdateIntegrationEntry(ctx, id, revision, func(e *IntegrationEntry) error {
		if e.State == integration.StateResolving {
			return fmt.Errorf("%w: the entry is being resolved; cancel its chain run first", ErrConflict)
		}
		e.State, e.Reason, e.DraftSeen = integration.StateParked, integration.ReasonOperator, false
		return nil
	})
}

// RetryIntegrationEntry puts a parked entry back at its place with a fresh budget.
func (s *Store) RetryIntegrationEntry(ctx context.Context, id int64, revision int) (*IntegrationEntry, error) {
	return s.UpdateIntegrationEntry(ctx, id, revision, func(e *IntegrationEntry) error {
		if e.State != integration.StateParked {
			return fmt.Errorf("%w: only a parked entry can be retried", ErrConflict)
		}
		e.State, e.Reason, e.DraftSeen, e.AutoAttempts, e.ConflictReads = integration.StateWaiting, "", false, 0, 0
		e.NextCheckAt = time.Time{}
		return nil
	})
}

// WithdrawIntegrationEntry removes an entry from the queue; the pull request is not touched.
func (s *Store) WithdrawIntegrationEntry(ctx context.Context, id int64, revision int) (*IntegrationEntry, error) {
	return s.UpdateIntegrationEntry(ctx, id, revision, func(e *IntegrationEntry) error {
		if e.State == integration.StateResolving {
			return fmt.Errorf("%w: the entry is being resolved; cancel its chain run first", ErrConflict)
		}
		e.State, e.Reason = integration.StateDone, integration.DoneWithdrawn
		return nil
	})
}

// MoveIntegrationEntry puts a waiting or parked entry before another, or last (before 0).
// The current target is never interrupted.
func (s *Store) MoveIntegrationEntry(ctx context.Context, id int64, revision int, before int64) (*IntegrationEntry, error) {
	var out *IntegrationEntry
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		e, err := queryIntegrationEntry(ctx, conn, id)
		if err != nil {
			return err
		}
		if e.Revision != revision || (e.State != integration.StateWaiting && e.State != integration.StateParked) {
			return fmt.Errorf("%w: integration entry %d is %s at revision %d; only waiting and parked entries move", ErrConflict, id, e.State, e.Revision)
		}
		rows, err := conn.QueryContext(ctx, `SELECT id FROM integration_entries WHERE repo_id = ? AND state != 'done' AND id != ? ORDER BY position, id`, e.RepoID, id)
		if err != nil {
			return err
		}
		var order []int64
		for rows.Next() {
			var v int64
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return err
			}
			order = append(order, v)
		}
		if err := errors.Join(rows.Close(), rows.Err()); err != nil {
			return err
		}
		at := len(order)
		if before != 0 {
			if at = slices.Index(order, before); at < 0 {
				return fmt.Errorf("%w: entry %d is not queued in the same repository", ErrInvalidInput, before)
			}
		}
		order = slices.Insert(order, at, id)
		var last int64
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), 0) FROM integration_entries`).Scan(&last); err != nil {
			return err
		}
		for i, v := range order {
			if _, err := conn.ExecContext(ctx, `UPDATE integration_entries SET position = ? WHERE id = ?`, last+int64(i)+1, v); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE integration_entries SET revision = revision + 1 WHERE id = ?`, id); err != nil {
			return err
		}
		out, err = queryIntegrationEntry(ctx, conn, id)
		return err
	})
	return out, err
}

// SyncIntegrationRepos marks which entries protect their managed worktree: a repository
// removed from the configuration is no longer checked, so its entries never finish.
func (s *Store) SyncIntegrationRepos(ctx context.Context, repos []string) error {
	list := "," + strings.Join(repos, ",") + ","
	var n int
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_entries WHERE protected != (instr(?, ',' || repo || ',') > 0)`, list).Scan(&n); err != nil || n == 0 {
		return err
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE integration_entries SET protected = (instr(?, ',' || repo || ',') > 0)`, list)
		return err
	})
}

// IntegrationPublish is a completed publish step the queue has not consumed.
type IntegrationPublish struct {
	RunID                string
	Seq                  int
	Repo                 string
	RepoID               string
	PR                   int
	FinishedAt           time.Time
	WorktreeAllocationID string
}

// PendingIntegrationPublishes returns the unconsumed completed publishes of the
// repositories that finished at or after since, oldest first. Times are compared after
// parsing: RFC3339Nano strings do not sort by time.
func (s *Store) PendingIntegrationPublishes(ctx context.Context, repos []string, since time.Time) ([]IntegrationPublish, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	args := make([]any, len(repos))
	for i, r := range repos {
		args[i] = r
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT p.run_id, p.seq, p.repo, p.repo_id, p.pr, p.finished_at, r.worktree_allocation_id
		FROM chain_publish p JOIN chain_runs r ON r.id = p.run_id
		LEFT JOIN integration_publishes c ON c.run_id = p.run_id AND c.seq = p.seq
		WHERE p.state = 'completed' AND c.run_id IS NULL AND p.repo IN (?`+strings.Repeat(",?", len(repos)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	var out, old []IntegrationPublish
	for rows.Next() {
		var (
			p  IntegrationPublish
			at string
		)
		if err := rows.Scan(&p.RunID, &p.Seq, &p.Repo, &p.RepoID, &p.PR, &at, &p.WorktreeAllocationID); err != nil {
			rows.Close()
			return nil, err
		}
		if p.FinishedAt, err = parseTime(at); err != nil {
			rows.Close()
			return nil, err
		}
		if p.FinishedAt.Before(since) {
			old = append(old, p)
		} else {
			out = append(out, p)
		}
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return nil, err
	}
	if len(old) > 0 {
		// Recorded once, so that history is not read on every sweep.
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			for _, p := range old {
				if err := recordPublishTx(ctx, conn, p, 0, "expired"); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out, func(a, b IntegrationPublish) int {
		return cmp.Or(a.FinishedAt.Compare(b.FinishedAt), cmp.Compare(a.RunID, b.RunID), cmp.Compare(a.Seq, b.Seq))
	})
	return out, nil
}

func recordPublishTx(ctx context.Context, conn *sql.Conn, p IntegrationPublish, entryID int64, outcome string) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO integration_publishes (run_id, seq, entry_id, outcome, consumed_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(run_id, seq) DO NOTHING`, p.RunID, p.Seq, entryID, outcome, formatTime(time.Now().UTC()))
	return err
}

// OpenIntegrationEntry returns the entry of a pull request that is not done, or nil.
func (s *Store) OpenIntegrationEntry(ctx context.Context, repoID string, pr int) (*IntegrationEntry, error) {
	return openIntegrationEntry(ctx, s.readDB, repoID, pr)
}

func openIntegrationEntry(ctx context.Context, q queryRower, repoID string, pr int) (*IntegrationEntry, error) {
	e, err := scanIntegrationEntry(q.QueryRowContext(ctx, `SELECT `+integrationEntryColumns+`
		FROM integration_entries WHERE repo_id = ? AND pr = ? AND state != 'done'`, repoID, pr))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return e, err
}

// ConsumeIntegrationPublish applies one completed publish to the queue exactly once.
// eligible (open, Ready, on the default branch) is only needed for a new entry. It returns
// the outcome and the entry, which is nil when nothing was queued.
func (s *Store) ConsumeIntegrationPublish(ctx context.Context, p IntegrationPublish, eligible bool) (string, *IntegrationEntry, error) {
	var (
		outcome string
		out     *IntegrationEntry
	)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		outcome, out = "", nil
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_publishes WHERE run_id = ? AND seq = ?`, p.RunID, p.Seq).Scan(&n); err != nil || n > 0 {
			return err
		}
		nowStr := formatTime(time.Now().UTC())
		old, err := openIntegrationEntry(ctx, conn, p.RepoID, p.PR)
		if err != nil {
			return err
		}
		var entryID int64
		switch {
		case old == nil && !eligible:
			outcome = "ineligible"
		case old == nil:
			res, err := conn.ExecContext(ctx, `INSERT INTO integration_entries (repo_id, repo, pr, origin_run_id, last_publish_run_id,
				last_publish_seq, worktree_allocation_id, position, state)
				VALUES (?, ?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM integration_entries), 'waiting')`,
				p.RepoID, p.Repo, p.PR, p.RunID, p.RunID, p.Seq, p.WorktreeAllocationID)
			if err != nil {
				return err
			}
			if entryID, err = res.LastInsertId(); err != nil {
				return err
			}
			outcome = "queued"
			if err := promoteTx(ctx, conn, p.RepoID); err != nil {
				return err
			}
		default:
			entryID = old.ID
			attempt, err := queryLatestAttempt(ctx, conn, old.ID)
			if err != nil {
				return err
			}
			e := *old
			e.LastPublishRunID, e.LastPublishSeq, e.WorktreeAllocationID = p.RunID, p.Seq, p.WorktreeAllocationID
			outcome = "updated"
			switch {
			case e.State == integration.StateResolving && attempt != nil && attempt.RunID == p.RunID:
				if err := finishAttemptTx(ctx, conn, e.ID, integration.PhaseSucceeded, "", nowStr); err != nil {
					return err
				}
				// The publish step made the pull request Ready again.
				e.State, e.Reason, e.FleetDraft, e.ConflictReads = integration.StateChecking, "", false, 0
				e.NextCheckAt = time.Time{}
				outcome = "resolved"
			case e.State == integration.StateParked && e.Reason != integration.ReasonOperator:
				e.State, e.Reason, e.DraftSeen, e.AutoAttempts, e.FleetDraft = integration.StateWaiting, "", false, 0, false
				e.ConflictReads, e.NextCheckAt = 0, time.Time{}
				outcome = "requeued"
			}
			if err := saveEntryTx(ctx, conn, old, &e, nowStr); err != nil {
				return err
			}
		}
		if err := recordPublishTx(ctx, conn, p, entryID, outcome); err != nil {
			return err
		}
		if entryID != 0 {
			out, err = queryIntegrationEntry(ctx, conn, entryID)
		}
		return err
	})
	return outcome, out, err
}

// StartIntegrationAttempt makes the entry resolving and records a new attempt.
func (s *Store) StartIntegrationAttempt(ctx context.Context, id int64, revision int, head, base string, now time.Time) (*IntegrationEntry, error) {
	var out *IntegrationEntry
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		old, err := queryIntegrationEntry(ctx, conn, id)
		if err != nil {
			return err
		}
		if old.Revision != revision || (old.State != integration.StateChecking && old.State != integration.StateMergeable) {
			return fmt.Errorf("%w: integration entry %d moved on", ErrConflict, id)
		}
		e := *old
		e.State, e.Reason, e.HeadSHA, e.BaseSHA = integration.StateResolving, "", head, base
		e.AutoAttempts++
		e.NextCheckAt = time.Time{}
		if err := saveEntryTx(ctx, conn, old, &e, formatTime(now)); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO integration_attempts (entry_id, attempt, head_sha, base_sha, phase, created_at)
			VALUES (?, (SELECT COALESCE(MAX(attempt), 0) + 1 FROM integration_attempts WHERE entry_id = ?), ?, ?, 'verifying', ?)`,
			id, id, head, base, formatTime(now)); err != nil {
			return err
		}
		out, err = queryIntegrationEntry(ctx, conn, id)
		return err
	})
	return out, err
}

// WorkspaceClaimed reports whether a job outside any chain is running under workdir.
func (s *Store) WorkspaceClaimed(ctx context.Context, host, workdir string) (bool, error) {
	return queryWorkspaceClaimed(ctx, s.readDB, host, workdir)
}

func queryWorkspaceClaimed(ctx context.Context, q queryRower, host, workdir string) (bool, error) {
	cond, args := underPath("workdir", workdir)
	var found bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE status = 'claimed' AND chain_run_id IS NULL AND host = ? AND `+cond+`)`,
		append([]any{host}, args...)...).Scan(&found)
	return found, err
}

// CreateIntegrationRunParams is a verified, admitted integration run.
type CreateIntegrationRunParams struct {
	EntryID           int64
	EntryRevision     int
	Attempt           int
	RunID             string
	Owner             string
	Title             string
	Scope             string
	DefinitionJSON    string
	DefinitionHash    string
	RequestID         string
	OriginRunID       string
	PR                int
	HeadSHA           string
	Host              string
	Workdir           string
	WorkspaceKey      string
	ExpectedActivity  ChainWorkspaceActivity
	AllocationID      string
	AllocationVersion int64
	First             ChainStepWrite
}

// CreateIntegrationRun writes the run, the inherited publish target, the resolve step and
// the attempt's run_id in one transaction.
func (s *Store) CreateIntegrationRun(ctx context.Context, p CreateIntegrationRunParams) (*ChainRun, error) {
	var out *ChainRun
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		e, err := queryIntegrationEntry(ctx, conn, p.EntryID)
		if err != nil {
			return err
		}
		a, err := queryLatestAttempt(ctx, conn, p.EntryID)
		if err != nil {
			return err
		}
		if e.State != integration.StateResolving || e.Revision != p.EntryRevision || a == nil || a.Attempt != p.Attempt || a.Phase != integration.PhaseDrafted {
			return fmt.Errorf("%w: integration entry %d moved on", ErrConflict, p.EntryID)
		}
		if _, err := queryChainRunByRequestID(ctx, conn, p.RequestID); err == nil {
			return ErrIntegrationRequestIDTaken
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		var running int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM chain_runs WHERE workspace_key = ? AND status = 'running'`, p.WorkspaceKey).Scan(&running); err != nil {
			return err
		}
		activity, err := queryChainWorkspaceActivity(ctx, conn, p.WorkspaceKey)
		if err != nil {
			return err
		}
		claimed, err := queryWorkspaceClaimed(ctx, conn, p.Host, p.Workdir)
		if err != nil {
			return err
		}
		if running > 0 || claimed || activity.ClaimedJobs > 0 || activity != p.ExpectedActivity {
			return ErrIntegrationWorkspaceBusy
		}
		if p.AllocationID != "" {
			alloc, err := queryAllocation(ctx, conn, p.AllocationID)
			if err != nil {
				return err
			}
			if err := alloc.ResumeConflict(); err != nil {
				return err
			}
			if alloc.Generation != p.AllocationVersion {
				return ErrIntegrationWorkspaceBusy
			}
		}
		target, err := queryChainTarget(ctx, conn, p.OriginRunID)
		if err != nil {
			return err
		}
		if target == nil || target.Status != ChainArtifactCaptured || target.PR != p.PR {
			return fmt.Errorf("%w: run %s has no publish target for #%d", ErrInvalidInput, p.OriginRunID, p.PR)
		}
		nowStr := formatTime(time.Now().UTC())
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO chain_runs (
				id, request_id, owner, title, scope, definition_json, definition_hash, definition_version,
				status, current_seq, revision, round, max_rounds, max_steps, stop_reason, stop_detail,
				next_check_at, check_failures, created_at, updated_at, publish_repo_id, workspace_key,
				worktree_allocation_id, integration_entry_id
			) VALUES (?, ?, ?, ?, ?, ?, ?, 2, 'running', 1, 1, 0, 1, 3, '', '', NULL, 0, ?, ?, ?, ?, ?, ?)
		`, p.RunID, p.RequestID, p.Owner, p.Title, p.Scope, p.DefinitionJSON, p.DefinitionHash, nowStr, nowStr,
			e.RepoID, p.WorkspaceKey, p.AllocationID, p.EntryID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO chain_publish_targets (run_id, seq, job_id, status, pr, raw_sha256,
				inherited_from_run_id, inherited_from_seq, verified_at, verified_head_sha)
			VALUES (?, 0, ?, ?, ?, ?, ?, ?, ?, ?)
		`, p.RunID, target.JobID, target.Status, target.PR, target.RawSHA256, p.OriginRunID, target.Seq, nowStr, p.HeadSHA); err != nil {
			return err
		}
		run := &ChainRun{ID: p.RunID, Owner: p.Owner, DefinitionVersion: 2, DefinitionJSON: p.DefinitionJSON}
		if _, _, err := s.insertChainStepTx(ctx, conn, changes, run, 1, ChainStepResolve, 0, nil, nil, ChainBranchStart, p.First, nowStr); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE integration_attempts SET phase = 'run_created', run_id = ? WHERE entry_id = ? AND attempt = ?`,
			p.RunID, p.EntryID, p.Attempt); err != nil {
			return err
		}
		if err := s.fault(ChainFaultCreateAfterStep); err != nil {
			return err
		}
		out, err = queryChainRun(ctx, conn, p.RunID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RunningChainRunInWorkspace reports whether a chain run is running in the workspace.
func (s *Store) RunningChainRunInWorkspace(ctx context.Context, workspaceKey string) (bool, error) {
	var found bool
	err := s.readDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chain_runs WHERE workspace_key = ? AND status = 'running')`, workspaceKey).Scan(&found)
	return found, err
}

// ReplaceIntegrationAttempt abandons an attempt whose request_id is taken and starts the
// next number with the same commits. It does not count against the automatic budget.
func (s *Store) ReplaceIntegrationAttempt(ctx context.Context, a IntegrationAttempt) error {
	now := formatTime(time.Now().UTC())
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := finishAttemptTx(ctx, conn, a.EntryID, integration.PhaseAbandoned, "request_id_taken", now); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO integration_attempts (entry_id, attempt, head_sha, base_sha, phase, created_at)
			VALUES (?, ?, ?, ?, 'verifying', ?)`, a.EntryID, a.Attempt+1, a.HeadSHA, a.BaseSHA, formatTime(a.CreatedAt))
		return err
	})
}

func init() {
	// Declared paths and repository names are not collected.
	registerInspectColumns("chain_predicted_paths", map[string]string{
		"never": "run_id seq source status reason paths_json captured_at",
	})
	registerInspectColumns("chain_overlaps", map[string]string{
		"never": "id repo_id subject_a subject_b path detected_at cleared_at",
	})
	registerInspectColumns("integration_entries", map[string]string{
		"default": "id pr origin_run_id last_publish_run_id last_publish_seq position state reason draft_seen fleet_draft " +
			"auto_attempts head_sha base_sha mergeable conflict_reads revision checked_at next_check_at failures",
		"never": "repo_id repo worktree_allocation_id protected last_error",
	})
	registerInspectColumns("integration_publishes", map[string]string{
		"default": "run_id seq entry_id outcome consumed_at",
	})
	registerInspectColumns("integration_attempts", map[string]string{
		"default": "entry_id attempt head_sha base_sha phase reason run_id created_at intent_at finished_at",
		"never":   "pr_node",
	})
	registerInspectColumns("chain_runs", map[string]string{
		"default": "integration_entry_id",
	})
}
