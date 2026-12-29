package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/sqlitero"
)

// Read-only database access for `quota-fleet simulate` (docs/29, Issue #112).
// Never calls store.Open (which runs migrations) and never selects prompt, title,
// instructions, acceptance criteria, result text, raw session_id, or created_by.

// UsageSnapshotRow is one row of usage_snapshot_history.
type UsageSnapshotRow struct {
	ID           int64
	FirstSeenAt  time.Time
	LastSeenAt   time.Time
	PollSeconds  int
	Format       string
	Status       string
	ErrorCode    string
	ContentHash  string
	SnapshotJSON string
}

// CooldownEventRow is one row of cooldown_events.
type CooldownEventRow struct {
	ID              int64
	Pool            string
	Event           string // triggered | extended | cleared | observed
	At              time.Time
	ActiveUntil     time.Time
	TriggeredAt     time.Time
	ConsecutiveHits int
	JobID           *int64
	ReasonCode      string
}

// SimJobRecord holds non-sensitive scheduling, execution, and #108 consumption fields
// for one job row.
type SimJobRecord struct {
	ID              int64
	Status          Status
	Agent           string
	Model           string
	LaunchedModel   string
	Pool            string
	AltPools        []string
	Host            string
	ParentID        *int64
	Attempts        int
	ClaimedAt       *time.Time
	CompletedAt     *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	Effort          string
	Project         string
	Priority        string
	SessionSource   string
	SelectedAgent   string
	SelectedModel   string
	SelectedPool    string
	SelectionMode   string
	AdmissionReq    *AdmissionRequest
	UsageStart      *UsageMeasurement
	UsageEnd        *UsageMeasurement
	ClaimNonce      string
	Requeued        bool
	UsageDelta      *UsageDelta
	UsageOverlapped bool
	UsageExcluded   string // "" | retried | not_comparable | overlapped
}

// SimRegistration is one canonical job registration reconstructed from held_jobs and jobs
// without double-counting released holds.
type SimRegistration struct {
	RegistrationID string // "held:<id>" or "job:<id>"
	SourceKind     string // "held" or "job"
	HeldID         string
	JobID          int64
	RegisteredAt   time.Time

	AdmissionRequest *AdmissionRequest

	// Non-mutated metadata
	ParentID      *int64
	Host          string
	Project       string
	Priority      string
	SessionSource string

	// Raw stored target fields (used when recording baseline actuals)
	RequestedPool     string
	RequestedAltPools []string
	RequestedAgent    string
	RequestedModel    string
	RequestedEffort   string

	// Recorded actuals for --baseline recorded
	RecordedHeld         bool
	RecordedHeldStatus   HeldStatus
	RecordedReleasedAt   *time.Time
	RecordedCancelledAt  *time.Time
	RecordedReleasedPool string
	RecordedCancelReason string
	Job                  *SimJobRecord
	ManualNotes          []string
}

// SimReadOptions configures a single read-only snapshot load for simulation.
type SimReadOptions struct {
	InstanceID   string
	From         time.Time
	To           time.Time
	ResolvePool  func(pool, agent, model string) string
	HistoryLimit int // default 1000
}

// SimDataset is everything loaded in a single read-only SQLite transaction for simulate.
type SimDataset struct {
	WindowFrom         time.Time
	WindowTo           time.Time
	Unsupported        []string
	Snapshots          []UsageSnapshotRow
	InitialCooldowns   map[string]quota.CooldownState
	CooldownEvents     []CooldownEventRow
	Registrations      []SimRegistration
	InitialHeldBacklog []SimRegistration
	InitialActiveJobs  []SimJobRecord
	ReferencedJobs     map[int64]*Job
	UsageAttempts      map[string][]quota.UsageAttempt
	HistoricalDoneJobs []SimJobRecord
}

// SimulateReader opens a SQLite database strictly read-only for replay.
type SimulateReader struct {
	db *sql.DB
}

// NewSimulateReader opens path with mode=ro and PRAGMA query_only=1.
func NewSimulateReader(path string) (*SimulateReader, error) {
	db, err := sqlitero.Open(path, true)
	if err != nil {
		return nil, err
	}
	return &SimulateReader{db: db}, nil
}

// Close closes the underlying read-only DB handle.
func (r *SimulateReader) Close() error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.Close()
}

type simReadTx struct {
	ctx         context.Context
	tx          *sql.Tx
	cols        map[string]map[string]bool
	unsupported map[string]struct{}
	resolvePool poolResolver
}

func (q *simReadTx) tableCols(table string) (map[string]bool, error) {
	if c, ok := q.cols[table]; ok {
		return c, nil
	}
	rows, err := q.tx.QueryContext(q.ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	q.cols[table] = found
	return found, nil
}

func (q *simReadTx) noteUnsupported(name string) {
	q.unsupported[name] = struct{}{}
}

// Read loads all replay inputs inside one read-only transaction.
func (r *SimulateReader) Read(ctx context.Context, opts SimReadOptions) (*SimDataset, error) {
	if opts.From.IsZero() || opts.To.IsZero() || !opts.To.After(opts.From) {
		return nil, fmt.Errorf("%w: simulation window requires from < to", ErrInvalidInput)
	}
	fromUTC := opts.From.UTC()
	toUTC := opts.To.UTC()
	histLimit := opts.HistoryLimit
	if histLimit <= 0 {
		histLimit = 1000
	}
	resolve := opts.ResolvePool
	if resolve == nil {
		resolve = func(pool, agent, model string) string { return pool }
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Pin the WAL snapshot immediately so every query sees one consistent database state.
	var dummy int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master LIMIT 1`).Scan(&dummy); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("simulate: pin read snapshot: %w", err)
	}

	q := &simReadTx{
		ctx:         ctx,
		tx:          tx,
		cols:        make(map[string]map[string]bool),
		unsupported: make(map[string]struct{}),
		resolvePool: resolve,
	}

	// Verify meta.instance_id when configured.
	if strings.TrimSpace(opts.InstanceID) != "" {
		metaCols, err := q.tableCols("meta")
		if err != nil {
			return nil, err
		}
		if len(metaCols) == 0 {
			return nil, ErrInstanceMismatch
		}
		var recorded string
		err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaKeyInstanceID).Scan(&recorded)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInstanceMismatch
		}
		if err != nil {
			return nil, fmt.Errorf("simulate: read instance_id: %w", err)
		}
		if recorded == "" || recorded != opts.InstanceID {
			return nil, ErrInstanceMismatch
		}
	}

	ds := &SimDataset{
		WindowFrom:       fromUTC,
		WindowTo:         toUTC,
		InitialCooldowns: make(map[string]quota.CooldownState),
		ReferencedJobs:   make(map[int64]*Job),
		UsageAttempts:    make(map[string][]quota.UsageAttempt),
	}

	// 1. usage_snapshot_history
	if err := q.loadSnapshots(ds, fromUTC, toUTC); err != nil {
		return nil, err
	}

	// 2. cooldown_events
	if err := q.loadCooldownEvents(ds, fromUTC, toUTC); err != nil {
		return nil, err
	}

	// 3. held_jobs + jobs -> canonical registrations, initial held backlog, initial active jobs
	if err := q.loadRegistrationsAndJobs(ds, fromUTC, toUTC); err != nil {
		return nil, err
	}

	// 4. Manual intervention annotations (gate_decisions, job_agent_changes)
	if err := q.annotateManualInterventions(ds); err != nil {
		return nil, err
	}

	// 5. usage_intervals for project budgets
	if err := q.loadBudgetAttempts(ds, fromUTC, toUTC); err != nil {
		return nil, err
	}

	// 6. Historical done jobs & #108 classification
	if err := q.loadHistoricalAndClassifyUsage(ds, toUTC, histLimit); err != nil {
		return nil, err
	}

	if len(q.unsupported) > 0 {
		ds.Unsupported = make([]string, 0, len(q.unsupported))
		for u := range q.unsupported {
			ds.Unsupported = append(ds.Unsupported, u)
		}
		sort.Strings(ds.Unsupported)
	}
	return ds, nil
}

func (q *simReadTx) loadSnapshots(ds *SimDataset, from, to time.Time) error {
	cols, err := q.tableCols("usage_snapshot_history")
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		q.noteUnsupported("usage_snapshot_history")
		return nil
	}

	fromLookback := from.Add(-2 * time.Hour).UTC().Format(historySecond)
	toBound := to.UTC().Format(historySecond)
	fromBound := from.UTC().Format(historySecond)

	byID := make(map[int64]UsageSnapshotRow)
	scanRows := func(rows *sql.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var r UsageSnapshotRow
			var firstRaw, lastRaw string
			if err := rows.Scan(&r.ID, &firstRaw, &lastRaw, &r.PollSeconds, &r.Format, &r.Status, &r.ErrorCode, &r.ContentHash, &r.SnapshotJSON); err != nil {
				return err
			}
			var err error
			if r.FirstSeenAt, err = parseTime(firstRaw); err != nil {
				return fmt.Errorf("parse usage_snapshot_history.first_seen_at (id=%d): %w", r.ID, err)
			}
			if r.LastSeenAt, err = parseTime(lastRaw); err != nil {
				return fmt.Errorf("parse usage_snapshot_history.last_seen_at (id=%d): %w", r.ID, err)
			}
			if !r.FirstSeenAt.Before(to) {
				continue
			}
			byID[r.ID] = r
		}
		return rows.Err()
	}

	const selectSnap = `SELECT id, first_seen_at, last_seen_at, poll_seconds, format, status, error_code, content_hash, snapshot_json FROM usage_snapshot_history`

	// Rows overlapping [from - 2h, to)
	rows, err := q.tx.QueryContext(q.ctx, selectSnap+` WHERE substr(first_seen_at,1,19) <= ? AND substr(last_seen_at,1,19) >= ?`, toBound, fromLookback)
	if err != nil {
		return err
	}
	if err := scanRows(rows); err != nil {
		return err
	}

	// Latest prior ok snapshot for carry-forward even if older than 2h
	rows, err = q.tx.QueryContext(q.ctx, selectSnap+` WHERE status = 'ok' AND substr(first_seen_at,1,19) <= ? ORDER BY substr(first_seen_at,1,19) DESC, id DESC LIMIT 10`, fromBound)
	if err != nil {
		return err
	}
	if err := scanRows(rows); err != nil {
		return err
	}

	// Latest prior row of any status (covers continuity if a long-lived row started earlier)
	rows, err = q.tx.QueryContext(q.ctx, selectSnap+` WHERE substr(first_seen_at,1,19) <= ? ORDER BY substr(last_seen_at,1,19) DESC, id DESC LIMIT 10`, fromBound)
	if err != nil {
		return err
	}
	if err := scanRows(rows); err != nil {
		return err
	}

	snaps := make([]UsageSnapshotRow, 0, len(byID))
	for _, r := range byID {
		snaps = append(snaps, r)
	}
	sort.Slice(snaps, func(i, j int) bool {
		if !snaps[i].FirstSeenAt.Equal(snaps[j].FirstSeenAt) {
			return snaps[i].FirstSeenAt.Before(snaps[j].FirstSeenAt)
		}
		return snaps[i].ID < snaps[j].ID
	})
	ds.Snapshots = snaps
	return nil
}

func (q *simReadTx) loadCooldownEvents(ds *SimDataset, from, to time.Time) error {
	cols, err := q.tableCols("cooldown_events")
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		q.noteUnsupported("cooldown_events")
		return nil
	}

	toBound := to.UTC().Format(historySecond)
	rows, err := q.tx.QueryContext(q.ctx, `SELECT id, pool, event, at, active_until, triggered_at, consecutive_hits, job_id, reason_code
		FROM cooldown_events WHERE substr(at,1,19) <= ?`, toBound)
	if err != nil {
		return err
	}
	defer rows.Close()

	latestBefore := make(map[string]CooldownEventRow)
	var inWindow []CooldownEventRow
	for rows.Next() {
		var e CooldownEventRow
		var atRaw, untilRaw, trigRaw string
		var jobID sql.NullInt64
		if err := rows.Scan(&e.ID, &e.Pool, &e.Event, &atRaw, &untilRaw, &trigRaw, &e.ConsecutiveHits, &jobID, &e.ReasonCode); err != nil {
			return err
		}
		if e.At, err = parseTime(atRaw); err != nil {
			return err
		}
		if e.ActiveUntil, err = parseTime(untilRaw); err != nil {
			return err
		}
		if e.TriggeredAt, err = parseTime(trigRaw); err != nil {
			return err
		}
		if jobID.Valid {
			v := jobID.Int64
			e.JobID = &v
		}
		if !e.At.Before(to) {
			continue
		}
		if !e.At.After(from) {
			if prev, ok := latestBefore[e.Pool]; !ok || e.At.After(prev.At) || (e.At.Equal(prev.At) && e.ID > prev.ID) {
				latestBefore[e.Pool] = e
			}
			continue
		}
		inWindow = append(inWindow, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for pool, e := range latestBefore {
		if e.Event != "cleared" && e.ConsecutiveHits > 0 {
			ds.InitialCooldowns[pool] = quota.CooldownState{
				Pool:            pool,
				ActiveUntil:     e.ActiveUntil,
				TriggeredAt:     e.TriggeredAt,
				ConsecutiveHits: e.ConsecutiveHits,
				LastJobID:       e.JobID,
				UpdatedAt:       e.At,
			}
		}
	}
	sort.Slice(inWindow, func(i, j int) bool {
		if !inWindow[i].At.Equal(inWindow[j].At) {
			return inWindow[i].At.Before(inWindow[j].At)
		}
		return inWindow[i].ID < inWindow[j].ID
	})
	ds.CooldownEvents = inWindow
	return nil
}

type simHeldPayload struct {
	AdmissionRequest *AdmissionRequest `json:"admission_request"`
	ParentID         *int64            `json:"parent_id"`
	Host             string            `json:"host"`
	Project          string            `json:"project"`
	Priority         string            `json:"priority"`
	SessionSource    string            `json:"session_source"`
	Agent            string            `json:"agent"`
	Model            string            `json:"model"`
	Pool             string            `json:"pool"`
	AltPools         []string          `json:"alt_pools"`
	Effort           string            `json:"effort"`
}

func (q *simReadTx) loadRegistrationsAndJobs(ds *SimDataset, from, to time.Time) error {
	jobCols, err := q.tableCols("jobs")
	if err != nil {
		return err
	}
	if len(jobCols) == 0 {
		q.noteUnsupported("jobs")
		return nil
	}
	if !jobCols["admission_request"] {
		q.noteUnsupported("jobs.admission_request")
	}

	heldCols, err := q.tableCols("held_jobs")
	if err != nil {
		return err
	}

	// Track every job.id that originated from a held_jobs release so we never double-count.
	allReleasedJobIDs := make(map[int64]bool)
	heldReleasedAtOrAfterFrom := make(map[int64]bool)
	var inWindowHolds []SimRegistration
	var initialBacklog []SimRegistration
	linkedJobIDs := make(map[int64]struct{})

	if len(heldCols) > 0 {
		relRows, err := q.tx.QueryContext(q.ctx, `SELECT released_job_id FROM held_jobs WHERE released_job_id IS NOT NULL`)
		if err != nil {
			return err
		}
		for relRows.Next() {
			var jid int64
			if err := relRows.Scan(&jid); err != nil {
				relRows.Close()
				return err
			}
			allReleasedJobIDs[jid] = true
		}
		if err := relRows.Err(); err != nil {
			relRows.Close()
			return err
		}
		relRows.Close()

		cancelReasonCol := "''"
		if heldCols["cancel_reason"] {
			cancelReasonCol = "cancel_reason"
		}
		toBound := to.UTC().Format(historySecond)
		fromBound := from.Add(-time.Second).UTC().Format(historySecond)
		query := fmt.Sprintf(`SELECT id, status, pool, alt_pools, payload_json, released_job_id, released_pool, released_at, cancelled_at, created_at, %s
			FROM held_jobs
			WHERE substr(created_at,1,19) <= ?
			  AND (substr(created_at,1,19) >= ? OR status = 'held' OR (released_at IS NOT NULL AND substr(released_at,1,19) >= ?) OR (cancelled_at IS NOT NULL AND substr(cancelled_at,1,19) >= ?))`,
			cancelReasonCol)
		hRows, err := q.tx.QueryContext(q.ctx, query, toBound, fromBound, fromBound, fromBound)
		if err != nil {
			return err
		}
		for hRows.Next() {
			var (
				id, statusStr, pool, altStr, payloadJSON, releasedPool, createdRaw, cancelReason string
				releasedJobID                                                                    sql.NullInt64
				releasedRaw, cancelledRaw                                                        sql.NullString
			)
			if err := hRows.Scan(&id, &statusStr, &pool, &altStr, &payloadJSON, &releasedJobID, &releasedPool, &releasedRaw, &cancelledRaw, &createdRaw, &cancelReason); err != nil {
				hRows.Close()
				return err
			}
			createdAt, err := parseTime(createdRaw)
			if err != nil {
				hRows.Close()
				return err
			}
			if !createdAt.Before(to) {
				continue
			}
			var relAt, canAt *time.Time
			if releasedRaw.Valid && releasedRaw.String != "" {
				t, err := parseTime(releasedRaw.String)
				if err != nil {
					hRows.Close()
					return err
				}
				relAt = &t
			}
			if cancelledRaw.Valid && cancelledRaw.String != "" {
				t, err := parseTime(cancelledRaw.String)
				if err != nil {
					hRows.Close()
					return err
				}
				canAt = &t
			}
			alts, err := decodeAltPools(altStr)
			if err != nil {
				hRows.Close()
				return err
			}
			var pl simHeldPayload
			if strings.TrimSpace(payloadJSON) != "" {
				_ = json.Unmarshal([]byte(payloadJSON), &pl)
			}
			reg := SimRegistration{
				RegistrationID:       "held:" + id,
				SourceKind:           "held",
				HeldID:               id,
				RegisteredAt:         createdAt,
				AdmissionRequest:     pl.AdmissionRequest,
				ParentID:             pl.ParentID,
				Host:                 pl.Host,
				Project:              pl.Project,
				Priority:             pl.Priority,
				SessionSource:        pl.SessionSource,
				RequestedPool:        pool,
				RequestedAltPools:    alts,
				RequestedAgent:       pl.Agent,
				RequestedModel:       pl.Model,
				RequestedEffort:      pl.Effort,
				RecordedHeld:         true,
				RecordedHeldStatus:   HeldStatus(statusStr),
				RecordedReleasedAt:   relAt,
				RecordedCancelledAt:  canAt,
				RecordedReleasedPool: releasedPool,
				RecordedCancelReason: cancelReason,
			}
			if releasedJobID.Valid {
				reg.JobID = releasedJobID.Int64
				linkedJobIDs[releasedJobID.Int64] = struct{}{}
			}
			if !createdAt.Before(from) {
				inWindowHolds = append(inWindowHolds, reg)
			} else {
				stillHeldAtFrom := HeldStatus(statusStr) == HeldStatusHeld ||
					(relAt != nil && !relAt.Before(from)) ||
					(canAt != nil && !canAt.Before(from))
				if stillHeldAtFrom {
					initialBacklog = append(initialBacklog, reg)
					if releasedJobID.Valid && relAt != nil && !relAt.Before(from) {
						heldReleasedAtOrAfterFrom[releasedJobID.Int64] = true
					}
				}
			}
		}
		if err := hRows.Err(); err != nil {
			hRows.Close()
			return err
		}
		hRows.Close()
	}

	// Load linked jobs for held_jobs.
	linkedJobs, err := q.loadMinJobsByIDs(jobCols, linkedJobIDs)
	if err != nil {
		return err
	}
	for i := range inWindowHolds {
		if inWindowHolds[i].JobID > 0 {
			if j, ok := linkedJobs[inWindowHolds[i].JobID]; ok {
				inWindowHolds[i].Job = j
			}
		}
	}
	for i := range initialBacklog {
		if initialBacklog[i].JobID > 0 {
			if j, ok := linkedJobs[initialBacklog[i].JobID]; ok {
				initialBacklog[i].Job = j
			}
		}
	}

	// Load in-window direct jobs (not released from held_jobs).
	fromBound := from.Add(-time.Second).UTC().Format(historySecond)
	toBound := to.UTC().Format(historySecond)
	windowJobs, err := q.queryMinJobs(jobCols, `WHERE substr(created_at,1,19) >= ? AND substr(created_at,1,19) <= ?`, fromBound, toBound)
	if err != nil {
		return err
	}
	regs := make([]SimRegistration, 0, len(inWindowHolds)+len(windowJobs))
	regs = append(regs, inWindowHolds...)
	for _, j := range windowJobs {
		if j.CreatedAt.Before(from) || !j.CreatedAt.Before(to) {
			continue
		}
		if allReleasedJobIDs[j.ID] {
			continue
		}
		jCopy := j
		regs = append(regs, SimRegistration{
			RegistrationID:    fmt.Sprintf("job:%d", j.ID),
			SourceKind:        "job",
			JobID:             j.ID,
			RegisteredAt:      j.CreatedAt,
			AdmissionRequest:  j.AdmissionReq,
			ParentID:          j.ParentID,
			Host:              j.Host,
			Project:           j.Project,
			Priority:          j.Priority,
			SessionSource:     j.SessionSource,
			RequestedPool:     j.Pool,
			RequestedAltPools: j.AltPools,
			RequestedAgent:    j.Agent,
			RequestedModel:    j.Model,
			RequestedEffort:   j.Effort,
			RecordedHeld:      false,
			Job:               &jCopy,
		})
	}
	sortSimRegistrations(regs)
	sortSimRegistrations(initialBacklog)
	ds.Registrations = regs
	ds.InitialHeldBacklog = initialBacklog

	// Load initial in-flight jobs at t = from (design.md §4.2.2).
	doneClause := `status = 'done' AND substr(updated_at,1,19) >= ?`
	if jobCols["completed_at"] {
		doneClause = `status = 'done' AND ((completed_at IS NOT NULL AND substr(completed_at,1,19) >= ?) OR (completed_at IS NULL AND substr(updated_at,1,19) >= ?))`
	}
	var activeArgs []any
	activeWhere := `WHERE substr(created_at,1,19) <= ? AND (status IN ('waiting','queued','claimed') OR (` + doneClause + `) OR (status IN ('failed','cancelled') AND substr(updated_at,1,19) >= ?))`
	fromSec := from.UTC().Format(historySecond)
	fromSecMinus := from.Add(-time.Second).UTC().Format(historySecond)
	if jobCols["completed_at"] {
		activeArgs = []any{fromSec, fromSecMinus, fromSecMinus, fromSecMinus}
	} else {
		activeArgs = []any{fromSec, fromSecMinus, fromSecMinus}
	}
	candActive, err := q.queryMinJobs(jobCols, activeWhere, activeArgs...)
	if err != nil {
		return err
	}
	for _, j := range candActive {
		if !j.CreatedAt.Before(from) {
			continue
		}
		if heldReleasedAtOrAfterFrom[j.ID] {
			continue
		}
		stillActive := false
		switch j.Status {
		case StatusWaiting, StatusQueued, StatusClaimed:
			stillActive = true
		case StatusDone:
			if j.CompletedAt != nil && !j.CompletedAt.IsZero() {
				stillActive = !j.CompletedAt.Before(from)
			} else if j.UsageEnd != nil && !j.UsageEnd.MeasuredAt.IsZero() {
				stillActive = !j.UsageEnd.MeasuredAt.Before(from)
			} else {
				stillActive = !j.UpdatedAt.Before(from)
			}
		case StatusFailed, StatusCancelled:
			stillActive = !j.UpdatedAt.Before(from)
		}
		if stillActive {
			ds.InitialActiveJobs = append(ds.InitialActiveJobs, j)
		}
	}
	sort.Slice(ds.InitialActiveJobs, func(i, j int) bool {
		if !ds.InitialActiveJobs[i].CreatedAt.Equal(ds.InitialActiveJobs[j].CreatedAt) {
			return ds.InitialActiveJobs[i].CreatedAt.Before(ds.InitialActiveJobs[j].CreatedAt)
		}
		return ds.InitialActiveJobs[i].ID < ds.InitialActiveJobs[j].ID
	})

	// Pre-load parent_id and review_of_job_id references.
	refIDs := make(map[int64]struct{})
	addRef := func(r SimRegistration) {
		if r.ParentID != nil && *r.ParentID > 0 {
			refIDs[*r.ParentID] = struct{}{}
		}
		if r.AdmissionRequest != nil && r.AdmissionRequest.ReviewOfJobID > 0 {
			refIDs[r.AdmissionRequest.ReviewOfJobID] = struct{}{}
		}
	}
	for _, r := range ds.Registrations {
		addRef(r)
	}
	for _, r := range ds.InitialHeldBacklog {
		addRef(r)
	}
	for _, j := range ds.InitialActiveJobs {
		if j.ParentID != nil && *j.ParentID > 0 {
			refIDs[*j.ParentID] = struct{}{}
		}
	}
	if len(refIDs) > 0 {
		refJobs, err := q.loadMinJobsByIDs(jobCols, refIDs)
		if err != nil {
			return err
		}
		for id, j := range refJobs {
			ds.ReferencedJobs[id] = &Job{
				ID:            j.ID,
				Status:        j.Status,
				Agent:         j.Agent,
				Model:         j.Model,
				LaunchedModel: j.LaunchedModel,
				Pool:          j.Pool,
				AltPools:      j.AltPools,
				Host:          j.Host,
				Project:       j.Project,
				Priority:      j.Priority,
				ClaimedAt:     j.ClaimedAt,
				CompletedAt:   j.CompletedAt,
				CreatedAt:     j.CreatedAt,
				UpdatedAt:     j.UpdatedAt,
			}
		}
	}
	return nil
}

func sortSimRegistrations(regs []SimRegistration) {
	sort.Slice(regs, func(i, j int) bool {
		if !regs[i].RegisteredAt.Equal(regs[j].RegisteredAt) {
			return regs[i].RegisteredAt.Before(regs[j].RegisteredAt)
		}
		if regs[i].SourceKind != regs[j].SourceKind {
			return regs[i].SourceKind < regs[j].SourceKind
		}
		if regs[i].SourceKind == "job" {
			return regs[i].JobID < regs[j].JobID
		}
		return regs[i].HeldID < regs[j].HeldID
	})
}

func (q *simReadTx) loadMinJobsByIDs(jobCols map[string]bool, ids map[int64]struct{}) (map[int64]*SimJobRecord, error) {
	out := make(map[int64]*SimJobRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	idList := make([]int64, 0, len(ids))
	for id := range ids {
		idList = append(idList, id)
	}
	sort.Slice(idList, func(i, j int) bool { return idList[i] < idList[j] })

	const chunkSize = 500
	for start := 0; start < len(idList); start += chunkSize {
		end := min(start+chunkSize, len(idList))
		chunk := idList[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := q.queryMinJobs(jobCols, `WHERE id IN (`+strings.Join(placeholders, ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			j := rows[i]
			out[j.ID] = &j
		}
	}
	return out, nil
}

func optCol(cols map[string]bool, name, fallback string) string {
	if cols[name] {
		return name
	}
	return fallback
}

func (q *simReadTx) queryMinJobs(cols map[string]bool, clause string, args ...any) ([]SimJobRecord, error) {
	// Strictly non-sensitive columns only (no title, instructions, acceptance_criteria,
	// result_text, last_error, session_id, created_by, request_id, workdir).
	selectExprs := []string{
		"id",
		"status",
		"agent",
		optCol(cols, "model", "''"),
		optCol(cols, "launched_model", "''"),
		optCol(cols, "pool", "''"),
		optCol(cols, "alt_pools", "'[]'"),
		optCol(cols, "host", "''"),
		optCol(cols, "parent_id", "NULL"),
		optCol(cols, "attempts", "0"),
		optCol(cols, "claimed_at", "NULL"),
		optCol(cols, "completed_at", "NULL"),
		"created_at",
		"updated_at",
		optCol(cols, "effort", "''"),
		optCol(cols, "project", "''"),
		optCol(cols, "priority", "''"),
		optCol(cols, "session_source", "''"),
		optCol(cols, "selected_agent", "''"),
		optCol(cols, "selected_model", "''"),
		optCol(cols, "selected_pool", "''"),
		optCol(cols, "selection_mode", "''"),
		optCol(cols, "admission_request", "''"),
		optCol(cols, "usage_start", "''"),
		optCol(cols, "usage_end", "''"),
		optCol(cols, "claimed_by", "''"),
	}
	query := "SELECT " + strings.Join(selectExprs, ", ") + " FROM jobs " + clause
	rows, err := q.tx.QueryContext(q.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SimJobRecord
	for rows.Next() {
		var (
			j                        SimJobRecord
			statusStr, altStr        string
			parentID                 sql.NullInt64
			claimedRaw, completedRaw sql.NullString
			createdRaw, updatedRaw   string
			admRaw, uStartRaw        string
			uEndRaw, claimedBy       string
		)
		if err := rows.Scan(
			&j.ID, &statusStr, &j.Agent, &j.Model, &j.LaunchedModel, &j.Pool, &altStr, &j.Host,
			&parentID, &j.Attempts, &claimedRaw, &completedRaw, &createdRaw, &updatedRaw,
			&j.Effort, &j.Project, &j.Priority, &j.SessionSource,
			&j.SelectedAgent, &j.SelectedModel, &j.SelectedPool, &j.SelectionMode,
			&admRaw, &uStartRaw, &uEndRaw, &claimedBy,
		); err != nil {
			return nil, err
		}
		j.Status = Status(statusStr)
		if parentID.Valid {
			v := parentID.Int64
			j.ParentID = &v
		}
		if j.AltPools, err = decodeAltPools(altStr); err != nil {
			return nil, err
		}
		if claimedRaw.Valid && claimedRaw.String != "" {
			t, err := parseTime(claimedRaw.String)
			if err != nil {
				return nil, err
			}
			j.ClaimedAt = &t
		}
		if completedRaw.Valid && completedRaw.String != "" {
			t, err := parseTime(completedRaw.String)
			if err != nil {
				return nil, err
			}
			j.CompletedAt = &t
		}
		if j.CreatedAt, err = parseTime(createdRaw); err != nil {
			return nil, err
		}
		if j.UpdatedAt, err = parseTime(updatedRaw); err != nil {
			return nil, err
		}
		if admRaw != "" {
			if j.AdmissionReq, err = decodeAdmissionRequest(admRaw); err != nil {
				return nil, err
			}
		}
		if uStartRaw != "" {
			if j.UsageStart, err = decodeUsageMeasurement(uStartRaw); err != nil {
				return nil, err
			}
		}
		if uEndRaw != "" {
			if j.UsageEnd, err = decodeUsageMeasurement(uEndRaw); err != nil {
				return nil, err
			}
		}
		if claimedBy != "" {
			j.ClaimNonce = simClaimNonce(claimedBy)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func simClaimNonce(claimedBy string) string {
	// Matches store.ClaimNonce without retaining claimed_by itself.
	if claimedBy == "" {
		return ""
	}
	if n := ClaimNonce(claimedBy); n != "" {
		return n
	}
	sum := sha256.Sum256([]byte(claimedBy))
	return hex.EncodeToString(sum[:8])
}

func (q *simReadTx) annotateManualInterventions(ds *SimDataset) error {
	if len(ds.Registrations) == 0 {
		return nil
	}
	heldManual := make(map[string]bool)
	jobManual := make(map[int64]bool)

	gdCols, err := q.tableCols("gate_decisions")
	if err != nil {
		return err
	}
	if len(gdCols) > 0 && gdCols["reason"] {
		rows, err := q.tx.QueryContext(q.ctx, `SELECT held_id, job_id FROM gate_decisions WHERE reason LIKE ?`, GateManualReleasePrefix+"%")
		if err != nil {
			return err
		}
		for rows.Next() {
			var hid string
			var jid sql.NullInt64
			if err := rows.Scan(&hid, &jid); err != nil {
				rows.Close()
				return err
			}
			if hid != "" {
				heldManual[hid] = true
			}
			if jid.Valid {
				jobManual[jid.Int64] = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	heldChanged := make(map[string]bool)
	jobChanged := make(map[int64]bool)
	acCols, err := q.tableCols("job_agent_changes")
	if err != nil {
		return err
	}
	if len(acCols) > 0 {
		rows, err := q.tx.QueryContext(q.ctx, `SELECT held_id, job_id FROM job_agent_changes`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var hid string
			var jid sql.NullInt64
			if err := rows.Scan(&hid, &jid); err != nil {
				rows.Close()
				return err
			}
			if hid != "" {
				heldChanged[hid] = true
			}
			if jid.Valid {
				jobChanged[jid.Int64] = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	for i := range ds.Registrations {
		r := &ds.Registrations[i]
		if (r.HeldID != "" && heldManual[r.HeldID]) || (r.JobID > 0 && jobManual[r.JobID]) {
			r.ManualNotes = append(r.ManualNotes, "gate_manual_release")
		}
		if (r.HeldID != "" && heldChanged[r.HeldID]) || (r.JobID > 0 && jobChanged[r.JobID]) {
			r.ManualNotes = append(r.ManualNotes, "agent_changed")
		}
		if r.RecordedHeld && r.RecordedHeldStatus == HeldStatusCancelled {
			r.ManualNotes = append(r.ManualNotes, "cancelled_while_held")
		}
	}
	return nil
}

func (q *simReadTx) loadBudgetAttempts(ds *SimDataset, from, to time.Time) error {
	cols, err := q.tableCols("usage_intervals")
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		q.noteUnsupported("usage_intervals")
		return nil
	}
	if !cols["start_json"] || !cols["project"] {
		return nil
	}
	fromBound := from.Add(-usageLookback).UTC().Format(historySecond)
	toBound := to.UTC().Format(historySecond)
	rows, err := q.tx.QueryContext(q.ctx, `SELECT pool, job_id, project, started_at, COALESCE(ended_at, ''), start_json, end_json
		FROM usage_intervals
		WHERE start_json <> '' AND substr(started_at,1,19) <= ? AND (ended_at IS NULL OR substr(ended_at,1,19) >= ?)
		ORDER BY job_id, claim_nonce`, toBound, fromBound)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pool, startedRaw, endedRaw, startJSON, endJSON string
		var a quota.UsageAttempt
		if err := rows.Scan(&pool, &a.JobID, &a.Project, &startedRaw, &endedRaw, &startJSON, &endJSON); err != nil {
			return err
		}
		if a.StartedAt, err = parseTime(startedRaw); err != nil {
			return err
		}
		if endedRaw != "" {
			if a.EndedAt, err = parseTime(endedRaw); err != nil {
				return err
			}
		}
		a.Start, a.End = budgetSample(startJSON), budgetSample(endJSON)
		if a.Start != nil && !a.Start.MeasuredAt.IsZero() {
			a.StartedAt = a.Start.MeasuredAt
		}
		if a.End != nil && !a.End.MeasuredAt.IsZero() {
			a.EndedAt = a.End.MeasuredAt
		}
		ds.UsageAttempts[pool] = append(ds.UsageAttempts[pool], a)
	}
	return rows.Err()
}

func (q *simReadTx) loadHistoricalAndClassifyUsage(ds *SimDataset, to time.Time, histLimit int) error {
	jobCols, err := q.tableCols("jobs")
	if err != nil || len(jobCols) == 0 {
		return err
	}
	toBound := to.UTC().Format(historySecond)
	histJobs, err := q.queryMinJobs(jobCols, `WHERE status = 'done' AND substr(created_at,1,19) <= ? ORDER BY id DESC LIMIT ?`, toBound, histLimit)
	if err != nil {
		return err
	}
	// Filter strictly < to on parsed time.
	filteredHist := make([]SimJobRecord, 0, len(histJobs))
	for _, j := range histJobs {
		if j.CreatedAt.Before(to) {
			filteredHist = append(filteredHist, j)
		}
	}
	ds.HistoricalDoneJobs = filteredHist

	// Collect all unique job records needing requeue & #108 overlap classification:
	// in-window registration jobs + historical done jobs.
	allPtrs := make([]*SimJobRecord, 0, len(ds.Registrations)+len(ds.HistoricalDoneJobs))
	byID := make(map[int64][]*SimJobRecord)
	registerPtr := func(j *SimJobRecord) {
		if j == nil || j.ID <= 0 {
			return
		}
		allPtrs = append(allPtrs, j)
		byID[j.ID] = append(byID[j.ID], j)
	}
	for i := range ds.Registrations {
		registerPtr(ds.Registrations[i].Job)
	}
	for i := range ds.InitialHeldBacklog {
		registerPtr(ds.InitialHeldBacklog[i].Job)
	}
	for i := range ds.HistoricalDoneJobs {
		registerPtr(&ds.HistoricalDoneJobs[i])
	}
	if len(byID) == 0 {
		return nil
	}

	// Check requeue signals from signal_outbox and usage_intervals count >= 2.
	outboxCols, err := q.tableCols("signal_outbox")
	if err != nil {
		return err
	}
	ivCols, err := q.tableCols("usage_intervals")
	if err != nil {
		return err
	}

	requeuedIDs := make(map[int64]bool)
	idList := make([]int64, 0, len(byID))
	for id := range byID {
		idList = append(idList, id)
	}
	sort.Slice(idList, func(i, j int) bool { return idList[i] < idList[j] })

	const chunkSize = 500
	for start := 0; start < len(idList); start += chunkSize {
		end := min(start+chunkSize, len(idList))
		chunk := idList[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		inClause := strings.Join(placeholders, ",")

		if len(outboxCols) > 0 {
			rows, err := q.tx.QueryContext(q.ctx, `SELECT DISTINCT job_id FROM signal_outbox WHERE job_id IN (`+inClause+`) AND src IN ('requeue', 'rate_limit_requeue', 'reset')`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var jid int64
				if err := rows.Scan(&jid); err != nil {
					rows.Close()
					return err
				}
				requeuedIDs[jid] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}

		if len(ivCols) > 0 {
			rows, err := q.tx.QueryContext(q.ctx, `SELECT job_id FROM usage_intervals WHERE job_id IN (`+inClause+`) GROUP BY job_id HAVING count(*) >= 2`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var jid int64
				if err := rows.Scan(&jid); err != nil {
					rows.Close()
					return err
				}
				requeuedIDs[jid] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
	}

	// Compute UsageDelta and union interval for #108 overlap detection.
	var spanFrom, spanTo time.Time
	ownIntervals := make(map[int64]usageInterval)
	for id, ptrs := range byID {
		j := ptrs[0]
		isRequeued := requeuedIDs[id] || j.Attempts != 1
		var delta *UsageDelta
		var excluded string
		if j.UsageStart != nil && j.UsageEnd != nil {
			delta = ComputeUsageDelta(j.UsageStart, j.UsageEnd)
			iv, ok := simOwnUsageInterval(j, q.resolvePool)
			switch {
			case isRequeued:
				excluded = usageExcludedRetried
			case delta == nil || delta.Reason != "" || !ok:
				excluded = usageExcludedNotComparable
			default:
				ownIntervals[id] = iv
				spanFrom = minNonZeroTime(ptrTime(spanFrom), &iv.start)
				spanTo = maxNonZeroTime(ptrTime(spanTo), &iv.end)
			}
		}
		for _, p := range ptrs {
			p.Requeued = isRequeued
			p.UsageDelta = delta
			p.UsageExcluded = excluded
		}
	}

	if spanFrom.IsZero() || len(ownIntervals) == 0 {
		return nil
	}

	// Load overlap intervals using non-sensitive columns only.
	others, err := q.loadMinUsageIntervals(jobCols, ivCols, to, spanFrom, spanTo)
	if err != nil {
		return err
	}
	for id, iv := range ownIntervals {
		if len(overlappingJobIDs(iv, others)) > 0 {
			for _, p := range byID[id] {
				p.UsageOverlapped = true
				p.UsageExcluded = usageExcludedOverlapped
			}
		}
	}
	return nil
}

func simUsagePool(j *SimJobRecord, resolve poolResolver) string {
	if j.UsageStart != nil && j.UsageStart.Pool != "" {
		return j.UsageStart.Pool
	}
	return resolve(j.Pool, j.Agent, j.Model)
}

func simOwnUsageInterval(j *SimJobRecord, resolve poolResolver) (usageInterval, bool) {
	if j.UsageStart == nil || j.UsageEnd == nil {
		return usageInterval{}, false
	}
	iv := usageInterval{jobID: j.ID, pool: simUsagePool(j, resolve)}
	iv.start = minNonZeroTime(j.ClaimedAt, ptrTime(j.UsageStart.MeasuredAt))
	end := j.CompletedAt
	if end == nil || end.IsZero() {
		end = ptrTime(j.UsageEnd.MeasuredAt)
	}
	iv.end = maxNonZeroTime(end, ptrTime(j.UsageEnd.MeasuredAt))
	return iv, !iv.start.IsZero() && !iv.end.IsZero()
}

func (q *simReadTx) loadMinUsageIntervals(jobCols, ivCols map[string]bool, now, from, to time.Time) ([]usageInterval, error) {
	fromSec := from.UTC().Format(historySecond)
	toSec := to.UTC().Format(historySecond)

	var out []usageInterval
	compClause := ""
	var jArgs []any
	if jobCols["completed_at"] {
		compClause = " OR substr(completed_at, 1, 19) >= ?"
		jArgs = []any{fromSec, fromSec}
	} else {
		jArgs = []any{fromSec}
	}
	jobs, err := q.queryMinJobs(jobCols, `WHERE claimed_at IS NOT NULL AND status IN ('done','failed','cancelled','claimed')
		AND (status = 'claimed' OR substr(updated_at, 1, 19) >= ?`+compClause+`)`, jArgs...)
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		k := &jobs[i]
		iv := usageInterval{jobID: k.ID, pool: simUsagePool(k, q.resolvePool)}
		var uStart, uEnd *time.Time
		if k.UsageStart != nil {
			uStart = ptrTime(k.UsageStart.MeasuredAt)
		}
		if k.UsageEnd != nil {
			uEnd = ptrTime(k.UsageEnd.MeasuredAt)
		}
		iv.start = minNonZeroTime(k.ClaimedAt, uStart)
		switch {
		case k.Status == StatusClaimed:
			iv.end = now
		case k.Status == StatusDone && k.CompletedAt != nil && !k.CompletedAt.IsZero():
			iv.end = maxNonZeroTime(k.CompletedAt, uEnd)
		default:
			iv.end = maxNonZeroTime(k.CompletedAt, uEnd, &k.UpdatedAt)
		}
		out = append(out, iv)
	}

	if len(ivCols) > 0 {
		rows, err := q.tx.QueryContext(q.ctx, `SELECT job_id, pool, started_at, ended_at FROM usage_intervals
			WHERE substr(started_at, 1, 19) <= ? AND (ended_at IS NULL OR substr(ended_at, 1, 19) >= ?)`, toSec, fromSec)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var iv usageInterval
			var started string
			var ended sql.NullString
			if err := rows.Scan(&iv.jobID, &iv.pool, &started, &ended); err != nil {
				return nil, err
			}
			if iv.start, err = parseTime(started); err != nil {
				return nil, err
			}
			iv.end = now
			if ended.Valid {
				if iv.end, err = parseTime(ended.String); err != nil {
					return nil, err
				}
			}
			out = append(out, iv)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SortHeldByPriorityValues orders items by effective priority (oldest first on ties),
// matching Store.SortHeldByPriority without needing a writable *Store.
func EffectivePriorityLevel(priority string, created, now time.Time, aging time.Duration) int {
	return effectivePriority(priority, created, now, aging)
}

// Re-export usage exclusion constants for internal/simulate.
const (
	UsageExcludedRetried       = usageExcludedRetried
	UsageExcludedNotComparable = usageExcludedNotComparable
	UsageExcludedOverlapped    = usageExcludedOverlapped
)
