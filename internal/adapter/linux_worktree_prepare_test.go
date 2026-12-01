package adapter

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestHostGateLinuxWorktreePreparation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux flock and realpath")
	}
	for _, command := range []string{"git", "flock", "realpath"} {
		if _, err := exec.LookPath(command); err != nil {
			t.Skipf("%s unavailable: %v", command, err)
		}
	}
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := filepath.Join(root, "repo")
	ctx := context.Background()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git("init")
	if err := os.WriteFile(filepath.Join(repo, "tracked"), []byte("tracked"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked")
	git("-c", "user.name=Host Gate Test", "-c", "user.email=host-gate@example.test", "commit", "-m", "initial")

	worker := newLinuxLauncher(NewLocalTransport(LocalTransportOptions{}), nil, 0, 0)
	host := config.HostConfig{OS: "linux", Transport: "local"}
	job := &store.Job{SafePreparation: true, WorktreeSpec: &store.WorktreeSpec{RepoPath: repo}}
	target := filepath.Join(root, "worker path")
	var concurrent sync.WaitGroup
	for range 2 {
		concurrent.Go(func() {
			if err := worker.PrepareWorkdir(ctx, host, job, target); err != nil {
				t.Errorf("concurrent preparation: %v", err)
			}
		})
	}
	concurrent.Wait()
	if _, err := os.Stat(filepath.Join(target, "tracked")); err != nil {
		t.Fatal(err)
	}
	// Simulate an interrupted checkout. Reusing it could start the job with
	// missing files. The worktree and any local modifications stay in place.
	if err := os.Remove(filepath.Join(target, "tracked")); err != nil {
		t.Fatal(err)
	}
	localFile := filepath.Join(target, "local")
	if err := os.WriteFile(localFile, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := worker.PrepareWorkdir(ctx, host, job, target); !errors.Is(err, ErrPreparationRepair) {
		t.Fatalf("partial checkout: %v", err)
	}
	if data, err := os.ReadFile(localFile); err != nil || string(data) != "keep" {
		t.Fatalf("local file was changed: %q %v", data, err)
	}

	job.WorktreeSpec.BaseRef = "nonexistent-ref"
	err := worker.PrepareWorkdir(ctx, host, job, filepath.Join(root, "bad-ref"))
	if err == nil || errors.Is(err, ErrPreparationRepair) || errors.Is(err, ErrPreparationUnconfirmed) {
		t.Fatalf("invalid ref must be a definitive command failure: %v", err)
	}
}
