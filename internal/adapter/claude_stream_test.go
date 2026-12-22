package adapter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type obj = map[string]any

// ev builds one event line. Go sorts the keys, so `type` is not the first one.
func ev(typ string, fields obj) string {
	if fields == nil {
		fields = obj{}
	}
	fields["type"], fields["session_id"] = typ, "s1"
	b, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func assistantEv(id, parent string, blocks ...obj) string {
	f := obj{"message": obj{"id": id, "content": blocks}}
	if parent != "" {
		f["parent_tool_use_id"] = parent
	}
	return ev("assistant", f)
}

func textBlock(s string) obj  { return obj{"type": "text", "text": s} }
func thinkBlock(s string) obj { return obj{"type": "thinking", "thinking": s} }
func toolBlock(name string, input obj) obj {
	return obj{"type": "tool_use", "name": name, "input": input}
}
func toolResultEv(content any, isError bool) string {
	return ev("user", obj{"message": obj{"content": []obj{{"type": "tool_result", "content": content, "is_error": isError}}}})
}
func deltaEv(parent string, index int, kind, key, val string) string {
	f := obj{"event": obj{"type": "content_block_delta", "index": index, "delta": obj{"type": kind, key: val}}}
	if parent != "" {
		f["parent_tool_use_id"] = parent
	}
	return ev("stream_event", f)
}
func resultEv(result string, isError bool, errs ...string) string {
	f := obj{"is_error": isError}
	if result != "" {
		f["result"] = result
	}
	if len(errs) > 0 {
		f["errors"] = errs
	}
	return ev("result", f)
}
func logOf(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

func TestRenderClaudeStream(t *testing.T) {
	toolStart := ev("stream_event", obj{"event": obj{"type": "content_block_start", "index": 1,
		"content_block": obj{"type": "tool_use", "name": "Read"}}})
	for _, tc := range []struct{ name, in, want string }{
		{"partial then confirmed", logOf(deltaEv("", 0, "text_delta", "text", "hel"), deltaEv("", 0, "text_delta", "text", "lo"),
			assistantEv("m1", "", textBlock("hello")), resultEv("hello", false)), "hello\n"},
		{"in progress", logOf(ev("system", obj{"subtype": "init"}), deltaEv("", 0, "text_delta", "text", "hel"), `{"type":"assist`), "hel\n"},
		{"tool and stderr", logOf("[claude-code:x] warning", assistantEv("m1", "", toolBlock("Bash", obj{"command": "ls"})),
			toolResultEv("a\nb", false), toolResultEv([]obj{{"type": "text", "text": "bad"}, {"type": "image"}}, true)),
			"[claude-code:x] warning\n[tool] Bash: ls\n[result] a\nb\n[error] bad\n[image]\n"},
		{"tool names", logOf(toolStart, deltaEv("", 2, "input_json_delta", "partial_json", `{"secret"`)), "[tool] Read …\n[tool] …\n"},
		{"parallel blocks", logOf(deltaEv("", 0, "text_delta", "text", "one"), deltaEv("p", 0, "text_delta", "text", "sub"),
			assistantEv("m1", "", textBlock("one!"))), "one!\nsub\n"},
		{"thinking", logOf(assistantEv("m1", "", thinkBlock("")), assistantEv("m1", "", thinkBlock("why"))), "[thinking] why\n"},
		{"unknown event", logOf(ev("rate_limit_event", nil), ev("new_thing", nil), assistantEv("m1", "", textBlock("x"))), "x\n"},
		{"errors only", logOf(resultEv("", true, "Reached maximum number of turns (1)", "more")),
			"[error] Reached maximum number of turns (1)\nmore\n"},
		{"error repeats answer", logOf(assistantEv("m1", "", textBlock("boom")), resultEv("boom", true)), "boom\n[error] boom\n"},
		{"multi block answer", logOf(assistantEv("m1", "", textBlock("a")), assistantEv("m1", "", textBlock("b")),
			assistantEv("s", "p", textBlock("sub")), resultEv("ab", false)), "a\nb\nsub\n"},
		{"different result", logOf(assistantEv("m1", "", textBlock("a")), resultEv("final", false)), "a\nfinal\n"},
	} {
		got, ok := renderClaudeStream(tc.in, false)
		if !ok || got != tc.want {
			t.Errorf("%s: got %q (%v), want %q", tc.name, got, ok, tc.want)
		}
	}

	long := strings.Repeat("あ", 600)
	got, _ := renderClaudeStream(logOf(assistantEv("m", "", toolBlock("Bash", obj{"command": long})),
		toolResultEv(strings.Repeat("line\n", 50), false), toolResultEv(long+long, false)), false)
	for _, want := range []string{strings.Repeat("あ", claudeToolArgRunes) + "…\n", "(30 lines, ", "bytes omitted)"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if !utf8.ValidString(got) || strings.Count(got, "line\n") != claudeToolResultLines {
		t.Errorf("tool result was not limited: %q", got)
	}
}

func TestRenderClaudeStreamTruncated(t *testing.T) {
	huge := toolResultEv(strings.Repeat("x", 550<<10), false)
	for name, after := range map[string]string{
		"nothing": "\n", "partial": "\n" + `{"type":"ass`, "exit": "\nEXIT:0\n", "no newline": "",
		"partial with exit": "\n" + `{"type":"assEXIT:1` + "\n",
	} {
		full := strings.Repeat("y", 50<<10) + "\n" + huge + after
		got, ok := renderClaudeStream(full[len(full)-claudeLiveReadBytes:], true)
		if !ok || strings.Contains(got, `{"`) || strings.Contains(got, "xxx") || !strings.Contains(got, claudeOmittedPartialLine) {
			t.Errorf("%s: %v %.200q", name, ok, got)
		}
		if name == "exit" && !strings.Contains(got, "EXIT:0") {
			t.Errorf("%s lost EXIT: %q", name, got)
		}
	}
	if _, ok := renderClaudeStream(`{"type":"system","sub`+"\n", false); ok {
		t.Error("an unfinished init line is not a stream log")
	}
	if got := stripClaudeFragment(`{"type":"system","sub` + "\n"); strings.Contains(got, `{"`) {
		t.Errorf("unfinished init line shown: %q", got)
	}
	// A cut first line that happens to be a whole event is used.
	if got, _ := renderClaudeStream(logOf(assistantEv("m", "", textBlock("kept"))), true); got != "kept\n" {
		t.Errorf("whole first line: %q", got)
	}
	// A large text log loses only its cut first line.
	body := strings.Repeat("text line\n", 100) + `{"type":"example"}` + "\n"
	if got, _ := renderClaudeStream("cut\n"+body, true); got != claudeOmittedPartialLine+"\n"+body {
		t.Errorf("text log changed: %q", got)
	}
}

func TestClaudeReport(t *testing.T) {
	const limit = "You've hit your session limit · resets 3pm (Asia/Tokyo)"
	noise := toolResultEv("API Error: 429 rate limit", false)
	for _, tc := range []struct{ name, in, want string }{
		{"same as text output", logOf(noise, ev("rate_limit_event", nil), resultEv(limit, true)), limit},
		{"last result wins, stderr stays after", logOf("[warn]", resultEv("old", false), resultEv("new\nanswer", false), "EXIT:0"),
			"[warn]\nnew\nanswer\nEXIT:0"},
		{"errors", logOf(resultEv("", true, "Reached maximum number of turns (1)")), "Reached maximum number of turns (1)"},
		{"no result", logOf(noise, assistantEv("m", "", textBlock("429")), "No such thing", `{"type":"x`, ""), "No such thing"},
		{"text log", "plain\nAPI Error: 429 x\n", "plain\nAPI Error: 429 x"},
		{"text log with JSON answer", `{"type":"x"}` + "\n", `{"type":"x"}`},
	} {
		if got := claudeReport(tc.in); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The result line is longer than the report limit and is parsed before the cut.
func TestClaudeEvidenceLargeResult(t *testing.T) {
	answer := strings.Repeat("長", 20<<10)
	for _, os := range []string{"linux", "windows"} {
		t.Run(os, func(t *testing.T) {
			fake := NewFakeTransport()
			raw := logOf(resultEv(answer, false), "EXIT:3")
			if os == "linux" {
				fake.OnContains("tail -n", CommandResult{Stdout: raw}, nil)
			} else {
				fake.OnContains(`agent.log' -Encoding UTF8 -Tail`, CommandResult{Stdout: strings.ReplaceAll(raw, "\n", "\r\n")}, nil)
			}
			a := NewSSHAdapter(&config.Config{Hosts: map[string]config.HostConfig{
				"h": {Transport: "ssh", OS: os, WorkdirRoot: "/w"},
			}}, SSHAdapterOptions{Transport: fake})
			got, err := a.CollectEvidence(context.Background(), &store.Job{ID: 1, Agent: "claude", Host: "h", Workdir: "/w"})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.FinalReport) > 16<<10 || len(got.FinalReport) < 15<<10 || !utf8.ValidString(got.FinalReport) ||
				strings.Contains(got.FinalReport, `"result"`) {
				t.Fatalf("report len %d: %.80q", len(got.FinalReport), got.FinalReport)
			}
			if os == "windows" && (!strings.HasSuffix(got.FinalReport, "長\nEXIT:3") || got.ExitCode != 3) {
				t.Fatalf("EXIT must stay after the answer and be read: %d %q", got.ExitCode, got.FinalReport[len(got.FinalReport)-20:])
			}
		})
	}
}

func TestClaudeJobLogLimits(t *testing.T) {
	line := assistantEv("m", "", textBlock(strings.Repeat("語", 100)))
	raw := strings.Repeat(line+"\n", 2000) // over 512KiB
	job := &store.Job{ID: 42, Agent: " Claude ", Host: "h", Workdir: "/w"}
	check := func(t *testing.T, a *SSHAdapter, job *store.Job, maxBytes int) {
		t.Helper()
		got, err := a.ReadJobLog(context.Background(), job, LogStreamStdout, maxBytes)
		if err != nil || !got.Available || !got.Truncated || len(got.Content) > maxBytes || len(got.Content) == 0 ||
			strings.Contains(got.Content, `"session_id"`) || !utf8.ValidString(got.Content) || got.SizeBytes != int64(len(raw)) {
			t.Fatalf("max %d: len %d size %d err %v", maxBytes, len(got.Content), got.SizeBytes, err)
		}
	}
	for _, maxBytes := range []int{1000, 600 << 10} {
		tail := raw[len(raw)-min(len(raw), max(maxBytes, claudeLiveReadBytes)):]
		for _, os := range []string{"linux", "windows"} {
			fake := NewFakeTransport()
			stdout := fmt.Sprintf("TAIL %d 1\n%s\n%s OK\n", len(raw), tail, noFollowEndMarker)
			if os == "windows" {
				stdout = fmt.Sprintf("TAIL|%d|False|%s", len(raw), base64.StdEncoding.EncodeToString([]byte(tail)))
			}
			fake.SetDefault(CommandResult{Stdout: stdout}, nil)
			check(t, NewSSHAdapter(&config.Config{Hosts: map[string]config.HostConfig{
				"h": {Transport: "ssh", OS: os, WorkdirRoot: "/w"},
			}}, SSHAdapterOptions{Transport: fake}), job, maxBytes)
		}
		if runtime.GOOS == "linux" {
			wd := t.TempDir()
			local := &store.Job{ID: 42, Agent: "claude", Host: "h", Workdir: wd}
			rel, err := linuxRunDir("", local)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(wd, rel), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wd, rel, logFileName), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			check(t, NewSSHAdapter(&config.Config{Hosts: map[string]config.HostConfig{
				"h": {Transport: "local", OS: "linux", WorkdirRoot: wd},
			}}, SSHAdapterOptions{Transport: NewLocalTransport(LocalTransportOptions{})}), local, maxBytes)
		}
	}
}

// A running claude job's log grows with each step, and the finished one yields the answer.
func TestClaudeLiveOutput(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	script := `wait_for() { while [ ! -e "$FAKE_STATE/$1" ]; do sleep 0.02; done; }
cat <<'QF'
` + assistantEv("m1", "", toolBlock("Bash", obj{"command": "make"})) + `
QF
wait_for one
cat <<'QF'
` + assistantEv("m2", "", textBlock("halfway")) + `
QF
wait_for two
cat <<'QF'
` + resultEv("all done", false) + `
QF
`
	r := newSessionRun(t, "claude", script, nil)
	job := resumeJob("claude")
	job.SessionID, job.SessionSource = "", ""
	ctx := context.Background()
	if _, err := r.a.Launch(ctx, job, nil); err != nil {
		t.Fatal(err)
	}
	waitLog := func(want string) string {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			got, err := r.a.ReadJobLog(ctx, job, LogStreamStdout, 64<<10)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(got.Content, want) {
				if strings.Contains(got.Content, `"session_id"`) {
					t.Fatalf("raw JSON shown: %q", got.Content)
				}
				return got.Content
			}
			if time.Now().After(deadline) {
				t.Fatalf("no %q in %q", want, got.Content)
			}
		}
	}
	release := func(name string) {
		if err := os.WriteFile(filepath.Join(r.state, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if first := waitLog("[tool] Bash: make"); strings.Contains(first, "halfway") {
		t.Fatalf("early: %q", first)
	}
	release("one")
	waitLog("halfway")
	release("two")
	waitForStatus(t, ctx, r.a, job, StateExited, 10*time.Second)
	got, err := r.a.CollectEvidence(ctx, job)
	if err != nil || !strings.HasSuffix(got.FinalReport, "all done") || strings.Contains(got.FinalReport, "halfway") {
		t.Fatalf("report %q, %v", got.FinalReport, err)
	}
}

func TestClaudeBuiltinResumeFallback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	reject := `echo "No conversation found with session ID: ` + testSessionID + `" >&2; echo '` + resultEv("", true, "No conversation found") + `'; exit 1`
	for _, tc := range []struct {
		name, resume string
		fallback     bool
	}{
		{"accepted", "echo '" + resultEv("resumed", false) + "'", false},
		{"rejected", reject, true},
		{"rate limit", "echo '" + resultEv("API Error: 429 x", true) + "'; exit 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSessionRun(t, "claude", `printf '%s\n' "$@" >> "$FAKE_STATE/args"
case "$*" in *--resume*) `+tc.resume+` ;; *) echo '`+resultEv("fresh", false)+`' ;; esac
`, nil)
			job := resumeJob("claude")
			got := r.run(job)
			args, _ := os.ReadFile(filepath.Join(r.state, "args"))
			if !strings.Contains(string(args), "--resume\n"+testSessionID) || !strings.Contains(string(args), "stream-json") {
				t.Fatalf("args = %q", args)
			}
			if (got.LaunchMode == LaunchModeFallback) != tc.fallback {
				t.Fatalf("evidence: %+v", got)
			}
		})
	}
}
