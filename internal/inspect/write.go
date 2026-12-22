package inspect

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"
)

// Notice is repeated in README.txt, the manifest and on the terminal.
const Notice = "Masking is not complete: unknown forms of secrets, short values and split or transformed values " +
	"can remain, and claim tokens already erased from the database cannot be matched. A person must read every file before sharing this."

// Formats of a bundle.
var Formats = []string{"dir", "tar.gz", "zip"}

// DefaultName is the bundle name for a target at now.
func DefaultName(t Target, now time.Time) string {
	return fmt.Sprintf("quota-fleet-inspect-%s-%s-%s", t.Kind, t.ID, now.UTC().Format("20060102T150405Z"))
}

type file struct {
	name string
	data []byte
}

// files are the bundle's contents, the manifest last: without it a directory is
// incomplete. Every byte passes the final check.
func (p *Plan) files(now time.Time) ([]file, error) {
	var out []file
	for _, e := range p.Entries {
		if e.State == StateIncluded {
			out = append(out, file{e.Path, e.Data})
		}
	}
	out = append(out, file{"README.txt", []byte("quota-fleet inspection bundle (" + FormatVersion + ")\n\n" + Notice +
		"\n\nmanifest.json lists every file, what is missing and why.\n")})
	manifest, err := json.MarshalIndent(map[string]any{
		"format": FormatVersion, "target": p.Target, "generated_at": now.UTC().Format(time.RFC3339),
		"plan_digest": p.Digest, "include": p.Include, "max_log_bytes": p.MaxLogBytes,
		"notice": Notice, "warnings": p.Warnings, "entries": p.Entries,
	}, "", "  ")
	if err != nil {
		return nil, fail("encode_failed")
	}
	out = append(out, file{"manifest.json", append(manifest, '\n')})
	for _, f := range out {
		if rule, found := p.redactor.FinalCheck(f.data); found {
			return nil, fail("final_check_failed entry=" + f.name + " rule=" + rule)
		}
		if _, found := p.redactor.FinalCheck([]byte(f.name)); found {
			return nil, fail("final_check_failed entry_name")
		}
	}
	return out, nil
}

// Write creates the bundle at output, which must not exist. Nothing that existed before
// is replaced, and on failure only what this call created is removed.
func (p *Plan) Write(ctx context.Context, format, output string, now time.Time) error {
	if !slices.Contains(Formats, format) {
		return fail("invalid_format")
	}
	files, err := p.files(now)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(output); !errors.Is(err, os.ErrNotExist) {
		return fail("output_exists")
	}
	if format == "dir" {
		return writeDir(ctx, output, files)
	}
	return writeArchive(ctx, format, output, DefaultName(p.Target, now), files, now)
}

func writeDir(ctx context.Context, output string, files []file) (err error) {
	if err := os.Mkdir(output, 0o700); err != nil {
		return fail("output_create_failed")
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(output)
		}
	}()
	for _, f := range files {
		if ctx.Err() != nil {
			return fail("interrupted")
		}
		full := filepath.Join(output, filepath.FromSlash(f.name))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return fail("write_failed")
		}
		out, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fail("write_failed")
		}
		_, werr := out.Write(f.data)
		if errors.Join(werr, out.Close()) != nil {
			return fail("write_failed")
		}
	}
	return nil
}

func writeArchive(ctx context.Context, format, output, root string, files []file, now time.Time) error {
	tmp, err := os.CreateTemp(filepath.Dir(output), ".quota-fleet-inspect-*")
	if err != nil {
		return fail("output_create_failed")
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	err = archive(ctx, tmp, format, root, files, now)
	if errors.Join(err, tmp.Sync(), tmp.Close()) != nil {
		return fail("write_failed")
	}
	// A hard link fails when the name exists, unlike a rename.
	if err := os.Link(tmp.Name(), output); err != nil {
		return fail("output_create_failed")
	}
	return nil
}

func archive(ctx context.Context, w io.Writer, format, root string, files []file, now time.Time) error {
	if format == "zip" {
		zw := zip.NewWriter(w)
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return err
			}
			h := &zip.FileHeader{Name: path.Join(root, f.name), Method: zip.Deflate, Modified: now}
			h.SetMode(0o600)
			out, err := zw.CreateHeader(h)
			if err != nil {
				return err
			}
			if _, err := out.Write(f.data); err != nil {
				return err
			}
		}
		return zw.Close()
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: path.Join(root, f.name), Mode: 0o600, Size: int64(len(f.data)),
			ModTime: now, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(f.data); err != nil {
			return err
		}
	}
	return errors.Join(tw.Close(), gz.Close())
}
