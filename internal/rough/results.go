package rough

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	preManifestFileName = "pre-manifest.json"
	outputFileName      = "output.txt"
	diffFileName        = "diff.patch"
	filesSubdirName     = "files"
	binaryProbeBytes    = 8 * 1024
)

// ManifestEntry describes one file snapshot in a non-git workdir.
type ManifestEntry struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	MtimeNS   int64  `json:"mtime_ns"`
	SHA256    string `json:"sha256,omitempty"`
}

// ManifestDiff describes a file change between pre- and post-run manifests.
type ManifestDiff struct {
	Path         string
	ChangeType   string // "added" | "modified" | "deleted"
	SizeBytes    int64
	OldSizeBytes int64
	SHA256       string
}

// DiffManifests computes the sorted list of added, modified, and deleted files between pre and post.
func DiffManifests(pre, post []ManifestEntry) []ManifestDiff {
	preMap := make(map[string]ManifestEntry, len(pre))
	for _, e := range pre {
		preMap[e.Path] = e
	}
	postMap := make(map[string]ManifestEntry, len(post))
	for _, e := range post {
		postMap[e.Path] = e
	}

	var diffs []ManifestDiff
	for path, pe := range postMap {
		prev, existed := preMap[path]
		if !existed {
			diffs = append(diffs, ManifestDiff{
				Path:       path,
				ChangeType: "added",
				SizeBytes:  pe.SizeBytes,
				SHA256:     pe.SHA256,
			})
			continue
		}
		changed := false
		if prev.SHA256 != "" && pe.SHA256 != "" {
			changed = prev.SHA256 != pe.SHA256
		} else {
			changed = prev.SizeBytes != pe.SizeBytes || prev.MtimeNS != pe.MtimeNS
		}
		if changed {
			diffs = append(diffs, ManifestDiff{
				Path:         path,
				ChangeType:   "modified",
				SizeBytes:    pe.SizeBytes,
				OldSizeBytes: prev.SizeBytes,
				SHA256:       pe.SHA256,
			})
		}
	}
	for path, prev := range preMap {
		if _, exists := postMap[path]; !exists {
			diffs = append(diffs, ManifestDiff{
				Path:         path,
				ChangeType:   "deleted",
				OldSizeBytes: prev.SizeBytes,
			})
		}
	}
	sort.Slice(diffs, func(i, j int) bool {
		return diffs[i].Path < diffs[j].Path
	})
	return diffs
}

// IsBinary reports whether data looks like binary content (contains a NUL byte or invalid
// UTF-8 within the first 8 KiB).
func IsBinary(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	probe := data
	truncatedProbe := false
	if len(probe) > binaryProbeBytes {
		probe = probe[:binaryProbeBytes]
		truncatedProbe = true
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return true
	}
	if truncatedProbe {
		// Trim up to 3 trailing bytes in case the probe boundary split a multi-byte UTF-8 rune.
		for trim := 0; trim < 4 && len(probe) > 0; trim++ {
			if utf8.Valid(probe) {
				return false
			}
			probe = probe[:len(probe)-1]
		}
		return !utf8.Valid(probe)
	}
	return !utf8.Valid(probe)
}

// TruncateUTF8 truncates data to at most maxBytes without splitting a multi-byte UTF-8 rune.
func TruncateUTF8(data []byte, maxBytes int) ([]byte, bool) {
	if maxBytes <= 0 || len(data) <= maxBytes {
		return data, false
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(data[end]) {
		end--
	}
	return data[:end], true
}

// ResultsStore manages durable server-side per-run result files under BaseDir
// (<state_dir>/rough-results/<rough_task_id>/run-<seq>/).
type ResultsStore struct {
	BaseDir string
}

// NewResultsStore constructs a ResultsStore rooted at baseDir.
func NewResultsStore(baseDir string) *ResultsStore {
	return &ResultsStore{BaseDir: strings.TrimSpace(baseDir)}
}

// RunRelDir returns the canonical relative directory for a run ("<rough_task_id>/run-<seq>").
func RunRelDir(roughTaskID string, seq int) string {
	return filepath.ToSlash(filepath.Join(sanitizeSegment(roughTaskID), fmt.Sprintf("run-%d", seq)))
}

func sanitizeSegment(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, `\`, "_")
	s = strings.ReplaceAll(s, "..", "_")
	if s == "" || s == "." {
		return "unknown"
	}
	return s
}

func (r *ResultsStore) resolveRelDir(relDir string) (string, error) {
	if r == nil || strings.TrimSpace(r.BaseDir) == "" {
		return "", errors.New("rough results store: base dir is empty")
	}
	clean := filepath.Clean(filepath.FromSlash(strings.TrimSpace(relDir)))
	if clean == "." || clean == "" || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("rough results store: invalid relDir %q", relDir)
	}
	base, err := filepath.Abs(r.BaseDir)
	if err != nil {
		return "", err
	}
	full := filepath.Join(base, clean)
	rel, err := filepath.Rel(base, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("rough results store: relDir escapes base: %q", relDir)
	}
	return full, nil
}

// WritePreManifest persists pre-manifest.json atomically for a run.
func (r *ResultsStore) WritePreManifest(relDir string, entries []ManifestEntry) error {
	dir, err := r.resolveRelDir(relDir)
	if err != nil {
		return err
	}
	if entries == nil {
		entries = []ManifestEntry{}
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, preManifestFileName), data)
}

// ReadPreManifest loads pre-manifest.json for a run.
func (r *ResultsStore) ReadPreManifest(relDir string) ([]ManifestEntry, bool, error) {
	dir, err := r.resolveRelDir(relDir)
	if err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(filepath.Join(dir, preManifestFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var entries []ManifestEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, false, err
	}
	return entries, true, nil
}

// WriteOutput writes output.txt atomically, truncating cleanly on a UTF-8 boundary when
// len(raw) exceeds maxBytes. Returns the original byte count and whether it was truncated.
func (r *ResultsStore) WriteOutput(relDir string, raw []byte, maxBytes int) (int, bool, error) {
	dir, err := r.resolveRelDir(relDir)
	if err != nil {
		return 0, false, err
	}
	origBytes := len(raw)
	clipped, truncated := TruncateUTF8(raw, maxBytes)
	if err := writeFileAtomic(filepath.Join(dir, outputFileName), clipped); err != nil {
		return 0, false, err
	}
	return origBytes, truncated, nil
}

// ReadOutput reads output.txt for a run.
func (r *ResultsStore) ReadOutput(relDir string) (string, bool, error) {
	dir, err := r.resolveRelDir(relDir)
	if err != nil {
		return "", false, err
	}
	data, err := os.ReadFile(filepath.Join(dir, outputFileName))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(data), true, nil
}

// WriteDiff writes diff.patch atomically, truncating cleanly on a UTF-8 boundary when
// len(raw) exceeds maxBytes.
func (r *ResultsStore) WriteDiff(relDir string, raw []byte, maxBytes int) (int, bool, error) {
	dir, err := r.resolveRelDir(relDir)
	if err != nil {
		return 0, false, err
	}
	origBytes := len(raw)
	clipped, truncated := TruncateUTF8(raw, maxBytes)
	if err := writeFileAtomic(filepath.Join(dir, diffFileName), clipped); err != nil {
		return 0, false, err
	}
	return origBytes, truncated, nil
}

// ReadDiff reads diff.patch for a run.
func (r *ResultsStore) ReadDiff(relDir string) (string, bool, error) {
	dir, err := r.resolveRelDir(relDir)
	if err != nil {
		return "", false, err
	}
	data, err := os.ReadFile(filepath.Join(dir, diffFileName))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(data), true, nil
}

// WriteFileBlob writes a non-git changed file's captured bytes into files/<index>-<sha[:16]>.bin.
// Using an indexed/hashed filename eliminates any host-side path traversal risk.
func (r *ResultsStore) WriteFileBlob(relDir string, index int, sha256Hex string, data []byte) (string, error) {
	dir, err := r.resolveRelDir(relDir)
	if err != nil {
		return "", err
	}
	hashPrefix := sanitizeHex(sha256Hex)
	if len(hashPrefix) > 16 {
		hashPrefix = hashPrefix[:16]
	}
	if hashPrefix == "" {
		hashPrefix = "0"
	}
	blobName := fmt.Sprintf("%04d-%s.bin", index, hashPrefix)
	if err := writeFileAtomic(filepath.Join(dir, filesSubdirName, blobName), data); err != nil {
		return "", err
	}
	return blobName, nil
}

// ReadFileBlob reads a previously stored file blob by its safe blobName.
func (r *ResultsStore) ReadFileBlob(relDir, blobName string) ([]byte, error) {
	dir, err := r.resolveRelDir(relDir)
	if err != nil {
		return nil, err
	}
	if blobName == "" || strings.ContainsAny(blobName, `/\`) || strings.Contains(blobName, "..") || filepath.Base(blobName) != blobName {
		return nil, fmt.Errorf("rough results store: invalid blob name %q", blobName)
	}
	return os.ReadFile(filepath.Join(dir, filesSubdirName, blobName))
}

// DeleteTaskResults removes all persisted run result directories for roughTaskID.
func (r *ResultsStore) DeleteTaskResults(roughTaskID string) error {
	if r == nil || strings.TrimSpace(r.BaseDir) == "" {
		return nil
	}
	dir, err := r.resolveRelDir(sanitizeSegment(roughTaskID))
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// PruneOldRuns deletes run-<seq> payload directories beyond maxRetained (newest kept).
// When maxRetained <= 0, nothing is pruned.
func (r *ResultsStore) PruneOldRuns(roughTaskID string, maxRetained int) error {
	if r == nil || strings.TrimSpace(r.BaseDir) == "" || maxRetained <= 0 {
		return nil
	}
	taskDir, err := r.resolveRelDir(sanitizeSegment(roughTaskID))
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(taskDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var seqs []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if rest, ok := strings.CutPrefix(e.Name(), "run-"); ok {
			if n, err := strconv.Atoi(rest); err == nil {
				seqs = append(seqs, n)
			}
		}
	}
	if len(seqs) <= maxRetained {
		return nil
	}
	sort.Ints(seqs)
	for _, seq := range seqs[:len(seqs)-maxRetained] {
		_ = os.RemoveAll(filepath.Join(taskDir, fmt.Sprintf("run-%d", seq)))
	}
	return nil
}

func sanitizeHex(s string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(strings.TrimSpace(s)) {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func writeFileAtomic(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	ok = true
	return nil
}
