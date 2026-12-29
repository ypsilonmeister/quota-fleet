package adapter

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func TestRoughCaptureGitWorkdir_DirtyInitialStateAndCommits(t *testing.T) {
	ctx := context.Background()
	wd := t.TempDir()
	runGit(t, wd, "init")
	if err := os.WriteFile(filepath.Join(wd, "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, "remove.txt"), []byte("bye\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, wd, "add", ".")
	runGit(t, wd, "commit", "-m", "initial")

	// Start with a dirty worktree BEFORE the turn!
	if err := os.WriteFile(filepath.Join(wd, "dirty-pre.txt"), []byte("pre-existing dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"local": {Transport: "local", OS: "linux"},
		},
	}
	ad := NewSSHAdapter(cfg, SSHAdapterOptions{Transport: NewLocalTransport(LocalTransportOptions{})})
	job := &store.Job{
		ID:          101,
		Agent:       "codex",
		Host:        "local",
		Workdir:     wd,
		RoughTaskID: "rough-git",
		RoughRunSeq: 1,
	}

	// Capture baseline.
	base, err := ad.CaptureRoughBaseline(ctx, job, 1000)
	if err != nil {
		t.Fatalf("CaptureRoughBaseline: %v", err)
	}
	if !base.IsGit || base.GitPreTree == "" || base.GitBaseHead == "" {
		t.Fatalf("unexpected baseline: %+v", base)
	}

	// Write agent.log in run directory so post-run output capture reads it.
	runDir := filepath.Join(wd, ".fleet", "runs", "101")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "agent.log"), []byte("\x1b[32mFixed tracked file\x1b[0m\n[QF_ITEM_STATUS: done]\n[QF_ITEM_SUMMARY: Updated tracked.txt]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create .qf-chain scratch file that must be excluded from diff.
	if err := os.MkdirAll(filepath.Join(wd, ".qf-chain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, ".qf-chain", "scratch.txt"), []byte("ignore me"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate turn changes: modify tracked, delete file, commit, and add untracked file.
	if err := os.WriteFile(filepath.Join(wd, "tracked.txt"), []byte("v1\nv2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wd, "remove.txt")); err != nil {
		t.Fatal(err)
	}
	runGit(t, wd, "add", "tracked.txt", "remove.txt")
	runGit(t, wd, "commit", "-m", "turn commit")
	if err := os.WriteFile(filepath.Join(wd, "new-untracked.txt"), []byte("fresh file\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	post, err := ad.CaptureRoughPostRun(ctx, job, RoughPostRunOptions{
		IsGit:       base.IsGit,
		GitBaseHead: base.GitBaseHead,
		GitPreTree:  base.GitPreTree,
	})
	if err != nil {
		t.Fatalf("CaptureRoughPostRun: %v", err)
	}
	if !strings.Contains(string(post.OutputRaw), "Fixed tracked file") || strings.Contains(string(post.OutputRaw), "\x1b[") {
		t.Fatalf("unexpected output: %q", string(post.OutputRaw))
	}
	if len(post.GitCommits) != 1 || post.GitCommits[0].Subject != "turn commit" {
		t.Fatalf("unexpected commits: %+v", post.GitCommits)
	}
	// dirty-pre.txt was already present before the turn so it must NOT appear in this run's diff!
	if strings.Contains(string(post.DiffRaw), "dirty-pre.txt") {
		t.Fatalf("pre-existing dirty file leaked into diff:\n%s", string(post.DiffRaw))
	}
	if strings.Contains(string(post.DiffRaw), ".fleet") || strings.Contains(string(post.DiffRaw), ".qf-chain") {
		t.Fatalf("control files leaked into diff:\n%s", string(post.DiffRaw))
	}
	found := map[string]string{}
	for _, f := range post.Files {
		found[f.Path] = f.ChangeType
	}
	if found["tracked.txt"] != "modified" || found["remove.txt"] != "deleted" || found["new-untracked.txt"] != "added" {
		t.Fatalf("unexpected changed files: %+v", found)
	}
	if _, leaked := found["dirty-pre.txt"]; leaked {
		t.Fatalf("dirty-pre.txt should not be in files: %+v", found)
	}
}

func TestRoughCaptureNonGitWorkdir_TextBinarySymlinkAndExclusions(t *testing.T) {
	ctx := context.Background()
	wd := t.TempDir()
	if err := os.WriteFile(filepath.Join(wd, "existing.scad"), []byte("cube(10);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, "old.txt"), []byte("remove me"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"local": {Transport: "local", OS: "linux"},
		},
	}
	ad := NewSSHAdapter(cfg, SSHAdapterOptions{Transport: NewLocalTransport(LocalTransportOptions{})})
	job := &store.Job{
		ID:          202,
		Agent:       "claude",
		Host:        "local",
		Workdir:     wd,
		RoughTaskID: "rough-nongit",
		RoughRunSeq: 1,
	}

	base, err := ad.CaptureRoughBaseline(ctx, job, 1000)
	if err != nil {
		t.Fatalf("CaptureRoughBaseline: %v", err)
	}
	if base.IsGit || len(base.PreManifest) != 2 {
		t.Fatalf("unexpected non-git baseline: %+v", base)
	}

	// Simulate turn outputs.
	if err := os.WriteFile(filepath.Join(wd, "existing.scad"), []byte("cube(20);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, "part.stl"), []byte{0x00, 0x01, 0x02, 0xff}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wd, "old.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(wd, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wd, ".fleet", "runs", "202"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, ".fleet", "runs", "202", "agent.log"),
		[]byte(`{"type":"result","session_id":"11111111-1111-1111-1111-111111111111","result":"Done creating part.stl\n[QF_ITEM_STATUS: done]"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	post, err := ad.CaptureRoughPostRun(ctx, job, RoughPostRunOptions{
		IsGit:            false,
		PreManifest:      base.PreManifest,
		MaxFileBytes:     1024,
		MaxRunFilesBytes: 4096,
	})
	if err != nil {
		t.Fatalf("CaptureRoughPostRun: %v", err)
	}
	if post.IsGit {
		t.Fatal("expected IsGit=false")
	}
	if !strings.Contains(string(post.OutputRaw), "Done creating part.stl") {
		t.Fatalf("unexpected claude stream output: %q", string(post.OutputRaw))
	}
	byPath := map[string]RoughCapturedFile{}
	for _, f := range post.Files {
		byPath[f.Path] = f
	}
	if _, hasLink := byPath["link.txt"]; hasLink {
		t.Fatal("symlink must be excluded from non-git manifest")
	}
	if scad, ok := byPath["existing.scad"]; !ok || scad.ChangeType != "modified" || string(scad.Data) != "cube(20);\n" || scad.IsBinary {
		t.Fatalf("unexpected existing.scad: %+v", scad)
	}
	if stl, ok := byPath["part.stl"]; !ok || stl.ChangeType != "added" || !stl.IsBinary || !stl.ContentStored || len(stl.Data) != 4 {
		t.Fatalf("unexpected part.stl: %+v", stl)
	}
	if old, ok := byPath["old.txt"]; !ok || old.ChangeType != "deleted" {
		t.Fatalf("unexpected old.txt: %+v", old)
	}
}

func TestDriverResumeWithModelForRoughTasks(t *testing.T) {
	sid := "11111111-1111-1111-1111-111111111111"
	for _, tc := range []struct {
		agent  string
		model  string
		effort string
	}{
		{"claude", "claude-opus-5-5", "high"},
		{"codex", "gpt-6.2-astra", "medium"},
		{"agy", "gemini-4-neon-xhigh", ""},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			drv, err := ResolveDriver(nil, config.HostConfig{OS: "linux"}, tc.agent)
			if err != nil {
				t.Fatal(err)
			}
			// Rough task job with ResumeWithModel=true emits --model on resume.
			roughJob := &store.Job{
				Agent:           tc.agent,
				Model:           tc.model,
				Effort:          tc.effort,
				SessionID:       sid,
				SessionSource:   store.SessionSourceCaptured,
				RoughTaskID:     "rough-1",
				ResumeWithModel: true,
			}
			cmd, err := drv.BuildLaunchCommand(roughJob, "/work", "/work/prompt.txt", "/work/agent.log", false)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(cmd, "--model '"+tc.model+"'") {
				t.Fatalf("expected --model on resume for %s, got: %s", tc.agent, cmd)
			}

			// Normal job without ResumeWithModel preserves existing behavior (claude & agy omit --model on resume).
			normalJob := *roughJob
			normalJob.RoughTaskID = ""
			normalJob.ResumeWithModel = false
			normalCmd, err := drv.BuildLaunchCommand(&normalJob, "/work", "/work/prompt.txt", "/work/agent.log", false)
			if err != nil {
				t.Fatal(err)
			}
			if tc.agent != "codex" && strings.Contains(normalCmd, "--model") {
				t.Fatalf("expected normal %s resume to omit --model, got: %s", tc.agent, normalCmd)
			}
		})
	}
}

func TestExtractRoughAgentOutput_TruncatedClaudeTailDiscardsPartialLeadingLine(t *testing.T) {
	raw := `artial_broken_json_from_middle_of_line"}` + "\n" +
		`{"type":"result","session_id":"11111111-1111-1111-1111-111111111111","result":"Clean final answer"}` + "\n"
	out := extractRoughAgentOutput("claude", raw, true)
	if out != "Clean final answer" {
		t.Fatalf("extractRoughAgentOutput = %q, want %q", out, "Clean final answer")
	}
}

func TestRoughCaptureGitWorkdir_UnbornRepo(t *testing.T) {
	ctx := context.Background()
	wd := t.TempDir()
	runGit(t, wd, "init")

	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"local": {Transport: "local", OS: "linux"},
		},
	}
	ad := NewSSHAdapter(cfg, SSHAdapterOptions{Transport: NewLocalTransport(LocalTransportOptions{})})
	job := &store.Job{
		ID:          303,
		Agent:       "codex",
		Host:        "local",
		Workdir:     wd,
		RoughTaskID: "rough-unborn",
		RoughRunSeq: 1,
	}

	base, err := ad.CaptureRoughBaseline(ctx, job, 1000)
	if err != nil {
		t.Fatalf("CaptureRoughBaseline: %v", err)
	}
	if !base.IsGit || base.GitPreTree == "" || base.DiffMode != "tree_diff" || base.CaptureError != "" {
		t.Fatalf("unexpected unborn baseline: %+v", base)
	}

	runDir := filepath.Join(wd, ".fleet", "runs", "303")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "agent.log"), []byte("Created hello.txt\n[QF_ITEM_STATUS: done]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, "hello.txt"), []byte("hello unborn\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	post, err := ad.CaptureRoughPostRun(ctx, job, RoughPostRunOptions{
		IsGit:       base.IsGit,
		GitBaseHead: base.GitBaseHead,
		GitPreTree:  base.GitPreTree,
	})
	if err != nil {
		t.Fatalf("CaptureRoughPostRun: %v", err)
	}
	if post.DiffMode != "tree_diff" || post.CaptureError != "" {
		t.Fatalf("unexpected post capture mode/err: %+v", post)
	}
	if !strings.Contains(string(post.DiffRaw), "+hello unborn") {
		t.Fatalf("expected diff for hello.txt, got:\n%s", string(post.DiffRaw))
	}
	if len(post.Files) != 1 || post.Files[0].Path != "hello.txt" || post.Files[0].ChangeType != "added" {
		t.Fatalf("unexpected changed files: %+v", post.Files)
	}
}
