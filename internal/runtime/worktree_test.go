package runtime

// Managed worktrees (docs/28, Issue #118) against real git on a local transport.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// stubLaunch prepares worktrees for real and never starts an agent.
type stubLaunch struct{ *adapter.SSHAdapter }

func (s stubLaunch) PlanLaunch(context.Context, *store.Job) (adapter.LaunchPlan, error) {
	return adapter.LaunchPlan{}, nil
}
func (s stubLaunch) Launch(context.Context, *store.Job, *adapter.LaunchPlan) (adapter.LaunchInfo, error) {
	return adapter.LaunchInfo{PID: 1}, nil
}

type wtEnv struct {
	t        *testing.T
	ctx      context.Context
	cfg      *config.Config
	st       *store.Store
	ad       *adapter.SSHAdapter
	launcher *Launcher
	janitor  *WorktreeJanitor
	notifier *checkedNotifier
	dir      string
	repo     string
	root     string
	seq      int
}

func (e *wtEnv) git(dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *wtEnv) write(path, content string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func newWorktreeEnv(t *testing.T) *wtEnv {
	t.Helper()
	if goruntime.GOOS != "linux" {
		t.Skip("requires a Linux worker")
	}
	for _, c := range []string{"git", "flock", "realpath"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("%s unavailable: %v", c, err)
		}
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	e := &wtEnv{t: t, ctx: context.Background(), dir: dir, notifier: &checkedNotifier{},
		// Spaces and quotes must survive the shell.
		repo: filepath.Join(dir, "my repo's"), root: filepath.Join(dir, "work root")}
	origin := filepath.Join(dir, "origin.git")
	e.git(dir, "init", "-q", "--bare", "-b", "main", origin)
	e.git(dir, "clone", "-q", origin, e.repo)
	e.write(filepath.Join(e.repo, "tracked"), "tracked\n")
	e.write(filepath.Join(e.repo, ".gitignore"), "*.log\nnode_modules/\n")
	e.git(e.repo, "add", ".")
	e.git(e.repo, "commit", "-q", "-m", "initial")
	e.git(e.repo, "push", "-q", "origin", "HEAD:main")
	e.cfg = &config.Config{
		Hosts: map[string]config.HostConfig{"w": {OS: "linux", Transport: "local", WorkdirRoot: e.root}},
	}
	st, err := store.Open(e.ctx, filepath.Join(dir, "fleet.db"), store.Options{InstanceID: "wt", Config: e.cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.st = st
	e.ad = adapter.NewSSHAdapter(e.cfg, adapter.SSHAdapterOptions{})
	e.launcher = NewLauncher(LauncherOptions{Config: e.cfg, Store: st, Adapter: stubLaunch{e.ad}, MaxClaimed: 100, Logger: discardLogger()})
	e.janitor = NewWorktreeJanitor(st, e.ad, e.cfg, e.notifier, discardLogger())
	return e
}

func (e *wtEnv) create(branch string) *store.Job {
	e.t.Helper()
	e.seq++
	job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{
		RequestID: "wt-" + string(rune('a'+e.seq)), Title: "t", Host: "w", Agent: "codex",
		WorktreeSpec: &store.WorktreeSpec{RepoPath: e.repo, BaseRef: "origin/main", Branch: branch, Managed: true},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return job
}

func (e *wtEnv) job(id int64) *store.Job {
	e.t.Helper()
	j, err := e.st.GetJob(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func (e *wtEnv) alloc(id string) *store.WorktreeAllocation {
	e.t.Helper()
	a, err := e.st.GetWorktree(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

// start launches the queued job; finish completes it.
func (e *wtEnv) start(id int64) *store.Job {
	e.t.Helper()
	e.launcher.DrainOnce(e.ctx)
	j := e.job(id)
	if j.Status != store.StatusClaimed {
		e.t.Fatalf("job %d was not launched: %s %s", id, j.Status, j.LastError)
	}
	return j
}

func (e *wtEnv) finish(j *store.Job) {
	e.t.Helper()
	if _, err := e.st.Complete(e.ctx, j.ID, j.ClaimedBy, "ok"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *wtEnv) finished() (*store.Job, *store.WorktreeAllocation) {
	e.t.Helper()
	j := e.create("")
	e.finish(e.start(j.ID))
	j = e.job(j.ID)
	return j, e.alloc(j.WorktreeAllocationID)
}

func (e *wtEnv) check(id string) store.WorktreeCheck {
	e.t.Helper()
	c, err := e.janitor.Cleanup(e.ctx, id, false, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *wtEnv) apply(id string) store.WorktreeCheck {
	e.t.Helper()
	c, err := e.janitor.Cleanup(e.ctx, id, true, e.alloc(id).Generation)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestManagedWorktreeLifecycle(t *testing.T) {
	e := newWorktreeEnv(t)
	first, second := e.create(""), e.create("")
	if first.Workdir == second.Workdir || !strings.HasPrefix(first.Workdir, filepath.Join(e.root, "qf-worktrees")+"/") {
		t.Fatalf("paths: %q %q", first.Workdir, second.Workdir)
	}
	a, b := e.start(first.ID), e.job(second.ID)
	if b.Status != store.StatusClaimed {
		t.Fatalf("second job: %s", b.Status)
	}
	al := e.alloc(a.WorktreeAllocationID)
	if al.State != store.WorktreePresent || al.BaseSHA == "" || al.PrepareStartedAt == nil {
		t.Fatalf("allocation: %+v", al)
	}
	// A new branch from a remote base must not track it.
	if out, err := exec.Command("git", "-C", a.Workdir, "rev-parse", "--abbrev-ref", "@{upstream}").CombinedOutput(); err == nil {
		t.Fatalf("upstream was set: %s", out)
	}
	e.write(filepath.Join(a.Workdir, "tracked"), "changed\n")
	e.git(a.Workdir, "commit", "-qam", "change")
	if got := e.git(b.Workdir, "status", "--porcelain"); got != "" {
		t.Fatalf("other worktree changed: %q", got)
	}
	e.git(a.Workdir, "push", "-q", "origin", "HEAD:refs/heads/feature")
	logRel := filepath.Join(".fleet", "runs", "1", "agent.log")
	e.write(filepath.Join(a.Workdir, logRel), "hello\n")
	e.finish(a)
	e.finish(b)

	// The retention period only applies to the automatic sweep.
	e.cfg.Worktrees.Cleanup = config.WorktreeCleanupEnforce
	e.janitor.Sweep(e.ctx)
	if got := e.alloc(al.ID); got.State != store.WorktreePresent {
		t.Fatalf("removed before the retention: %+v", got)
	}
	if c := e.check(al.ID); c.Result != store.WorktreeCleanupRemovable {
		t.Fatalf("check: %+v", c)
	}
	e.cfg.Worktrees.KeepCompleted = "0s"
	e.cfg.Worktrees.Cleanup = config.WorktreeCleanupReportOnly
	e.janitor.Sweep(e.ctx)
	if !exists(a.Workdir) || !exists(b.Workdir) {
		t.Fatal("report-only removed a worktree")
	}
	e.cfg.Worktrees.Cleanup = config.WorktreeCleanupEnforce
	e.janitor.Sweep(e.ctx)
	got := e.alloc(al.ID)
	if got.State != store.WorktreeRemoved || exists(a.Workdir) || exists(b.Workdir) {
		t.Fatalf("not removed: %+v", got)
	}
	if out := e.git(e.repo, "worktree", "list", "--porcelain"); strings.Contains(out, al.ID) {
		t.Fatalf("registration left: %s", out)
	}
	e.git(e.repo, "rev-parse", "--verify", al.Branch) // the branch stays
	if !exists(filepath.Join(al.ArchiveDir(), logRel)) || !exists(filepath.Join(al.ArchiveDir(), "HEAD.reflog")) {
		t.Fatal("artifacts were not archived")
	}
	if _, err := e.st.Requeue(e.ctx, first.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("requeue of a done job: %v", err)
	}
	// The branch is free again.
	e.create(al.Branch)
}

func TestManagedWorktreeLogAfterCleanup(t *testing.T) {
	e := newWorktreeEnv(t)
	j := e.create("")
	run := e.start(j.ID)
	e.write(filepath.Join(run.Workdir, ".fleet", "runs", itoa(j.ID), "agent.log"), "from the archive\n")
	e.finish(run)
	if c := e.apply(run.WorktreeAllocationID); c.Result != store.WorktreeCleanupRemoved {
		t.Fatalf("apply: %+v", c)
	}
	chunk, err := e.ad.ReadJobLog(e.ctx, e.job(j.ID), adapter.LogStreamStdout, 1024)
	if err != nil || !chunk.Available || !strings.Contains(chunk.Content, "from the archive") {
		t.Fatalf("log: %+v %v", chunk, err)
	}
}

func itoa(v int64) string { b, _ := json.Marshal(v); return string(b) }

func TestManagedWorktreeCleanupRefusals(t *testing.T) {
	e := newWorktreeEnv(t)
	_, al := e.finished()
	wt := al.Path
	admin := e.git(wt, "rev-parse", "--path-format=absolute", "--git-dir")
	e.cfg.Worktrees.DisposablePaths = []string{"node_modules"}
	snapshot := func() string {
		out, err := exec.Command("sh", "-c", `cd "$1" && find . -printf '%p %y %m %s\n' | sort`, "sh", wt).Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	remove := func(p string) func() { return func() { _ = os.RemoveAll(p) } }
	cases := []struct {
		name, reason string
		arrange      func() func()
	}{
		{"untracked file", "dirty", func() func() {
			e.write(filepath.Join(wt, "new"), "x")
			return remove(filepath.Join(wt, "new"))
		}},
		{"modified file", "dirty", func() func() {
			e.write(filepath.Join(wt, "tracked"), "changed")
			return func() { e.git(wt, "checkout", "-q", "tracked") }
		}},
		{"ignored file", "ignored_files", func() func() {
			e.write(filepath.Join(wt, "build.log"), "x")
			return remove(filepath.Join(wt, "build.log"))
		}},
		{"name prefix of a disposable path", "ignored_files", func() func() {
			e.write(filepath.Join(wt, "node_modules.log"), "x")
			return remove(filepath.Join(wt, "node_modules.log"))
		}},
		{"nested directory with a disposable name", "ignored_files", func() func() {
			e.write(filepath.Join(wt, "pkg", "keep"), "x")
			e.git(wt, "add", "pkg/keep")
			e.git(wt, "commit", "-qm", "pkg")
			e.git(wt, "push", "-q", "origin", "HEAD:refs/heads/pkg")
			e.write(filepath.Join(wt, "pkg", "node_modules", "m"), "x")
			return remove(filepath.Join(wt, "pkg", "node_modules"))
		}},
		{"initialised submodule", "submodules", func() func() {
			sub := filepath.Join(wt, "sub")
			e.git(wt, "init", "-q", sub)
			e.git(sub, "commit", "-q", "--allow-empty", "-m", "sub")
			e.git(wt, "add", "sub")
			e.git(wt, "commit", "-qm", "gitlink")
			e.git(wt, "push", "-q", "origin", "HEAD:refs/heads/sub")
			return func() {
				_ = os.RemoveAll(sub)
				e.git(wt, "reset", "-q", "--hard", "HEAD~1")
				_ = os.RemoveAll(sub)
			}
		}},
		{"unpushed commit", "unpushed", func() func() {
			e.git(wt, "commit", "-q", "--allow-empty", "-m", "local only")
			return func() { e.git(wt, "reset", "-q", "--hard", "HEAD~1") }
		}},
		{"other branch", "branch_mismatch", func() func() {
			e.git(wt, "checkout", "-q", "--detach")
			return func() { e.git(wt, "checkout", "-q", al.Branch) }
		}},
		{"merge in progress", "git_operation_in_progress", func() func() {
			e.write(filepath.Join(admin, "MERGE_HEAD"), "x")
			return remove(filepath.Join(admin, "MERGE_HEAD"))
		}},
		{"unwritable directory", "not_removable", func() func() {
			d := filepath.Join(wt, "node_modules", "locked")
			e.write(filepath.Join(d, "f"), "x")
			_ = os.Chmod(d, 0o555)
			return func() { _ = os.Chmod(d, 0o755); _ = os.RemoveAll(filepath.Join(wt, "node_modules")) }
		}},
		{"attempt that may still run", "attempt_unconfirmed", func() func() {
			d := filepath.Join(wt, ".fleet", "runs", "1", "attempts", "n1")
			e.write(filepath.Join(d, "x"), "")
			_ = os.Symlink("run", filepath.Join(d, "owner"))
			return remove(filepath.Join(wt, ".fleet"))
		}},
		{"process inside", "process_running", func() func() {
			cmd := exec.Command("sleep", "60")
			cmd.Dir = wt
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			return func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
		}},
		{"marker of another allocation", "ownership_mismatch", func() func() {
			marker := filepath.Join(admin, "quota-fleet-allocation")
			e.write(marker, "someone-else\n")
			return func() { e.write(marker, al.ID+"\n") }
		}},
	}
	for _, c := range cases {
		if c.name == "unwritable directory" && os.Geteuid() == 0 {
			continue
		}
		undo := c.arrange()
		before := snapshot()
		if got := e.apply(al.ID); got.Result != store.WorktreeCleanupRefused || got.Reason != c.reason {
			t.Errorf("%s: %+v, want refused %s", c.name, got, c.reason)
		}
		if after := snapshot(); after != before {
			t.Fatalf("%s: the worktree changed:\n%s\n---\n%s", c.name, before, after)
		}
		if a := e.alloc(al.ID); a.State != store.WorktreePresent {
			t.Fatalf("%s: state %s", c.name, a.State)
		}
		undo()
	}
	// Disposable ignored files do not block.
	e.write(filepath.Join(wt, "node_modules", "dep"), "x")
	if got := e.apply(al.ID); got.Result != store.WorktreeCleanupRemoved {
		t.Fatalf("disposable: %+v", got)
	}
}

func TestManagedWorktreeReuseAndMissing(t *testing.T) {
	e := newWorktreeEnv(t)
	j := e.create("")
	run := e.start(j.ID)
	// Work left by an interrupted attempt, including a deletion, survives the retry.
	if err := os.Remove(filepath.Join(run.Workdir, "tracked")); err != nil {
		t.Fatal(err)
	}
	e.write(filepath.Join(run.Workdir, "wip"), "keep")
	if _, err := e.st.ResolveStoppedClaim(e.ctx, j.ID, run.ClaimedBy); err != nil {
		t.Fatal(err)
	}
	run = e.start(j.ID)
	if !exists(filepath.Join(run.Workdir, "wip")) || exists(filepath.Join(run.Workdir, "tracked")) {
		t.Fatal("the retry changed the worktree")
	}
	if _, err := e.st.ResolveStoppedClaim(e.ctx, j.ID, run.ClaimedBy); err != nil {
		t.Fatal(err)
	}
	// A worktree that vanished is never created again.
	if err := os.RemoveAll(run.Workdir); err != nil {
		t.Fatal(err)
	}
	other := e.create("")
	e.launcher.DrainOnce(e.ctx)
	if got := e.job(j.ID); got.Status != store.StatusQueued || exists(run.Workdir) {
		t.Fatalf("missing worktree: %s %v", got.Status, exists(run.Workdir))
	}
	// It does not stop unrelated jobs on the host, and is reported at once.
	if got := e.job(other.ID); got.Status != store.StatusClaimed {
		t.Fatalf("unrelated job: %s", got.Status)
	}
	info, err := e.st.DescribeHostGate(e.ctx, []*store.Job{e.job(j.ID)})
	if err != nil || info[j.ID] == nil || info[j.ID].Reason != "prepare_review" {
		t.Fatalf("host gate: %+v %v", info[j.ID], err)
	}
	reports, err := e.st.PendingPreparationLimitReports(e.ctx)
	if err != nil || len(reports["w"]) != 1 {
		t.Fatalf("reports: %v %v", reports, err)
	}
}

func TestManagedWorktreeSpaceBacksOffOneJob(t *testing.T) {
	e := newWorktreeEnv(t)
	e.cfg.Worktrees.MinFreeMB = 1 << 30
	j := e.create("")
	for range 2 {
		e.launcher.DrainOnce(e.ctx)
	}
	got := e.job(j.ID)
	if got.Status != store.StatusQueued || got.Attempts != 0 || exists(got.Workdir) {
		t.Fatalf("job: %+v", got)
	}
	info, err := e.st.DescribeHostGate(e.ctx, []*store.Job{got})
	if err != nil || info[j.ID].Reason != "prepare_backoff" {
		t.Fatalf("host gate: %+v %v", info[j.ID], err)
	}
	hosts, err := e.st.HostGateStates(e.ctx)
	if err != nil || hosts["w"].BackoffUntil != 0 {
		t.Fatalf("the host was backed off: %+v %v", hosts["w"], err)
	}
}

func TestManagedWorktreeInterruptedCleanup(t *testing.T) {
	e := newWorktreeEnv(t)
	claim := func(al *store.WorktreeAllocation) {
		t.Helper()
		if _, err := e.st.ClaimWorktreeCleanup(e.ctx, al.ID, al.Generation, true); err != nil {
			t.Fatal(err)
		}
		e.write(filepath.Join(al.ArchiveDir(), ".fleet", "log"), "x")
	}
	// Interrupted after the artifacts were moved: cleanup off takes it back.
	_, al := e.finished()
	_ = os.RemoveAll(filepath.Join(al.Path, ".fleet"))
	claim(al)
	e.git(e.repo, "worktree", "unlock", al.Path)
	e.janitor.Sweep(e.ctx)
	if got := e.alloc(al.ID); got.State != store.WorktreePresent || !exists(filepath.Join(al.Path, ".fleet", "log")) {
		t.Fatalf("not restored: %+v", got)
	}
	if got := e.apply(al.ID); got.Result != store.WorktreeCleanupRemoved {
		t.Fatalf("after recovery: %+v", got)
	}
	// Interrupted in the middle of the removal: never taken back as intact.
	_, al = e.finished()
	_ = os.RemoveAll(filepath.Join(al.Path, ".fleet"))
	claim(al)
	if err := os.Remove(filepath.Join(al.Path, "tracked")); err != nil {
		t.Fatal(err)
	}
	e.cfg.Worktrees.Cleanup = config.WorktreeCleanupEnforce
	e.janitor.Sweep(e.ctx)
	e.janitor.Sweep(e.ctx)
	got := e.alloc(al.ID)
	if got.State != store.WorktreeRemoving || got.Attention != store.WorktreeAttentionIncomplete || !exists(al.ArchiveDir()) {
		t.Fatalf("incomplete: %+v", got)
	}
	if n := len(e.notifier.Reports()); n != 1 {
		t.Fatalf("reports: %d", n)
	}
	if _, err := e.janitor.Forget(e.ctx, al.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("forget while present on the worker: %v", err)
	}
	e.git(e.repo, "worktree", "unlock", al.Path)
	e.git(e.repo, "worktree", "remove", "--force", al.Path)
	if a, err := e.janitor.Forget(e.ctx, al.ID); err != nil || a.State != store.WorktreeRemoved {
		t.Fatalf("forget: %+v %v", a, err)
	}
}

func TestManagedWorktreeRegistration(t *testing.T) {
	e := newWorktreeEnv(t)
	spec := func() *store.WorktreeSpec {
		return &store.WorktreeSpec{RepoPath: e.repo, Branch: "topic", Managed: true}
	}
	held := store.CreateJobParams{RequestID: "held", Title: "t", Host: "w", WorktreeSpec: spec()}
	h, _, err := e.st.HoldJob(e.ctx, store.HoldJobParams{RequestID: "held", Payload: held})
	if err != nil || h.Payload.WorktreeAllocationID == "" || h.Payload.Workdir == "" {
		t.Fatalf("hold: %+v %v", h, err)
	}
	if again, created, err := e.st.HoldJob(e.ctx, store.HoldJobParams{RequestID: "held", Payload: held}); err != nil || created || again.Payload.WorktreeAllocationID != h.Payload.WorktreeAllocationID {
		t.Fatalf("resend: %v %v", created, err)
	}
	conflict := store.CreateJobParams{RequestID: "other", Title: "t", Host: "w", WorktreeSpec: spec()}
	if _, _, err := e.st.CreateJob(e.ctx, conflict); !errors.Is(err, store.ErrWorktreeBranchInUse) {
		t.Fatalf("branch in use: %v", err)
	}
	out, err := e.st.ReleaseHeld(e.ctx, store.ReleaseHeldParams{HeldID: h.ID, ExpectedVersion: h.Version})
	if err != nil || out.Job == nil || out.Job.WorktreeAllocationID != h.Payload.WorktreeAllocationID {
		t.Fatalf("release: %+v %v", out, err)
	}
	// An external worker cannot claim it.
	if _, ok, err := e.st.ClaimByID(e.ctx, out.Job.ID, 10); ok || !errors.Is(err, store.ErrManagedWorktree) {
		t.Fatalf("external claim: %v %v", ok, err)
	}
	// Cancelled before it ever ran: the branch is free although cleanup is off.
	if _, err := e.st.Cancel(e.ctx, out.Job.ID, "x"); err != nil {
		t.Fatal(err)
	}
	next, _, err := e.st.CreateJob(e.ctx, conflict)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Requeue(e.ctx, out.Job.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("requeue into a removed worktree: %v", err)
	}
	// A path in the managed area must be exactly a usable allocation.
	explicit := func(id, workdir string) error {
		_, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: id, Title: "t", Host: "w", Workdir: workdir})
		return err
	}
	if err := explicit("sub", next.Workdir+"/sub"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("subdirectory: %v", err)
	}
	if err := explicit("gone", out.Job.Workdir); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("removed path: %v", err)
	}
	if err := explicit("shared", next.Workdir); err != nil {
		t.Fatal(err)
	}
	if got, err := e.st.GetJobByRequestID(e.ctx, "shared"); err != nil || got.WorktreeAllocationID != next.WorktreeAllocationID {
		t.Fatalf("shared: %+v %v", got, err)
	}
	// Invalid input.
	for name, p := range map[string]store.CreateJobParams{
		"workdir":  {Host: "w", Workdir: "/x", WorktreeSpec: spec()},
		"no host":  {WorktreeSpec: spec()},
		"relative": {Host: "w", WorktreeSpec: &store.WorktreeSpec{RepoPath: "rel", Managed: true}},
	} {
		p.RequestID, p.Title = "bad-"+name, "t"
		if _, _, err := e.st.CreateJob(e.ctx, p); !errors.Is(err, store.ErrInvalidInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestManagedWorktreeChain(t *testing.T) {
	e := newWorktreeEnv(t)
	c := newChainEnv(t, config.GateModeOff)
	c.st = e.st
	c.rebuild()
	create := func(req string) (*store.ChainRun, *store.WorktreeAllocation) {
		t.Helper()
		step := func(instr string) map[string]any {
			return map[string]any{"title": "s", "agent": "codex", "model": "gpt-6.2-sol", "instructions": instr}
		}
		review := step("review {{verdict.path}} {{verdict.nonce}}")
		review["model"] = "gpt-6.2-astra"
		b, _ := json.Marshal(map[string]any{
			"request_id": req, "title": req,
			"workspace": map[string]any{"host": "w", "worktree_spec": map[string]any{"repo_path": e.repo, "managed": true}},
			"steps": map[string]any{"implement": step("work in {{workspace.workdir}} on {{workspace.branch}}"),
				"review": review, "fix": step("fix {{verdict.reviewed_commit}}"), "publish": step("publish {{verdict.reviewed_commit}}")},
		})
		d, err := chain.ParseDefinition(b, 10)
		if err != nil {
			t.Fatal(err)
		}
		js, hash, _ := d.CanonicalJSON()
		al, err := e.st.PlanWorktree("w", d.Workspace.WorktreeSpec, "")
		if err != nil {
			t.Fatal(err)
		}
		ws := chain.ResolveWorkspace(d, al)
		runID, _ := chain.NewRunID()
		first, reject, err := chain.PlanStep(e.ctx, c.adm, d, chain.StepInput{Run: &store.ChainRun{ID: runID, Owner: "owner"}, Step: d.Start, Seq: 1, Workspace: &ws})
		if err != nil || reject != nil {
			t.Fatal(err, reject)
		}
		if !strings.Contains(first.Params.Instructions, al.Path) || !strings.Contains(first.Params.Instructions, al.Branch) {
			t.Fatalf("instructions: %q", first.Params.Instructions)
		}
		p := store.CreateChainRunParams{RequestID: req, Owner: "owner", Title: req, DefinitionJSON: js, DefinitionHash: hash,
			DefinitionVersion: d.EffectiveVersion(), MaxRounds: d.MaxRounds, MaxSteps: d.StepBudget(), RunID: runID,
			WorkspaceKey: store.ChainWorkspaceKey("w", al.Path), FirstStep: d.Start, First: first, Worktree: al}
		run, _, err := e.st.CreateChainRun(e.ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, created, err := e.st.CreateChainRun(e.ctx, p); err != nil || created {
			t.Fatal("resend", created, err)
		}
		if strings.Contains(js, al.ID) {
			t.Fatal("the definition stores the allocation")
		}
		return run, al
	}
	one, a := create("one")
	_, b := create("two")
	if all, err := e.st.ListWorktrees(e.ctx, ""); err != nil || len(all) != 2 || a.Path == b.Path {
		t.Fatalf("allocations: %v %v", all, err)
	}
	// Each step of a run works in the run's worktree.
	e.launcher.DrainOnce(e.ctx)
	snap := c.snapshot(one.ID)
	impl := e.job(snap.Job.ID)
	if err := e.st.RecordLaunchedModel(e.ctx, impl, impl.Model); err != nil {
		t.Fatal(err)
	}
	e.finish(impl)
	c.now = time.Now()
	c.sweep()
	review := c.snapshot(one.ID)
	if review.Step.Step != store.ChainStepReview || review.Job.Workdir != a.Path || review.Job.WorktreeAllocationID != a.ID {
		t.Fatalf("review: %+v", review.Job)
	}
	if got := e.check(a.ID); got.Reason != "referenced" {
		t.Fatalf("cleanup of a running chain: %+v", got)
	}
}

// A resumed run keeps the source's worktree, and a worktree that is gone or being removed
// refuses the resume before the worker is touched.
func TestManagedWorktreeResume(t *testing.T) {
	e := newResumeEnv(t, config.GateModeOff)
	src := e.stoppedAtFix("managed-resume")
	const id = "11111111-1111-4111-8111-111111111111"
	now := time.Now().UTC().Format(time.RFC3339Nano)
	e.exec(`INSERT INTO worktree_allocations(id, host, endpoint_json, root, path, repo_path, branch, state, created_at, updated_at)
		VALUES (?, '', '{}', ?, ?, ?, 'b', 'present', ?, ?)`, id, e.dir, e.workdir, e.workdir, now, now)
	// The saved model selection travels with the worktree.
	const selection = `{"steps":[{"step":"fix","agent":"codex","model":"gpt-picked","auto":true,"reason":"why"}]}`
	e.exec(`UPDATE chain_runs SET worktree_allocation_id = ?, selection_json = ? WHERE id = ?`, id, selection, src.ID)
	for state, code := range map[string]string{
		"reserved": "worktree_not_prepared", "removing": "worktree_cleanup_in_progress", "removed": "worktree_removed",
	} {
		e.exec(`UPDATE worktree_allocations SET state = ? WHERE id = ?`, state, id)
		status, _, bad := e.resume(src.ID, map[string]any{"request_id": "r-" + state})
		if status != 409 || bad.Code != code {
			t.Fatalf("%s: HTTP %d %+v", state, status, bad)
		}
	}
	e.exec(`UPDATE worktree_allocations SET state = 'present' WHERE id = ?`, id)
	out := e.mustResume(src.ID, "r-ok", nil)
	run := e.run(out.Run.ID)
	if run.WorktreeAllocationID != id || out.Run.Worktree == nil || out.Run.Worktree.Path != e.workdir {
		t.Fatalf("resumed run: %+v %+v", run.WorktreeAllocationID, out.Run.Worktree)
	}
	job := e.snapshot(run.ID).Job
	if run.SelectionJSON != selection {
		t.Fatalf("resumed selection: %q", run.SelectionJSON)
	}
	if job.WorktreeAllocationID != id || job.Workdir != e.workdir {
		t.Fatalf("resumed job: %+v", job)
	}
}

func TestManagedWorktreeVerifiedHeadAndLeftoverProcess(t *testing.T) {
	e := newWorktreeEnv(t)
	_, al := e.finished()
	e.git(al.Path, "commit", "-q", "--allow-empty", "-m", "squash merged elsewhere")
	req := adapter.WorktreeCleanupRequest{Allocation: al, Mode: adapter.WorktreeModeCheck, Nonces: []string{"abc"}}
	run := func() store.WorktreeCheck {
		t.Helper()
		c, err := e.ad.CleanupWorktree(e.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := run(); c.Reason != "unpushed" {
		t.Fatalf("unverified: %+v", c)
	}
	req.VerifiedHeads = []string{e.git(al.Path, "rev-parse", "HEAD")}
	if c := run(); c.Result != store.WorktreeCleanupRemovable {
		t.Fatalf("verified: %+v", c)
	}
	// A process outside the worktree that still carries the launch nonce.
	cmd := exec.Command("sleep", "60")
	cmd.Env = append(os.Environ(), "QF_LAUNCH_NONCE=abc")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if c := run(); c.Reason != "process_running" {
		t.Fatalf("nonce: %+v", c)
	}
}

// A claim and a cleanup racing over one worktree never both succeed.
func TestManagedWorktreeRequeueCleanupRace(t *testing.T) {
	e := newWorktreeEnv(t)
	other, err := store.Open(e.ctx, filepath.Join(e.dir, "fleet.db"), store.Options{InstanceID: "wt", Config: e.cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for i := range 25 {
		j := e.create("")
		run := e.start(j.ID)
		if _, err := e.st.Fail(e.ctx, j.ID, run.ClaimedBy, "x"); err != nil {
			t.Fatal(err)
		}
		al := e.alloc(run.WorktreeAllocationID)
		done := make(chan error)
		go func() {
			_, err := other.Requeue(e.ctx, j.ID)
			done <- err
		}()
		plan, err := e.st.ClaimWorktreeCleanup(e.ctx, al.ID, 0, true)
		if err != nil {
			t.Fatal(err)
		}
		requeueErr := <-done
		claimed := plan.Blocked == ""
		if claimed == (requeueErr == nil) {
			t.Fatalf("round %d: cleanup claimed=%v (%q), requeue: %v", i, claimed, plan.Blocked, requeueErr)
		}
		if requeueErr == nil {
			if _, err := e.st.Cancel(e.ctx, j.ID, "x"); err != nil {
				t.Fatal(err)
			}
		}
	}
}
