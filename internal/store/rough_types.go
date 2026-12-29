package store

import (
	"fmt"
	"strings"
	"time"
)

// RoughRequestIDPrefix marks request_ids owned by Rough Task runs.
// Jobs, holds, and chain runs registered through external APIs may not use it.
const RoughRequestIDPrefix = "rough:"

// IsRoughRequestID reports whether requestID uses the rough-task-reserved prefix.
func IsRoughRequestID(requestID string) bool {
	return strings.HasPrefix(strings.TrimSpace(requestID), RoughRequestIDPrefix)
}

// RoughRunRequestID returns the canonical request_id for run seq of a rough task.
func RoughRunRequestID(taskID string, seq int) string {
	return fmt.Sprintf("%s%s:%d", RoughRequestIDPrefix, taskID, seq)
}

// RoughTaskStatus is the lifecycle state of a rough_tasks row.
type RoughTaskStatus string

const (
	RoughTaskIdle         RoughTaskStatus = "idle"
	RoughTaskRunning      RoughTaskStatus = "running"
	RoughTaskQuotaWaiting RoughTaskStatus = "quota_waiting"
	RoughTaskPaused       RoughTaskStatus = "paused"
	RoughTaskStopped      RoughTaskStatus = "stopped"
)

// Valid reports whether s is a defined RoughTaskStatus.
func (s RoughTaskStatus) Valid() bool {
	switch s {
	case RoughTaskIdle, RoughTaskRunning, RoughTaskQuotaWaiting, RoughTaskPaused, RoughTaskStopped:
		return true
	}
	return false
}

// RoughRunMode controls whether RoughDriver executes all Todo items or only manual prompts.
type RoughRunMode string

const (
	RoughRunModeAll         RoughRunMode = "all"
	RoughRunModePromptsOnly RoughRunMode = "prompts_only"
)

// RoughItemKind distinguishes sequential Todo items from owner-injected manual prompts.
type RoughItemKind string

const (
	RoughItemTodo   RoughItemKind = "todo"
	RoughItemPrompt RoughItemKind = "prompt"
)

// RoughItemStatus is the lifecycle state of a rough_task_items row.
type RoughItemStatus string

const (
	RoughItemPending   RoughItemStatus = "pending"
	RoughItemRunning   RoughItemStatus = "running"
	RoughItemDone      RoughItemStatus = "done"
	RoughItemFailed    RoughItemStatus = "failed"
	RoughItemCancelled RoughItemStatus = "cancelled"
)

// Valid reports whether s is a defined RoughItemStatus.
func (s RoughItemStatus) Valid() bool {
	switch s {
	case RoughItemPending, RoughItemRunning, RoughItemDone, RoughItemFailed, RoughItemCancelled:
		return true
	}
	return false
}

// RoughRunStatus is the lifecycle state of a rough_task_runs row.
type RoughRunStatus string

const (
	RoughRunQueued       RoughRunStatus = "queued"
	RoughRunQuotaWaiting RoughRunStatus = "quota_waiting"
	RoughRunRunning      RoughRunStatus = "running"
	RoughRunDone         RoughRunStatus = "done"
	RoughRunFailed       RoughRunStatus = "failed"
	RoughRunCancelled    RoughRunStatus = "cancelled"
)

// Item completion sources recorded on rough_task_items.completion_source.
const (
	RoughCompletionExplicitSelfReport = "explicit_self_report"
	RoughCompletionImplicitExit0      = "implicit_exit_0"
	RoughCompletionExplicitIncomplete = "explicit_incomplete"
	RoughCompletionPromptCompleted    = "prompt_completed"
	RoughCompletionManual             = "manual"
)

// RoughTask represents a row in rough_tasks (1 folder = 1 persistent session).
type RoughTask struct {
	ID                 string          `json:"id"`
	Title              string          `json:"title"`
	Host               string          `json:"host"`
	Workdir            string          `json:"workdir"`
	WorkdirKey         string          `json:"workdir_key"`
	Agent              string          `json:"agent"`
	Model              string          `json:"model"`
	Pool               string          `json:"pool"`
	Effort             string          `json:"effort"`
	Weight             string          `json:"weight"`
	ProviderLocked     bool            `json:"provider_locked"`
	SelectionMode      string          `json:"selection_mode"`
	SelectionReason    string          `json:"selection_reason"`
	SessionID          string          `json:"session_id"`
	SessionSource      string          `json:"session_source"`
	SessionEndpoint    string          `json:"session_endpoint"`
	SessionAccount     string          `json:"session_account"`
	SessionEpoch       int             `json:"session_epoch"`
	PendingHandoffNote string          `json:"pending_handoff_note"`
	Status             RoughTaskStatus `json:"status"`
	RunMode            RoughRunMode    `json:"run_mode"`
	CurrentRunSeq      int             `json:"current_run_seq"`
	Revision           int             `json:"revision"`
	LastError          string          `json:"last_error"`
	CreatedBy          string          `json:"created_by"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`

	// Derived counts populated by list/get queries.
	TotalItems   int           `json:"total_items,omitempty"`
	DoneItems    int           `json:"done_items,omitempty"`
	PendingItems int           `json:"pending_items,omitempty"`
	LatestRun    *RoughTaskRun `json:"latest_run,omitempty"`
}

// RoughTaskItem represents a row in rough_task_items.
type RoughTaskItem struct {
	ID               string          `json:"id"`
	RoughTaskID      string          `json:"rough_task_id"`
	Position         int             `json:"position"`
	Kind             RoughItemKind   `json:"kind"`
	Title            string          `json:"title"`
	Body             string          `json:"body"`
	Status           RoughItemStatus `json:"status"`
	CompletionSource string          `json:"completion_source"`
	CompletionNote   string          `json:"completion_note"`
	CompletedAt      *time.Time      `json:"completed_at,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

// RoughGitCommit records one commit made during a git-workdir rough task run.
type RoughGitCommit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

// RoughTaskRun represents a row in rough_task_runs.
type RoughTaskRun struct {
	ID                string           `json:"id"`
	RoughTaskID       string           `json:"rough_task_id"`
	Seq               int              `json:"seq"`
	ItemID            string           `json:"item_id"`
	JobID             *int64           `json:"job_id,omitempty"`
	HeldID            string           `json:"held_id,omitempty"`
	Kind              RoughItemKind    `json:"kind"`
	PromptText        string           `json:"prompt_text"`
	Agent             string           `json:"agent"`
	Model             string           `json:"model"`
	Pool              string           `json:"pool"`
	Effort            string           `json:"effort"`
	SessionID         string           `json:"session_id"`
	SessionEpoch      int              `json:"session_epoch"`
	Status            RoughRunStatus   `json:"status"`
	ExitCode          *int             `json:"exit_code,omitempty"`
	SelfReportStatus  string           `json:"self_report_status"`
	SelfReportSummary string           `json:"self_report_summary"`
	IsGit             bool             `json:"is_git"`
	GitBaseHead       string           `json:"git_base_head"`
	GitPostHead       string           `json:"git_post_head"`
	GitPreTree        string           `json:"git_pre_tree"`
	GitPostTree       string           `json:"git_post_tree"`
	GitCommits        []RoughGitCommit `json:"git_commits"`
	DiffStat          string           `json:"diff_stat"`
	DiffMode          string           `json:"diff_mode"`
	ChangedFileCount  int              `json:"changed_file_count"`
	OutputBytes       int              `json:"output_bytes"`
	OutputTruncated   bool             `json:"output_truncated"`
	DiffBytes         int              `json:"diff_bytes"`
	DiffTruncated     bool             `json:"diff_truncated"`
	ManifestTruncated bool             `json:"manifest_truncated"`
	BaselineCaptured  bool             `json:"baseline_captured"`
	CaptureError      string           `json:"capture_error"`
	ArtifactsRelDir   string           `json:"artifacts_rel_dir"`
	RateLimitRetries  int              `json:"rate_limit_retries"`
	RetryAfter        *time.Time       `json:"retry_after,omitempty"`
	WaitReason        string           `json:"wait_reason"`
	LastError         string           `json:"last_error"`
	StartedAt         *time.Time       `json:"started_at,omitempty"`
	CompletedAt       *time.Time       `json:"completed_at,omitempty"`
	CreatedAt         time.Time        `json:"created_at"`
	UpdatedAt         time.Time        `json:"updated_at"`
}

// RoughTaskRunFile represents a row in rough_task_run_files.
type RoughTaskRunFile struct {
	RunID         string `json:"run_id"`
	Path          string `json:"path"`
	ChangeType    string `json:"change_type"` // added | modified | deleted | renamed
	SizeBytes     int64  `json:"size_bytes"`
	OldSizeBytes  int64  `json:"old_size_bytes"`
	SHA256        string `json:"sha256"`
	IsBinary      bool   `json:"is_binary"`
	Truncated     bool   `json:"truncated"`
	ContentStored bool   `json:"content_stored"`
	StoredBytes   int64  `json:"stored_bytes"`
	BlobName      string `json:"blob_name,omitempty"`
	Additions     int    `json:"additions"`
	Deletions     int    `json:"deletions"`
}

// CreateRoughTaskItemInput defines an initial or newly added Todo item.
type CreateRoughTaskItemInput struct {
	Title    string
	Body     string
	Position *int
}

// CreateRoughTaskParams defines inputs for CreateRoughTask.
type CreateRoughTaskParams struct {
	Title           string
	Host            string
	Workdir         string
	Agent           string
	Model           string
	Pool            string
	Effort          string
	Weight          string
	SelectionMode   string
	SelectionReason string
	Items           []CreateRoughTaskItemInput
	AutoStart       bool
	CreatedBy       string
}

// ListRoughTasksFilter filters ListRoughTasks.
type ListRoughTasksFilter struct {
	Status RoughTaskStatus
	Cursor string
	Limit  int
}

// ListRoughTasksPage is a cursor-paginated page of RoughTasks.
type ListRoughTasksPage struct {
	Tasks      []*RoughTask
	NextCursor string
	HasMore    bool
}

// UpdateRoughTaskItemParams defines mutable fields on a rough_task_items row.
type UpdateRoughTaskItemParams struct {
	Title  *string
	Body   *string
	Status *RoughItemStatus
}

// UpdateRoughTaskSettingsParams defines mutable provider/model/effort settings.
type UpdateRoughTaskSettingsParams struct {
	Agent          *string
	Model          *string
	Pool           *string
	Effort         *string
	ProviderLocked *bool
	NewSession     bool
	HandoffNote    string
}

// DispatchRoughTurnParams describes a turn launch committed atomically by RoughDriver.
type DispatchRoughTurnParams struct {
	TaskID           string
	ExpectedRevision int
	ItemID           string
	ItemKind         RoughItemKind
	PromptText       string
	Agent            string
	Model            string
	Pool             string
	Effort           string
	SelectionMode    string
	SelectionReason  string
	LockProvider     bool
	ArtifactsRelDir  string
	JobParams        CreateJobParams
	Hold             bool
	HoldPool         string
	HoldReason       string
	HoldSnapshot     string
	Gate             *GateDecision
}

// DispatchRoughTurnResult reports what DispatchRoughTurn persisted.
type DispatchRoughTurnResult struct {
	Task *RoughTask
	Run  *RoughTaskRun
	Job  *Job
	Held *HeldJob
}

// RecordRoughRunBaselineParams persists pre-run baseline metadata once per run.
type RecordRoughRunBaselineParams struct {
	RunID             string
	IsGit             bool
	GitBaseHead       string
	GitPreTree        string
	DiffMode          string
	ManifestTruncated bool
	CaptureError      string
}

// RecordRoughRunCaptureParams persists post-run output, diff, and changed file rows.
type RecordRoughRunCaptureParams struct {
	RunID             string
	IsGit             bool
	GitPostHead       string
	GitPostTree       string
	GitCommits        []RoughGitCommit
	DiffStat          string
	DiffMode          string
	OutputBytes       int
	OutputTruncated   bool
	DiffBytes         int
	DiffTruncated     bool
	ManifestTruncated bool
	CaptureError      string
	Files             []RoughTaskRunFile
}

// SettleRoughRunParams supplies parsed self-report metadata when settling a completed run.
type SettleRoughRunParams struct {
	TaskID            string
	RunSeq            int
	ExitCode          *int
	SelfReportStatus  string
	SelfReportSummary string
	SelfReportExplicit bool
}

// PauseRoughTaskResult reports what PauseRoughTask cancelled or left running.
type PauseRoughTaskResult struct {
	Task             *RoughTask
	CancelledJobIDs  []int64
	CancelledHeldIDs []string
	RunningJobID     *int64
}
