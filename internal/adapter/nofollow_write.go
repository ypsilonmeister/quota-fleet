package adapter

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// NoFollowWriter writes a regular file below the workdir without following symbolic
// links (Issue #104: a resume copies verified report files into .qf-chain/<new_run_id>/).
// Every directory between the workdir and the file is created when missing and must not
// be a symbolic link; the file is written to a temporary name in its directory and
// renamed into place, and an existing link or directory at the final name is refused.
type NoFollowWriter interface {
	WriteFileNoFollow(ctx context.Context, relPath string, data []byte) error
}

// ErrWriteRefused is returned when a path component is a link, or not a directory/file.
var ErrWriteRefused = errors.New("write refused: path contains a symbolic link or a non-regular file")

// WorkdirFileAccessProvider builds a FileAccess scoped to an explicit host and workdir
// (the workspace of a chain definition), without a job.
type WorkdirFileAccessProvider interface {
	FileAccessForWorkdir(hostName, workdir string) (FileAccess, error)
}

// FileAccessForWorkdir implements WorkdirFileAccessProvider.
func (a *SSHAdapter) FileAccessForWorkdir(hostName, workdir string) (FileAccess, error) {
	host, err := a.lookupHost(hostName)
	if err != nil {
		return nil, err
	}
	if isLocalTarget(a.transport, host) {
		return newLocalFileAccess(workdir, host.DenyPaths), nil
	}
	return NewRemoteFileAccess(a.transport, host, workdir)
}

// WriteFileNoFollow implements NoFollowWriter on the local filesystem.
func (l *LocalFileAccess) WriteFileNoFollow(ctx context.Context, relPath string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parts, err := relComponents(relPath)
	if err != nil {
		return err
	}
	wd := strings.TrimSpace(l.workdir)
	if wd == "" {
		return ErrEmptyWorkdir
	}
	full := filepath.Join(append([]string{wd}, parts...)...)
	if len(l.denyPaths) > 0 && isPathDenied(full, l.denyPaths) {
		return fmt.Errorf("%w: %s", ErrDeniedPath, relPath)
	}
	cur := wd
	for _, p := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, p)
		info, err := os.Lstat(cur)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := os.Mkdir(cur, 0o755); err != nil {
				return err
			}
		case err != nil:
			return err
		case info.Mode()&os.ModeSymlink != 0 || !info.IsDir():
			return fmt.Errorf("%w: %s", ErrWriteRefused, relPath)
		}
	}
	if info, err := os.Lstat(full); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", ErrWriteRefused, relPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), "."+parts[len(parts)-1]+".qf-tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, full); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// linuxWriteChunk is the raw bytes carried by one remote command (kept well below the
// per-argument limit of a shell command line).
const linuxWriteChunk = 48 << 10

// WriteFileNoFollow implements NoFollowWriter on a Linux host. Each command enters the
// directories below the workdir with `[ -L ]` checks and `cd -P` (creating missing ones),
// requires `env pwd -P` to be the expected physical path, and then appends one base64
// chunk to a temporary file; the last command renames it over the final name after
// refusing a link or directory there. Windows hosts are not supported.
func (f *linuxFileAccess) WriteFileNoFollow(ctx context.Context, relPath string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parts, err := relComponents(relPath)
	if err != nil {
		return err
	}
	wd := strings.TrimSpace(f.workdir)
	if wd == "" {
		return ErrEmptyWorkdir
	}
	if len(f.host.DenyPaths) > 0 && isPathDenied(joinRemotePath(wd, strings.Join(parts, "/")), f.host.DenyPaths) {
		return fmt.Errorf("%w: %s", ErrDeniedPath, relPath)
	}
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	name := parts[len(parts)-1]
	tmp := "." + name + ".qf-tmp-" + hex.EncodeToString(nonce[:])
	var enter strings.Builder
	fmt.Fprintf(&enter, "cd %s || exit 40; ", shellPath(wd))
	enter.WriteString(`e=$(env pwd -P); `)
	for _, d := range parts[:len(parts)-1] {
		q := shellQuote(d)
		fmt.Fprintf(&enter, `[ -L %[1]s ] && exit 61; if [ -e %[1]s ]; then [ -d %[1]s ] || exit 61; else mkdir %[1]s || exit 41; fi; `+
			`cd -P %[1]s || exit 42; e="${e%%/}/"%[1]s; [ "$(env pwd -P)" = "$e" ] || exit 61; `, q)
	}
	run := func(script string) error {
		res, err := f.transport.Run(ctx, f.host, "set -u; "+enter.String()+script)
		if err != nil {
			return err
		}
		if res.ExitCode == 61 {
			return fmt.Errorf("%w: %s", ErrWriteRefused, relPath)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("remote no-follow write failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		return nil
	}
	qt, qn := shellQuote(tmp), shellQuote(name)
	if err := run(fmt.Sprintf(`[ -L %[2]s ] && exit 61; [ -d %[2]s ] && exit 61; (set -C; : > %[1]s) || exit 43`, qt, qn)); err != nil {
		return err
	}
	cleanup := func() { _ = run(fmt.Sprintf(`rm -f %s`, qt)) }
	for off := 0; off < len(data); off += linuxWriteChunk {
		end := off + linuxWriteChunk
		if end > len(data) {
			end = len(data)
		}
		enc := base64.StdEncoding.EncodeToString(data[off:end])
		if err := run(fmt.Sprintf(`printf %%s '%s' | base64 -d >> %s`, enc, qt)); err != nil {
			cleanup()
			return err
		}
	}
	if err := run(fmt.Sprintf(`[ -L %[2]s ] && { rm -f %[1]s; exit 61; }; [ -d %[2]s ] && { rm -f %[1]s; exit 61; }; chmod 644 %[1]s && mv -f %[1]s %[2]s`, qt, qn)); err != nil {
		cleanup()
		return err
	}
	return nil
}

// WriteFileNoFollow is not supported on Windows hosts.
func (f *windowsFileAccess) WriteFileNoFollow(ctx context.Context, relPath string, data []byte) error {
	return fmt.Errorf("%w: no-follow write on windows hosts", ErrUnsupportedOS)
}
