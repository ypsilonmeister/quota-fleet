package adapter

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestAgyDriverDefaults(t *testing.T) {
	d := resumeDriver(t, "agy", "linux", config.AgentConfig{})
	if !strings.Contains(d.Launch, "--output-format json") || d.SessionCapture != sessionCaptureAgy {
		t.Fatalf("driver = %+v", d)
	}
	if !strings.Contains(d.Resume, "--conversation {session_id}") || d.ResumeRejectPrefix != "error: conversation " || d.ResumeRejectScanLines != 2 {
		t.Fatalf("agy resume defaults: %+v", d)
	}
	if w := resumeDriver(t, "agy", "windows", config.AgentConfig{}); w.Resume != "" {
		t.Fatalf("agy resume on windows: %q", w.Resume)
	}
	if c := resumeDriver(t, "codex", "linux", config.AgentConfig{}); c.ResumeRejectScanLines > 1 {
		t.Fatalf("codex scan lines = %d", c.ResumeRejectScanLines)
	}
	if o := resumeDriver(t, "agy", "linux", config.AgentConfig{ResumeRejectScanLines: 4}); o.ResumeRejectScanLines != 4 {
		t.Fatalf("override = %d", o.ResumeRejectScanLines)
	}
	for _, flag := range []string{"--conversation", "--resume", "-r"} {
		found := false
		for _, o := range resumeIDOptions("agy") {
			found = found || o == flag
		}
		if !found {
			t.Errorf("resumeIDOptions(agy) lacks %s", flag)
		}
	}
}

func TestAgyResumeCommandAndFreshOnly(t *testing.T) {
	d := resumeDriver(t, "agy", "linux", config.AgentConfig{
		Resume: "agy --output-format json --conversation {session_id} --print",
	})
	job := resumeJob("agy")
	cmd, err := d.BuildLaunchCommand(job, "/w", "/w/prompt.txt", "/w/agent.log", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmd, "--conversation '"+testSessionID+"'") || strings.Count(cmd, "--print") != 1 {
		t.Fatalf("resume command = %s", cmd)
	}
	job.FreshOnly = true
	cmd, err = d.BuildLaunchCommand(job, "/w", "/w/prompt.txt", "/w/agent.log", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cmd, "--conversation") || strings.Contains(cmd, testSessionID) {
		t.Fatalf("fresh-only job resumed: %s", cmd)
	}
}

func TestAgySessionCapture(t *testing.T) {
	const jsonID = "aaaaaaaa-2222-3333-4444-555555555555"
	const otherID = "bbbbbbbb-2222-3333-4444-555555555555"
	write := `mkdir -p "$HOME/.gemini/antigravity-cli/conversations"; : > "$HOME/.gemini/antigravity-cli/conversations/%s.db"; `
	for _, tc := range []struct {
		name, script, want string
	}{
		{"json conversation_id", `echo '{"response":"ok","conversation_id":"` + jsonID + `"}'`, jsonID},
		{"json beats directory", fmtScript(write, otherID) + `echo '{"conversation_id":"` + jsonID + `"}'`, jsonID},
		{"broken json, one new db", fmtScript(write, otherID) + `echo '{"conversation_id":'`, otherID},
		{"broken json, two new dbs", fmtScript(write, otherID) + fmtScript(write, jsonID) + `echo oops`, ""},
		{"conversation_id not on last line", `echo '{"conversation_id":"` + jsonID + `"}'; echo trailing`, ""},
		{"non-UUID id", `echo '{"conversation_id":"../../etc"}'`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSessionRun(t, "agy", "sleep 0.05\n"+tc.script+"\nexit 0\n", nil)
			job := resumeJob("agy")
			job.SessionID, job.SessionSource = "", ""
			ev := r.run(job)
			if ev.LaunchRecord != LaunchRecordOK || ev.LaunchMode != LaunchModeFresh || ev.SessionID != tc.want {
				log, _ := os.ReadFile(filepath.Join(r.runDir(job), "agent.log"))
				t.Fatalf("evidence: %+v\nlog: %s", ev, log)
			}
		})
	}
}

func fmtScript(format, id string) string { return strings.Replace(format, "%s", id, 1) + "\n" }

func TestAgyJSONResponse(t *testing.T) {
	for _, tc := range []struct {
		name, agent, tail, want string
		ok                      bool
	}{
		{"response", "agy", "noise\n{\"response\":\"line1\\nline2\",\"conversation_id\":\"x\"}\n", "line1\nline2", true},
		{"error field kept raw", "agy", `{"response":"x","error":"RESOURCE_EXHAUSTED"}`, "", false},
		{"no response", "agy", `{"conversation_id":"x"}`, "", false},
		{"plain text", "agy", "something failed", "", false},
		{"other agent", "claude", `{"response":"x"}`, "", false},
		{"not last line", "agy", "{\"response\":\"x\"}\ntrailing", "", false},
	} {
		got, ok := agyJSONResponse(tc.agent, tc.tail)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: got %q,%v want %q,%v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestAgyConversationIDQuotedInResponse(t *testing.T) {
	const real = "aaaaaaaa-2222-3333-4444-555555555555"
	const quoted = "bbbbbbbb-2222-3333-4444-555555555555"
	line := `{"response":"see \"conversation_id\": \"` + quoted + `\" above","conversation_id":"` + real + `"}`
	r := newSessionRun(t, "agy", "sleep 0.05\necho '"+line+"'\nexit 0\n", nil)
	job := resumeJob("agy")
	job.SessionID, job.SessionSource = "", ""
	if ev := r.run(job); ev.SessionID != real {
		t.Fatalf("session = %q, want %q", ev.SessionID, real)
	}
}

func TestAgyBuiltinResumeFallback(t *testing.T) {
	const freshID = "99999999-2222-3333-4444-555555555555"
	const otherID = "cccccccc-2222-3333-4444-555555555555"
	rej := func(id string) string { return `echo 'error: conversation "` + id + `" not found' >&2` }
	js := func(id string) string {
		return `echo '{"conversation_id":"` + id + `","status":"ERROR","response":"","num_turns":0,"finished_reason":"error"}'`
	}
	for _, tc := range []struct {
		name, resume string
		fallback     bool
		exit         string
	}{
		{"stderr line then json", rej(testSessionID) + "; " + js(testSessionID) + "; exit 1", true, "0"},
		{"json then stderr line", js(testSessionID) + "; " + rej(testSessionID) + "; exit 1", true, "0"},
		{"other id", rej(otherID) + "; " + js(otherID) + "; exit 1", false, "1"},
		{"exit 0", rej(testSessionID) + "; " + js(testSessionID) + "; exit 0", false, "0"},
		{"rejection three lines back", rej(testSessionID) + "; echo a; echo b; exit 1", false, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSessionRun(t, "agy", `case "$*" in *--conversation*) `+tc.resume+` ;; *) echo '{"conversation_id":"`+freshID+`","status":"OK","response":"x","num_turns":1}' ;; esac
`, nil)
			job := resumeJob("agy")
			ev := r.run(job)
			exit, _ := os.ReadFile(filepath.Join(r.runDir(job), "agent.exit"))
			if strings.TrimSpace(string(exit)) != tc.exit {
				t.Fatalf("agent.exit = %q, want %s", exit, tc.exit)
			}
			_, err := os.Stat(filepath.Join(r.runDir(job), "agent.resume-rejected.log"))
			if (err == nil) != tc.fallback {
				t.Fatalf("rejected log: %v, fallback=%v", err, tc.fallback)
			}
			if tc.fallback && (ev.LaunchMode != LaunchModeFallback || ev.SessionID != freshID) {
				t.Fatalf("evidence: %+v", ev)
			}
			if !tc.fallback && ev.SessionID == testSessionID {
				t.Fatalf("rejected ID recorded: %+v", ev)
			}
		})
	}
}

func TestSingleScanLineRunScriptUnchangedShape(t *testing.T) {
	d := resumeDriver(t, "codex", "linux", config.AgentConfig{})
	script := buildRunScript("/w", "/w/r", d, runPlan{claim: "c", command: "x", resume: true, fallbackCommand: "y", sessionID: testSessionID})
	if !strings.Contains(script, "awk 'NF { l = $0 } END { print l }'") || strings.Contains(script, "tail -n") {
		t.Fatalf("codex run.sh changed:\n%s", script)
	}
}

func TestAgyPrimaryCaptureSkipsZeroTurnError(t *testing.T) {
	const id = "aaaaaaaa-2222-3333-4444-555555555555"
	for _, tc := range []struct{ name, line, want string }{
		{"zero turns", `{"conversation_id":"` + id + `","status":"ERROR","num_turns":0}`, ""},
		{"later turns", `{"conversation_id":"` + id + `","status":"ERROR","num_turns":3}`, id},
		{"ok", `{"conversation_id":"` + id + `","status":"OK","num_turns":0}`, id},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSessionRun(t, "agy", "sleep 0.05\necho '"+tc.line+"'\nexit 1\n", nil)
			job := resumeJob("agy")
			job.SessionID, job.SessionSource = "", ""
			if ev := r.run(job); ev.SessionID != tc.want {
				t.Fatalf("session = %q, want %q", ev.SessionID, tc.want)
			}
		})
	}
}
