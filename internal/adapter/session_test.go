package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const testSessionID = "11111111-2222-3333-4444-555555555555"

func resumeDriver(t *testing.T, agent, os string, ac config.AgentConfig) AgentDriver {
	t.Helper()
	d, err := ResolveDriver(&config.Config{Agents: map[string]config.AgentConfig{agent: ac}}, config.HostConfig{OS: os}, agent)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestBuildResumeCommand(t *testing.T) {
	const redirect = ` > '/w/agent.log' 2>&1`
	for _, tc := range []struct {
		name, agent, want string
		cfg               config.AgentConfig
		effort            string
		sandbox           bool
	}{
		{name: "codex stdin", agent: "codex", effort: "high", sandbox: true, cfg: config.AgentConfig{SandboxFlag: "--full"},
			want: "codex exec resume --skip-git-repo-check --model 'm' -c 'model_reasoning_effort=high' --full '" + testSessionID + "' - < '/w/prompt.txt'" + redirect},
		{name: "codex argument", agent: "codex", cfg: config.AgentConfig{PromptStyle: "argument"},
			want: "codex exec resume --skip-git-repo-check --model 'm' '" + testSessionID + `' "$(cat '/w/prompt.txt')" </dev/null` + redirect},
		{name: "codex explicit with dash", agent: "codex", cfg: config.AgentConfig{Resume: "codex exec resume --skip-git-repo-check {session_id} -"},
			want: "codex exec resume --skip-git-repo-check --model 'm' '" + testSessionID + "' - < '/w/prompt.txt'" + redirect},
		{name: "codex explicit without dash", agent: "codex", cfg: config.AgentConfig{Resume: "codex exec resume {session_id}"},
			want: "codex exec resume --model 'm' '" + testSessionID + "' < '/w/prompt.txt'" + redirect},
		{name: "claude", agent: "claude", effort: "high", sandbox: true, cfg: config.AgentConfig{SandboxFlag: "--dangerously-skip-permissions"},
			want: "claude -p --output-format stream-json --verbose --include-partial-messages --effort high --dangerously-skip-permissions --resume '" + testSessionID + "' < '/w/prompt.txt'" + redirect},
		{name: "claude -r", agent: "claude", effort: "high", cfg: config.AgentConfig{Resume: "claude -p -r {session_id}"},
			want: "claude -p --effort high -r '" + testSessionID + "' < '/w/prompt.txt'" + redirect},
		{name: "claude one token", agent: "claude", sandbox: true, cfg: config.AgentConfig{Resume: "claude -p --resume={session_id}", SandboxFlag: "--x"},
			want: "claude -p --x --resume='" + testSessionID + "' < '/w/prompt.txt'" + redirect},
	} {
		d := resumeDriver(t, tc.agent, "linux", tc.cfg)
		job := &store.Job{Agent: tc.agent, Model: "m", Effort: tc.effort, SessionID: testSessionID, SessionSource: store.SessionSourceCaptured}
		got, err := d.BuildLaunchCommand(job, "/w", "/w/prompt.txt", "/w/agent.log", tc.sandbox)
		if err != nil || got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s (%v)", tc.name, got, tc.want, err)
		}
	}
}

func TestCodexResumeModel(t *testing.T) {
	for _, tc := range []struct {
		name, source, resume string
		want                 string // model options expected on the resume command
	}{
		{name: "captured", source: store.SessionSourceCaptured, want: "--model 'm'"},
		{name: "inherited", source: store.SessionSourceInherited, want: "--model 'm'"},
		{name: "unpinned", source: store.SessionSourceCapturedUnpinned},
		{name: "api id", source: ""},
		{name: "template model", source: store.SessionSourceCaptured, resume: "codex exec resume -m {model} {session_id}", want: "--model 'm'"},
		{name: "template literal", source: store.SessionSourceCaptured, resume: "codex exec resume --model=x {session_id}", want: "--model 'm'"},
		{name: "template short literal", source: store.SessionSourceInherited, resume: "codex exec resume -m x {session_id}", want: "--model 'm'"},
		{name: "unmanaged keeps template", source: "", resume: "codex exec resume --model=x {session_id}", want: "--model=x"},
	} {
		d := resumeDriver(t, "codex", "linux", config.AgentConfig{Resume: tc.resume})
		job := &store.Job{Agent: "codex", Model: "m", SessionID: testSessionID, SessionSource: tc.source}
		got, err := d.BuildLaunchCommand(job, "/w", "/w/prompt.txt", "/w/agent.log", false)
		if err != nil {
			t.Fatal(err)
		}
		var models []string
		fields := strings.Fields(got)
		for i, f := range fields {
			switch {
			case f == "--model" || f == "-m":
				models = append(models, f+" "+fields[i+1])
			case strings.HasPrefix(f, "--model="):
				models = append(models, f)
			}
		}
		if strings.Join(models, ",") != tc.want {
			t.Errorf("%s: model options %q, want %q in %s", tc.name, models, tc.want, got)
		}
	}
}

// A resume template naming another model must neither run it nor have the bound model recorded
// for it.
func TestManagedResumeModelMatchesRecord(t *testing.T) {
	for _, tc := range []struct{ agent, resume, want string }{
		{"codex", "codex exec resume --model=x {session_id}", "exec resume --model m " + testSessionID},
		{"codex", "codex exec resume -m x {session_id}", "exec resume --model m " + testSessionID},
		{"codex", `codex exec resume "-mx" {session_id}`, "exec resume --model m " + testSessionID},
		{"codex", "codex exec -m x resume --model x {session_id}", "exec resume --model m " + testSessionID},
		{"claude", "claude -p --model x --resume {session_id}", "-p --resume " + testSessionID},
	} {
		r := newSessionRun(t, tc.agent, `echo "$*" > "$FAKE_STATE/args"`+"\n", nil)
		r.cfg.Agents[tc.agent] = config.AgentConfig{Resume: tc.resume}
		job := resumeJob(tc.agent)
		info, err := r.a.Launch(context.Background(), job, nil)
		if err != nil {
			t.Fatal(err)
		}
		waitForStatus(t, context.Background(), r.a, job, StateExited, 10*time.Second)
		args, err := os.ReadFile(filepath.Join(r.state, "args"))
		if err != nil || strings.TrimSpace(string(args)) != tc.want {
			t.Errorf("%s: args %q, want %q (%v)", tc.resume, args, tc.want, err)
		}
		if got := info.Meta[LaunchMetaPinnedModel]; got != "m" {
			t.Errorf("%s: recorded model %q", tc.resume, got)
		}
	}

	win := resumeDriver(t, "codex", "windows", config.AgentConfig{Resume: "codex exec resume --model=x {session_id} -"})
	got, err := win.BuildWindowsLaunchCommand(resumeJob("codex"), `C:\w`, `C:\w\p.txt`, `C:\w\a.log`, `C:\w\e.log`, false)
	if err != nil || strings.Contains(got, "--model=x") || !strings.Contains(got, "--model m") {
		t.Errorf("windows: %s (%v)", got, err)
	}
}

// Injected options go before the resume flag however the template quotes it, so the session ID
// stays its value.
func TestResumeOptionsPrecedeQuotedResumeFlag(t *testing.T) {
	for _, flag := range []string{`--re"sume"`, `'--resume'`, `\-r`} {
		r := newSessionRun(t, "claude", `printf '%s\n' "$@" > "$FAKE_STATE/args"`+"\n", nil)
		r.cfg.Agents["claude"] = config.AgentConfig{Resume: "claude -p " + flag + " {session_id}"}
		job := resumeJob("claude")
		job.Effort = "high"
		if _, err := r.a.Launch(context.Background(), job, nil); err != nil {
			t.Fatal(err)
		}
		waitForStatus(t, context.Background(), r.a, job, StateExited, 10*time.Second)
		resume := "--resume"
		if flag == `\-r` {
			resume = "-r"
		}
		want := "-p\n--effort\nhigh\n" + resume + "\n" + testSessionID
		args, err := os.ReadFile(filepath.Join(r.state, "args"))
		if err != nil || strings.TrimSpace(string(args)) != want {
			t.Errorf("%s: args %q, want %q (%v)", flag, args, want, err)
		}
	}
}

// The session ID reaches the CLI exactly, next to its resume flag and after the injected options,
// whether the template leaves the placeholder unquoted or quotes it.
func TestResumeQuotedSessionIDPlaceholder(t *testing.T) {
	const hostile = `a'b"c$(echo x)` + "`echo y`" + `\$HOME`
	for _, flag := range []string{"--resume", "-r", `--re"sume"`, `'--resume'`, `\-r`} {
		for _, placeholder := range []string{"{session_id}", `"{session_id}"`, "'{session_id}'"} {
			for _, id := range []string{testSessionID, hostile} {
				r := newSessionRun(t, "claude", `printf '%s\n' "$@" > "$FAKE_STATE/args"`+"\n", nil)
				r.cfg.Agents["claude"] = config.AgentConfig{Resume: "claude -p " + flag + " " + placeholder, SandboxFlag: "--x"}
				job := resumeJob("claude")
				job.Effort = "high"
				job.SessionID, job.SessionSource = id, "" // an API ID is passed as is
				r.run(job)
				name, ok := shellWordValue(flag)
				if !ok {
					t.Fatalf("flag %s", flag)
				}
				want := "-p\n--effort\nhigh\n--x\n" + name + "\n" + id
				args, err := os.ReadFile(filepath.Join(r.state, "args"))
				if err != nil || strings.TrimSpace(string(args)) != want {
					t.Errorf("%s %s: args %q, want %q (%v)", flag, placeholder, args, want, err)
				}
			}
		}
	}
}

// Removing model options works on whole shell arguments: a quoted argument that mentions one is
// passed through, and a quoted model value is removed entirely.
func TestManagedResumeKeepsQuotedArguments(t *testing.T) {
	for _, tc := range []struct{ agent, resume, want string }{
		{"claude", "claude -p --append-system-prompt 'Explain --model usage' --model x --resume {session_id}",
			"-p\n--append-system-prompt\nExplain --model usage\n--resume\n" + testSessionID},
		{"claude", `claude -p --append-system-prompt "Explain --model=x usage" --model 'a b' --resume {session_id}`,
			"-p\n--append-system-prompt\nExplain --model=x usage\n--resume\n" + testSessionID},
		{"codex", `codex exec resume -c 'note=pass -m x here' -m "a b" --model='c d' {session_id}`,
			"exec\nresume\n-c\nnote=pass -m x here\n--model\nm\n" + testSessionID},
		{"claude", "claude -p --append-system-prompt '--model=x is an example' --model x --resume {session_id}",
			"-p\n--append-system-prompt\n--model=x is an example\n--resume\n" + testSessionID},
		{"claude", "claude -p '--append-system-prompt' '--model' --model=x --resume {session_id}",
			"-p\n--append-system-prompt\n--model\n--resume\n" + testSessionID},
		{"codex", "codex exec resume -c '-m is a note' --enable '--model=x' -mx {session_id}",
			"exec\nresume\n-c\n-m is a note\n--enable\n--model=x\n--model\nm\n" + testSessionID},
		{"claude", `claude -p --mo"del"=x --resume {session_id}`, "-p\n--resume\n" + testSessionID},
		{"claude", `claude -p \-\-mo'del' x --append-system-prompt a" b" --resume {session_id}`,
			"-p\n--append-system-prompt\na b\n--resume\n" + testSessionID},
		{"claude", `claude -p --mo"del"="$HOME" --resume {session_id}`, "-p\n--resume\n" + testSessionID},
		{"codex", `codex exec resume -"m"x --mod\el={model} {session_id}`, "exec\nresume\n--model\nm\n" + testSessionID},
	} {
		r := newSessionRun(t, tc.agent, `printf '%s\n' "$@" > "$FAKE_STATE/args"`+"\n", nil)
		r.cfg.Agents[tc.agent] = config.AgentConfig{Resume: tc.resume}
		job := resumeJob(tc.agent)
		if _, err := r.a.Launch(context.Background(), job, nil); err != nil {
			t.Fatal(err)
		}
		waitForStatus(t, context.Background(), r.a, job, StateExited, 10*time.Second)
		args, err := os.ReadFile(filepath.Join(r.state, "args"))
		if err != nil || strings.TrimSpace(string(args)) != tc.want {
			t.Errorf("%s: args %q, want %q (%v)", tc.resume, args, tc.want, err)
		}
	}
}

func TestResumeSelectionAndModelBinding(t *testing.T) {
	d := resumeDriver(t, "codex", "linux", config.AgentConfig{Launch: "codex exec"})
	for _, tc := range []struct {
		source, id   string
		resume, pins bool
	}{
		{store.SessionSourceCaptured, testSessionID, true, true},
		{store.SessionSourceInherited, testSessionID, true, true},
		{store.SessionSourceCapturedUnpinned, testSessionID, true, false},
		{"", "api-id", true, false},
		{store.SessionSourceCaptured, "not-a-uuid", false, false},
	} {
		job := &store.Job{Agent: "codex", Model: "m", SessionID: tc.id, SessionSource: tc.source}
		if _, resume := d.selectLaunchTemplate(job); resume != tc.resume {
			t.Errorf("%q %q: resume=%v", tc.source, tc.id, resume)
		}
		if got := d.launchPinsModel(job, false); got != tc.pins {
			t.Errorf("%q %q: pins=%v", tc.source, tc.id, got)
		}
	}

	// The built-in codex resume is Linux only; an explicit template is kept on Windows.
	job := &store.Job{Agent: "codex", SessionID: testSessionID}
	win := resumeDriver(t, "codex", "windows", config.AgentConfig{})
	if _, resume := win.selectLaunchTemplate(job); resume {
		t.Error("built-in codex resume selected on windows")
	}
	win = resumeDriver(t, "codex", "windows", config.AgentConfig{Resume: "codex exec resume {session_id} -"})
	if _, resume := win.selectLaunchTemplate(job); !resume || win.ResumeStdinArg != "" {
		t.Error("explicit codex resume not used on windows")
	}
}

func TestBuildLaunchCommandUsesTransportHomeForFleetPaths(t *testing.T) {
	for _, style := range []string{"stdin", "argument"} {
		for _, sessionID := range []string{"", testSessionID} {
			tmpl := "claude -p --dir {workdir} --file {prompt_file}"
			resume := "claude -p --dir {workdir} --file {prompt_file} --resume {session_id}"
			for _, ac := range []config.AgentConfig{{PromptStyle: style}, {PromptStyle: style, Launch: tmpl, Resume: resume}} {
				d := resumeDriver(t, "claude", "linux", ac)
				d.CommandOverride = "~/bin/fake-claude"
				cmd, err := d.BuildLaunchCommand(&store.Job{Agent: "claude", SessionID: sessionID}, "~/w", "~/w/prompt.txt", "~/w/agent.log", false)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(cmd, `"$HOME"/'bin/fake-claude' `) || strings.Count(cmd, `$HOME`) != 1 || !strings.Contains(cmd, `"$qf_home"/'w/agent.log'`) {
					t.Errorf("%s %q: %s", style, sessionID, cmd)
				}
			}
		}
	}
}

type sessionRun struct {
	t     *testing.T
	home  string
	cfg   *config.Config
	a     *SSHAdapter
	state string
}

// newSessionRun prepares a local host whose fleet paths are under a temporary HOME.
func newSessionRun(t *testing.T, agent, script string, env map[string]string) *sessionRun {
	t.Helper()
	home, state := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	fake := filepath.Join(t.TempDir(), agent)
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	if env == nil {
		env = map[string]string{}
	}
	env["FAKE_STATE"] = state
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{"w": {Transport: "local", OS: "linux", WorkdirRoot: "~/agent-work",
			Agents: map[string]config.HostAgentOverride{agent: {Command: fake, Env: env}}}},
		Agents: map[string]config.AgentConfig{},
	}
	return &sessionRun{t: t, home: home, cfg: cfg, state: state,
		a: NewSSHAdapter(cfg, SSHAdapterOptions{Transport: NewLocalTransport(LocalTransportOptions{})})}
}

func (r *sessionRun) run(job *store.Job) Evidence {
	r.t.Helper()
	ctx := context.Background()
	if _, err := r.a.Launch(ctx, job, nil); err != nil {
		r.t.Fatal(err)
	}
	waitForStatus(r.t, ctx, r.a, job, StateExited, 10*time.Second)
	ev, err := r.a.CollectEvidence(ctx, job)
	if err != nil {
		r.t.Fatal(err)
	}
	return ev
}

func (r *sessionRun) runDir(job *store.Job) string {
	id := "700"
	return filepath.Join(r.home, "agent-work", "job-"+id, ".fleet", "runs", id, "attempts", store.ClaimNonce(job.ClaimedBy))
}

func resumeJob(agent string) *store.Job {
	return &store.Job{ID: 700, Title: "t", Agent: agent, Model: "m", Host: "w", Instructions: "do it", ClaimedBy: "claim-1",
		SessionID: testSessionID, SessionSource: store.SessionSourceCaptured}
}

func TestRunScriptResumeFallback(t *testing.T) {
	const reject = `echo "Error: thread/resume: thread/resume failed: no rollout found for thread id ` + testSessionID + `" >&2`
	const freshID = "99999999-2222-3333-4444-555555555555"
	for _, tc := range []struct {
		name, resume string
		fallback     bool
		exit         string
	}{
		{"rejected", reject + "; exit 1", true, "0"},
		{"rate limit", "echo usage_limit_reached >&2; exit 1", false, "1"},
		{"rejection with exit 0", reject + "; exit 0", false, "0"},
		{"rejection with exit 2", reject + "; exit 2", false, "2"},
		{"rejection followed by a rate limit", reject + "; echo usage_limit_reached >&2; exit 1", false, "1"},
		{"quoted and foreign rejections", `echo "> Error: thread/resume: thread/resume failed: no rollout found for thread id ` + testSessionID +
			`"; echo "Error: thread/resume: thread/resume failed: no rollout found for thread id ` + freshID + `"; exit 1`, false, "1"},
		{"launch record not writable at fallback", `mkdir "$(dirname "$(ls -d "$HOME"/agent-work/job-700/.fleet/runs/700/attempts/*/run.sh)")"/agent.launch.tmp; ` + reject + "; exit 1", false, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSessionRun(t, "codex", `case "$*" in *resume*) `+tc.resume+` ;; esac
echo "session id: `+freshID+`" >&2
`, nil)
			job := resumeJob("codex")
			ev := r.run(job)
			exit, _ := os.ReadFile(filepath.Join(r.runDir(job), "agent.exit"))
			if strings.TrimSpace(string(exit)) != tc.exit {
				t.Fatalf("agent.exit = %q, want %s", exit, tc.exit)
			}
			_, err := os.Stat(filepath.Join(r.runDir(job), "agent.resume-rejected.log"))
			if (err == nil) != tc.fallback {
				t.Fatalf("rejected log: %v, fallback=%v", err, tc.fallback)
			}
			wantMode := LaunchModeResume
			if tc.fallback {
				wantMode = LaunchModeFallback
				if lg, _ := os.ReadFile(filepath.Join(r.runDir(job), "agent.log")); !strings.HasPrefix(string(lg), "quota-fleet: launch ") {
					t.Fatalf("fallback agent.log lost its launch header: %q", lg)
				}
				if ev.SessionID != freshID || ev.LaunchPinned != LaunchPinnedYes {
					t.Fatalf("evidence: %+v", ev)
				}
			}
			if ev.LaunchRecord != LaunchRecordOK || ev.LaunchMode != wantMode {
				t.Fatalf("evidence: %+v", ev)
			}
		})
	}
}

func TestRunScriptDoesNotStartWithoutLaunchRecord(t *testing.T) {
	r := newSessionRun(t, "codex", `: > "$FAKE_STATE/started"`+"\n", nil)
	job := resumeJob("codex")
	// An unfenced run.sh (BuildRunScript) in the per-job run directory itself.
	runDir := filepath.Dir(filepath.Dir(r.runDir(job)))
	d, err := ResolveDriver(r.cfg, r.cfg.Hosts["w"], "codex")
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := d.BuildLaunchCommand(job, "~/agent-work/job-700", "~/agent-work/job-700/.fleet/runs/700/prompt.txt",
		"~/agent-work/job-700/.fleet/runs/700/agent.log", false)
	if err != nil {
		t.Fatal(err)
	}
	script := BuildRunScript("~/agent-work/job-700", "~/agent-work/job-700/.fleet/runs/700", d, cmd)
	// A directory in place of the temporary file survives the script's rm -f.
	if err := os.MkdirAll(filepath.Join(runDir, "agent.launch.tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "run.sh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := NewLocalTransport(LocalTransportOptions{}).Run(context.Background(), r.cfg.Hosts["w"], "sh "+shellQuote(filepath.Join(runDir, "run.sh")))
	if err != nil || res.ExitCode != 1 {
		t.Fatalf("run.sh: %+v, %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(r.state, "started")); !os.IsNotExist(err) {
		t.Fatal("agent was started without a launch record")
	}
}

func TestCollectEvidenceIgnoresRecordsOfAnotherAttempt(t *testing.T) {
	r := newSessionRun(t, "codex", `echo "session id: `+testSessionID+`" >&2`+"\n", nil)
	job := resumeJob("codex")
	job.SessionID, job.SessionSource = "", ""
	if ev := r.run(job); ev.LaunchRecord != LaunchRecordOK || ev.SessionID != testSessionID {
		t.Fatalf("evidence: %+v", ev)
	}
	other := *job
	other.ClaimedBy = "claim-2"
	ev, err := r.a.CollectEvidence(context.Background(), &other)
	if err != nil || ev.LaunchRecord == LaunchRecordOK || ev.SessionID != "" {
		t.Fatalf("stale records used: %+v, %v", ev, err)
	}
}

func TestClaudeSessionCaptureWithAgentHome(t *testing.T) {
	const otherID = "22222222-2222-3333-4444-555555555555"
	// The fake writes a transcript under its own HOME and a decoy under the transport's.
	const script = `cat > "$FAKE_STATE/prompt"
sleep 0.05
write() { mkdir -p "$1" && printf '{"sessionId":"%s","cwd":"%s"}\n' "$2" "$3" > "$1/$2.jsonl"; }
cwd=$(pwd -P)
[ -n "${FAKE_CWD:-}" ] && cwd=$FAKE_CWD
write "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects/x" ` + testSessionID + ` "$cwd"
write "$TRANSPORT_HOME/.claude/projects/y" ` + otherID + ` "$(pwd -P)"
[ -n "${FAKE_TWO:-}" ] && write "$HOME/.claude/projects/z" ` + otherID + ` "$cwd"
exit 0
`
	for _, tc := range []struct {
		name string
		env  func(agentHome string) map[string]string
		want string
	}{
		{"HOME override", func(h string) map[string]string { return map[string]string{"HOME": h} }, testSessionID},
		{"CLAUDE_CONFIG_DIR", func(h string) map[string]string { return map[string]string{"CLAUDE_CONFIG_DIR": h} }, testSessionID},
		{"other cwd", func(h string) map[string]string { return map[string]string{"HOME": h, "FAKE_CWD": "/elsewhere"} }, ""},
		{"two candidates", func(h string) map[string]string { return map[string]string{"HOME": h, "FAKE_TWO": "1"} }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := tc.env(t.TempDir())
			r := newSessionRun(t, "claude", script, env)
			env["TRANSPORT_HOME"] = r.home
			job := resumeJob("claude")
			job.SessionID, job.SessionSource = "", ""
			ev := r.run(job)
			if ev.LaunchRecord != LaunchRecordOK || ev.LaunchMode != LaunchModeFresh || ev.SessionID != tc.want {
				log, _ := os.ReadFile(filepath.Join(r.runDir(job), "agent.log"))
				t.Fatalf("evidence: %+v\nlog: %s", ev, log)
			}
			prompt, err := os.ReadFile(filepath.Join(r.state, "prompt"))
			if err != nil || string(prompt) != BuildPromptText(job) {
				t.Fatalf("prompt = %q, %v", prompt, err)
			}
			if agentHome := env["HOME"]; agentHome != "" {
				if _, err := os.Stat(filepath.Join(agentHome, "agent-work")); !os.IsNotExist(err) {
					t.Fatalf("fleet files under the agent HOME: %v", err)
				}
			}
		})
	}
}
