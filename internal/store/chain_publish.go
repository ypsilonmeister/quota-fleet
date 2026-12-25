package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const ChainNotifyPublishCancelOutcome = "chain_publish_cancel_outcome"

const publishSchema = `
CREATE TABLE IF NOT EXISTS chain_publish_targets (
 run_id TEXT PRIMARY KEY REFERENCES chain_runs(id),
 seq INTEGER NOT NULL,
 job_id INTEGER NOT NULL REFERENCES jobs(id),
 status TEXT NOT NULL CHECK(status IN ('captured','missing','invalid','unavailable')),
 pr INTEGER NOT NULL,
 raw_sha256 TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS chain_publish (
 run_id TEXT NOT NULL,
 seq INTEGER NOT NULL,
 repo TEXT NOT NULL,
 repo_id TEXT NOT NULL,
 pr INTEGER NOT NULL,
 review_seq INTEGER NOT NULL,
 verdict_hash TEXT NOT NULL,
 expected_sha TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','checking','mutation_intent','reconciling','completed','stopped','cancelled')),
 attempt_id TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL DEFAULT '',
 deadline INTEGER NOT NULL DEFAULT 0,
 finished_at TEXT NOT NULL DEFAULT '',
 pr_node TEXT NOT NULL DEFAULT '',
 observed_sha TEXT NOT NULL DEFAULT '',
 observed_draft INTEGER NULL,
 reason TEXT NOT NULL DEFAULT '',
 detail TEXT NOT NULL DEFAULT '',
 require_body_head INTEGER NOT NULL DEFAULT 0,
 observed_body_head TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(run_id,seq),
 FOREIGN KEY(run_id,seq) REFERENCES chain_steps(run_id,seq)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chain_publish_active ON chain_publish((1))
 WHERE state IN ('checking','mutation_intent','reconciling');
`

// Migrate the outbox under the same writer lock as its inserts. Copy the whole
// delivery record so outstanding events keep their IDs, attempts and schedule.
func migrateChainPublish(ctx context.Context, db *sql.DB) error {
	s := Store{writeDB: db}
	return s.withImmediateTx(ctx, func(c *sql.Conn) error {
		for _, col := range []struct{ table, name, definition string }{
			{"chain_runs", "publish_repo_id", "TEXT NOT NULL DEFAULT ''"},
			{"chain_steps", "kind", "TEXT NOT NULL DEFAULT 'job' CHECK(kind IN ('job','gh_pr_ready'))"},
			{"chain_artifacts", "repo", "TEXT NOT NULL DEFAULT ''"},
			{"chain_artifacts", "pr", "INTEGER NOT NULL DEFAULT 0"},
			{"chain_artifacts", "unresolved_findings_json", "TEXT NULL"},
		} {
			var n int
			if err := c.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_info(?) WHERE name=?", col.table, col.name).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				if _, err := c.ExecContext(ctx, "ALTER TABLE "+col.table+" ADD COLUMN "+col.name+" "+col.definition); err != nil {
					return err
				}
			}
		}
		var ddl string
		if err := c.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name='chain_notifications'").Scan(&ddl); err != nil {
			return err
		}
		if !strings.Contains(ddl, ChainNotifyApprovalRequested) {
			const columns = "run_id, revision, kind, payload_json, attempts, last_error, next_attempt_at, sent_at, created_at"
			if _, err := c.ExecContext(ctx, `DROP INDEX IF EXISTS idx_chain_notifications_pending;
    ALTER TABLE chain_notifications RENAME TO chain_notifications_v1;`+chainSchemaSQL+
				"INSERT INTO chain_notifications ("+columns+") SELECT "+columns+" FROM chain_notifications_v1; DROP TABLE chain_notifications_v1;"); err != nil {
				return err
			}
		}
		if _, err := c.ExecContext(ctx, publishSchema); err != nil {
			return err
		}
		// Tables created before Issue #173 lack these columns.
		for _, col := range []struct{ name, definition string }{
			{"require_body_head", "INTEGER NOT NULL DEFAULT 0"},
			{"observed_body_head", "TEXT NOT NULL DEFAULT ''"},
		} {
			var n int
			if err := c.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_info('chain_publish') WHERE name=?", col.name).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				if _, err := c.ExecContext(ctx, "ALTER TABLE chain_publish ADD COLUMN "+col.name+" "+col.definition); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

type ChainPublishTarget struct {
	Seq       int
	JobID     int64
	Status    string
	PR        int
	RawSHA256 string
	// Inherited* and Verified* are set on the target a resumed run inherits (Issue #104).
	InheritedFromRunID string
	InheritedFromSeq   int
	VerifiedAt         string
	VerifiedHeadSHA    string
}

func queryChainTarget(ctx context.Context, q queryRower, runID string) (*ChainPublishTarget, error) {
	var t ChainPublishTarget
	err := q.QueryRowContext(ctx, `SELECT seq,job_id,status,pr,raw_sha256,inherited_from_run_id,inherited_from_seq,verified_at,verified_head_sha
  FROM chain_publish_targets WHERE run_id=?`, runID).
		Scan(&t.Seq, &t.JobID, &t.Status, &t.PR, &t.RawSHA256, &t.InheritedFromRunID, &t.InheritedFromSeq, &t.VerifiedAt, &t.VerifiedHeadSHA)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &t, err
}

type ChainPublish struct {
	RunID         string `json:"run_id"`
	Seq           int    `json:"seq"`
	Repo          string `json:"repo"`
	RepoID        string `json:"-"`
	PR            int    `json:"pr"`
	ReviewSeq     int    `json:"review_seq"`
	VerdictHash   string `json:"-"`
	ExpectedSHA   string `json:"expected_sha"`
	State         string `json:"state"`
	AttemptID     string `json:"attempt_id,omitempty"`
	StartedAt     string `json:"started_at,omitempty"`
	Deadline      int64  `json:"-"`
	FinishedAt    string `json:"finished_at,omitempty"`
	PRNode        string `json:"-"`
	ObservedSHA   string `json:"observed_sha,omitempty"`
	ObservedDraft *bool  `json:"observed_draft,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Detail        string `json:"detail,omitempty"`
	// RequireBodyHead is copied from the run definition. ObservedBodyHead is the
	// marker read from the pull request body: a SHA, "pending" or "missing".
	RequireBodyHead  bool   `json:"require_body_head,omitempty"`
	ObservedBodyHead string `json:"observed_body_head,omitempty"`
}

const chainPublishColumns = `run_id,seq,repo,repo_id,pr,review_seq,verdict_hash,expected_sha,state,attempt_id,
  started_at,deadline,finished_at,pr_node,observed_sha,observed_draft,reason,detail,
  require_body_head,observed_body_head`

func queryChainPublish(ctx context.Context, q queryRower, id string, seq int) (*ChainPublish, error) {
	p, err := scanChainPublish(q.QueryRowContext(ctx, `SELECT `+chainPublishColumns+` FROM chain_publish WHERE run_id=? AND seq=?`, id, seq))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

func scanChainPublish(row rowScanner) (*ChainPublish, error) {
	var p ChainPublish
	err := row.Scan(&p.RunID, &p.Seq, &p.Repo, &p.RepoID, &p.PR, &p.ReviewSeq, &p.VerdictHash, &p.ExpectedSHA, &p.State, &p.AttemptID,
		&p.StartedAt, &p.Deadline, &p.FinishedAt, &p.PRNode, &p.ObservedSHA, &p.ObservedDraft, &p.Reason, &p.Detail,
		&p.RequireBodyHead, &p.ObservedBodyHead)
	return &p, err
}

func (s *Store) GetChainPublish(ctx context.Context, id string, seq int) (*ChainPublish, error) {
	return queryChainPublish(ctx, s.readDB, id, seq)
}

func insertChainPublishTx(ctx context.Context, c *sql.Conn, r *ChainRun, seq, round, from int, p *ChainPublish, now string) error {
	if _, err := c.ExecContext(ctx, `INSERT INTO chain_steps
  (run_id,seq,step,round,request_id,decided_from_seq,decided_branch,created_at,kind)
  VALUES (?,?,'publish',?,?,?,'ok_to_merge',?,'gh_pr_ready')`, r.ID, seq, round, ChainStepRequestID(r.ID, seq), from, now); err != nil {
		return err
	}
	// The definition is immutable, so it is the source of the publish options.
	var def struct {
		Steps struct {
			Publish struct {
				RequireBodyHead bool `json:"require_body_head"`
			} `json:"publish"`
		} `json:"steps"`
	}
	if err := json.Unmarshal([]byte(r.DefinitionJSON), &def); err != nil {
		return err
	}
	_, err := c.ExecContext(ctx, `INSERT INTO chain_publish
  (run_id,seq,repo,repo_id,pr,review_seq,verdict_hash,expected_sha,state,require_body_head)
  VALUES (?,?,?,?,?,?,?,?,'pending',?)`, r.ID, seq, p.Repo, p.RepoID, p.PR, from, p.VerdictHash, p.ExpectedSHA,
		def.Steps.Publish.RequireBodyHead)
	return err
}

type ChainPublishClaim struct {
	ChainPublish
	Owner           string
	Revision        int
	RecoveryExpired bool
}

// ClaimChainPublish uses a single active slot across every driver sharing the DB.
func (s *Store) ClaimChainPublish(ctx context.Context, attempt string) (out *ChainPublishClaim, err error) {
	err = s.withImmediateTx(ctx, func(c *sql.Conn) error {
		out = nil
		now := time.Now()
		var id string
		var seq int
		var deadline int64
		var previous string
		err := c.QueryRowContext(ctx, `SELECT run_id,seq,state,deadline FROM chain_publish
   WHERE state IN ('checking','mutation_intent','reconciling')`).Scan(&id, &seq, &previous, &deadline)
		if errors.Is(err, sql.ErrNoRows) {
			err = c.QueryRowContext(ctx, `SELECT p.run_id,p.seq,p.state FROM chain_publish p JOIN chain_runs r ON r.id=p.run_id
    WHERE p.state='pending' AND r.status='running' AND r.current_seq=p.seq ORDER BY r.created_at,r.id LIMIT 1`).Scan(&id, &seq, &previous)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if previous != "pending" && deadline > now.UnixNano() {
			return nil
		}
		snap, err := loadChainSnapshot(ctx, c, id)
		if err != nil {
			return err
		}
		if snap.Step == nil || snap.Step.Seq != seq || snap.Publish == nil || snap.OwnershipProblem() != "" {
			if previous == "pending" {
				return ErrConflict
			}
			// The lease has expired. Quarantine only the selected execution row.
			// Its target cannot be trusted for a GitHub read or mutation.
			reason := ChainStopInternalInconsistency
			if previous != "checking" {
				reason = "publish_outcome_unknown"
			}
			_, err := c.ExecContext(ctx, `UPDATE chain_publish SET state='stopped',finished_at=?,reason=?,detail=?
   WHERE run_id=? AND seq=?`, formatTime(now.UTC()), reason, "invalid_publish_ownership", id, seq)
			return err
		}
		next := "checking"
		if previous == "mutation_intent" || previous == "reconciling" {
			next = "reconciling"
		} else if snap.Run.Status != ChainRunRunning {
			return ErrConflict
		}
		deadline = now.Add(90 * time.Second).UnixNano()
		_, err = c.ExecContext(ctx, `UPDATE chain_publish SET state=?,attempt_id=?,started_at=CASE WHEN started_at='' OR ?='checking' THEN ? ELSE started_at END,deadline=?
   WHERE run_id=? AND seq=?`, next, attempt, next, formatTime(now.UTC()), deadline, id, seq)
		if err != nil {
			return err
		}
		p := *snap.Publish
		p.State, p.AttemptID, p.Deadline = next, attempt, deadline
		if p.StartedAt == "" || next == "checking" {
			p.StartedAt = formatTime(now.UTC())
		}
		out = &ChainPublishClaim{ChainPublish: p, Owner: snap.Run.Owner, Revision: snap.Run.Revision, RecoveryExpired: previous == "reconciling"}
		return nil
	})
	return
}

// MarkChainPublishIntent is the sole transition granting permission to send a mutation.
func (s *Store) MarkChainPublishIntent(ctx context.Context, p *ChainPublishClaim, node string, allowed func(owner, repo, repoID string) bool) (bool, error) {
	var ok bool
	err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		ok = false
		snap, err := loadChainSnapshot(ctx, c, p.RunID)
		if err != nil {
			return err
		}
		r, x := snap.Run, snap.Publish
		if x == nil || snap.OwnershipProblem() != "" || r.Status != ChainRunRunning || r.Revision != p.Revision ||
			x.Seq != p.Seq || x.State != "checking" || x.AttemptID != p.AttemptID || x.Deadline <= time.Now().UnixNano() ||
			!allowed(r.Owner, x.Repo, x.RepoID) {
			return nil
		}
		_, err = c.ExecContext(ctx, `UPDATE chain_publish SET state='mutation_intent',pr_node=? WHERE run_id=? AND seq=?`, node, p.RunID, p.Seq)
		ok = err == nil
		return err
	})
	return ok, err
}

type ChainPublishResult struct {
	Reason, Detail, SHA string
	Draft               *bool
	BodyHead            string
	// SecretScan is written with the result, so a lost lease discards both.
	SecretScan *ChainSecretScan
}

func (s *Store) FinishChainPublish(ctx context.Context, p *ChainPublishClaim, result ChainPublishResult) error {
	return s.withImmediateTx(ctx, func(c *sql.Conn) error {
		snap, err := loadChainSnapshot(ctx, c, p.RunID)
		if err != nil {
			return err
		}
		x, r := snap.Publish, snap.Run
		if x == nil || x.Seq != p.Seq || x.AttemptID != p.AttemptID || x.State != p.State || snap.OwnershipProblem() != "" {
			return nil
		}
		if x.State == "checking" && x.Deadline <= time.Now().UnixNano() {
			return nil
		}
		if r.Status != ChainRunRunning && r.Status != ChainRunCancelled {
			return nil
		}
		now := formatTime(time.Now().UTC())
		state := "completed"
		if result.Reason != "" {
			state = "stopped"
		}
		if r.Status == ChainRunCancelled {
			state = "cancelled"
		}
		if _, err = c.ExecContext(ctx, `UPDATE chain_publish SET state=?,finished_at=?,observed_sha=?,observed_draft=?,reason=?,detail=?,observed_body_head=?
   WHERE run_id=? AND seq=?`, state, now, result.SHA, result.Draft, result.Reason, result.Detail, result.BodyHead, p.RunID, p.Seq); err != nil {
			return err
		}
		if result.SecretScan != nil {
			if err := insertChainSecretScanTx(ctx, c, p.RunID, p.Seq, result.SecretScan, now); err != nil {
				return err
			}
		}
		x.ObservedBodyHead = result.BodyHead
		x.State, x.FinishedAt, x.ObservedSHA, x.ObservedDraft, x.Reason, x.Detail = state, now, result.SHA, result.Draft, result.Reason, result.Detail
		detail := fmt.Sprintf("%s; %s#%d expected=%s observed=%s", result.Detail, x.Repo, x.PR, x.ExpectedSHA, result.SHA)
		if result.Draft != nil {
			detail += fmt.Sprintf(" draft=%t", *result.Draft)
		}
		if result.BodyHead != "" {
			detail += " body_head=" + result.BodyHead
		}
		if r.Status == ChainRunCancelled {
			// Intent may have caused a side effect even when the observation changed.
			if result.Reason == "publish_rejected" {
				return nil
			}
			return insertChainNotificationTx(ctx, c, r.ID, r.Revision, ChainNotifyPublishCancelOutcome,
				buildChainPayload(snap, ChainRunCancelled, result.Reason, detail), now)
		}
		if result.Reason != "" {
			_, err = stopChainRunTx(ctx, c, snap, result.Reason, detail, now)
			return err
		}
		if _, err = c.ExecContext(ctx, `UPDATE chain_runs SET status='completed',revision=revision+1,next_check_at=NULL,check_failures=0,updated_at=?
   WHERE id=? AND revision=? AND status='running'`, now, r.ID, r.Revision); err != nil {
			return err
		}
		return insertChainNotificationTx(ctx, c, r.ID, r.Revision+1, ChainNotifyCompleted, buildChainPayload(snap, ChainRunCompleted, "", detail), now)
	})
}

func init() {
	registerInspectColumns("chain_publish", map[string]string{
		"default": "run_id seq repo pr review_seq verdict_hash expected_sha state started_at deadline finished_at " +
			"observed_sha observed_draft reason require_body_head",
		"notes": "detail observed_body_head",
		"never": "repo_id pr_node attempt_id",
	})
	registerInspectColumns("chain_publish_targets", map[string]string{
		"default": "run_id seq job_id status pr raw_sha256",
	})
	registerInspectColumns("chain_runs", map[string]string{
		"never": "publish_repo_id",
	})
	registerInspectColumns("chain_artifacts", map[string]string{
		"default": "repo pr",
		"parsed":  "unresolved_findings_json",
	})
}
