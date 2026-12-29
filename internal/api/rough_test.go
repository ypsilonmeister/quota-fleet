package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func newRoughTestServer(t *testing.T, optsFunc func(*Options)) (*Server, *store.Store, *rough.ResultsStore) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"linux1": {OS: "linux", DenyPaths: []string{"/etc"}},
			"win1":   {OS: "windows"},
		},
		Agents: map[string]config.AgentConfig{
			"claude": {Models: []config.ModelConfig{{ID: "claude-sonnet-5-5"}, {ID: "claude-opus-5-5"}}},
			"codex":  {Models: []config.ModelConfig{{ID: "gpt-6.2-sol"}, {ID: "gpt-6.2-astra"}}},
		},
		Pools: map[string]config.PoolConfig{
			"claude": {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
			"codex":  {AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
		},
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "fleet.db"), store.Options{Config: cfg})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	rs := rough.NewResultsStore(filepath.Join(dir, "rough-results"))
	opts := Options{
		Config:       cfg,
		Pools:        cfg.Pools,
		RoughResults: rs,
	}
	if optsFunc != nil {
		optsFunc(&opts)
	}
	srv := NewServer(st, opts)
	return srv, st, rs
}

func doJSONReq(t *testing.T, srv *Server, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestRoughTasksAPI_FullLifecycleAndResultViewing(t *testing.T) {
	woke := 0
	srv, st, rs := newRoughTestServer(t, func(o *Options) {
		o.RoughWake = func() { woke++ }
	})

	// Windows host rejected with 400.
	rec := doJSONReq(t, srv, http.MethodPost, "/rough-tasks", "", map[string]any{
		"title":   "Win Task",
		"host":    "win1",
		"workdir": "/work/win",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("windows host status = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// Deny path rejected with 400.
	rec = doJSONReq(t, srv, http.MethodPost, "/rough-tasks", "", map[string]any{
		"title":   "Denied",
		"host":    "linux1",
		"workdir": "/etc/secret",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("deny path status = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// Create valid rough task (AC 1).
	rec = doJSONReq(t, srv, http.MethodPost, "/rough-tasks", "", map[string]any{
		"title":   "CAD Bracket",
		"host":    "linux1",
		"workdir": "/work/cad",
		"model":   "claude-sonnet-5-5",
		"items": []map[string]any{
			{"title": "Step 1", "body": "Draft base"},
			{"title": "Step 2", "body": "Export STL"},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Task  store.RoughTask       `json:"task"`
		Items []store.RoughTaskItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatal(err)
	}
	taskID := createResp.Task.ID
	if createResp.Task.Agent != "claude" || createResp.Task.Pool != "claude" || len(createResp.Items) != 2 {
		t.Fatalf("unexpected createResp: %+v", createResp)
	}

	// Duplicate folder returns 409 Conflict.
	rec = doJSONReq(t, srv, http.MethodPost, "/rough-tasks", "", map[string]any{
		"title":   "Dup",
		"host":    "linux1",
		"workdir": "/work/cad/",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate workdir status = %d, want 409", rec.Code)
	}

	// Add, reorder, delete items (AC 1).
	rec = doJSONReq(t, srv, http.MethodPost, "/rough-tasks/"+taskID+"/items", "", map[string]any{
		"title": "Step 3",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("add item status = %d: %s", rec.Code, rec.Body.String())
	}
	var addResp struct{ Item store.RoughTaskItem `json:"item"` }
	_ = json.Unmarshal(rec.Body.Bytes(), &addResp)

	rec = doJSONReq(t, srv, http.MethodPost, "/rough-tasks/"+taskID+"/items/reorder", "", map[string]any{
		"item_ids": []string{addResp.Item.ID, createResp.Items[1].ID, createResp.Items[0].ID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("reorder status = %d: %s", rec.Code, rec.Body.String())
	}

	// Settings: same-provider model + effort switch (keeps session), then cross-provider with new_session.
	rec = doJSONReq(t, srv, http.MethodPatch, "/rough-tasks/"+taskID+"/settings", "", map[string]any{
		"model":  "claude-opus-5-5",
		"effort": "high",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("same-provider settings status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = doJSONReq(t, srv, http.MethodPatch, "/rough-tasks/"+taskID+"/settings", "", map[string]any{
		"agent":        "codex",
		"new_session":  true,
		"handoff_note": "Continue mesh optimization",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("cross-provider settings without model status = %d: %s", rec.Code, rec.Body.String())
	}
	var switchResp struct{ Task store.RoughTask `json:"task"` }
	_ = json.Unmarshal(rec.Body.Bytes(), &switchResp)
	if switchResp.Task.Agent != "codex" || switchResp.Task.Model != "" || switchResp.Task.Pool != "codex" {
		t.Fatalf("expected cleared model and resolved codex pool, got %+v", switchResp.Task)
	}
	rec = doJSONReq(t, srv, http.MethodPatch, "/rough-tasks/"+taskID+"/settings", "", map[string]any{
		"model":  "gpt-6.2-sol",
		"effort": "medium",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("follow-up model/effort settings status = %d: %s", rec.Code, rec.Body.String())
	}

	// Start wakes RoughDriver; settings rejected with 409 while running.
	rec = doJSONReq(t, srv, http.MethodPost, "/rough-tasks/"+taskID+"/start", "", nil)
	if rec.Code != http.StatusOK || woke == 0 {
		t.Fatalf("start status = %d, woke = %d", rec.Code, woke)
	}
	rec = doJSONReq(t, srv, http.MethodPatch, "/rough-tasks/"+taskID+"/settings", "", map[string]any{"effort": "low"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("settings while running status = %d, want 409", rec.Code)
	}

	// Pause, then seed a captured non-git run to test AC 6 viewing endpoints (JSON + ?raw=1 + ?path=).
	rec = doJSONReq(t, srv, http.MethodPost, "/rough-tasks/"+taskID+"/pause", "", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("pause status = %d", rec.Code)
	}
	ctx := context.Background()
	curTask, _ := st.GetRoughTask(ctx, taskID)
	_, _ = st.StartRoughTask(ctx, taskID)
	curTask, _ = st.GetRoughTask(ctx, taskID)
	relDir := rough.RunRelDir(taskID, 1)
	disp, err := st.DispatchRoughTurn(ctx, store.DispatchRoughTurnParams{
		TaskID:           taskID,
		ExpectedRevision: curTask.Revision,
		ItemID:           addResp.Item.ID,
		ItemKind:         store.RoughItemTodo,
		PromptText:       "Step 3",
		Agent:            "codex",
		Model:            "gpt-6.2-sol",
		Pool:             "codex",
		ArtifactsRelDir:  relDir,
		JobParams:        store.CreateJobParams{Title: "turn 1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = rs.WriteOutput(relDir, []byte("Generated model.scad and part.stl"), 1024)
	scadBlob, _ := rs.WriteFileBlob(relDir, 0, "aaaa111122223333", []byte("cube(42);\n"))
	stlBlob, _ := rs.WriteFileBlob(relDir, 1, "bbbb111122223333", []byte{0x00, 0x01, 0x02})
	if err := st.RecordRoughRunCapture(ctx, store.RecordRoughRunCaptureParams{
		RunID:       disp.Run.ID,
		IsGit:       false,
		OutputBytes: 33,
		Files: []store.RoughTaskRunFile{
			{Path: "dir/my model.scad", ChangeType: "added", SizeBytes: 10, ContentStored: true, StoredBytes: 10, BlobName: scadBlob},
			{Path: "part.stl", ChangeType: "added", SizeBytes: 3, IsBinary: true, ContentStored: true, StoredBytes: 3, BlobName: stlBlob},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// GET /rough-tasks/{id}/runs/1?include_file_contents=true
	rec = doJSONReq(t, srv, http.MethodGet, "/rough-tasks/"+taskID+"/runs/1?include_file_contents=true", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get run status = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Generated model.scad") || !strings.Contains(rec.Body.String(), "cube(42);") {
		t.Fatalf("run detail missing expected output/file content: %s", rec.Body.String())
	}

	// GET /rough-tasks/{id}/runs/1/files?path=dir/my+model.scad (query fallback for spaces)
	rec = doJSONReq(t, srv, http.MethodGet, "/rough-tasks/"+taskID+"/runs/1/files?path=dir/my%20model.scad", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cube(42);") {
		t.Fatalf("get file JSON status = %d: %s", rec.Code, rec.Body.String())
	}

	// GET /rough-tasks/{id}/runs/1/files/part.stl?raw=1 -> attachment + nosniff
	rec = doJSONReq(t, srv, http.MethodGet, "/rough-tasks/"+taskID+"/runs/1/files/part.stl?raw=1", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get raw file status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(rec.Header().Get("Content-Disposition"), `attachment; filename="part.stl"`) {
		t.Fatalf("unexpected raw headers: %+v", rec.Header())
	}
	if !bytes.Equal(rec.Body.Bytes(), []byte{0x00, 0x01, 0x02}) {
		t.Fatalf("unexpected raw bytes: %x", rec.Body.Bytes())
	}

	// Reserved rough: prefix rejected in POST /jobs.
	rec = doJSONReq(t, srv, http.MethodPost, "/jobs", "", map[string]any{
		"request_id": "rough:evil:1",
		"title":      "Forbidden",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /jobs with rough: prefix status = %d, want 400", rec.Code)
	}
}

func TestRoughTasksAPI_ScopesEnforced(t *testing.T) {
	srv, _, _ := newRoughTestServer(t, func(o *Options) {
		o.RequireAuth = true
		o.Tokens = []config.APITokenConfig{
			{Name: "reader", Token: "tok-read", Scopes: []string{config.ScopeRead}},
			{Name: "reg", Token: "tok-reg", Scopes: []string{config.ScopeRegister, config.ScopeRead}},
		}
	})

	// Reader cannot POST /rough-tasks (needs register).
	rec := doJSONReq(t, srv, http.MethodPost, "/rough-tasks", "tok-read", map[string]any{
		"title": "X", "host": "linux1", "workdir": "/work/s1",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("reader POST /rough-tasks = %d, want 403", rec.Code)
	}

	// Register token can create, but cannot start (needs operate).
	rec = doJSONReq(t, srv, http.MethodPost, "/rough-tasks", "tok-reg", map[string]any{
		"title": "X", "host": "linux1", "workdir": "/work/s1",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("reg POST /rough-tasks = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	var cr struct{ Task store.RoughTask `json:"task"` }
	_ = json.Unmarshal(rec.Body.Bytes(), &cr)

	rec = doJSONReq(t, srv, http.MethodPost, "/rough-tasks/"+cr.Task.ID+"/start", "tok-reg", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("reg POST start = %d, want 403", rec.Code)
	}
}
