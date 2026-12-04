package adapter

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestJobLogLinuxTail(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	wd := t.TempDir()
	job := &store.Job{ID: 42, ClaimedBy: "tracked", LaunchTracked: true}
	rel, err := linuxRunDir("", job)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(wd, rel)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(rel+"/"+logFileName, "/")
	logPath := filepath.Join(dir, logFileName)
	marker := "\n" + noFollowEndMarker + " OK"
	raw := "start日本語" + marker + "\r\n\x00end"
	const remaining = "語" + "\n" + noFollowEndMarker + " OK\nend"
	limit := len("語"+marker+"\r\n\x00end") + 1 // starts inside the preceding rune
	if err := os.WriteFile(logPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	assertTail := func(t *testing.T, got JobLogChunk, err error) {
		t.Helper()
		if err != nil || !got.Available || !got.Truncated || got.Content != remaining ||
			got.SizeBytes != int64(len(raw)) || got.ModTime.IsZero() {
			t.Fatalf("tail = %+v, %v", got, err)
		}
	}
	ctx := context.Background()
	l := newLinuxLauncher(NewLocalTransport(LocalTransportOptions{}), nil, 0, 0)
	got, err := l.readJobLog(ctx, config.HostConfig{}, wd, job, LogStreamStdout, limit)
	assertTail(t, got, err)
	for _, interpreter := range []string{"python3", "perl"} {
		t.Run(interpreter, func(t *testing.T) {
			if _, err := exec.LookPath(interpreter); err != nil {
				t.Skip(err)
			}
			// Appending during the remote read should not invalidate its bounded snapshot.
			script := linuxNoFollowReadScript(wd, parts, int64(limit), linuxNoFollowOptions{
				interp: interpreter, tail: true, afterRead: "printf later >> agent.log",
			})
			stdout, err := exec.Command("sh", "-c", script).Output()
			if err != nil {
				t.Fatal(err)
			}
			got, err := parseLinuxJobLog(string(stdout), limit)
			assertTail(t, got, err)
			if err := os.Truncate(logPath, int64(len(raw))); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestJobLogRejectsNonRegularLinuxPaths(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux")
	}
	wd := t.TempDir()
	parts := []string{".fleet", "runs", "7", logFileName}
	dir := filepath.Join(wd, filepath.Join(parts[:3]...))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, logFileName)
	outside := t.TempDir()
	outsideLog := filepath.Join(outside, logFileName)
	if err := os.WriteFile(outsideLog, []byte("unrelated output"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertAbsent := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		got, err, _ := readLocalJobLog(ctx, wd, parts, 64)
		if err != nil || got.Available {
			t.Fatalf("local got %+v, %v", got, err)
		}
		script := linuxNoFollowReadScript(wd, parts, 64, linuxNoFollowOptions{tail: true})
		out, err := exec.CommandContext(ctx, "sh", "-c", script).Output()
		if err != nil {
			t.Fatal(err)
		}
		got, err = parseLinuxJobLog(string(out), 64)
		if err != nil || got.Available {
			t.Fatalf("remote got %+v, %v", got, err)
		}
	}
	assertAbsent()
	if err := exec.Command("mkfifo", logPath).Run(); err != nil {
		t.Fatal(err)
	}
	assertAbsent()
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideLog, logPath); err != nil {
		t.Fatal(err)
	}
	assertAbsent()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	assertAbsent()
}

func TestJobLogWindowsProtocol(t *testing.T) {
	payload := "\r\nline\x00"
	wire := "TAIL|123|True|" + base64.StdEncoding.EncodeToString([]byte(payload)) + "\r\n"
	chunk, err := parseWindowsJobLog(wire, 16)
	if err != nil || !chunk.Available || !chunk.HasStderr || !chunk.Truncated ||
		chunk.SizeBytes != 123 || chunk.Content != "\nline" {
		t.Fatalf("got %+v, %v", chunk, err)
	}
	for _, status := range []string{"MISSING", "LINK", "DIR", "OTHER", "CHANGED"} {
		chunk, err := parseWindowsJobLog(status, 16)
		if err != nil || chunk.Available {
			t.Fatalf("%s: %+v, %v", status, chunk, err)
		}
	}
}

func TestJobLogWindowsLauncher(t *testing.T) {
	const limit = 256 * 1024
	tr := NewFakeTransport()
	tr.SetDefault(CommandResult{Stdout: "TAIL|300000|True|" +
		base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", limit)))}, nil)
	a := NewSSHAdapter(&config.Config{Hosts: map[string]config.HostConfig{
		"windows": {OS: "windows", Transport: "ssh"},
	}}, SSHAdapterOptions{Transport: tr})
	job := &store.Job{ID: 7, Host: "windows", Workdir: `C:\work`, ClaimedBy: "tracked", LaunchTracked: true}
	got, err := a.ReadJobLog(context.Background(), job, LogStreamStderr, limit)
	if err != nil || !got.Available || !got.Truncated || !got.HasStderr || len(got.Content) != limit {
		t.Fatalf("Windows log size=%d available=%t truncated=%t stderr=%t err=%v", len(got.Content), got.Available, got.Truncated, got.HasStderr, err)
	}
	calls := tr.Calls()
	if len(calls) != 1 {
		t.Fatalf("transport calls=%d", len(calls))
	}
	script := calls[0].Command
	for _, want := range []string{
		"OpenReparsePoint = 0x00200000", "ShareRead | ShareWrite | ShareDelete",
		"OpenReparsePoint | BackupSemantics, keep, out err)", // pinned directory chain
		"GetFileType(probe) == FileTypeDisk", "fs.Seek(", "Convert.ToBase64String(",
		"ai.IdxHigh != fi.IdxHigh", attemptDirName(job), errLogFileName,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("Windows command lacks %q", want)
		}
	}
	if strings.Count(script, errLogFileName) != 2 || len(script) > 8000 {
		t.Errorf("expected separate stderr read and probe in a bounded Windows command")
	}
}
