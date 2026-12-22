package adapter

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
)

func readLocalJobLog(ctx context.Context, wd string, parts []string, maxBytes int) (JobLogChunk, error, bool) {
	chunk, err := localJobLog(ctx, wd, parts, maxBytes)
	return chunk, err, true
}

func localJobLog(ctx context.Context, wd string, parts []string, maxBytes int) (JobLogChunk, error) {
	if err := ctx.Err(); err != nil {
		return JobLogChunk{}, err
	}
	wd = expandLocalTilde(wd)
	info, stop, err := lstatChain(wd, parts)
	if errors.Is(err, syscall.ENOTDIR) {
		return JobLogChunk{State: LogStateMissing}, nil
	}
	if err != nil {
		return JobLogChunk{}, err
	}
	if stop != nil {
		if stop.Symlink {
			return JobLogChunk{State: LogStateSymlink}, nil
		}
		return JobLogChunk{State: LogStateMissing}, nil
	}
	if !info.Mode().IsRegular() {
		return JobLogChunk{State: LogStateNotRegular}, nil
	}
	parent, err := syscall.Open(wd, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
		return JobLogChunk{State: LogStateMissing}, nil
	}
	if err != nil {
		return JobLogChunk{}, err
	}
	defer func() { _ = syscall.Close(parent) }()
	// Walk from directory handles so a rename cannot redirect the final open
	// through a symlink swapped into an ancestor.
	for _, part := range parts[:len(parts)-1] {
		next, err := syscall.Openat(parent, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
			return JobLogChunk{State: LogStateChanged}, nil
		}
		if err != nil {
			return JobLogChunk{}, err
		}
		_ = syscall.Close(parent)
		parent = next
	}
	fd, err := syscall.Openat(parent, parts[len(parts)-1], syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.ENODEV) {
		return JobLogChunk{State: LogStateChanged}, nil
	}
	if err != nil {
		return JobLogChunk{}, err
	}
	f := os.NewFile(uintptr(fd), parts[len(parts)-1])
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return JobLogChunk{}, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return JobLogChunk{State: LogStateChanged}, nil
	}
	if opened.Size() > int64(maxBytes) {
		if _, err := f.Seek(opened.Size()-int64(maxBytes), io.SeekStart); err != nil {
			return JobLogChunk{}, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, min(opened.Size(), int64(maxBytes))))
	if err != nil {
		return JobLogChunk{}, err
	}
	again, stop, err := lstatChain(wd, parts)
	if err != nil || stop != nil || !os.SameFile(opened, again) {
		return JobLogChunk{State: LogStateChanged}, nil
	}
	return makeJobLogChunk(string(data), opened.Size(), opened.ModTime(), maxBytes), nil
}
