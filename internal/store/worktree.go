package store

// Managed worktree ledger (docs/28, Issue #118). A row is created in the same transaction
// as the run, job or hold that uses it; references are always derived from those rows,
// never counted.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// Allocation states. removed is terminal: its ID and path are never reused.
const (
	WorktreeReserved = "reserved"
	WorktreePresent  = "present"
	WorktreeRemoving = "removing"
	WorktreeRemoved  = "removed"
)

// Preparation failure reasons of a managed job (host_gate_preparations.reason).
const (
	PrepareReasonSpace           = "insufficient_space"
	PrepareReasonMissing         = "worktree_missing"
	PrepareReasonInvalid         = "worktree_invalid"
	PrepareReasonEndpointChanged = "worktree_endpoint_changed"
)

// WorktreeAttentionIncomplete marks a removal that may have deleted only part of the tree.
const WorktreeAttentionIncomplete = "cleanup_incomplete"

var (
	// ErrWorktreeBranchInUse: the branch belongs to another allocation that is not removed.
	ErrWorktreeBranchInUse = fmt.Errorf("%w: worktree_branch_in_use", ErrConflict)
	// ErrManagedWorktree: an external worker asked to claim a job of a managed worktree.
	ErrManagedWorktree = fmt.Errorf("%w: managed_worktree", ErrConflict)
)

// WorktreeAllocation is one row of worktree_allocations.
type WorktreeAllocation struct {
	ID               string     `json:"id"`
	Host             string     `json:"host"`
	Endpoint         string     `json:"-"`
	Root             string     `json:"-"`
	Path             string     `json:"path"`
	RepoPath         string     `json:"repo_path"`
	Branch           string     `json:"branch"`
	BaseRef          string     `json:"base_ref,omitempty"`
	BaseSHA          string     `json:"base_sha,omitempty"`
	State            string     `json:"state"`
	RemovingFrom     string     `json:"removing_from,omitempty"`
	PrepareStartedAt *time.Time `json:"prepare_started_at,omitempty"`
	Generation       int64      `json:"generation"`
	Attention        string     `json:"attention,omitempty"`
	LastCheck        string     `json:"last_check,omitempty"`
	ArchivePath      string     `json:"archive_path,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	RemovedAt        *time.Time `json:"removed_at,omitempty"`
	// MinFreeMB is set at launch time (never stored): worktrees.min_free_mb.
	MinFreeMB int `json:"-"`
}

// ArchiveDir is where the run artifacts of the worktree are moved before it is removed.
func (a *WorktreeAllocation) ArchiveDir() string {
	return path.Join(a.Root, config.ManagedArchiveDir, a.ID)
}

// ResumeConflict says why a run cannot be resumed in this worktree; nil when it can.
func (a *WorktreeAllocation) ResumeConflict() error {
	switch a.State {
	case WorktreePresent:
		return nil
	case WorktreeRemoving:
		return resumeConflict("worktree_cleanup_in_progress", "managed worktree %s is being cleaned up", a.ID)
	case WorktreeRemoved:
		return resumeConflict("worktree_removed", "managed worktree %s was removed", a.ID)
	default:
		return resumeConflict("worktree_not_prepared", "managed worktree %s was never prepared", a.ID)
	}
}

func (a *WorktreeAllocation) usable() bool {
	return a.State == WorktreeReserved || a.State == WorktreePresent
}

const worktreeSchemaSQL = `
CREATE TABLE IF NOT EXISTS worktree_allocations (
    id TEXT PRIMARY KEY,
    host TEXT NOT NULL,
    endpoint_json TEXT NOT NULL,
    root TEXT NOT NULL,
    path TEXT NOT NULL,
    repo_path TEXT NOT NULL,
    branch TEXT NOT NULL,
    base_ref TEXT NOT NULL DEFAULT '',
    base_sha TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK(state IN ('reserved','present','removing','removed')),
    removing_from TEXT NOT NULL DEFAULT '',
    prepare_started_at TEXT NULL,
    generation INTEGER NOT NULL DEFAULT 1,
    attention TEXT NOT NULL DEFAULT '',
    last_check TEXT NOT NULL DEFAULT '',
    archive_path TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    removed_at TEXT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_worktree_path ON worktree_allocations(host, path);
CREATE UNIQUE INDEX IF NOT EXISTS idx_worktree_branch
    ON worktree_allocations(host, repo_path, branch) WHERE state != 'removed';
`

func ensureWorktreeSchema(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, worktreeSchemaSQL); err != nil {
		return err
	}
	for _, c := range []struct{ table, name, ddl string }{
		{"jobs", "worktree_allocation_id", `TEXT NOT NULL DEFAULT ''`},
		{"chain_runs", "worktree_allocation_id", `TEXT NOT NULL DEFAULT ''`},
		{"held_jobs", "worktree_allocation_id", `TEXT NOT NULL DEFAULT ''`},
		{"host_gate_preparations", "retry_at", `INTEGER NOT NULL DEFAULT 0`},
		{"host_gate_preparations", "reason", `TEXT NOT NULL DEFAULT ''`},
	} {
		if err := ensureTableColumn(ctx, db, c.table, c.name, `ALTER TABLE `+c.table+` ADD COLUMN `+c.name+` `+c.ddl); err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_jobs_worktree ON jobs(worktree_allocation_id)
		WHERE worktree_allocation_id != ''`)
	return err
}

const worktreeColumns = `id, host, endpoint_json, root, path, repo_path, branch, base_ref, base_sha, state,
	removing_from, prepare_started_at, generation, attention, last_check, archive_path, created_at, updated_at, removed_at`

func scanAllocation(row rowScanner) (*WorktreeAllocation, error) {
	var a WorktreeAllocation
	var started, removed sql.NullString
	var created, updated string
	if err := row.Scan(&a.ID, &a.Host, &a.Endpoint, &a.Root, &a.Path, &a.RepoPath, &a.Branch, &a.BaseRef, &a.BaseSHA,
		&a.State, &a.RemovingFrom, &started, &a.Generation, &a.Attention, &a.LastCheck, &a.ArchivePath,
		&created, &updated, &removed); err != nil {
		return nil, err
	}
	a.CreatedAt, _ = parseTime(created)
	a.UpdatedAt, _ = parseTime(updated)
	if t, err := parseTime(started.String); started.Valid && err == nil {
		a.PrepareStartedAt = &t
	}
	if t, err := parseTime(removed.String); removed.Valid && err == nil {
		a.RemovedAt = &t
	}
	return &a, nil
}

func queryAllocation(ctx context.Context, q queryRower, id string) (*WorktreeAllocation, error) {
	a, err := scanAllocation(q.QueryRowContext(ctx, `SELECT `+worktreeColumns+` FROM worktree_allocations WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: worktree allocation %s", ErrNotFound, id)
	}
	return a, err
}

// GetWorktree returns one allocation.
func (s *Store) GetWorktree(ctx context.Context, id string) (*WorktreeAllocation, error) {
	return queryAllocation(ctx, s.readDB, id)
}

// ListWorktrees returns allocations, newest first. An empty state returns every state.
func (s *Store) ListWorktrees(ctx context.Context, state string) ([]*WorktreeAllocation, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+worktreeColumns+` FROM worktree_allocations
		WHERE ? = '' OR state = ? ORDER BY created_at DESC, id`, state, state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*WorktreeAllocation{}
	for rows.Next() {
		a, err := scanAllocation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func managedSpec(spec *WorktreeSpec) bool { return spec != nil && spec.Managed }

// PlanWorktree validates a managed worktree_spec and decides the ID, path and branch of a
// new allocation. It writes nothing. stateBranch is the branch of a chain's state_target.
func (s *Store) PlanWorktree(hostName string, spec *WorktreeSpec, stateBranch string) (*WorktreeAllocation, error) {
	invalid := func(format string, args ...any) (*WorktreeAllocation, error) {
		return nil, fmt.Errorf("%w: managed worktree: "+format, append([]any{ErrInvalidInput}, args...)...)
	}
	if !managedSpec(spec) {
		return invalid("worktree_spec.managed is not set")
	}
	if s.config == nil {
		return invalid("the server has no host configuration")
	}
	host, ok := s.config.Hosts[hostName]
	if !ok {
		return invalid("workspace host is not configured")
	}
	if !host.HostGateProbes() {
		return invalid("only Linux hosts are supported")
	}
	root, ok := config.ManagedRoot(host)
	if !ok {
		return invalid("hosts.%s.workdir_root must be an absolute path", hostName)
	}
	repo := strings.TrimSpace(spec.RepoPath)
	if !path.IsAbs(repo) || strings.ContainsAny(repo, "\x00\n") {
		return invalid("repo_path must be an absolute path")
	}
	repo = path.Clean(repo)
	base := strings.TrimSpace(spec.BaseRef)
	branch := strings.TrimSpace(spec.Branch)
	if stateBranch = strings.TrimSpace(stateBranch); stateBranch != "" {
		if branch != "" && branch != stateBranch {
			return invalid("worktree_spec.branch differs from state_target.branch")
		}
		branch = stateBranch
	}
	for _, ref := range []string{base, branch} {
		if strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, "\x00\n") {
			return invalid("invalid base_ref or branch")
		}
	}
	id, err := newUUIDv4()
	if err != nil {
		return nil, err
	}
	if branch == "" {
		branch = "qf/" + id
	}
	a := &WorktreeAllocation{
		ID: id, Host: hostName, Endpoint: config.EndpointSnapshot(host), Root: root,
		Path:     path.Join(root, config.ManagedWorktreeDir, id),
		RepoPath: repo, Branch: branch, BaseRef: base, State: WorktreeReserved, Generation: 1,
	}
	for _, p := range []string{a.RepoPath, a.Path, a.ArchiveDir()} {
		if config.PathDenied(p, host.DenyPaths) {
			return invalid("the repository or worktree path is denied by deny_paths")
		}
	}
	return a, nil
}

// insertAllocationTx writes a planned allocation. An allocation of the same branch that
// never reached a worker and has no references is closed instead of blocking it.
func (s *Store) insertAllocationTx(ctx context.Context, conn *sql.Conn, a *WorktreeAllocation) error {
	now := time.Now().UTC()
	nowStr := formatTime(now)
	other, err := scanAllocation(conn.QueryRowContext(ctx, `SELECT `+worktreeColumns+` FROM worktree_allocations
		WHERE host = ? AND repo_path = ? AND branch = ? AND state != 'removed'`, a.Host, a.RepoPath, a.Branch))
	switch {
	case err == nil:
		referenced, err := worktreeReferenced(ctx, conn, other)
		if err != nil {
			return err
		}
		if other.State != WorktreeReserved || other.PrepareStartedAt != nil || referenced {
			return fmt.Errorf("%w: the branch is used by allocation %s", ErrWorktreeBranchInUse, other.ID)
		}
		if err := closeUnstartedTx(ctx, conn, other.ID, nowStr); err != nil {
			return err
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO worktree_allocations
		(id, host, endpoint_json, root, path, repo_path, branch, base_ref, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'reserved', ?, ?)`,
		a.ID, a.Host, a.Endpoint, a.Root, a.Path, a.RepoPath, a.Branch, a.BaseRef, nowStr, nowStr)
	a.State, a.Generation, a.CreatedAt, a.UpdatedAt = WorktreeReserved, 1, now, now
	return err
}

func closeUnstartedTx(ctx context.Context, conn *sql.Conn, id, now string) error {
	_, err := conn.ExecContext(ctx, `UPDATE worktree_allocations SET state = 'removed', generation = generation + 1,
		updated_at = ?, removed_at = ? WHERE id = ? AND state = 'reserved' AND prepare_started_at IS NULL`, now, now, id)
	return err
}

// allocateJobTx creates the allocation of a single managed job and points p at it.
func (s *Store) allocateJobTx(ctx context.Context, conn *sql.Conn, p *CreateJobParams) (string, error) {
	if strings.TrimSpace(p.Workdir) != "" {
		return "", fmt.Errorf("%w: managed worktree: workdir must be empty", ErrInvalidInput)
	}
	a, err := s.PlanWorktree(strings.TrimSpace(p.Host), p.WorktreeSpec, "")
	if err != nil {
		return "", err
	}
	if err := s.insertAllocationTx(ctx, conn, a); err != nil {
		return "", err
	}
	p.Workdir, p.WorktreeAllocationID = a.Path, a.ID
	return a.ID, nil
}

// jobAllocationTx decides which allocation a new jobs row uses: a chain step inherits the
// run's (never allocating), a released hold keeps the one in its payload, and only a
// direct managed job allocates.
func (s *Store) jobAllocationTx(ctx context.Context, conn *sql.Conn, p *CreateJobParams, chainRunID string) (string, error) {
	id := p.WorktreeAllocationID
	if chainRunID != "" {
		if err := conn.QueryRowContext(ctx, `SELECT worktree_allocation_id FROM chain_runs WHERE id = ?`, chainRunID).Scan(&id); err != nil {
			return "", err
		}
		if id == "" && (managedSpec(p.WorktreeSpec) || p.WorktreeAllocationID != "") {
			return "", fmt.Errorf("%w: chain run %s has no managed worktree to inherit", ErrInvalidInput, chainRunID)
		}
	}
	if id == "" {
		if !managedSpec(p.WorktreeSpec) {
			return "", nil
		}
		return s.allocateJobTx(ctx, conn, p)
	}
	a, err := queryAllocation(ctx, conn, id)
	if errors.Is(err, ErrNotFound) || (err == nil && !a.usable()) {
		return "", fmt.Errorf("%w: managed worktree %s is not available", ErrInvalidInput, id)
	}
	if err != nil {
		return "", err
	}
	p.Workdir = a.Path
	return id, nil
}

// bindExplicitWorkdirTx applies the rule for registrations that name a path below
// <workdir_root>/qf-worktrees/ themselves: it must be exactly a usable allocation.
func (s *Store) bindExplicitWorkdirTx(ctx context.Context, conn *sql.Conn, p *CreateJobParams) error {
	workdir := strings.TrimSpace(p.Workdir)
	hostName := strings.TrimSpace(p.Host)
	if workdir == "" || s.config == nil {
		return nil
	}
	host, ok := s.config.Hosts[hostName]
	if !ok {
		return nil
	}
	root, ok := config.ManagedRoot(host)
	if !ok {
		return nil
	}
	clean := path.Clean(workdir)
	area := path.Join(root, config.ManagedWorktreeDir)
	if clean != area && !strings.HasPrefix(clean, area+"/") {
		return nil
	}
	var id, state string
	err := conn.QueryRowContext(ctx, `SELECT id, state FROM worktree_allocations WHERE host = ? AND path = ?`, hostName, clean).Scan(&id, &state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && state != WorktreeReserved && state != WorktreePresent) {
		return fmt.Errorf("%w: workdir is in the managed worktree area but is not a usable allocation", ErrConflict)
	}
	if err != nil {
		return err
	}
	if p.WorktreeSpec != nil {
		return fmt.Errorf("%w: worktree_spec must be omitted when workdir is a managed worktree", ErrInvalidInput)
	}
	p.Workdir, p.WorktreeAllocationID = clean, id
	return nil
}

func markPrepareStartedTx(ctx context.Context, conn *sql.Conn, jobID int64, now string) error {
	_, err := conn.ExecContext(ctx, `UPDATE worktree_allocations SET prepare_started_at = ?, updated_at = ?
		WHERE prepare_started_at IS NULL AND id = (SELECT worktree_allocation_id FROM jobs WHERE id = ?)`, now, now, jobID)
	return err
}

// MarkWorktreePresent records a verified preparation before the launch intent, so a
// worktree the agent ran in is always present.
func (s *Store) MarkWorktreePresent(ctx context.Context, job *Job, baseSHA string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := verifyHostClaim(ctx, conn, job); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `UPDATE worktree_allocations SET
			generation = generation + CASE WHEN state = 'reserved' THEN 1 ELSE 0 END,
			base_sha = CASE WHEN base_sha = '' THEN ? ELSE base_sha END,
			state = 'present', updated_at = ?
			WHERE id = ? AND state IN ('reserved','present')`,
			baseSHA, formatTime(time.Now().UTC()), job.WorktreeAllocationID)
		return requireAgentChangeRow(res, err)
	})
}

// underPath matches a column equal to or below an allocation path.
func underPath(column, p string) (string, []any) {
	prefix := p + "/"
	return "(" + column + " = ? OR substr(" + column + ", 1, ?) = ?)", []any{p, len([]rune(prefix)), prefix}
}

// worktreeReferenced reports whether unfinished work uses the worktree: a running chain
// run, a job that may still run, or a held job.
func worktreeReferenced(ctx context.Context, q queryRower, a *WorktreeAllocation) (bool, error) {
	exists := func(query string, args ...any) (bool, error) {
		var found bool
		err := q.QueryRowContext(ctx, `SELECT EXISTS(`+query+`)`, args...).Scan(&found)
		return found, err
	}
	jobPath, jobArgs := underPath("workdir", a.Path)
	heldPath, heldArgs := underPath("json_extract(payload_json, '$.workdir')", a.Path)
	for _, c := range []struct {
		query string
		args  []any
	}{
		{`SELECT 1 FROM chain_runs WHERE status = 'running' AND (worktree_allocation_id = ? OR workspace_key = ?)`,
			[]any{a.ID, ChainWorkspaceKey(a.Host, a.Path)}},
		// A queued pull request may still need its checkout to be resolved or fixed.
		{`SELECT 1 FROM integration_entries WHERE state != 'done' AND protected = 1 AND worktree_allocation_id = ?`,
			[]any{a.ID}},
		{`SELECT 1 FROM jobs WHERE status IN ('draft','queued','waiting','claimed') AND (worktree_allocation_id = ? OR (host = ? AND ` + jobPath + `))`,
			append([]any{a.ID, a.Host}, jobArgs...)},
		{`SELECT 1 FROM held_jobs WHERE status = 'held' AND (worktree_allocation_id = ?
			OR (json_valid(payload_json) AND json_extract(payload_json, '$.host') = ? AND ` + heldPath + `))`,
			append([]any{a.ID, a.Host}, heldArgs...)},
	} {
		if found, err := exists(c.query, c.args...); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// WorktreeRetention says when the worktree becomes removable by age. ok is false when it
// is kept indefinitely.
type WorktreeRetention struct {
	Completed bool
	Since     time.Time
}

func worktreeRetention(ctx context.Context, conn *sql.Conn, a *WorktreeAllocation) (WorktreeRetention, error) {
	r := WorktreeRetention{Since: a.CreatedAt}
	for _, q := range []string{
		`SELECT updated_at FROM chain_runs WHERE worktree_allocation_id = ?`,
		`SELECT updated_at FROM jobs WHERE worktree_allocation_id = ?`,
		`SELECT updated_at FROM held_jobs WHERE worktree_allocation_id = ?`,
	} {
		rows, err := conn.QueryContext(ctx, q, a.ID)
		if err != nil {
			return r, err
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return r, err
			}
			if t, err := parseTime(v); err == nil && t.After(r.Since) {
				r.Since = t
			}
		}
		if err := rows.Close(); err != nil {
			return r, err
		}
	}
	// The newest run decides; a single job has no run.
	var status string
	err := conn.QueryRowContext(ctx, `SELECT status FROM chain_runs WHERE worktree_allocation_id = ?
		ORDER BY created_at DESC, rowid DESC LIMIT 1`, a.ID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		err = conn.QueryRowContext(ctx, `SELECT status FROM jobs WHERE worktree_allocation_id = ? ORDER BY id DESC LIMIT 1`, a.ID).Scan(&status)
		r.Completed = status == string(StatusDone)
	} else {
		r.Completed = status == string(ChainRunCompleted)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}

// cleanupBlocker is the database half of the removal conditions (docs/28). It returns ""
// when the worktree may be handed to the worker checks.
func (s *Store) cleanupBlocker(ctx context.Context, conn *sql.Conn, a *WorktreeAllocation, now time.Time, ignoreRetention bool) (string, error) {
	if a.Attention != "" {
		return "attention:" + a.Attention, nil
	}
	referenced, err := worktreeReferenced(ctx, conn, a)
	if err != nil || referenced {
		return "referenced", err
	}
	jobPath, jobArgs := underPath("workdir", a.Path)
	var held, unknown bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workspace_holds WHERE
		job_id IN (SELECT id FROM jobs WHERE worktree_allocation_id = ?) OR (host = ? AND `+jobPath+`)),
		EXISTS(SELECT 1 FROM host_gate_attempts h JOIN jobs j ON j.id = h.job_id WHERE j.worktree_allocation_id = ? AND h.unknown)`,
		append(append([]any{a.ID, a.Host}, jobArgs...), a.ID)...).Scan(&held, &unknown); err != nil {
		return "", err
	}
	if held {
		return "workspace_held", nil
	}
	if unknown {
		return "attempt_unconfirmed", nil
	}
	if s.config == nil {
		return "host_unavailable", nil
	}
	host, ok := s.config.Hosts[a.Host]
	if !ok {
		return "host_unavailable", nil
	}
	if config.EndpointSnapshot(host) != a.Endpoint {
		return PrepareReasonEndpointChanged, nil
	}
	var paused, isolated bool
	err = conn.QueryRowContext(ctx, `SELECT paused_at <> 0, isolated FROM host_gate WHERE host = ?`, a.Host).Scan(&paused, &isolated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if paused {
		return "host_paused", nil
	}
	if isolated {
		return "host_isolated", nil
	}
	if !ignoreRetention {
		r, err := worktreeRetention(ctx, conn, a)
		if err != nil {
			return "", err
		}
		keep := s.config.Worktrees.KeepCompletedFor()
		if !r.Completed {
			var limited bool
			if keep, limited = s.config.Worktrees.KeepFailedFor(); !limited {
				return "retention", nil
			}
		}
		if now.Before(r.Since.Add(keep)) {
			return "retention", nil
		}
	}
	return "", nil
}

// WorktreeCleanupPlan is what the worker checks of one cleanup need.
type WorktreeCleanupPlan struct {
	Allocation *WorktreeAllocation
	// Blocked is the database condition that stopped the cleanup; empty otherwise.
	Blocked string
	// Closed: the worktree never reached a worker, so no command is needed.
	Closed bool
	// Nonces are the launch attempts of the allocation's jobs.
	Nonces []string
	// OperatorStopped are the attempts an operator declared stopped.
	OperatorStopped []string
	// VerifiedHeads are commits the fleet itself confirmed on GitHub.
	VerifiedHeads []string
}

func queryStrings(ctx context.Context, conn *sql.Conn, query string, args ...any) ([]string, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func cleanupInputsTx(ctx context.Context, conn *sql.Conn, plan *WorktreeCleanupPlan) error {
	id := plan.Allocation.ID
	const attempts = `SELECT l.nonce FROM launch_attempts l JOIN jobs j ON j.id = l.job_id WHERE j.worktree_allocation_id = ?`
	var err error
	if plan.Nonces, err = queryStrings(ctx, conn, attempts, id); err != nil {
		return err
	}
	if plan.OperatorStopped, err = queryStrings(ctx, conn, attempts+` AND l.outcome = ?`, id, AttemptOutcomeOperatorStopped); err != nil {
		return err
	}
	// Only values the fleet verified against GitHub; never an agent's own report.
	const runs = `(SELECT id FROM chain_runs WHERE worktree_allocation_id = ?)`
	plan.VerifiedHeads, err = queryStrings(ctx, conn, `
		SELECT head_sha FROM chain_state_heads WHERE head_sha <> '' AND run_id IN `+runs+`
		UNION SELECT verified_head_sha FROM chain_publish_targets WHERE verified_head_sha <> '' AND run_id IN `+runs+`
		UNION SELECT head_sha FROM chain_fix_heads WHERE head_sha <> '' AND state = 'final' AND source = 'github' AND run_id IN `+runs+`
		UNION SELECT observed_sha FROM chain_publish WHERE observed_sha <> '' AND state = 'completed' AND run_id IN `+runs,
		id, id, id, id)
	return err
}

// PlanWorktreeCleanup evaluates the database conditions without changing the state.
func (s *Store) PlanWorktreeCleanup(ctx context.Context, id string, ignoreRetention bool) (*WorktreeCleanupPlan, error) {
	var plan *WorktreeCleanupPlan
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		plan, err = s.planCleanupTx(ctx, conn, id, ignoreRetention)
		return err
	})
	return plan, err
}

func (s *Store) planCleanupTx(ctx context.Context, conn *sql.Conn, id string, ignoreRetention bool) (*WorktreeCleanupPlan, error) {
	a, err := queryAllocation(ctx, conn, id)
	if err != nil {
		return nil, err
	}
	plan := &WorktreeCleanupPlan{Allocation: a}
	if !a.usable() {
		plan.Blocked = "state:" + a.State
		return plan, nil
	}
	if plan.Blocked, err = s.cleanupBlocker(ctx, conn, a, time.Now().UTC(), ignoreRetention); err != nil || plan.Blocked != "" {
		return plan, err
	}
	return plan, cleanupInputsTx(ctx, conn, plan)
}

// ClaimWorktreeCleanup re-checks the database conditions and moves the allocation to
// removing in one transaction. generation 0 accepts any generation. An allocation that
// never reached a worker is closed here.
func (s *Store) ClaimWorktreeCleanup(ctx context.Context, id string, generation int64, ignoreRetention bool) (*WorktreeCleanupPlan, error) {
	var plan *WorktreeCleanupPlan
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		if plan, err = s.planCleanupTx(ctx, conn, id, ignoreRetention); err != nil {
			return err
		}
		a := plan.Allocation
		if generation != 0 && a.Generation != generation {
			return fmt.Errorf("%w: allocation %s is at generation %d, not %d", ErrConflict, id, a.Generation, generation)
		}
		if plan.Blocked != "" {
			return nil
		}
		now := formatTime(time.Now().UTC())
		if a.State == WorktreeReserved && a.PrepareStartedAt == nil {
			plan.Closed = true
			if err := closeUnstartedTx(ctx, conn, id, now); err != nil {
				return err
			}
		} else {
			res, err := conn.ExecContext(ctx, `UPDATE worktree_allocations SET removing_from = state, state = 'removing',
				archive_path = ?, generation = generation + 1, updated_at = ? WHERE id = ? AND generation = ?`,
				a.ArchiveDir(), now, id, a.Generation)
			if err := requireAgentChangeRow(res, err); err != nil {
				return err
			}
		}
		plan.Allocation, err = queryAllocation(ctx, conn, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// RemovingWorktree returns the worker inputs of an allocation left in removing.
func (s *Store) RemovingWorktree(ctx context.Context, id string) (*WorktreeCleanupPlan, error) {
	plan := &WorktreeCleanupPlan{}
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		if plan.Allocation, err = queryAllocation(ctx, conn, id); err != nil {
			return err
		}
		if plan.Allocation.State != WorktreeRemoving {
			return ErrConflict
		}
		return cleanupInputsTx(ctx, conn, plan)
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// Results of a worker-side cleanup.
const (
	// WorktreeCleanupRemoved: neither the path nor the registration exists.
	WorktreeCleanupRemoved = "removed"
	// WorktreeCleanupRefused: a check failed and the worktree is intact.
	WorktreeCleanupRefused = "refused"
	// WorktreeCleanupIncomplete: the worktree may be partially deleted.
	WorktreeCleanupIncomplete = "incomplete"
	// WorktreeCleanupRemovable: every check passed (check mode only).
	WorktreeCleanupRemovable = "removable"
	// WorktreeCleanupUnknown: the worker could not be asked; the state stays as it is.
	WorktreeCleanupUnknown = "unknown"
)

// WorktreeCheck is the last cleanup judgement, stored as last_check.
type WorktreeCheck struct {
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
	// Unreadable counts processes whose cwd and environment could not be read.
	Unreadable int       `json:"unreadable_processes,omitempty"`
	CheckedAt  time.Time `json:"checked_at"`
}

// RecordWorktreeCheck stores a judgement that changes nothing else.
func (s *Store) RecordWorktreeCheck(ctx context.Context, id string, check WorktreeCheck) error {
	b, err := json.Marshal(check)
	if err != nil {
		return err
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE worktree_allocations SET last_check = ? WHERE id = ?`, string(b), id)
		return err
	})
}

// FinishWorktreeCleanup records the result of the worker step of a removing allocation.
func (s *Store) FinishWorktreeCleanup(ctx context.Context, id string, generation int64, check WorktreeCheck) (*WorktreeAllocation, error) {
	b, err := json.Marshal(check)
	if err != nil {
		return nil, err
	}
	var out *WorktreeAllocation
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		now := formatTime(time.Now().UTC())
		set, args := `last_check = ?`, []any{string(b)}
		switch check.Result {
		case WorktreeCleanupRemoved:
			set += `, state = 'removed', removing_from = '', attention = '', removed_at = ?, updated_at = ?, generation = generation + 1`
			args = append(args, now, now)
		case WorktreeCleanupRefused:
			set += `, state = removing_from, removing_from = '', updated_at = ?, generation = generation + 1`
			args = append(args, now)
		case WorktreeCleanupIncomplete:
			set += `, attention = ?, updated_at = ?`
			args = append(args, WorktreeAttentionIncomplete, now)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE worktree_allocations SET `+set+` WHERE id = ? AND state = 'removing' AND generation = ?`,
			append(args, id, generation)...); err != nil {
			return err
		}
		out, err = queryAllocation(ctx, conn, id)
		return err
	})
	return out, err
}

// ForgetWorktree closes the ledger row after the caller confirmed on the worker that
// neither the path nor the registration exists.
func (s *Store) ForgetWorktree(ctx context.Context, id string, generation int64) (*WorktreeAllocation, error) {
	var out *WorktreeAllocation
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		a, err := queryAllocation(ctx, conn, id)
		if err != nil {
			return err
		}
		if a.State == WorktreeRemoved || a.Generation != generation {
			return fmt.Errorf("%w: allocation %s changed", ErrConflict, id)
		}
		if referenced, err := worktreeReferenced(ctx, conn, a); err != nil {
			return err
		} else if referenced {
			return fmt.Errorf("%w: allocation %s is still referenced", ErrConflict, id)
		}
		now := formatTime(time.Now().UTC())
		// The archive location is kept so that logs moved there stay readable.
		if _, err := conn.ExecContext(ctx, `UPDATE worktree_allocations SET state = 'removed', removing_from = '',
			attention = '', archive_path = ?, generation = generation + 1, updated_at = ?, removed_at = ? WHERE id = ?`,
			a.ArchiveDir(), now, now, id); err != nil {
			return err
		}
		out, err = queryAllocation(ctx, conn, id)
		return err
	})
	return out, err
}

// WorktreeReferenced reports whether unfinished work uses the allocation.
func (s *Store) WorktreeReferenced(ctx context.Context, id string) (bool, error) {
	a, err := s.GetWorktree(ctx, id)
	if err != nil {
		return false, err
	}
	return worktreeReferenced(ctx, s.readDB, a)
}

// ChainWorktree returns the managed worktree of a run, or nil.
func (s *Store) ChainWorktree(ctx context.Context, run *ChainRun) (*WorktreeAllocation, error) {
	if run == nil || run.WorktreeAllocationID == "" {
		return nil, nil
	}
	return s.GetWorktree(ctx, run.WorktreeAllocationID)
}

func init() {
	// Paths, the repository and the endpoint of managed worktrees are not collected.
	registerInspectColumns("worktree_allocations", map[string]string{
		"never": "id host endpoint_json root path repo_path branch base_ref base_sha state removing_from prepare_started_at generation attention last_check archive_path created_at updated_at removed_at",
	})
	registerInspectColumns("jobs", map[string]string{
		"default": "worktree_allocation_id",
	})
	registerInspectColumns("held_jobs", map[string]string{
		"default": "worktree_allocation_id",
	})
	registerInspectColumns("chain_runs", map[string]string{
		"default": "worktree_allocation_id",
	})
}
