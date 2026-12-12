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
	if d.Resume != "" {
		t.Fatalf("agy resume must stay off until the rejection form is verified: %q", d.Resume)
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
