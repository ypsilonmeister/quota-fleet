package adapter

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// shTransport runs the remote Linux command with the local sh.
type shTransport struct{}

func (shTransport) Run(ctx context.Context, _ config.HostConfig, cmd string) (CommandResult, error) {
	var out, errOut bytes.Buffer
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	c.Stdout, c.Stderr = &out, &errOut
	err := c.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return CommandResult{ExitCode: exit.ExitCode(), Stdout: out.String(), Stderr: errOut.String()}, nil
	}
	return CommandResult{Stdout: out.String(), Stderr: errOut.String()}, err
}

func TestWriteFileNoFollow(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	for name, newWriter := range map[string]func(string) NoFollowWriter{
		"local": func(wd string) NoFollowWriter { return NewLocalFileAccess(wd) },
		"linux": func(wd string) NoFollowWriter {
			return &linuxFileAccess{transport: shTransport{}, workdir: wd}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			wd, outside := filepath.Join(t.TempDir(), "work dir's"), t.TempDir()
			if err := os.Mkdir(wd, 0o755); err != nil {
				t.Fatal(err)
			}
			w := newWriter(wd)
			const rel = ".qf-chain/run/design.md"
			full := filepath.Join(wd, rel)
			// Larger than one remote chunk, with bytes a shell would interpret.
			data := bytes.Repeat([]byte("a'$(x)\n\x00"), 20000)
			for range 2 {
				if err := w.WriteFileNoFollow(ctx, rel, data); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := os.ReadFile(full); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("content: %d bytes, %v", len(got), err)
			}
			if entries, _ := os.ReadDir(filepath.Dir(full)); len(entries) != 1 {
				t.Fatalf("temporary files remain: %v", entries)
			}

			target := filepath.Join(outside, "design.md")
			_ = os.Remove(full)
			if err := os.Symlink(target, full); err != nil {
				t.Fatal(err)
			}
			if err := w.WriteFileNoFollow(ctx, rel, []byte("x")); !errors.Is(err, ErrWriteRefused) {
				t.Fatalf("file link: %v", err)
			}
			_ = os.RemoveAll(filepath.Dir(full))
			if err := os.Symlink(outside, filepath.Dir(full)); err != nil {
				t.Fatal(err)
			}
			if err := w.WriteFileNoFollow(ctx, rel, []byte("x")); !errors.Is(err, ErrWriteRefused) {
				t.Fatalf("directory link: %v", err)
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("wrote through a link: %v", err)
			}
			if err := w.WriteFileNoFollow(ctx, "../escape", []byte("x")); !errors.Is(err, ErrNotRelative) {
				t.Fatalf("escape: %v", err)
			}
		})
	}
}
