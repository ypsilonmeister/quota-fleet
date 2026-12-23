package adapter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

var testLimits = AttemptLogLimits{Raw: 1 << 20, Output: 1 << 20}

func localAttempt(t *testing.T) (*config.Config, AttemptLogRequest, string) {
	t.Helper()
	wd := t.TempDir()
	cfg := &config.Config{Hosts: map[string]config.HostConfig{"h": {Transport: "local"}}}
	run := filepath.Join(wd, ".fleet", "runs", "5")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	return cfg, AttemptLogRequest{JobID: 5, Host: "h", Workdir: wd, Nonce: "ab12", Fenced: true, Stream: LogStreamStdout}, run
}

func write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadAttemptLogStatesAndPaths(t *testing.T) {
	ctx := context.Background()
	cfg, req, run := localAttempt(t)
	log := filepath.Join(run, "attempts", "ab12", "agent.log")
	expect := func(what, state, reason string) AttemptLogResult {
		t.Helper()
		res := ReadAttemptLog(ctx, cfg, nil, req, testLimits, nil)
		if res.State != state || res.Reason != reason {
			t.Errorf("%s: %s/%s, want %s/%s", what, res.State, res.Reason, state, reason)
		}
		return res
	}
	expect("no file", AttemptLogMissing, "")
	write(t, filepath.Join(run, "agent.log"), "run dir\n")
	expect("fenced ignores the run dir", AttemptLogMissing, "")
	req.Fenced = false
	expect("run dir not allowed", AttemptLogNotRecorded, "ambiguous_attempt")
	req.AllowRunDir = true
	if res := expect("run dir", AttemptLogIncluded, ""); res.Content != "run dir\n" {
		t.Error(res.Content)
	}
	write(t, filepath.Join(run, "attempt-ab12", "agent.log"), "attempt dir\n")
	if res := expect("attempt dir", AttemptLogIncluded, ""); res.Content != "attempt dir\n" {
		t.Error(res.Content)
	}
	req.Fenced = true
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(run, "agent.log"), log); err != nil {
		t.Fatal(err)
	}
	expect("link", AttemptLogDenied, "symlink")
	os.Remove(log)
	if err := syscall.Mkfifo(log, 0o600); err != nil {
		t.Fatal(err)
	}
	expect("fifo", AttemptLogDenied, "not_regular")
	os.Remove(log)
	write(t, log, "ok\n")
	expect("file", AttemptLogIncluded, "")

	req.Stream = LogStreamStderr
	expect("linux stderr", AttemptLogNotApplicable, "merged_into_stdout")
	req.Stream = LogStreamStdout
	req.Nonce = "../x"
	expect("nonce", AttemptLogDenied, "invalid_identifier")
	req.Nonce = "ab12"
	req.RepoPath = "/secret/repo"
	cfg.Hosts["h"] = config.HostConfig{Transport: "local", DenyPaths: []string{"/secret"}}
	expect("repo_path denied", AttemptLogDenied, "deny_paths")
	req.RepoPath = ""
	cfg.Hosts["h"] = config.HostConfig{Transport: "local", DenyPaths: []string{filepath.Dir(log)}}
	expect("log path denied", AttemptLogDenied, "deny_paths")
	req.Host = "gone"
	expect("host", AttemptLogDenied, "host_not_configured")
}

func TestReadAttemptLogChecksTheEndpointFirst(t *testing.T) {
	host := config.HostConfig{Transport: "ssh", SSH: "u@h", OS: "linux"}
	cfg := &config.Config{Hosts: map[string]config.HostConfig{"h": host}}
	binding := func(b launchBinding) (string, string) {
		raw, _ := json.Marshal(b)
		return string(raw), endpointFingerprint(config.HostConfig{Transport: b.Transport, SSH: b.SSH, OS: b.OS}, b.Workdir)
	}
	good := launchBinding{Transport: "ssh", SSH: "u@h", OS: "linux", Workdir: "/w"}
	transport := NewFakeTransport()
	read := func(raw, fp string) AttemptLogResult {
		return ReadAttemptLog(context.Background(), cfg, transport, AttemptLogRequest{JobID: 1, Host: "h", Workdir: "/w",
			Nonce: "ab", Fenced: true, Stream: LogStreamStdout, BindingJSON: raw, EndpointFP: fp}, testLimits, nil)
	}
	for _, change := range []func(*launchBinding){
		func(b *launchBinding) { b.Transport = "" },
		func(b *launchBinding) { b.SSH = "u@other" },
		func(b *launchBinding) { b.OS = "windows" },
		func(b *launchBinding) { b.Transport, b.SSH = "local", "" },
	} {
		b := good
		change(&b)
		// The fingerprint is rewritten together with the binding.
		raw, fp := binding(b)
		if res := read(raw, fp); res.State != AttemptLogDenied || res.Reason != "endpoint_changed" {
			t.Errorf("%+v: %+v", b, res)
		}
	}
	raw, fp := binding(good)
	for _, bad := range [][2]string{{"{", fp}, {raw, ""}, {raw, "0000"}} {
		if res := read(bad[0], bad[1]); res.Reason != "binding_invalid" {
			t.Errorf("%v: %+v", bad, res)
		}
	}
	if n := len(transport.Calls()); n != 0 {
		t.Fatalf("%d transport calls for refused bindings", n)
	}

	proxy := "nc %h %p"
	host.ProxyCommand = &proxy
	cfg.Hosts["h"] = host
	if res := read(raw, fp); res.Reason != "proxy_unsupported" || len(transport.Calls()) != 0 {
		t.Errorf("proxy: %+v", res)
	}
	host.ProxyCommand = nil
	cfg.Hosts["h"] = host
	moved := good
	moved.Workdir = "/elsewhere"
	transport.SetDefault(CommandResult{Stdout: "MISSING\n"}, nil)
	movedRaw, movedFP := binding(moved)
	if res := read(movedRaw, movedFP); res.State != AttemptLogMissing || len(res.Notes) != 1 || res.Notes[0] != "workdir_drift" {
		t.Errorf("drift: %+v", res)
	}
	if res := read("", ""); len(res.Notes) != 1 || res.Notes[0] != "endpoint_unverified" {
		t.Errorf("no binding: %+v", res)
	}
	for status, reason := range map[string]string{"LINK": "symlink", "DIR": "not_regular", "OTHER": "not_regular", "CHANGED": "changed_during_read"} {
		transport.SetDefault(CommandResult{Stdout: status + "\n"}, nil)
		if res := read(raw, fp); res.State != AttemptLogDenied || res.Reason != reason {
			t.Errorf("%s: %+v", status, res)
		}
	}
	transport.SetDefault(CommandResult{ExitCode: 255}, nil)
	if res := read(raw, fp); res.State != AttemptLogReadFailed || res.Reason != "remote_exit" {
		t.Errorf("ssh failure: %+v", res)
	}

	cfg.Hosts["h"] = config.HostConfig{Transport: "ssh", SSH: "u@h", OS: "windows"}
	transport.SetDefault(CommandResult{Stdout: "TAIL|3|false|" + base64.StdEncoding.EncodeToString([]byte("err"))}, nil)
	res := ReadAttemptLog(context.Background(), cfg, transport, AttemptLogRequest{JobID: 1, Host: "h", Workdir: `C:\w`,
		Nonce: "ab", Stream: LogStreamStderr}, testLimits, nil)
	if res.State != AttemptLogIncluded || res.Content != "err" {
		t.Errorf("windows stderr: %+v", res)
	}
}

func mask(s string) string { return strings.ReplaceAll(s, "SECRETVALUE", "[X]") }

func TestReadAttemptLogLimits(t *testing.T) {
	cfg, req, run := localAttempt(t)
	log := filepath.Join(run, "attempts", "ab12", "agent.log")
	write(t, log, "first SECRETVALUE\nsecond SECRETVALUE\nthird\n")
	for n := 1; n < 60; n++ {
		for _, limits := range []AttemptLogLimits{{Raw: n, Output: 1000}, {Raw: 1000, Output: n}} {
			res := ReadAttemptLog(context.Background(), cfg, nil, req, limits, mask)
			if strings.Contains(res.Content, "VALUE") || len(res.Content) > limits.Output {
				t.Fatalf("%+v: %q", limits, res.Content)
			}
		}
	}
	write(t, log, strings.Repeat("a", 100))
	if res := ReadAttemptLog(context.Background(), cfg, nil, req, AttemptLogLimits{Raw: 10, Output: 10}, nil); res.Reason != "no_line_boundary" {
		t.Errorf("%+v", res)
	}
	if err := os.Truncate(log, 100<<20); err != nil {
		t.Fatal(err)
	}
	res := ReadAttemptLog(context.Background(), cfg, nil, req, AttemptLogLimits{Raw: 4096, Output: 1024}, nil)
	if res.SizeBytes != 100<<20 || res.RawBytes > 4096 || !res.RawTruncated {
		t.Errorf("sparse: %d %d %v", res.SizeBytes, res.RawBytes, res.RawTruncated)
	}
}

func TestClaudeFilterRunsBeforeCuts(t *testing.T) {
	ev := func(body string) string { return `{"session_id":"s",` + body + "}" }
	long := strings.Repeat("a", claudeToolArgRunes-5) + "SECRETVALUE"
	result := strings.Repeat("b", claudeToolResultBytes-5) + "SECRETVALUE"
	stream := strings.Join([]string{
		ev(`"type":"assistant","message":{"id":"1","content":[{"type":"text","text":"a SECRETVALUE"},{"type":"thinking","thinking":"SECRETVALUE"},{"type":"tool_use","name":"SECRETVALUE","input":{"command":"` + long + `"}}]}`),
		ev(`"type":"user","message":{"content":[{"type":"tool_result","content":"` + result + `"}]}`),
		"plain SECRETVALUE",
		ev(`"type":"result","is_error":true,"errors":["SECRETVALUE"]`),
		ev(`"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"SECRET"}}`),
		ev(`"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"VALUE"}}`),
	}, "\n")
	for _, tc := range []struct {
		raw       string
		truncated bool
	}{{stream, false}, {"x\nplain SECRETVALUE", true}} {
		out, ok := renderClaudeStreamFiltered(tc.raw, tc.truncated, mask)
		if !ok || strings.Contains(out, "SECRE") {
			t.Errorf("%v: %q", ok, out)
		}
	}
}
