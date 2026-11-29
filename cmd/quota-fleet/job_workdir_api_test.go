package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Review r2: the default CLI path sends --request-id as given to POST /jobs. In enforce
// mode the server matches the trimmed id, so a padded resend of a legacy job with a ~
// workdir returns that job; a new id with the same workdir is rejected.
func TestCLIJobCreateViaAPIResendPaddedLegacy(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "fleet.db"), store.Options{InstanceID: "cli-wd-api"})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	legacy, _, err := st.CreateJob(context.Background(), store.CreateJobParams{
		RequestID: "cli-http-legacy", Title: "legacy", Workdir: "~/agent-work/example",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	srv := api.NewServer(st, api.Options{
		InstanceID: "cli-wd-api",
		GateMode:   config.GateModeEnforce,
		Logger:     log.New(io.Discard, "", 0),
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	cfg := filepath.Join(dir, "fleet.yaml")
	if err := os.WriteFile(cfg, []byte("instance_id: cli-wd-api\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		reqID string
		ok    bool
	}{{" cli-http-legacy ", true}, {"cli-http-legacy-new", false}} {
		var out, errBuf bytes.Buffer
		code := run([]string{
			"job", "create", "--config", cfg, "--url", ts.URL,
			"--title", "legacy", "--workdir", "~/agent-work/example", "--request-id", c.reqID,
		}, &out, &errBuf)
		if (code == 0) != c.ok {
			t.Fatalf("request_id %q: exit=%d, want ok=%v (stdout=%q stderr=%q)", c.reqID, code, c.ok, out.String(), errBuf.String())
		}
		if c.ok && !strings.Contains(out.String(), "existing job #"+strconv.FormatInt(legacy.ID, 10)) {
			t.Fatalf("resend output %q does not name existing job %d", out.String(), legacy.ID)
		}
		if !c.ok && !strings.Contains(errBuf.String(), "absolute path") {
			t.Fatalf("new id stderr %q lacks the workdir error", errBuf.String())
		}
	}
	page, err := st.ListJobs(context.Background(), store.ListJobsFilter{Status: store.StatusQueued, Limit: 100})
	if err != nil || len(page.Jobs) != 1 {
		t.Fatalf("jobs after resends: err=%v n=%d, want 1", err, len(page.Jobs))
	}
	if held, err := st.ListHeldJobs(context.Background(), "all", 100); err != nil || len(held) != 0 {
		t.Fatalf("held after resends: err=%v n=%d, want 0", err, len(held))
	}
}
