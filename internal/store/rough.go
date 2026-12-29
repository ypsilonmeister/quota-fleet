package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

const roughTaskColumns = `
	id, title, host, workdir, workdir_key,
	agent, model, pool, effort, weight,
	provider_locked, selection_mode, selection_reason,
	session_id, session_source, session_endpoint, session_account, session_epoch,
	pending_handoff_note, status, run_mode, current_run_seq, revision,
	last_error, created_by, created_at, updated_at
`

const roughItemColumns = `
	id, rough_task_id, position, kind, title, body, status,
	completion_source, completion_note, completed_at, created_at, updated_at
`

const roughRunColumns = `
	id, rough_task_id, seq, item_id, job_id, held_id, kind, prompt_text,
	agent, model, pool, effort, session_id, session_epoch, status, exit_code,
	self_report_status, self_report_summary,
	is_git, git_base_head, git_post_head, git_pre_tree, git_post_tree, git_commits_json,
	diff_stat, diff_mode, changed_file_count,
	output_bytes, output_truncated, diff_bytes, diff_truncated, manifest_truncated,
	baseline_captured, capture_error, artifacts_rel_dir,
	rate_limit_retries, retry_after, wait_reason, last_error,
	started_at, completed_at, created_at, updated_at
`

const roughRunFileColumns = `
	run_id, path, change_type, size_bytes, old_size_bytes, sha256,
	is_binary, truncated, content_stored, stored_bytes, blob_name, additions, deletions
`

// NormalizeRoughWorkdirKey normalizes a Linux remote workdir path for 1:1 uniqueness.
func NormalizeRoughWorkdirKey(workdir string) string {
	wd := strings.TrimSpace(workdir)
	if wd == "" {
		return ""
	}
	cleaned := path.Clean(wd)
	if cleaned != "/" {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned
}

// CreateRoughTask creates a new rough task list bound 1:1 to (host, workdir) along with
// any initial Todo items inside one transaction.
func (s *Store) CreateRoughTask(ctx context.Context, p CreateRoughTaskParams) (*RoughTask, []*RoughTaskItem, error) {
	title := strings.TrimSpace(p.Title)
	host := strings.TrimSpace(p.Host)
	workdir := strings.TrimSpace(p.Workdir)
	if title == "" {
		return nil, nil, fmt.Errorf("%w: title must not be empty", ErrInvalidInput)
	}
	if host == "" {
		return nil, nil, fmt.Errorf("%w: host must not be empty", ErrInvalidInput)
	}
	if workdir == "" {
		return nil, nil, fmt.Errorf("%w: workdir must not be empty", ErrInvalidInput)
	}
	if err := ValidateWorkdir(WorkdirOSLinux, workdir); err != nil {
		return nil, nil, err
	}
	workdirKey := NormalizeRoughWorkdirKey(workdir)
	agent := strings.TrimSpace(p.Agent)
	model := strings.TrimSpace(p.Model)
	pool := strings.TrimSpace(p.Pool)
	effort := strings.TrimSpace(p.Effort)
	weight := strings.TrimSpace(p.Weight)
	if err := ValidateEffort(agent, effort); err != nil {
		return nil, nil, err
	}
	for i, it := range p.Items {
		if strings.TrimSpace(it.Title) == "" {
			return nil, nil, fmt.Errorf("%w: items[%d].title must not be empty", ErrInvalidInput, i)
		}
	}

	var (
		task  *RoughTask
		items []*RoughTaskItem
	)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		task, items = nil, nil
		suffix, err := randomHex(8)
		if err != nil {
			return fmt.Errorf("generate rough task id: %w", err)
		}
		taskID := "rough-" + suffix
		nowStr := formatTime(time.Now().UTC())
		status := RoughTaskIdle
		if p.AutoStart && len(p.Items) > 0 {
			status = RoughTaskRunning
		}

		_, err = conn.ExecContext(ctx, `
			INSERT INTO rough_tasks (
				id, title, host, workdir, workdir_key,
				agent, model, pool, effort, weight,
				provider_locked, selection_mode, selection_reason,
				session_id, session_source, session_endpoint, session_account, session_epoch,
				pending_handoff_note, status, run_mode, current_run_seq, revision,
				last_error, created_by, created_at, updated_at
			) VALUES (
				?, ?, ?, ?, ?,
				?, ?, ?, ?, ?,
				0, ?, ?,
				'', '', '', '', 1,
				'', ?, 'all', 0, 1,
				'', ?, ?, ?
			)
		`,
			taskID, title, host, workdir, workdirKey,
			agent, model, pool, effort, weight,
			strings.TrimSpace(p.SelectionMode), strings.TrimSpace(p.SelectionReason),
			string(status), strings.TrimSpace(p.CreatedBy), nowStr, nowStr,
		)
		if err != nil {
			if isUniqueConstraintError(err) {
				return fmt.Errorf("%w: a rough task already exists for host %q and workdir %q", ErrConflict, host, workdirKey)
			}
			return err
		}

		for idx, it := range p.Items {
			itemSuffix, err := randomHex(8)
			if err != nil {
				return fmt.Errorf("generate rough item id: %w", err)
			}
			itemID := "ritem-" + itemSuffix
			pos := idx + 1
			_, err = conn.ExecContext(ctx, `
				INSERT INTO rough_task_items (
					id, rough_task_id, position, kind, title, body, status,
					completion_source, completion_note, completed_at, created_at, updated_at
				) VALUES (?, ?, ?, 'todo', ?, ?, 'pending', '', '', NULL, ?, ?)
			`, itemID, taskID, pos, strings.TrimSpace(it.Title), it.Body, nowStr, nowStr)
			if err != nil {
				return err
			}
		}

		task, err = queryRoughTaskByID(ctx, conn, taskID)
		if err != nil {
			return err
		}
		items, err = queryRoughTaskItems(ctx, conn, taskID)
		if err != nil {
			return err
		}
		populateRoughTaskItemCounts(task, items)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return task, items, nil
}

// GetRoughTask returns a rough task by ID along with derived item counts and latest run.
func (s *Store) GetRoughTask(ctx context.Context, taskID string) (*RoughTask, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, fmt.Errorf("%w: rough task id must not be empty", ErrInvalidInput)
	}
	t, err := queryRoughTaskByID(ctx, s.readDB, taskID)
	if err != nil {
		return nil, err
	}
	items, err := queryRoughTaskItems(ctx, s.readDB, taskID)
	if err != nil {
		return nil, err
	}
	populateRoughTaskItemCounts(t, items)
	if t.CurrentRunSeq > 0 {
		if run, rerr := queryRoughTaskRunBySeq(ctx, s.readDB, taskID, t.CurrentRunSeq); rerr == nil {
			t.LatestRun = run
		}
	}
	return t, nil
}

// ListRoughTasks returns a cursor-paginated list of rough tasks ordered newest updated first.
func (s *Store) ListRoughTasks(ctx context.Context, filter ListRoughTasksFilter) (*ListRoughTasksPage, error) {
	if filter.Status != "" && !filter.Status.Valid() {
		return nil, fmt.Errorf("%w: invalid rough task status %q", ErrInvalidInput, filter.Status)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}

	var (
		conds []string
		args  []any
	)
	if filter.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, string(filter.Status))
	}
	if cursor := strings.TrimSpace(filter.Cursor); cursor != "" {
		curTime, curID, err := parseCompositeTimeStringCursor(cursor)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid cursor %q: %v", ErrInvalidInput, cursor, err)
		}
		conds = append(conds, "(updated_at < ? OR (updated_at = ? AND id < ?))")
		args = append(args, curTime, curTime, curID)
	}
	query := `SELECT ` + roughTaskColumns + ` FROM rough_tasks`
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	query += ` ORDER BY updated_at DESC, id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var out []*RoughTask
	for rows.Next() {
		t, err := scanRoughTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	page := &ListRoughTasksPage{}
	if len(out) > limit {
		page.HasMore = true
		out = out[:limit]
	}
	for _, t := range out {
		items, err := queryRoughTaskItems(ctx, s.readDB, t.ID)
		if err != nil {
			return nil, err
		}
		populateRoughTaskItemCounts(t, items)
		if t.CurrentRunSeq > 0 {
			if run, rerr := queryRoughTaskRunBySeq(ctx, s.readDB, t.ID, t.CurrentRunSeq); rerr == nil {
				t.LatestRun = run
			}
		}
	}
	page.Tasks = out
	if page.HasMore && len(out) > 0 {
		last := out[len(out)-1]
		page.NextCursor = formatCompositeTimeStringCursor(last.UpdatedAt, last.ID)
	}
	return page, nil
}

// DeleteRoughTask deletes a rough task. Unless force is true, active (running/quota_waiting)
// tasks or tasks with a claimed job return ErrConflict. With force=true, active jobs and
// holds are cancelled first.
func (s *Store) DeleteRoughTask(ctx context.Context, taskID string, force bool) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("%w: rough task id must not be empty", ErrInvalidInput)
	}
	return s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		t, err := queryRoughTaskByID(ctx, conn, taskID)
		if err != nil {
			return err
		}
		claimedJob, err := findActiveRoughJobTx(ctx, conn, taskID, StatusClaimed)
		if err != nil {
			return err
		}
		if !force && (t.Status == RoughTaskRunning || t.Status == RoughTaskQuotaWaiting || claimedJob != nil) {
			return fmt.Errorf("%w: rough task %s is %s (use force=true or pause first)", ErrConflict, taskID, t.Status)
		}
		nowStr := formatTime(time.Now().UTC())
		if _, err := cancelRoughHoldsTx(ctx, conn, taskID, "rough task deleted", nowStr); err != nil {
			return err
		}
		if _, err := s.cancelRoughJobsTx(ctx, conn, changes, taskID, true, "rough task deleted", nowStr); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `DELETE FROM rough_tasks WHERE id = ?`, taskID)
		return err
	})
}

// ListRoughTaskItems returns all items of a rough task ordered by position ASC, created_at ASC, id ASC.
func (s *Store) ListRoughTaskItems(ctx context.Context, taskID string) ([]*RoughTaskItem, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, fmt.Errorf("%w: rough task id must not be empty", ErrInvalidInput)
	}
	if _, err := queryRoughTaskByID(ctx, s.readDB, taskID); err != nil {
		return nil, err
	}
	return queryRoughTaskItems(ctx, s.readDB, taskID)
}

// AddRoughTaskItem appends (or inserts at Position) a new Todo item on a rough task.
func (s *Store) AddRoughTaskItem(ctx context.Context, taskID string, in CreateRoughTaskItemInput) (*RoughTaskItem, error) {
	taskID = strings.TrimSpace(taskID)
	title := strings.TrimSpace(in.Title)
	if taskID == "" || title == "" {
		return nil, fmt.Errorf("%w: rough task id and item title must not be empty", ErrInvalidInput)
	}
	var out *RoughTaskItem
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := queryRoughTaskByID(ctx, conn, taskID); err != nil {
			return err
		}
		nowStr := formatTime(time.Now().UTC())
		var pos int
		if in.Position != nil && *in.Position > 0 {
			pos = *in.Position
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_task_items SET position = position + 1, updated_at = ?
				WHERE rough_task_id = ? AND position >= ?
			`, nowStr, taskID, pos); err != nil {
				return err
			}
		} else {
			var maxPos int
			if err := conn.QueryRowContext(ctx, `SELECT coalesce(MAX(position), 0) FROM rough_task_items WHERE rough_task_id = ?`, taskID).Scan(&maxPos); err != nil {
				return err
			}
			pos = maxPos + 1
		}
		suffix, err := randomHex(8)
		if err != nil {
			return err
		}
		itemID := "ritem-" + suffix
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO rough_task_items (
				id, rough_task_id, position, kind, title, body, status,
				completion_source, completion_note, completed_at, created_at, updated_at
			) VALUES (?, ?, ?, 'todo', ?, ?, 'pending', '', '', NULL, ?, ?)
		`, itemID, taskID, pos, title, in.Body, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE rough_tasks SET revision = revision + 1, updated_at = ? WHERE id = ?`, nowStr, taskID); err != nil {
			return err
		}
		out, err = queryRoughTaskItemByID(ctx, conn, taskID, itemID)
		return err
	})
	return out, err
}

// UpdateRoughTaskItem edits a non-running item's title/body and/or toggles status (pending/done; also resets failed -> pending).
func (s *Store) UpdateRoughTaskItem(ctx context.Context, taskID, itemID string, p UpdateRoughTaskItemParams) (*RoughTaskItem, error) {
	taskID = strings.TrimSpace(taskID)
	itemID = strings.TrimSpace(itemID)
	if taskID == "" || itemID == "" {
		return nil, fmt.Errorf("%w: task id and item id are required", ErrInvalidInput)
	}
	var out *RoughTaskItem
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		it, err := queryRoughTaskItemByID(ctx, conn, taskID, itemID)
		if err != nil {
			return err
		}
		if it.Status == RoughItemRunning {
			return fmt.Errorf("%w: cannot edit item %s while it is running", ErrConflict, itemID)
		}
		newTitle := it.Title
		if p.Title != nil {
			newTitle = strings.TrimSpace(*p.Title)
			if newTitle == "" {
				return fmt.Errorf("%w: title must not be empty", ErrInvalidInput)
			}
		}
		newBody := it.Body
		if p.Body != nil {
			newBody = *p.Body
		}
		newStatus := it.Status
		completionSource := it.CompletionSource
		completionNote := it.CompletionNote
		var completedAt any
		if it.CompletedAt != nil {
			completedAt = formatTime(*it.CompletedAt)
		}
		nowStr := formatTime(time.Now().UTC())
		if p.Status != nil {
			target := *p.Status
			switch target {
			case RoughItemPending:
				newStatus = RoughItemPending
				completionSource = ""
				completionNote = ""
				completedAt = nil
			case RoughItemDone:
				newStatus = RoughItemDone
				completionSource = RoughCompletionManual
				completedAt = nowStr
			default:
				return fmt.Errorf("%w: item status can only be set to pending or done", ErrInvalidInput)
			}
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_task_items
			SET title = ?, body = ?, status = ?, completion_source = ?, completion_note = ?, completed_at = ?, updated_at = ?
			WHERE rough_task_id = ? AND id = ?
		`, newTitle, newBody, string(newStatus), completionSource, completionNote, completedAt, nowStr, taskID, itemID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE rough_tasks SET revision = revision + 1, updated_at = ? WHERE id = ?`, nowStr, taskID); err != nil {
			return err
		}
		out, err = queryRoughTaskItemByID(ctx, conn, taskID, itemID)
		return err
	})
	return out, err
}

// DeleteRoughTaskItem deletes a non-running item.
func (s *Store) DeleteRoughTaskItem(ctx context.Context, taskID, itemID string) error {
	taskID = strings.TrimSpace(taskID)
	itemID = strings.TrimSpace(itemID)
	if taskID == "" || itemID == "" {
		return fmt.Errorf("%w: task id and item id are required", ErrInvalidInput)
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		it, err := queryRoughTaskItemByID(ctx, conn, taskID, itemID)
		if err != nil {
			return err
		}
		if it.Status == RoughItemRunning {
			return fmt.Errorf("%w: cannot delete item %s while it is running", ErrConflict, itemID)
		}
		nowStr := formatTime(time.Now().UTC())
		if _, err := conn.ExecContext(ctx, `DELETE FROM rough_task_items WHERE rough_task_id = ? AND id = ?`, taskID, itemID); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `UPDATE rough_tasks SET revision = revision + 1, updated_at = ? WHERE id = ?`, nowStr, taskID)
		return err
	})
}

// ReorderRoughTaskItems reorders pending Todo items according to itemIDs.
func (s *Store) ReorderRoughTaskItems(ctx context.Context, taskID string, itemIDs []string) ([]*RoughTaskItem, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, fmt.Errorf("%w: rough task id must not be empty", ErrInvalidInput)
	}
	if len(itemIDs) == 0 {
		return nil, fmt.Errorf("%w: item_ids must not be empty", ErrInvalidInput)
	}
	var out []*RoughTaskItem
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := queryRoughTaskByID(ctx, conn, taskID); err != nil {
			return err
		}
		items, err := queryRoughTaskItems(ctx, conn, taskID)
		if err != nil {
			return err
		}
		pendingTodos := make(map[string]*RoughTaskItem)
		var pendingPositions []int
		for _, it := range items {
			if it.Kind == RoughItemTodo && it.Status == RoughItemPending {
				pendingTodos[it.ID] = it
				pendingPositions = append(pendingPositions, it.Position)
			}
		}
		seen := make(map[string]struct{}, len(itemIDs))
		for _, id := range itemIDs {
			id = strings.TrimSpace(id)
			if _, dup := seen[id]; dup {
				return fmt.Errorf("%w: duplicate item id %q", ErrInvalidInput, id)
			}
			seen[id] = struct{}{}
			if _, ok := pendingTodos[id]; !ok {
				return fmt.Errorf("%w: item %q is not a pending todo item of rough task %s", ErrInvalidInput, id, taskID)
			}
		}
		if len(seen) != len(pendingTodos) {
			return fmt.Errorf("%w: item_ids must include all %d pending todo items (got %d)", ErrInvalidInput, len(pendingTodos), len(seen))
		}
		nowStr := formatTime(time.Now().UTC())
		for i, id := range itemIDs {
			pos := pendingPositions[i]
			if _, err := conn.ExecContext(ctx, `UPDATE rough_task_items SET position = ?, updated_at = ? WHERE rough_task_id = ? AND id = ?`, pos, nowStr, taskID, strings.TrimSpace(id)); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE rough_tasks SET revision = revision + 1, updated_at = ? WHERE id = ?`, nowStr, taskID); err != nil {
			return err
		}
		out, err = queryRoughTaskItems(ctx, conn, taskID)
		return err
	})
	return out, err
}

// StartRoughTask starts or resumes sequential Todo execution (run_mode = 'all').
// Returns ErrConflict if a previous run's jobs row is still claimed.
func (s *Store) StartRoughTask(ctx context.Context, taskID string) (*RoughTask, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, fmt.Errorf("%w: rough task id must not be empty", ErrInvalidInput)
	}
	var out *RoughTask
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		t, err := queryRoughTaskByID(ctx, conn, taskID)
		if err != nil {
			return err
		}
		claimedJob, err := findActiveRoughJobTx(ctx, conn, taskID, StatusClaimed)
		if err != nil {
			return err
		}
		if claimedJob != nil && t.Status == RoughTaskPaused {
			return fmt.Errorf("%w: previous run job #%d is still running; wait for it to finish or pause with cancel_running=true", ErrConflict, claimedJob.ID)
		}
		nowStr := formatTime(time.Now().UTC())
		if t.Status == RoughTaskRunning || t.Status == RoughTaskQuotaWaiting {
			// Ensure run_mode is 'all' so pending todos proceed after any active prompt.
			if t.RunMode != RoughRunModeAll {
				if _, err := conn.ExecContext(ctx, `UPDATE rough_tasks SET run_mode = 'all', revision = revision + 1, updated_at = ? WHERE id = ?`, nowStr, taskID); err != nil {
					return err
				}
			}
			out, err = queryRoughTaskByID(ctx, conn, taskID)
			return err
		}
		nextItem, err := nextPendingRoughItemTx(ctx, conn, taskID, RoughRunModeAll)
		if err != nil {
			return err
		}
		newStatus := RoughTaskRunning
		if nextItem == nil {
			newStatus = RoughTaskIdle
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET status = ?, run_mode = 'all', last_error = '', revision = revision + 1, updated_at = ?
			WHERE id = ?
		`, string(newStatus), nowStr, taskID); err != nil {
			return err
		}
		out, err = queryRoughTaskByID(ctx, conn, taskID)
		return err
	})
	return out, err
}

// PauseRoughTask pauses a rough task and cancels any queued/held work (and claimed job if cancelRunning is true).
func (s *Store) PauseRoughTask(ctx context.Context, taskID string, cancelRunning bool) (*PauseRoughTaskResult, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, fmt.Errorf("%w: rough task id must not be empty", ErrInvalidInput)
	}
	var out *PauseRoughTaskResult
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		out = &PauseRoughTaskResult{}
		if _, err := queryRoughTaskByID(ctx, conn, taskID); err != nil {
			return err
		}
		nowStr := formatTime(time.Now().UTC())
		heldIDs, err := cancelRoughHoldsTx(ctx, conn, taskID, "rough task paused", nowStr)
		if err != nil {
			return err
		}
		out.CancelledHeldIDs = heldIDs

		jobIDs, err := s.cancelRoughJobsTx(ctx, conn, changes, taskID, cancelRunning, "rough task paused", nowStr)
		if err != nil {
			return err
		}
		out.CancelledJobIDs = jobIDs

		if !cancelRunning {
			claimedJob, err := findActiveRoughJobTx(ctx, conn, taskID, StatusClaimed)
			if err != nil {
				return err
			}
			if claimedJob != nil {
				id := claimedJob.ID
				out.RunningJobID = &id
			}
		}

		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET status = 'paused', revision = revision + 1, updated_at = ?
			WHERE id = ?
		`, nowStr, taskID); err != nil {
			return err
		}
		out.Task, err = queryRoughTaskByID(ctx, conn, taskID)
		return err
	})
	return out, err
}

// EnqueueRoughPrompt inserts a manual prompt item (kind='prompt') that interrupts ahead
// of pending todo items. Tri-state resumeTodos:
//   - If idle/paused/stopped: defaults run_mode to 'prompts_only' unless resumeTodos is true.
//   - If running/quota_waiting: preserves existing run_mode when resumeTodos is nil.
func (s *Store) EnqueueRoughPrompt(ctx context.Context, taskID, title, prompt string, resumeTodos *bool) (*RoughTask, *RoughTaskItem, error) {
	taskID = strings.TrimSpace(taskID)
	prompt = strings.TrimSpace(prompt)
	if taskID == "" || prompt == "" {
		return nil, nil, fmt.Errorf("%w: rough task id and prompt must not be empty", ErrInvalidInput)
	}
	title = strings.TrimSpace(title)
	if title == "" {
		firstLine, _, _ := strings.Cut(prompt, "\n")
		title = strings.TrimSpace(firstLine)
		if len([]rune(title)) > 80 {
			title = string([]rune(title)[:80])
		}
		if title == "" {
			title = "Manual prompt"
		}
	}
	var (
		task *RoughTask
		item *RoughTaskItem
	)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		t, err := queryRoughTaskByID(ctx, conn, taskID)
		if err != nil {
			return err
		}
		nowStr := formatTime(time.Now().UTC())
		var maxPos int
		if err := conn.QueryRowContext(ctx, `SELECT coalesce(MAX(position), 0) FROM rough_task_items WHERE rough_task_id = ?`, taskID).Scan(&maxPos); err != nil {
			return err
		}
		suffix, err := randomHex(8)
		if err != nil {
			return err
		}
		itemID := "ritem-" + suffix
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO rough_task_items (
				id, rough_task_id, position, kind, title, body, status,
				completion_source, completion_note, completed_at, created_at, updated_at
			) VALUES (?, ?, ?, 'prompt', ?, ?, 'pending', '', '', NULL, ?, ?)
		`, itemID, taskID, maxPos+1, title, prompt, nowStr, nowStr); err != nil {
			return err
		}

		newStatus := t.Status
		newRunMode := t.RunMode
		newLastError := t.LastError
		switch t.Status {
		case RoughTaskIdle, RoughTaskPaused, RoughTaskStopped:
			newStatus = RoughTaskRunning
			newLastError = ""
			if resumeTodos != nil && *resumeTodos {
				newRunMode = RoughRunModeAll
			} else {
				newRunMode = RoughRunModePromptsOnly
			}
		case RoughTaskRunning, RoughTaskQuotaWaiting:
			if resumeTodos != nil {
				if *resumeTodos {
					newRunMode = RoughRunModeAll
				} else {
					newRunMode = RoughRunModePromptsOnly
				}
			}
		}

		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET status = ?, run_mode = ?, last_error = ?, revision = revision + 1, updated_at = ?
			WHERE id = ?
		`, string(newStatus), string(newRunMode), newLastError, nowStr, taskID); err != nil {
			return err
		}
		task, err = queryRoughTaskByID(ctx, conn, taskID)
		if err != nil {
			return err
		}
		item, err = queryRoughTaskItemByID(ctx, conn, taskID, itemID)
		return err
	})
	return task, item, err
}

// UpdateRoughTaskSettings updates model/effort within the same provider or switches providers
// when NewSession is true (clearing session_id, incrementing session_epoch, and saving
// optional manual HandoffNote). Rejects updates with ErrConflict while running or quota_waiting.
func (s *Store) UpdateRoughTaskSettings(ctx context.Context, taskID string, p UpdateRoughTaskSettingsParams) (*RoughTask, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, fmt.Errorf("%w: rough task id must not be empty", ErrInvalidInput)
	}
	var out *RoughTask
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		t, err := queryRoughTaskByID(ctx, conn, taskID)
		if err != nil {
			return err
		}
		if t.Status == RoughTaskRunning || t.Status == RoughTaskQuotaWaiting {
			return fmt.Errorf("%w: cannot change settings while rough task is %s (pause first)", ErrConflict, t.Status)
		}
		agent := t.Agent
		model := t.Model
		pool := t.Pool
		effort := t.Effort
		providerLocked := t.ProviderLocked
		sessionID := t.SessionID
		sessionSource := t.SessionSource
		sessionEndpoint := t.SessionEndpoint
		sessionAccount := t.SessionAccount
		sessionEpoch := t.SessionEpoch
		handoff := t.PendingHandoffNote

		if p.Agent != nil {
			agent = strings.TrimSpace(*p.Agent)
		}
		if p.Model != nil {
			model = strings.TrimSpace(*p.Model)
		}
		if p.Pool != nil {
			pool = strings.TrimSpace(*p.Pool)
		}
		if p.Effort != nil {
			effort = strings.TrimSpace(*p.Effort)
		}
		if p.ProviderLocked != nil {
			providerLocked = *p.ProviderLocked
		}

		// Cross-provider switch guard when provider is already locked.
		providerChanged := t.ProviderLocked && ((agent != "" && t.Agent != "" && !strings.EqualFold(agent, t.Agent)) ||
			(pool != "" && t.Pool != "" && pool != t.Pool))
		if providerChanged && !p.NewSession {
			return fmt.Errorf("%w: switching provider/pool from %s/%s to %s/%s requires new_session=true", ErrInvalidInput, t.Agent, t.Pool, agent, pool)
		}
		if err := ValidateEffort(agent, effort); err != nil {
			return err
		}

		if p.NewSession {
			sessionID = ""
			sessionSource = ""
			sessionEndpoint = ""
			sessionAccount = ""
			sessionEpoch++
			handoff = strings.TrimSpace(p.HandoffNote)
			if agent == "" && model == "" && pool == "" {
				providerLocked = false
			}
		}

		nowStr := formatTime(time.Now().UTC())
		lockedInt := 0
		if providerLocked {
			lockedInt = 1
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET agent = ?, model = ?, pool = ?, effort = ?, provider_locked = ?,
				session_id = ?, session_source = ?, session_endpoint = ?, session_account = ?,
				session_epoch = ?, pending_handoff_note = ?,
				revision = revision + 1, updated_at = ?
			WHERE id = ?
		`, agent, model, pool, effort, lockedInt,
			sessionID, sessionSource, sessionEndpoint, sessionAccount,
			sessionEpoch, handoff, nowStr, taskID); err != nil {
			return err
		}
		out, err = queryRoughTaskByID(ctx, conn, taskID)
		return err
	})
	return out, err
}

// ListRoughTaskRuns returns all runs for a rough task ordered newest first (seq DESC).
func (s *Store) ListRoughTaskRuns(ctx context.Context, taskID string) ([]*RoughTaskRun, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, fmt.Errorf("%w: rough task id must not be empty", ErrInvalidInput)
	}
	if _, err := queryRoughTaskByID(ctx, s.readDB, taskID); err != nil {
		return nil, err
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+roughRunColumns+` FROM rough_task_runs WHERE rough_task_id = ? ORDER BY seq DESC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*RoughTaskRun
	for rows.Next() {
		r, err := scanRoughTaskRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRoughTaskRun returns one run by (taskID, seq).
func (s *Store) GetRoughTaskRun(ctx context.Context, taskID string, seq int) (*RoughTaskRun, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || seq <= 0 {
		return nil, fmt.Errorf("%w: valid rough task id and positive seq are required", ErrInvalidInput)
	}
	return queryRoughTaskRunBySeq(ctx, s.readDB, taskID, seq)
}

// GetRoughTaskRunByJobID returns the run linked to jobID, or ErrNotFound.
func (s *Store) GetRoughTaskRunByJobID(ctx context.Context, jobID int64) (*RoughTaskRun, error) {
	if jobID <= 0 {
		return nil, ErrNotFound
	}
	row := s.readDB.QueryRowContext(ctx, `SELECT `+roughRunColumns+` FROM rough_task_runs WHERE job_id = ?`, jobID)
	r, err := scanRoughTaskRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// ListRoughTaskRunFiles returns all changed file records for a run, sorted by path ASC.
func (s *Store) ListRoughTaskRunFiles(ctx context.Context, runID string) ([]*RoughTaskRunFile, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+roughRunFileColumns+` FROM rough_task_run_files WHERE run_id = ? ORDER BY path ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*RoughTaskRunFile
	for rows.Next() {
		f, err := scanRoughTaskRunFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetRoughTaskRunFile returns one changed file record for a run by exact relative path.
func (s *Store) GetRoughTaskRunFile(ctx context.Context, runID, filePath string) (*RoughTaskRunFile, error) {
	row := s.readDB.QueryRowContext(ctx, `SELECT `+roughRunFileColumns+` FROM rough_task_run_files WHERE run_id = ? AND path = ?`, runID, filePath)
	f, err := scanRoughTaskRunFile(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return f, err
}

// ListActiveRoughTasks returns rough tasks that RoughDriver needs to inspect:
// those in running/quota_waiting, plus paused tasks that still have an unsettled run.
func (s *Store) ListActiveRoughTasks(ctx context.Context) ([]*RoughTask, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT `+roughTaskColumns+`
		FROM rough_tasks
		WHERE status IN ('running', 'quota_waiting')
		   OR (status = 'paused' AND EXISTS (
		       SELECT 1 FROM rough_task_runs r
		       WHERE r.rough_task_id = rough_tasks.id
		         AND r.status IN ('queued', 'quota_waiting', 'running')
		   ))
		ORDER BY updated_at ASC, id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*RoughTask
	for rows.Next() {
		t, err := scanRoughTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// NextPendingRoughItem returns the next pending item to execute for taskID respecting runMode:
// pending 'prompt' items always come before pending 'todo' items.
func (s *Store) NextPendingRoughItem(ctx context.Context, taskID string, runMode RoughRunMode) (*RoughTaskItem, error) {
	return nextPendingRoughItemTx(ctx, s.readDB, taskID, runMode)
}

func nextPendingRoughItemTx(ctx context.Context, q queryRower, taskID string, runMode RoughRunMode) (*RoughTaskItem, error) {
	// Prompts always interrupt ahead of pending todos.
	row := q.QueryRowContext(ctx, `
		SELECT `+roughItemColumns+`
		FROM rough_task_items
		WHERE rough_task_id = ? AND kind = 'prompt' AND status = 'pending'
		ORDER BY position ASC, id ASC
		LIMIT 1
	`, taskID)
	it, err := scanRoughTaskItem(row)
	if err == nil {
		return it, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if runMode == RoughRunModePromptsOnly {
		return nil, nil
	}
	row = q.QueryRowContext(ctx, `
		SELECT `+roughItemColumns+`
		FROM rough_task_items
		WHERE rough_task_id = ? AND kind = 'todo' AND status = 'pending'
		ORDER BY position ASC, id ASC
		LIMIT 1
	`, taskID)
	it, err = scanRoughTaskItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// MarkRoughTaskIdleIfDone transitions a running/quota_waiting task to idle when no
// runnable items remain and no unsettled run exists.
func (s *Store) MarkRoughTaskIdleIfDone(ctx context.Context, taskID string, expectedRevision int) (bool, error) {
	var changed bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		t, err := queryRoughTaskByID(ctx, conn, taskID)
		if err != nil {
			return err
		}
		if t.Revision != expectedRevision || (t.Status != RoughTaskRunning && t.Status != RoughTaskQuotaWaiting) {
			return nil
		}
		nextItem, err := nextPendingRoughItemTx(ctx, conn, taskID, t.RunMode)
		if err != nil {
			return err
		}
		if nextItem != nil {
			return nil
		}
		nowStr := formatTime(time.Now().UTC())
		res, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET status = 'idle', revision = revision + 1, updated_at = ?
			WHERE id = ? AND revision = ?
		`, nowStr, taskID, expectedRevision)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = n > 0
		return nil
	})
	return changed, err
}

// MarkRoughTaskQuotaWaiting parks a task in quota_waiting before provider lock (when all
// candidate pools are exhausted under gate_mode=enforce).
func (s *Store) MarkRoughTaskQuotaWaiting(ctx context.Context, taskID string, expectedRevision int, reason string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		nowStr := formatTime(time.Now().UTC())
		_, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET status = 'quota_waiting', selection_reason = ?, updated_at = ?
			WHERE id = ? AND revision = ? AND status IN ('running', 'quota_waiting')
		`, strings.TrimSpace(reason), nowStr, taskID, expectedRevision)
		return err
	})
}

// DispatchRoughTurn atomically starts the next turn for a rough task: locks provider if
// requested, clears pending_handoff_note, marks the item running, creates rough_task_runs,
// and creates either a jobs row or a held_jobs row.
func (s *Store) DispatchRoughTurn(ctx context.Context, p DispatchRoughTurnParams) (*DispatchRoughTurnResult, error) {
	var out *DispatchRoughTurnResult
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		out = nil
		t, err := queryRoughTaskByID(ctx, conn, p.TaskID)
		if err != nil {
			return err
		}
		if t.Revision != p.ExpectedRevision {
			return fmt.Errorf("%w: rough task %s revision mismatch", ErrConflict, p.TaskID)
		}
		if t.Status != RoughTaskRunning && t.Status != RoughTaskQuotaWaiting {
			return fmt.Errorf("%w: rough task %s is %s", ErrConflict, p.TaskID, t.Status)
		}
		// Ensure no active unsettled run already exists.
		var activeCount int
		if err := conn.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM rough_task_runs
			WHERE rough_task_id = ? AND status IN ('queued','quota_waiting','running')
		`, p.TaskID).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount > 0 {
			return fmt.Errorf("%w: rough task %s already has an active run", ErrConflict, p.TaskID)
		}
		it, err := queryRoughTaskItemByID(ctx, conn, p.TaskID, p.ItemID)
		if err != nil {
			return err
		}
		if it.Status != RoughItemPending {
			return fmt.Errorf("%w: item %s is %s, expected pending", ErrConflict, p.ItemID, it.Status)
		}

		seq := t.CurrentRunSeq + 1
		reqID := RoughRunRequestID(t.ID, seq)
		nowStr := formatTime(time.Now().UTC())

		jobParams := p.JobParams
		jobParams.RequestID = reqID
		jobParams.AltPools = nil // Spec #6: strict no-failover
		jobParams.AcceptanceCriteria = ""
		jobParams.Agent = p.Agent
		jobParams.Model = p.Model
		jobParams.Pool = p.Pool
		jobParams.Effort = p.Effort
		jobParams.Host = t.Host
		jobParams.Workdir = t.Workdir
		jobParams.SessionID = t.SessionID
		jobParams.SessionSource = t.SessionSource
		jobParams.SessionEndpoint = t.SessionEndpoint
		jobParams.SessionAccount = t.SessionAccount
		jobParams.OnRateLimit = OnRateLimitRequeue
		if jobParams.CreatedBy == "" {
			jobParams.CreatedBy = t.CreatedBy
		}

		var (
			createdJob  *Job
			createdHeld *HeldJob
			runStatus   RoughRunStatus
			taskStatus  RoughTaskStatus
			waitReason  string
		)
		if p.Hold {
			payloadBytes, err := json.Marshal(jobParams)
			if err != nil {
				return fmt.Errorf("encode held payload: %w", err)
			}
			holdParams := HoldJobParams{
				RequestID:       reqID,
				Pool:            strings.TrimSpace(p.HoldPool),
				AltPools:        nil,
				Payload:         jobParams,
				Reason:          strings.TrimSpace(p.HoldReason),
				SnapshotSummary: strings.TrimSpace(p.HoldSnapshot),
				RoughTaskID:     t.ID,
				RoughRunSeq:     seq,
			}
			heldID, err := insertHeldWithOwnerTx(ctx, conn, reqID, holdParams, "[]", string(payloadBytes), "", 0, t.ID, seq)
			if err != nil {
				return err
			}
			createdHeld, err = queryHeldJobByID(ctx, conn, heldID)
			if err != nil {
				return err
			}
			runStatus = RoughRunQuotaWaiting
			taskStatus = RoughTaskQuotaWaiting
			waitReason = strings.TrimSpace(p.HoldReason)
			if p.Gate != nil {
				d := *p.Gate
				d.HeldID = heldID
				d.Held = true
				if err := insertGateDecisionTx(ctx, conn, d); err != nil {
					return err
				}
			}
		} else {
			altJSON, wtJSON, eff, err := heldInsertInputs(jobParams)
			if err != nil {
				return err
			}
			createdJob, err = s.insertJobWithOwnerTx(ctx, conn, changes, jobParams, altJSON, wtJSON, eff, "", 0, t.ID, seq)
			if err != nil {
				return err
			}
			runStatus = RoughRunQueued
			taskStatus = RoughTaskRunning
			if p.Gate != nil {
				d := *p.Gate
				d.JobID = createdJob.ID
				d.Held = false
				if err := insertGateDecisionTx(ctx, conn, d); err != nil {
					return err
				}
			}
		}

		runSuffix, err := randomHex(8)
		if err != nil {
			return err
		}
		runID := "rrun-" + runSuffix
		var jobIDArg any
		if createdJob != nil {
			jobIDArg = createdJob.ID
		}
		var heldIDArg any
		if createdHeld != nil {
			heldIDArg = createdHeld.ID
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO rough_task_runs (
				id, rough_task_id, seq, item_id, job_id, held_id, kind, prompt_text,
				agent, model, pool, effort, session_id, session_epoch, status, exit_code,
				self_report_status, self_report_summary,
				is_git, git_base_head, git_post_head, git_pre_tree, git_post_tree, git_commits_json,
				diff_stat, diff_mode, changed_file_count,
				output_bytes, output_truncated, diff_bytes, diff_truncated, manifest_truncated,
				baseline_captured, capture_error, artifacts_rel_dir,
				rate_limit_retries, retry_after, wait_reason, last_error,
				started_at, completed_at, created_at, updated_at
			) VALUES (
				?, ?, ?, ?, ?, ?, ?, ?,
				?, ?, ?, ?, ?, ?, ?, NULL,
				'', '',
				0, '', '', '', '', '[]',
				'', '', 0,
				0, 0, 0, 0, 0,
				0, '', ?,
				0, NULL, ?, '',
				NULL, NULL, ?, ?
			)
		`,
			runID, t.ID, seq, it.ID, jobIDArg, heldIDArg, string(p.ItemKind), p.PromptText,
			p.Agent, p.Model, p.Pool, p.Effort, t.SessionID, t.SessionEpoch, string(runStatus),
			p.ArtifactsRelDir, waitReason, nowStr, nowStr,
		); err != nil {
			return err
		}

		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_task_items SET status = 'running', updated_at = ?
			WHERE id = ?
		`, nowStr, it.ID); err != nil {
			return err
		}

		lockedInt := 0
		if t.ProviderLocked || p.LockProvider {
			lockedInt = 1
		}
		selMode := t.SelectionMode
		if p.SelectionMode != "" {
			selMode = p.SelectionMode
		}
		selReason := t.SelectionReason
		if p.SelectionReason != "" {
			selReason = p.SelectionReason
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET agent = ?, model = ?, pool = ?, effort = ?,
				provider_locked = ?, selection_mode = ?, selection_reason = ?,
				pending_handoff_note = '',
				status = ?, current_run_seq = ?, last_error = '',
				revision = revision + 1, updated_at = ?
			WHERE id = ?
		`, p.Agent, p.Model, p.Pool, p.Effort,
			lockedInt, selMode, selReason,
			string(taskStatus), seq, nowStr, t.ID); err != nil {
			return err
		}

		updatedTask, err := queryRoughTaskByID(ctx, conn, t.ID)
		if err != nil {
			return err
		}
		createdRun, err := queryRoughTaskRunBySeq(ctx, conn, t.ID, seq)
		if err != nil {
			return err
		}
		out = &DispatchRoughTurnResult{
			Task: updatedTask,
			Run:  createdRun,
			Job:  createdJob,
			Held: createdHeld,
		}
		return nil
	})
	return out, err
}

// MarkRoughRunStarted updates rough_task_runs (and rough_tasks if quota_waiting) to running
// when its job is claimed/launched.
func (s *Store) MarkRoughRunStarted(ctx context.Context, taskID string, seq int, sessionID string) error {
	if strings.TrimSpace(taskID) == "" || seq <= 0 {
		return nil
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		nowStr := formatTime(time.Now().UTC())
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_task_runs
			SET status = 'running',
				started_at = coalesce(started_at, ?),
				retry_after = NULL,
				wait_reason = '',
				session_id = CASE WHEN ? <> '' THEN ? ELSE session_id END,
				updated_at = ?
			WHERE rough_task_id = ? AND seq = ? AND status IN ('queued', 'quota_waiting', 'running')
		`, nowStr, sessionID, sessionID, nowStr, taskID, seq); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET status = 'running', updated_at = ?
			WHERE id = ? AND status = 'quota_waiting'
		`, nowStr, taskID)
		return err
	})
}

// RecordRoughRunBaseline persists pre-run baseline capture metadata once per run.
func (s *Store) RecordRoughRunBaseline(ctx context.Context, p RecordRoughRunBaselineParams) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		nowStr := formatTime(time.Now().UTC())
		isGit := 0
		if p.IsGit {
			isGit = 1
		}
		manifestTrunc := 0
		if p.ManifestTruncated {
			manifestTrunc = 1
		}
		_, err := conn.ExecContext(ctx, `
			UPDATE rough_task_runs
			SET is_git = ?,
				git_base_head = ?,
				git_pre_tree = ?,
				diff_mode = ?,
				manifest_truncated = ?,
				baseline_captured = 1,
				capture_error = CASE WHEN ? <> '' THEN ? ELSE capture_error END,
				updated_at = ?
			WHERE id = ? AND baseline_captured = 0
		`, isGit, p.GitBaseHead, p.GitPreTree, p.DiffMode, manifestTrunc,
			p.CaptureError, p.CaptureError, nowStr, p.RunID)
		return err
	})
}

// RecordRoughRunCapture persists post-run output, diff, commits, and changed file rows atomically.
func (s *Store) RecordRoughRunCapture(ctx context.Context, p RecordRoughRunCaptureParams) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		nowStr := formatTime(time.Now().UTC())
		commits := p.GitCommits
		if commits == nil {
			commits = []RoughGitCommit{}
		}
		commitsJSON, err := json.Marshal(commits)
		if err != nil {
			return err
		}
		isGit := 0
		if p.IsGit {
			isGit = 1
		}
		outTrunc := 0
		if p.OutputTruncated {
			outTrunc = 1
		}
		diffTrunc := 0
		if p.DiffTruncated {
			diffTrunc = 1
		}
		manifestTrunc := 0
		if p.ManifestTruncated {
			manifestTrunc = 1
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_task_runs
			SET is_git = ?,
				git_post_head = ?,
				git_post_tree = ?,
				git_commits_json = ?,
				diff_stat = ?,
				diff_mode = CASE WHEN ? <> '' THEN ? ELSE diff_mode END,
				changed_file_count = ?,
				output_bytes = ?,
				output_truncated = ?,
				diff_bytes = ?,
				diff_truncated = ?,
				manifest_truncated = CASE WHEN ? = 1 THEN 1 ELSE manifest_truncated END,
				capture_error = ?,
				updated_at = ?
			WHERE id = ?
		`, isGit, p.GitPostHead, p.GitPostTree, string(commitsJSON),
			p.DiffStat, p.DiffMode, p.DiffMode, len(p.Files),
			p.OutputBytes, outTrunc, p.DiffBytes, diffTrunc, manifestTrunc,
			p.CaptureError, nowStr, p.RunID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM rough_task_run_files WHERE run_id = ?`, p.RunID); err != nil {
			return err
		}
		for _, f := range p.Files {
			isBin, trunc, stored := 0, 0, 0
			if f.IsBinary {
				isBin = 1
			}
			if f.Truncated {
				trunc = 1
			}
			if f.ContentStored {
				stored = 1
			}
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO rough_task_run_files (
					run_id, path, change_type, size_bytes, old_size_bytes, sha256,
					is_binary, truncated, content_stored, stored_bytes, blob_name, additions, deletions
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, p.RunID, f.Path, f.ChangeType, f.SizeBytes, f.OldSizeBytes, f.SHA256,
				isBin, trunc, stored, f.StoredBytes, f.BlobName, f.Additions, f.Deletions); err != nil {
				return err
			}
		}
		return nil
	})
}

// SettleRoughRun synchronizes an active rough_task_runs row with its linked jobs/held_jobs row,
// performs epoch-fenced session writeback, records item completion, and updates rough_tasks status.
// Returns settled=true if the run reached a terminal state (done/failed/cancelled).
func (s *Store) SettleRoughRun(ctx context.Context, p SettleRoughRunParams) (settled bool, err error) {
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		t, err := queryRoughTaskByID(ctx, conn, p.TaskID)
		if err != nil {
			return err
		}
		run, err := queryRoughTaskRunBySeq(ctx, conn, p.TaskID, p.RunSeq)
		if err != nil {
			return err
		}
		if run.Status == RoughRunDone || run.Status == RoughRunFailed || run.Status == RoughRunCancelled {
			settled = true
			return nil
		}
		nowStr := formatTime(time.Now().UTC())

		// If linked only to a held_jobs row (not yet released), sync from held_jobs.
		if run.JobID == nil && run.HeldID != "" {
			held, herr := queryHeldJobByID(ctx, conn, run.HeldID)
			if herr != nil {
				if errors.Is(herr, ErrNotFound) {
					return s.cancelRoughRunRowTx(ctx, conn, t, run, "held job missing", nowStr, &settled)
				}
				return herr
			}
			switch held.Status {
			case HeldStatusHeld:
				return nil
			case HeldStatusCancelled:
				reason := held.CancelReason
				if reason == "" {
					reason = "held job cancelled"
				}
				return s.cancelRoughRunRowTx(ctx, conn, t, run, reason, nowStr, &settled)
			case HeldStatusReleased:
				if held.ReleasedJobID == nil {
					return nil
				}
				jid := *held.ReleasedJobID
				if _, err := conn.ExecContext(ctx, `UPDATE rough_task_runs SET job_id = ?, status = 'queued', wait_reason = '', updated_at = ? WHERE id = ?`, jid, nowStr, run.ID); err != nil {
					return err
				}
				run.JobID = &jid
			}
		}

		if run.JobID == nil {
			return s.cancelRoughRunRowTx(ctx, conn, t, run, "no linked job or hold", nowStr, &settled)
		}
		job, err := queryJobByID(ctx, conn, *run.JobID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return s.cancelRoughRunRowTx(ctx, conn, t, run, "linked job missing", nowStr, &settled)
			}
			return err
		}

		// Epoch-fenced session writeback whenever the job captured a session_id.
		if job.SessionID != "" && run.SessionEpoch == t.SessionEpoch {
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_tasks
				SET session_id = ?, session_source = ?, session_endpoint = ?, session_account = ?, updated_at = ?
				WHERE id = ? AND session_epoch = ?
			`, job.SessionID, job.SessionSource, job.SessionEndpoint, job.SessionAccount, nowStr, t.ID, run.SessionEpoch); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `UPDATE rough_task_runs SET session_id = ?, updated_at = ? WHERE id = ?`, job.SessionID, nowStr, run.ID); err != nil {
				return err
			}
		}

		switch job.Status {
		case StatusQueued:
			if job.RateLimitRetries > 0 {
				var retryAfterArg any
				if job.RetryAfter != nil {
					retryAfterArg = formatTime(*job.RetryAfter)
				}
				if _, err := conn.ExecContext(ctx, `
					UPDATE rough_task_runs
					SET status = 'quota_waiting', rate_limit_retries = ?, retry_after = ?, wait_reason = ?, updated_at = ?
					WHERE id = ?
				`, job.RateLimitRetries, retryAfterArg, job.LastError, nowStr, run.ID); err != nil {
					return err
				}
				if t.Status == RoughTaskRunning {
					if _, err := conn.ExecContext(ctx, `UPDATE rough_tasks SET status = 'quota_waiting', updated_at = ? WHERE id = ?`, nowStr, t.ID); err != nil {
						return err
					}
				}
			}
			return nil

		case StatusClaimed:
			if run.Status != RoughRunRunning {
				if _, err := conn.ExecContext(ctx, `
					UPDATE rough_task_runs
					SET status = 'running', started_at = coalesce(started_at, ?), retry_after = NULL, wait_reason = '', updated_at = ?
					WHERE id = ?
				`, nowStr, nowStr, run.ID); err != nil {
					return err
				}
			}
			if t.Status == RoughTaskQuotaWaiting {
				if _, err := conn.ExecContext(ctx, `UPDATE rough_tasks SET status = 'running', updated_at = ? WHERE id = ?`, nowStr, t.ID); err != nil {
					return err
				}
			}
			return nil

		case StatusDone:
			exitCode := 0
			if p.ExitCode != nil {
				exitCode = *p.ExitCode
			}
			srStatus := p.SelfReportStatus
			srSummary := p.SelfReportSummary
			if run.Kind == RoughItemPrompt && srStatus == "" {
				srStatus = "done"
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_task_runs
				SET status = 'done', exit_code = ?, self_report_status = ?, self_report_summary = ?,
					retry_after = NULL, wait_reason = '', completed_at = ?, updated_at = ?
				WHERE id = ?
			`, exitCode, srStatus, srSummary, nowStr, nowStr, run.ID); err != nil {
				return err
			}

			pauseForIncomplete := false
			if run.Kind == RoughItemPrompt {
				if _, err := conn.ExecContext(ctx, `
					UPDATE rough_task_items
					SET status = 'done', completion_source = ?, completion_note = ?, completed_at = ?, updated_at = ?
					WHERE id = ?
				`, RoughCompletionPromptCompleted, srSummary, nowStr, nowStr, run.ItemID); err != nil {
					return err
				}
			} else if srStatus == "incomplete" || srStatus == "blocked" {
				pauseForIncomplete = true
				if _, err := conn.ExecContext(ctx, `
					UPDATE rough_task_items
					SET status = 'pending', completion_source = ?, completion_note = ?, updated_at = ?
					WHERE id = ?
				`, RoughCompletionExplicitIncomplete, srSummary, nowStr, run.ItemID); err != nil {
					return err
				}
			} else {
				compSrc := RoughCompletionImplicitExit0
				if p.SelfReportExplicit {
					compSrc = RoughCompletionExplicitSelfReport
				}
				if _, err := conn.ExecContext(ctx, `
					UPDATE rough_task_items
					SET status = 'done', completion_source = ?, completion_note = ?, completed_at = ?, updated_at = ?
					WHERE id = ?
				`, compSrc, srSummary, nowStr, nowStr, run.ItemID); err != nil {
					return err
				}
			}

			// Decide next rough_tasks.status.
			newTaskStatus := t.Status
			newLastError := t.LastError
			if pauseForIncomplete {
				newTaskStatus = RoughTaskPaused
				newLastError = fmt.Sprintf("agent reported item %s", srStatus)
			} else if t.Status == RoughTaskRunning || t.Status == RoughTaskQuotaWaiting {
				nextItem, err := nextPendingRoughItemTx(ctx, conn, t.ID, t.RunMode)
				if err != nil {
					return err
				}
				if nextItem == nil {
					newTaskStatus = RoughTaskIdle
				} else {
					newTaskStatus = RoughTaskRunning
				}
			}
			// If task was already 'paused' (pause with cancel_running=false), keep it 'paused'.
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_tasks
				SET status = ?, last_error = ?, revision = revision + 1, updated_at = ?
				WHERE id = ?
			`, string(newTaskStatus), newLastError, nowStr, t.ID); err != nil {
				return err
			}
			settled = true
			return nil

		case StatusFailed:
			var exitCodeArg any
			if p.ExitCode != nil {
				exitCodeArg = *p.ExitCode
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_task_runs
				SET status = 'failed', exit_code = ?, last_error = ?, retry_after = NULL, wait_reason = '',
					completed_at = ?, updated_at = ?
				WHERE id = ?
			`, exitCodeArg, job.LastError, nowStr, nowStr, run.ID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_task_items
				SET status = 'failed', completion_note = ?, updated_at = ?
				WHERE id = ?
			`, job.LastError, nowStr, run.ItemID); err != nil {
				return err
			}
			newStatus := RoughTaskStopped
			if t.Status == RoughTaskPaused {
				newStatus = RoughTaskPaused
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_tasks
				SET status = ?, last_error = ?, revision = revision + 1, updated_at = ?
				WHERE id = ?
			`, string(newStatus), job.LastError, nowStr, t.ID); err != nil {
				return err
			}
			settled = true
			return nil

		case StatusCancelled:
			return s.cancelRoughRunRowTx(ctx, conn, t, run, job.LastError, nowStr, &settled)
		}
		return nil
	})
	return settled, err
}

func (s *Store) cancelRoughRunRowTx(ctx context.Context, conn *sql.Conn, t *RoughTask, run *RoughTaskRun, reason, nowStr string, settled *bool) error {
	if _, err := conn.ExecContext(ctx, `
		UPDATE rough_task_runs
		SET status = 'cancelled', last_error = ?, retry_after = NULL, wait_reason = '', completed_at = ?, updated_at = ?
		WHERE id = ?
	`, reason, nowStr, nowStr, run.ID); err != nil {
		return err
	}
	// Reset running item back to pending so it isn't lost on cancellation.
	if _, err := conn.ExecContext(ctx, `
		UPDATE rough_task_items
		SET status = 'pending', updated_at = ?
		WHERE id = ? AND status = 'running'
	`, nowStr, run.ItemID); err != nil {
		return err
	}
	if t.Status == RoughTaskRunning || t.Status == RoughTaskQuotaWaiting {
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET status = 'paused', last_error = ?, revision = revision + 1, updated_at = ?
			WHERE id = ?
		`, reason, nowStr, t.ID); err != nil {
			return err
		}
	}
	*settled = true
	return nil
}

// CancelOrphanRoughHolds cancels any held_jobs rows whose parent rough task is paused,
// stopped, idle, or missing (mirroring CancelOrphanChainHolds).
func (s *Store) CancelOrphanRoughHolds(ctx context.Context) (int, error) {
	var cancelled int
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		nowStr := formatTime(time.Now().UTC())
		rows, err := conn.QueryContext(ctx, `
			SELECT h.id, h.rough_task_id, coalesce(t.status, 'deleted')
			FROM held_jobs h
			LEFT JOIN rough_tasks t ON t.id = h.rough_task_id
			WHERE h.status = 'held' AND h.rough_task_id IS NOT NULL
			  AND (t.id IS NULL OR t.status IN ('paused', 'stopped', 'idle'))
		`)
		if err != nil {
			return err
		}
		type orphan struct{ heldID, taskID, status string }
		var list []orphan
		for rows.Next() {
			var o orphan
			if err := rows.Scan(&o.heldID, &o.taskID, &o.status); err != nil {
				rows.Close()
				return err
			}
			list = append(list, o)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, o := range list {
			reason := "rough task " + o.status
			res, err := conn.ExecContext(ctx, `
				UPDATE held_jobs SET status = 'cancelled', cancel_reason = ?, cancelled_at = ?, updated_at = ?
				WHERE id = ? AND status = 'held'
			`, reason, nowStr, nowStr, o.heldID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				cancelled++
				_, _ = conn.ExecContext(ctx, `
					UPDATE rough_task_runs SET status = 'cancelled', last_error = ?, completed_at = ?, updated_at = ?
					WHERE held_id = ? AND status IN ('queued', 'quota_waiting')
				`, reason, nowStr, nowStr, o.heldID)
				_, _ = conn.ExecContext(ctx, `
					UPDATE rough_task_items SET status = 'pending', updated_at = ?
					WHERE status = 'running' AND id IN (SELECT item_id FROM rough_task_runs WHERE held_id = ?)
				`, nowStr, o.heldID)
			}
		}
		return nil
	})
	return cancelled, err
}

// NextRetryAfter returns the earliest retry_after timestamp among queued jobs that is
// at or after `after` (or any non-null retry_after when after is Unix(0,0)).
// Used by Launcher's timer-driven wakeup when gate_mode is off/dry-run.
func (s *Store) NextRetryAfter(ctx context.Context, after time.Time) (time.Time, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT retry_after FROM jobs WHERE status = 'queued' AND retry_after IS NOT NULL`)
	if err != nil {
		return time.Time{}, err
	}
	defer rows.Close()
	var earliest time.Time
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return time.Time{}, err
		}
		t, err := parseTime(raw)
		if err != nil {
			continue
		}
		if !after.IsZero() && t.Before(after) {
			// Already due: wake immediately.
			return after, nil
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest, rows.Err()
}

// --- Internal helpers ---

func findActiveRoughJobTx(ctx context.Context, q queryRower, taskID string, status Status) (*Job, error) {
	row := q.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE rough_task_id = ? AND status = ? ORDER BY id DESC LIMIT 1`, taskID, string(status))
	j, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

func cancelRoughHoldsTx(ctx context.Context, conn *sql.Conn, taskID, reason, nowStr string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT id FROM held_jobs WHERE rough_task_id = ? AND status = 'held'`, taskID)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := conn.ExecContext(ctx, `
			UPDATE held_jobs SET status = 'cancelled', cancel_reason = ?, cancelled_at = ?, updated_at = ?
			WHERE id = ? AND status = 'held'
		`, reason, nowStr, nowStr, id); err != nil {
			return nil, err
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_task_runs SET status = 'cancelled', last_error = ?, completed_at = ?, updated_at = ?
			WHERE held_id = ? AND status IN ('queued', 'quota_waiting')
		`, reason, nowStr, nowStr, id); err != nil {
			return nil, err
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_task_items SET status = 'pending', updated_at = ?
			WHERE status = 'running' AND id IN (SELECT item_id FROM rough_task_runs WHERE held_id = ?)
		`, nowStr, id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func (s *Store) cancelRoughJobsTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange, taskID string, cancelClaimed bool, reason, nowStr string) ([]int64, error) {
	statuses := "'queued','waiting','draft'"
	if cancelClaimed {
		statuses = "'queued','waiting','draft','claimed'"
	}
	jobs, err := queryJobs(ctx, conn, `SELECT `+jobColumns+` FROM jobs WHERE rough_task_id = ? AND status IN (`+statuses+`) ORDER BY id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	var cancelled []int64
	for _, j := range jobs {
		if j.Status == StatusClaimed {
			if _, err := s.cancelClaimedTx(ctx, conn, changes, j.ID, j.ClaimedBy, reason); err != nil {
				return nil, err
			}
		} else {
			if _, err := conn.ExecContext(ctx, `
				UPDATE jobs SET status = 'cancelled', last_error = ?, completed_at = ?, updated_at = ?
				WHERE id = ? AND status IN ('queued','waiting','draft')
			`, reason, nowStr, nowStr, j.ID); err != nil {
				return nil, err
			}
			*changes = append(*changes, statusChange{jobID: j.ID, prev: j.Status, next: StatusCancelled})
		}
		cancelled = append(cancelled, j.ID)
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_task_runs SET status = 'cancelled', last_error = ?, retry_after = NULL, wait_reason = '', completed_at = ?, updated_at = ?
			WHERE job_id = ? AND status IN ('queued', 'quota_waiting', 'running')
		`, reason, nowStr, nowStr, j.ID); err != nil {
			return nil, err
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_task_items SET status = 'pending', updated_at = ?
			WHERE status = 'running' AND id IN (SELECT item_id FROM rough_task_runs WHERE job_id = ?)
		`, nowStr, j.ID); err != nil {
			return nil, err
		}
	}
	return cancelled, nil
}

func queryRoughTaskByID(ctx context.Context, q queryRower, id string) (*RoughTask, error) {
	row := q.QueryRowContext(ctx, `SELECT `+roughTaskColumns+` FROM rough_tasks WHERE id = ?`, id)
	t, err := scanRoughTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

func queryRoughTaskItems(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, taskID string) ([]*RoughTaskItem, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+roughItemColumns+` FROM rough_task_items WHERE rough_task_id = ? ORDER BY position ASC, created_at ASC, id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*RoughTaskItem
	for rows.Next() {
		it, err := scanRoughTaskItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func queryRoughTaskItemByID(ctx context.Context, q queryRower, taskID, itemID string) (*RoughTaskItem, error) {
	row := q.QueryRowContext(ctx, `SELECT `+roughItemColumns+` FROM rough_task_items WHERE rough_task_id = ? AND id = ?`, taskID, itemID)
	it, err := scanRoughTaskItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return it, err
}

func queryRoughTaskRunBySeq(ctx context.Context, q queryRower, taskID string, seq int) (*RoughTaskRun, error) {
	row := q.QueryRowContext(ctx, `SELECT `+roughRunColumns+` FROM rough_task_runs WHERE rough_task_id = ? AND seq = ?`, taskID, seq)
	r, err := scanRoughTaskRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func populateRoughTaskItemCounts(t *RoughTask, items []*RoughTaskItem) {
	if t == nil {
		return
	}
	t.TotalItems, t.DoneItems, t.PendingItems = 0, 0, 0
	for _, it := range items {
		if it.Kind != RoughItemTodo {
			continue
		}
		t.TotalItems++
		switch it.Status {
		case RoughItemDone:
			t.DoneItems++
		case RoughItemPending, RoughItemRunning:
			t.PendingItems++
		}
	}
}

func scanRoughTask(s rowScanner) (*RoughTask, error) {
	var (
		t              RoughTask
		providerLocked int
		statusStr      string
		runModeStr     string
		createdAt      string
		updatedAt      string
	)
	err := s.Scan(
		&t.ID, &t.Title, &t.Host, &t.Workdir, &t.WorkdirKey,
		&t.Agent, &t.Model, &t.Pool, &t.Effort, &t.Weight,
		&providerLocked, &t.SelectionMode, &t.SelectionReason,
		&t.SessionID, &t.SessionSource, &t.SessionEndpoint, &t.SessionAccount, &t.SessionEpoch,
		&t.PendingHandoffNote, &statusStr, &runModeStr, &t.CurrentRunSeq, &t.Revision,
		&t.LastError, &t.CreatedBy, &createdAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	t.ProviderLocked = providerLocked != 0
	t.Status = RoughTaskStatus(statusStr)
	t.RunMode = RoughRunMode(runModeStr)
	if t.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, fmt.Errorf("parse rough_task created_at: %w", err)
	}
	if t.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, fmt.Errorf("parse rough_task updated_at: %w", err)
	}
	return &t, nil
}

func scanRoughTaskItem(s rowScanner) (*RoughTaskItem, error) {
	var (
		it          RoughTaskItem
		kindStr     string
		statusStr   string
		completedAt sql.NullString
		createdAt   string
		updatedAt   string
	)
	err := s.Scan(
		&it.ID, &it.RoughTaskID, &it.Position, &kindStr, &it.Title, &it.Body, &statusStr,
		&it.CompletionSource, &it.CompletionNote, &completedAt, &createdAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	it.Kind = RoughItemKind(kindStr)
	it.Status = RoughItemStatus(statusStr)
	if completedAt.Valid {
		t, err := parseTime(completedAt.String)
		if err != nil {
			return nil, fmt.Errorf("parse rough_task_item completed_at: %w", err)
		}
		it.CompletedAt = &t
	}
	if it.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, fmt.Errorf("parse rough_task_item created_at: %w", err)
	}
	if it.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, fmt.Errorf("parse rough_task_item updated_at: %w", err)
	}
	return &it, nil
}

func scanRoughTaskRun(s rowScanner) (*RoughTaskRun, error) {
	var (
		r                 RoughTaskRun
		jobID             sql.NullInt64
		heldID            sql.NullString
		kindStr           string
		statusStr         string
		exitCode          sql.NullInt64
		isGit             int
		commitsJSON       string
		outputTrunc       int
		diffTrunc         int
		manifestTrunc     int
		baselineCaptured  int
		retryAfter        sql.NullString
		startedAt         sql.NullString
		completedAt       sql.NullString
		createdAt         string
		updatedAt         string
	)
	err := s.Scan(
		&r.ID, &r.RoughTaskID, &r.Seq, &r.ItemID, &jobID, &heldID, &kindStr, &r.PromptText,
		&r.Agent, &r.Model, &r.Pool, &r.Effort, &r.SessionID, &r.SessionEpoch, &statusStr, &exitCode,
		&r.SelfReportStatus, &r.SelfReportSummary,
		&isGit, &r.GitBaseHead, &r.GitPostHead, &r.GitPreTree, &r.GitPostTree, &commitsJSON,
		&r.DiffStat, &r.DiffMode, &r.ChangedFileCount,
		&r.OutputBytes, &outputTrunc, &r.DiffBytes, &diffTrunc, &manifestTrunc,
		&baselineCaptured, &r.CaptureError, &r.ArtifactsRelDir,
		&r.RateLimitRetries, &retryAfter, &r.WaitReason, &r.LastError,
		&startedAt, &completedAt, &createdAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	if jobID.Valid {
		v := jobID.Int64
		r.JobID = &v
	}
	r.HeldID = heldID.String
	r.Kind = RoughItemKind(kindStr)
	r.Status = RoughRunStatus(statusStr)
	if exitCode.Valid {
		v := int(exitCode.Int64)
		r.ExitCode = &v
	}
	r.IsGit = isGit != 0
	r.OutputTruncated = outputTrunc != 0
	r.DiffTruncated = diffTrunc != 0
	r.ManifestTruncated = manifestTrunc != 0
	r.BaselineCaptured = baselineCaptured != 0
	if strings.TrimSpace(commitsJSON) != "" {
		_ = json.Unmarshal([]byte(commitsJSON), &r.GitCommits)
	}
	if r.GitCommits == nil {
		r.GitCommits = []RoughGitCommit{}
	}
	if retryAfter.Valid {
		t, err := parseTime(retryAfter.String)
		if err != nil {
			return nil, fmt.Errorf("parse rough_task_run retry_after: %w", err)
		}
		r.RetryAfter = &t
	}
	if startedAt.Valid {
		t, err := parseTime(startedAt.String)
		if err != nil {
			return nil, fmt.Errorf("parse rough_task_run started_at: %w", err)
		}
		r.StartedAt = &t
	}
	if completedAt.Valid {
		t, err := parseTime(completedAt.String)
		if err != nil {
			return nil, fmt.Errorf("parse rough_task_run completed_at: %w", err)
		}
		r.CompletedAt = &t
	}
	if r.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, fmt.Errorf("parse rough_task_run created_at: %w", err)
	}
	if r.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, fmt.Errorf("parse rough_task_run updated_at: %w", err)
	}
	return &r, nil
}

func scanRoughTaskRunFile(s rowScanner) (*RoughTaskRunFile, error) {
	var (
		f             RoughTaskRunFile
		isBinary      int
		truncated     int
		contentStored int
	)
	err := s.Scan(
		&f.RunID, &f.Path, &f.ChangeType, &f.SizeBytes, &f.OldSizeBytes, &f.SHA256,
		&isBinary, &truncated, &contentStored, &f.StoredBytes, &f.BlobName, &f.Additions, &f.Deletions,
	)
	if err != nil {
		return nil, err
	}
	f.IsBinary = isBinary != 0
	f.Truncated = truncated != 0
	f.ContentStored = contentStored != 0
	return &f, nil
}
