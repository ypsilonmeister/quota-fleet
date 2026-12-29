package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestRoughCLISmoke(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{"linux1": {OS: "linux"}},
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "fleet.db"), store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := api.NewServer(st, api.Options{
		Config:       cfg,
		RoughResults: rough.NewResultsStore(filepath.Join(dir, "rough-results")),
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	execCLI := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := run(args, &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	code, out, errOut := execCLI("rough", "create", "--url", ts.URL, "--title", "CLI Task", "--host", "linux1", "--workdir", "/work/cli")
	if code != 0 {
		t.Fatalf("rough create failed (%d): %s", code, errOut)
	}
	var cr struct{ Task store.RoughTask `json:"task"` }
	if err := json.Unmarshal([]byte(out), &cr); err != nil || cr.Task.ID == "" {
		t.Fatalf("parse create output: %v (%s)", err, out)
	}

	for _, cmd := range [][]string{
		{"rough", "list", "--url", ts.URL},
		{"rough", "show", "--url", ts.URL, cr.Task.ID},
		{"rough", "item", "add", "--url", ts.URL, "--title", "Todo 1", cr.Task.ID},
		{"rough", "start", "--url", ts.URL, cr.Task.ID},
		{"rough", "pause", "--url", ts.URL, cr.Task.ID},
		{"rough", "prompt", "--url", ts.URL, "--prompt", "Check output", cr.Task.ID},
		{"rough", "runs", "--url", ts.URL, cr.Task.ID},
		{"rough", "delete", "--url", ts.URL, "--force", cr.Task.ID},
	} {
		code, _, errOut := execCLI(cmd...)
		if code != 0 {
			t.Fatalf("command %v failed (%d): %s", cmd, code, errOut)
		}
	}
}
