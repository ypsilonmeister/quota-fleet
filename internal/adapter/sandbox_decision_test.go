package adapter

import (
	"context"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Issue #34: SandboxDecision adds the reason, and ShouldAttachSandboxFlag must agree with
// it in every case. The only policy change (review r1) is that a linux workdir containing
// a backslash is never relaxed, because a backslash is a name character there, not a separator.
func TestSandboxDecisionReasons(t *testing.T) {
	absRoot := config.HostConfig{OS: "linux", WorkdirRoot: "/home/worker/agent-work", DenyPaths: []string{"/home/worker/secret"}}
	tildeRoot := config.HostConfig{OS: "linux", WorkdirRoot: "~/agent-work"}
	winRoot := config.HostConfig{OS: "windows", WorkdirRoot: `C:\Users\worker\agent-work`}
	noRoot := config.HostConfig{OS: "linux"}
	wt := &store.WorktreeSpec{RepoPath: "/home/worker/repos/app", Branch: "b"}

	cases := []struct {
		name    string
		host    config.HostConfig
		job     *store.Job
		workdir string
		allow   bool
		reason  string
	}{
		{"under absolute root", absRoot, &store.Job{}, "/home/worker/agent-work/t1", true, ""},
		{"tilde under tilde root (legacy)", tildeRoot, &store.Job{}, "~/agent-work/t1", true, ""},
		{"windows under root", winRoot, &store.Job{}, `C:\Users\worker\agent-work\t1`, true, ""},
		{"windows case and slash", winRoot, &store.Job{}, "c:/users/worker/agent-work/t1", true, ""},
		{"worktree outside root", absRoot, &store.Job{WorktreeSpec: wt}, "/tmp/wt", true, ""},
		{"issue 34: tilde workdir, absolute root", absRoot, &store.Job{}, "~/agent-work/t1", false, "different forms"},
		{"absolute workdir, tilde root", tildeRoot, &store.Job{}, "/home/worker/agent-work/t1", false, "different forms"},
		{"outside root", absRoot, &store.Job{}, "/srv/other", false, "not under the host's workdir_root"},
		{"sibling prefix", absRoot, &store.Job{}, "/home/worker/agent-work-evil/t", false, "not under the host's workdir_root"},
		{"dot-dot escape", absRoot, &store.Job{}, "/home/worker/agent-work/../x", false, "not under the host's workdir_root"},
		{"root itself", absRoot, &store.Job{}, "/home/worker/agent-work/", false, "workdir_root itself"},
		{"windows other drive", winRoot, &store.Job{}, `D:\Users\worker\agent-work\t1`, false, "not under the host's workdir_root"},
		{"linux backslash sibling of root (review r1)", absRoot, &store.Job{}, `/home/worker/agent-work\t1`, false, "backslash is part of a name"},
		{"linux backslash outside root (review r1)", absRoot, &store.Job{}, `/srv/projects/team\archive`, false, "backslash is part of a name"},
		{"linux backslash with worktree keeps worktree rule", absRoot, &store.Job{WorktreeSpec: wt}, `/srv/projects/team\archive`, true, ""},
		{"no root", noRoot, &store.Job{}, "/srv/x", false, "has no workdir_root"},
		{"denied workdir", absRoot, &store.Job{WorktreeSpec: wt}, "/home/worker/secret/x", false, "deny_paths"},
		{"denied repo", absRoot, &store.Job{WorktreeSpec: &store.WorktreeSpec{RepoPath: "/home/worker/secret/r"}}, "/home/worker/agent-work/t", false, "repo_path is inside"},
		{"nil job", absRoot, nil, "/home/worker/agent-work/t", false, "no job"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allow, reason := SandboxDecision(tc.host, tc.job, tc.workdir)
			if allow != tc.allow {
				t.Fatalf("allow = %v, want %v (reason %q)", allow, tc.allow, reason)
			}
			if got := ShouldAttachSandboxFlag(tc.host, tc.job, tc.workdir); got != allow {
				t.Fatalf("ShouldAttachSandboxFlag = %v, SandboxDecision = %v", got, allow)
			}
			if tc.allow && reason != "" {
				t.Fatalf("reason %q for an allowed launch", reason)
			}
			if !strings.Contains(reason, tc.reason) {
				t.Fatalf("reason %q does not contain %q", reason, tc.reason)
			}
			// The reason must not echo paths (deny_paths entries or the workdir itself).
			for _, leak := range []string{"/home/worker", "secret", `C:\`} {
				if strings.Contains(reason, leak) {
					t.Fatalf("reason %q leaks %q", reason, leak)
				}
			}
		})
	}
}

// Launch reports the reason in LaunchInfo.Meta exactly when a configured sandbox_flag was
// left out of run.sh, so the log and the real launch command cannot disagree.
func TestSSHAdapterLaunchSandboxNote(t *testing.T) {
	cfg := testFleetConfig()
	ctx := context.Background()
	cases := []struct {
		name     string
		job      *store.Job
		wantFlag bool
		wantNote string
	}{
		{"attached: no note", &store.Job{ID: 40, Agent: "claude", Host: "penguin", Workdir: "/home/worker/agent-work/t40", Instructions: "x"}, true, ""},
		{"issue 34 tilde workdir on absolute root", &store.Job{ID: 41, Agent: "claude", Host: "penguin", Workdir: "~/agent-work/t41", Instructions: "x"}, false, "different forms"},
		{"outside root", &store.Job{ID: 42, Agent: "codex", Host: "penguin", Workdir: "/srv/t42", Instructions: "x"}, false, "not under the host's workdir_root"},
		{"agent without sandbox_flag: no note", &store.Job{ID: 43, Agent: "agy", Host: "penguin", Workdir: "/srv/t43", Instructions: "x"}, false, ""},
		{"review r1: linux backslash name is launched quoted, without flag", &store.Job{ID: 45, Agent: "claude", Host: "penguin", Workdir: `/home/worker/agent-work\t45`, Instructions: "x"}, false, "backslash is part of a name"},
		{"default workdir under root", &store.Job{ID: 44, Agent: "claude", Host: "penguin", Instructions: "x"}, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := NewFakeTransport()
			fake.OnContains("setsid nohup", CommandResult{Stdout: "1234\n"}, nil)
			a := NewSSHAdapter(cfg, SSHAdapterOptions{Transport: fake})
			info, err := a.Launch(ctx, tc.job, nil)
			if err != nil {
				t.Fatalf("Launch: %v", err)
			}
			_, runSh := extractBase64Payloads(t, fake.Calls()[0].Command)
			hasFlag := strings.Contains(runSh, "--permission-mode bypassPermissions") ||
				strings.Contains(runSh, "--dangerously-bypass-approvals-and-sandbox")
			if hasFlag != tc.wantFlag {
				t.Fatalf("flag in run.sh = %v, want %v", hasFlag, tc.wantFlag)
			}
			note := info.Meta[LaunchMetaSandboxNote]
			if tc.wantNote == "" {
				if note != "" {
					t.Fatalf("unexpected note %q", note)
				}
				return
			}
			if !strings.HasPrefix(note, "sandbox_flag not attached: ") || !strings.Contains(note, tc.wantNote) {
				t.Fatalf("note = %q, want it to explain %q", note, tc.wantNote)
			}
			if info.Meta["sandbox_relaxed"] != "false" {
				t.Fatalf("sandbox_relaxed = %q, want false", info.Meta["sandbox_relaxed"])
			}
		})
	}
}
