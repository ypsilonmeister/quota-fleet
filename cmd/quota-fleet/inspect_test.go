package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestInspectCLIRequiresReview(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inspect is Linux only")
	}
	dir := t.TempDir()
	cfg := filepath.Join(dir, "fleet.yaml")
	if err := os.WriteFile(cfg, []byte("instance_id: cli-inspect\nstate_dir: "+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "fleet.db"), store.Options{InstanceID: "cli-inspect"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InitInstanceID(ctx, "cli-inspect"); err != nil {
		t.Fatal(err)
	}
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "r", Title: "t", Instructions: "do it"})
	st.Close()
	if err != nil || job == nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "bundle")
	cli := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := run(append([]string{"inspect", "1", "--config", cfg}, args...), &stdout, &stderr)
		return code, stdout.String() + stderr.String()
	}
	code, text := cli("--include", "prompt")
	digest := regexp.MustCompile(`plan_digest: ([0-9a-f]{64})`).FindStringSubmatch(text)
	if code != 0 || digest == nil {
		t.Fatal(code, text)
	}
	for _, confirm := range [][]string{nil, {"--confirm", strings.Repeat("0", 64)}} {
		if code, text := cli(append([]string{"--include", "prompt", "--bundle", "--output", out}, confirm...)...); code != 1 {
			t.Fatal(code, text)
		}
		if _, err := os.Lstat(out); err == nil {
			t.Fatal("written without a matching --confirm")
		}
	}
	if code, text := cli("--include", "prompt", "--bundle", "--output", out, "--confirm", digest[1]); code != 0 {
		t.Fatal(code, text)
	}
	if code, text := cli("--include", "prompt", "--show", "jobs/1/text/instructions.txt"); code != 0 || !strings.Contains(text, "do it") {
		t.Fatal(code, text)
	}
}
