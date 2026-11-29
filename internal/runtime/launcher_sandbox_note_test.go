package runtime

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Issue #34: when the adapter withholds a configured sandbox_flag, the launcher logs why
// instead of the run silently losing permissions; a normal launch logs no warning.
func TestLauncherLogsSandboxNote(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t, "launcher-sandbox-note")
	mock := adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{StayRunning: true}})
	noted, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "note-1", Title: "noted", Agent: "claude", Host: "h"})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	plain, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "note-2", Title: "plain", Agent: "claude", Host: "h"})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	const note = "sandbox_flag not attached: workdir is not under the host's workdir_root and the job has no worktree_spec.repo_path"
	mock.SetJobBehavior(noted.ID, adapter.MockBehavior{StayRunning: true, LaunchMeta: map[string]string{adapter.LaunchMetaSandboxNote: note}})

	var buf bytes.Buffer
	l := NewLauncher(LauncherOptions{Store: st, Adapter: mock, NotifyCh: make(chan struct{}, 1), MaxClaimed: 2, Logger: log.New(&buf, "", 0)})
	if n := l.DrainOnce(ctx); n != 2 {
		t.Fatalf("launched = %d, want 2", n)
	}
	out := buf.String()
	if !strings.Contains(out, fmt.Sprintf("WARNING: launcher job #%d", noted.ID)+" (agent=claude host=h): "+note) {
		t.Fatalf("log does not explain the withheld sandbox_flag:\n%s", out)
	}
	if strings.Contains(out, fmt.Sprintf("WARNING: launcher job #%d ", plain.ID)) {
		t.Fatalf("unexpected warning for job #%d:\n%s", plain.ID, out)
	}
}
