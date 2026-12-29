package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// CreateRoughTaskItemRequest is one initial item in POST /rough-tasks or POST /rough-tasks/{id}/items.
type CreateRoughTaskItemRequest struct {
	Title    string `json:"title"`
	Body     string `json:"body,omitempty"`
	Position *int   `json:"position,omitempty"`
}

// CreateRoughTaskRequest is the body of POST /rough-tasks.
type CreateRoughTaskRequest struct {
	Title     string                       `json:"title"`
	Host      string                       `json:"host"`
	Workdir   string                       `json:"workdir"`
	Agent     string                       `json:"agent,omitempty"`
	Model     string                       `json:"model,omitempty"`
	Pool      string                       `json:"pool,omitempty"`
	Effort    string                       `json:"effort,omitempty"`
	Weight    string                       `json:"weight,omitempty"`
	Items     []CreateRoughTaskItemRequest `json:"items,omitempty"`
	AutoStart bool                         `json:"auto_start,omitempty"`
}

// PauseRoughTaskRequest is the optional body of POST /rough-tasks/{id}/pause.
type PauseRoughTaskRequest struct {
	CancelRunning bool `json:"cancel_running,omitempty"`
}

// RoughPromptRequest is the body of POST /rough-tasks/{id}/prompt.
type RoughPromptRequest struct {
	Prompt      string `json:"prompt"`
	Title       string `json:"title,omitempty"`
	ResumeTodos *bool  `json:"resume_todos,omitempty"`
}

// UpdateRoughTaskSettingsRequest is the body of PATCH /rough-tasks/{id}/settings.
type UpdateRoughTaskSettingsRequest struct {
	Agent       *string `json:"agent,omitempty"`
	Model       *string `json:"model,omitempty"`
	Pool        *string `json:"pool,omitempty"`
	Effort      *string `json:"effort,omitempty"`
	NewSession  bool    `json:"new_session,omitempty"`
	HandoffNote string  `json:"handoff_note,omitempty"`
}

// UpdateRoughTaskItemRequest is the body of PATCH /rough-tasks/{id}/items/{item_id}.
type UpdateRoughTaskItemRequest struct {
	Title  *string `json:"title,omitempty"`
	Body   *string `json:"body,omitempty"`
	Status *string `json:"status,omitempty"`
}

// ReorderRoughTaskItemsRequest is the body of POST /rough-tasks/{id}/items/reorder.
type ReorderRoughTaskItemsRequest struct {
	ItemIDs []string `json:"item_ids"`
}

func (s *Server) handleCreateRoughTask(w http.ResponseWriter, r *http.Request) {
	var req CreateRoughTaskRequest
	body, err := readLimitedBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	scan, ok := s.scanRegistration(w, r, body, &req)
	if !ok {
		return
	}
	w = scan
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	host := strings.TrimSpace(req.Host)
	workdir := strings.TrimSpace(req.Workdir)
	if host == "" {
		writeError(w, http.StatusBadRequest, "host must not be empty")
		return
	}
	if workdir == "" {
		writeError(w, http.StatusBadRequest, "workdir must not be empty")
		return
	}
	if err := store.ValidateWorkdir(store.WorkdirOSLinux, workdir); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var hostCfg config.HostConfig
	if s.cfg != nil && len(s.cfg.Hosts) > 0 {
		var exists bool
		hostCfg, exists = s.cfg.Hosts[host]
		if !exists {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("host %q is not configured", host))
			return
		}
		if strings.EqualFold(strings.TrimSpace(hostCfg.OS), "windows") {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("host %q is a windows host; rough task mode requires a linux host with session capture and resume support", host))
			return
		}
		if adapter.IsPathDenied(workdir, hostCfg.DenyPaths) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("workdir %q is denied by host %q deny_paths", workdir, host))
			return
		}
	}

	weight := strings.TrimSpace(req.Weight)
	if !selector.ValidWeight(weight) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid weight %q (allowed: light, standard, heavy)", weight))
		return
	}

	agent := strings.TrimSpace(req.Agent)
	model := strings.TrimSpace(req.Model)
	pool := strings.TrimSpace(req.Pool)
	effort := strings.TrimSpace(req.Effort)

	if model != "" && agent == "" {
		agent = rough.InferAgentForModel(s.cfg, host, model)
		if agent == "" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("cannot infer agent for model %q; specify agent explicitly", model))
			return
		}
	}
	if agent != "" {
		if status, err := s.validateRoughAgentAndModel(r.Context(), host, hostCfg, agent, model, effort, ""); err != nil {
			writeError(w, status, err.Error())
			return
		}
	} else if effort != "" {
		if err := store.ValidateEffort("", effort); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if pool == "" && (agent != "" || model != "") && s.cfg != nil {
		pool = quota.ResolvePoolByAppliesTo(s.cfg.Pools, agent, model)
	}

	if scan.blocked {
		scan.reject()
		return
	}
	scan.pass()

	items := make([]store.CreateRoughTaskItemInput, 0, len(req.Items))
	for _, it := range req.Items {
		items = append(items, store.CreateRoughTaskItemInput{
			Title:    it.Title,
			Body:     it.Body,
			Position: it.Position,
		})
	}
	selMode := ""
	selReason := ""
	if model != "" {
		selMode = rough.SelectionExplicit
		selReason = fmt.Sprintf("explicit model=%s agent=%s", model, agent)
	}

	task, createdItems, err := s.store.CreateRoughTask(r.Context(), store.CreateRoughTaskParams{
		Title:           req.Title,
		Host:            host,
		Workdir:         workdir,
		Agent:           agent,
		Model:           model,
		Pool:            pool,
		Effort:          effort,
		Weight:          weight,
		SelectionMode:   selMode,
		SelectionReason: selReason,
		Items:           items,
		AutoStart:       req.AutoStart,
		CreatedBy:       callerName(r.Context()),
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if task.Status == store.RoughTaskRunning {
		s.wakeRoughDriver()
	}
	if createdItems == nil {
		createdItems = []*store.RoughTaskItem{}
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"task":  task,
		"items": createdItems,
	})
}

func (s *Server) handleListRoughTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := store.DefaultListLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = n
	}
	page, err := s.store.ListRoughTasks(r.Context(), store.ListRoughTasksFilter{
		Status: store.RoughTaskStatus(strings.TrimSpace(q.Get("status"))),
		Cursor: strings.TrimSpace(q.Get("cursor")),
		Limit:  limit,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	tasks := page.Tasks
	if tasks == nil {
		tasks = []*store.RoughTask{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tasks":       tasks,
		"next_cursor": page.NextCursor,
		"has_more":    page.HasMore,
	})
}

func (s *Server) handleGetRoughTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	task, err := s.store.GetRoughTask(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	items, err := s.store.ListRoughTaskItems(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	runs, err := s.store.ListRoughTaskRuns(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if items == nil {
		items = []*store.RoughTaskItem{}
	}
	if runs == nil {
		runs = []*store.RoughTaskRun{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task":  task,
		"items": items,
		"runs":  runs,
	})
}

func (s *Server) handleDeleteRoughTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	force := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("force")), "true") || r.URL.Query().Get("force") == "1"
	if err := s.store.DeleteRoughTask(r.Context(), id, force); err != nil {
		writeStoreError(w, err)
		return
	}
	if s.roughResults != nil {
		if err := s.roughResults.DeleteTaskResults(id); err != nil {
			s.logger.Printf("warning: remove rough results for %s: %v", id, err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStartRoughTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	task, err := s.store.StartRoughTask(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.wakeRoughDriver()
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (s *Server) handlePauseRoughTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req PauseRoughTaskRequest
	if err := decodeJSON(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.store.PauseRoughTask(r.Context(), id, req.CancelRunning)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.wakeRoughDriver()
	writeJSON(w, http.StatusOK, map[string]any{
		"task":               res.Task,
		"cancelled_job_ids":  nonNilInt64Slice(res.CancelledJobIDs),
		"cancelled_held_ids": nonNilStringSlice(res.CancelledHeldIDs),
		"running_job_id":     res.RunningJobID,
	})
}

func (s *Server) handlePromptRoughTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req RoughPromptRequest
	body, err := readLimitedBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	scan, ok := s.scanRegistration(w, r, body, &req)
	if !ok {
		return
	}
	w = scan
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if scan.blocked {
		scan.reject()
		return
	}
	scan.pass()

	task, item, err := s.store.EnqueueRoughPrompt(r.Context(), id, req.Title, req.Prompt, req.ResumeTodos)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.wakeRoughDriver()
	writeJSON(w, http.StatusCreated, map[string]any{
		"task": task,
		"item": item,
	})
}

func (s *Server) handleUpdateRoughTaskSettings(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req UpdateRoughTaskSettingsRequest
	body, err := readLimitedBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	scan, ok := s.scanRegistration(w, r, body, &req)
	if !ok {
		return
	}
	w = scan
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	task, err := s.store.GetRoughTask(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if task.Status == store.RoughTaskRunning || task.Status == store.RoughTaskQuotaWaiting {
		writeError(w, http.StatusConflict, fmt.Sprintf("cannot change settings while rough task is %s (pause first)", task.Status))
		return
	}

	targetAgent := task.Agent
	if req.Agent != nil {
		targetAgent = strings.TrimSpace(*req.Agent)
	}
	switchingProvider := req.NewSession && req.Agent != nil && !strings.EqualFold(targetAgent, task.Agent)
	targetModel := task.Model
	if req.Model != nil {
		targetModel = strings.TrimSpace(*req.Model)
	} else if switchingProvider {
		targetModel = ""
	}
	targetPool := task.Pool
	if req.Pool != nil {
		targetPool = strings.TrimSpace(*req.Pool)
	} else if switchingProvider {
		targetPool = ""
	}
	targetEffort := task.Effort
	if req.Effort != nil {
		targetEffort = strings.TrimSpace(*req.Effort)
	}

	// If model changed without explicit agent during a new_session or unlocked task, infer agent.
	if req.Model != nil && targetModel != "" && (req.Agent == nil && (req.NewSession || !task.ProviderLocked)) {
		if inferred := rough.InferAgentForModel(s.cfg, task.Host, targetModel); inferred != "" {
			if req.NewSession || targetAgent == "" {
				targetAgent = inferred
			}
		}
	}
	// Resolve pool when switching provider or when pool is empty.
	if (req.NewSession || targetPool == "" || !task.ProviderLocked) && req.Pool == nil && s.cfg != nil && (targetAgent != "" || targetModel != "") {
		if resolved := quota.ResolvePoolByAppliesTo(s.cfg.Pools, targetAgent, targetModel); resolved != "" {
			targetPool = resolved
		}
	}
	// Guard same-provider switch when model's inferred provider differs from locked agent.
	if task.ProviderLocked && !req.NewSession && req.Model != nil && targetModel != "" && targetAgent != "" {
		if inferred := rough.InferAgentForModel(s.cfg, task.Host, targetModel); inferred != "" && !strings.EqualFold(inferred, task.Agent) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("model %q belongs to provider %q (current locked provider is %q); pass new_session=true to switch providers", targetModel, inferred, task.Agent))
			return
		}
	}

	var hostCfg config.HostConfig
	if s.cfg != nil {
		hostCfg = s.cfg.Hosts[task.Host]
	}
	sessionForProbe := task.SessionID
	if req.NewSession {
		sessionForProbe = ""
	}
	if targetAgent != "" {
		if status, err := s.validateRoughAgentAndModel(r.Context(), task.Host, hostCfg, targetAgent, targetModel, targetEffort, sessionForProbe); err != nil {
			writeError(w, status, err.Error())
			return
		}
	} else if targetEffort != "" {
		if err := store.ValidateEffort("", targetEffort); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	if scan.blocked {
		scan.reject()
		return
	}
	scan.pass()

	var lockedPtr *bool
	if req.NewSession && targetAgent != "" {
		// Keep unlocked until turn 1 launches unless explicit model/agent is chosen?
		// Actually lock on launch (or if explicit model chosen). Leave provider_locked=false
		// on new_session if model/agent cleared, else keep/lock cleanly on next dispatch.
		v := false
		lockedPtr = &v
	}

	updated, err := s.store.UpdateRoughTaskSettings(r.Context(), id, store.UpdateRoughTaskSettingsParams{
		Agent:          &targetAgent,
		Model:          &targetModel,
		Pool:           &targetPool,
		Effort:         &targetEffort,
		ProviderLocked: lockedPtr,
		NewSession:     req.NewSession,
		HandoffNote:    req.HandoffNote,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": updated})
}

func (s *Server) handleAddRoughTaskItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req CreateRoughTaskItemRequest
	body, err := readLimitedBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	scan, ok := s.scanRegistration(w, r, body, &req)
	if !ok {
		return
	}
	w = scan
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if scan.blocked {
		scan.reject()
		return
	}
	scan.pass()

	item, err := s.store.AddRoughTaskItem(r.Context(), id, store.CreateRoughTaskItemInput{
		Title:    req.Title,
		Body:     req.Body,
		Position: req.Position,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"item": item})
}

func (s *Server) handleUpdateRoughTaskItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	itemID := strings.TrimSpace(r.PathValue("item_id"))
	var req UpdateRoughTaskItemRequest
	body, err := readLimitedBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	scan, ok := s.scanRegistration(w, r, body, &req)
	if !ok {
		return
	}
	w = scan
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if scan.blocked {
		scan.reject()
		return
	}
	scan.pass()

	var statusPtr *store.RoughItemStatus
	if req.Status != nil {
		st := store.RoughItemStatus(strings.TrimSpace(*req.Status))
		statusPtr = &st
	}
	item, err := s.store.UpdateRoughTaskItem(r.Context(), id, itemID, store.UpdateRoughTaskItemParams{
		Title:  req.Title,
		Body:   req.Body,
		Status: statusPtr,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": item})
}

func (s *Server) handleDeleteRoughTaskItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	itemID := strings.TrimSpace(r.PathValue("item_id"))
	if err := s.store.DeleteRoughTaskItem(r.Context(), id, itemID); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleReorderRoughTaskItems(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req ReorderRoughTaskItemsRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, err := s.store.ReorderRoughTaskItems(r.Context(), id, req.ItemIDs)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if items == nil {
		items = []*store.RoughTaskItem{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) validateRoughAgentAndModel(ctx context.Context, host string, hostCfg config.HostConfig, agent, model, effort, sessionID string) (int, error) {
	if err := store.ValidateEffort(agent, effort); err != nil {
		return http.StatusBadRequest, err
	}
	if s.cfg != nil {
		if _, err := adapter.ResolveDriver(s.cfg, hostCfg, agent); err != nil {
			return http.StatusBadRequest, fmt.Errorf("agent %q is not supported on host %q: %v", agent, host, err)
		}
		if model != "" {
			if err := s.validateRoughModelCatalog(ctx, host, agent, model); err != nil {
				return http.StatusBadRequest, err
			}
		}
	}
	if effort != "" {
		if status, err := s.checkEffortLaunch(ctx, store.CreateJobParams{
			Host:      host,
			Agent:     agent,
			Effort:    effort,
			SessionID: sessionID,
		}); err != nil {
			return status, err
		}
	}
	return 0, nil
}

func (s *Server) validateRoughModelCatalog(ctx context.Context, host, agent, model string) error {
	// Check probed catalog in store if present and OK; otherwise check static config catalog if non-empty.
	if rows, err := s.store.ListAgentModels(ctx); err == nil {
		for _, row := range rows {
			if row.Host == host && strings.EqualFold(row.Agent, agent) && row.Status == "ok" && len(row.Models) > 0 {
				for _, m := range row.Models {
					if m.ID == model {
						return nil
					}
				}
				return fmt.Errorf("model %q is not in %s/%s model catalog", model, host, agent)
			}
		}
	}
	if s.cfg != nil {
		if ac, ok := s.cfg.Agents[agent]; ok && len(ac.Models) > 0 {
			for _, m := range ac.Models {
				if m.ID == model {
					return nil
				}
			}
			return fmt.Errorf("model %q is not in configured models for agent %q", model, agent)
		}
	}
	return nil
}

func (s *Server) wakeRoughDriver() {
	if s.roughWake != nil {
		s.roughWake()
	}
}

func readLimitedBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func nonNilInt64Slice(s []int64) []int64 {
	if s == nil {
		return []int64{}
	}
	return s
}

func nonNilStringSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
