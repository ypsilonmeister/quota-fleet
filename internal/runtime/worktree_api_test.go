package runtime

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestManagedWorktreeAPI(t *testing.T) {
	e := newWorktreeEnv(t)
	srv := api.NewServer(e.st, api.Options{Config: e.cfg, Worktrees: e.janitor, GateMode: config.GateModeOff, Logger: discardLogger()})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	call := func(method, path, body string, want int) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: HTTP %d %s", method, path, resp.StatusCode, raw)
		}
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)
		return out
	}
	spec, _ := json.Marshal(map[string]any{"repo_path": e.repo, "branch": "api", "managed": true})
	body := `{"request_id":"j1","title":"t","host":"w","agent":"codex","worktree_spec":` + string(spec) + `}`
	job := call("POST", "/jobs", body, 201)["job"].(map[string]any)
	wt := job["worktree"].(map[string]any)
	id := wt["id"].(string)
	if wt["state"] != "reserved" || wt["branch"] != "api" || wt["path"] != job["workdir"] {
		t.Fatalf("job worktree: %+v", wt)
	}
	clash := call("POST", "/jobs", strings.Replace(body, "j1", "j2", 1), 409)
	if msg, _ := clash["error"].(string); !strings.Contains(msg, "worktree_branch_in_use") || !strings.Contains(msg, id) {
		t.Fatalf("clash: %+v", clash)
	}
	chainBody := `{"request_id":"c1","title":"c","workspace":{"host":"w","worktree_spec":{"repo_path":` + strings.Split(strings.SplitN(string(spec), `"repo_path":`, 2)[1], "}")[0] + `}},"steps":{
		"implement":{"title":"i","agent":"codex","instructions":"x"},
		"review":{"title":"r","agent":"codex","instructions":"{{verdict.path}} {{verdict.nonce}}"},
		"fix":{"title":"f","agent":"codex","instructions":"f"},
		"publish":{"title":"p","agent":"codex","instructions":"p"}}}`
	chainBody = strings.Replace(chainBody, `"branch":"api",`, "", 1)
	chainBody = strings.Replace(chainBody, `"managed":true,`, "", 1)
	chainBody = strings.Replace(chainBody, `"worktree_spec":{`, `"worktree_spec":{"managed":true,`, 1)
	run := call("POST", "/chains", chainBody, 201)["run"].(map[string]any)
	chainWT := run["worktree"].(map[string]any)
	if chainWT["id"] == id || chainWT["state"] != "reserved" || chainWT["branch"] != "qf/"+chainWT["id"].(string) {
		t.Fatalf("chain worktree: %+v", chainWT)
	}
	if again := call("POST", "/chains", chainBody, 200)["run"].(map[string]any); again["id"] != run["id"] {
		t.Fatalf("resend: %+v", again)
	}
	if list := call("GET", "/worktrees", "", 200)["worktrees"].([]any); len(list) != 2 {
		t.Fatalf("list: %v", list)
	}
	if got := call("POST", "/jobs/1/claim", "", 200); got["reason"] != "managed_worktree" {
		t.Fatalf("claim: %+v", got)
	}
	check := call("POST", "/worktrees/"+id+"/cleanup", `{"apply":false}`, 200)["check"].(map[string]any)
	if check["reason"] != "referenced" {
		t.Fatalf("check: %+v", check)
	}
	call("POST", "/worktrees/"+id+"/cleanup", `{"apply":true}`, 400)
	call("POST", "/worktrees/"+id+"/forget", "", 409)
	call("POST", "/jobs/1/cancel", `{}`, 200)
	done := call("POST", "/worktrees/"+id+"/cleanup", `{"apply":true,"generation":1}`, 200)
	if done["worktree"].(map[string]any)["state"] != "removed" {
		t.Fatalf("never prepared: %+v", done)
	}
	call("GET", "/worktrees/nope", "", 404)
}
