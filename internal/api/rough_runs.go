package api

import (
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const roughInlineContentsBudgetBytes = 1024 * 1024 // 1 MiB response cap for ?include_file_contents=true

// RoughRunOutputDTO represents captured agent output text for a rough task run.
type RoughRunOutputDTO struct {
	Text      string `json:"text"`
	SizeBytes int    `json:"size_bytes"`
	Truncated bool   `json:"truncated"`
	Available bool   `json:"available"`
}

// RoughRunFileDTO represents one changed file entry in GET /rough-tasks/{id}/runs/{seq}.
type RoughRunFileDTO struct {
	Path          string `json:"path"`
	ChangeType    string `json:"change_type"`
	SizeBytes     int64  `json:"size_bytes"`
	OldSizeBytes  int64  `json:"old_size_bytes"`
	SHA256        string `json:"sha256,omitempty"`
	IsBinary      bool   `json:"is_binary"`
	Truncated     bool   `json:"truncated"`
	ContentStored bool   `json:"content_stored"`
	StoredBytes   int64  `json:"stored_bytes"`
	Additions     int    `json:"additions,omitempty"`
	Deletions     int    `json:"deletions,omitempty"`
	Content       string `json:"content,omitempty"`
}

// RoughRunChangesDTO represents the git diff or non-git changed file list for a run.
type RoughRunChangesDTO struct {
	IsGit             bool                   `json:"is_git"`
	DiffMode          string                 `json:"diff_mode,omitempty"`
	Stat              string                 `json:"stat,omitempty"`
	Commits           []store.RoughGitCommit `json:"commits"`
	Diff              string                 `json:"diff,omitempty"`
	DiffBytes         int                    `json:"diff_bytes"`
	DiffTruncated     bool                   `json:"diff_truncated"`
	ManifestTruncated bool                   `json:"manifest_truncated"`
	Files             []RoughRunFileDTO      `json:"files"`
}

func (s *Server) handleListRoughTaskRuns(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	runs, err := s.store.ListRoughTaskRuns(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if runs == nil {
		runs = []*store.RoughTaskRun{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) handleGetRoughTaskRun(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	seq, err := strconv.Atoi(strings.TrimSpace(r.PathValue("seq")))
	if err != nil || seq <= 0 {
		writeError(w, http.StatusBadRequest, "seq must be a positive integer")
		return
	}
	run, err := s.store.GetRoughTaskRun(r.Context(), id, seq)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	files, err := s.store.ListRoughTaskRunFiles(r.Context(), run.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	output := RoughRunOutputDTO{
		SizeBytes: run.OutputBytes,
		Truncated: run.OutputTruncated,
	}
	if s.roughResults != nil && run.ArtifactsRelDir != "" {
		if text, avail, rerr := s.roughResults.ReadOutput(run.ArtifactsRelDir); rerr == nil && avail {
			output.Text = text
			output.Available = true
		}
	}

	changes := RoughRunChangesDTO{
		IsGit:             run.IsGit,
		DiffMode:          run.DiffMode,
		Stat:              run.DiffStat,
		Commits:           run.GitCommits,
		DiffBytes:         run.DiffBytes,
		DiffTruncated:     run.DiffTruncated,
		ManifestTruncated: run.ManifestTruncated,
		Files:             make([]RoughRunFileDTO, 0, len(files)),
	}
	if changes.Commits == nil {
		changes.Commits = []store.RoughGitCommit{}
	}
	if run.IsGit && s.roughResults != nil && run.ArtifactsRelDir != "" {
		if diff, avail, rerr := s.roughResults.ReadDiff(run.ArtifactsRelDir); rerr == nil && avail {
			changes.Diff = diff
		}
	}

	includeContents := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_file_contents")), "true") ||
		r.URL.Query().Get("include_file_contents") == "1"
	inlineBudget := roughInlineContentsBudgetBytes

	for _, f := range files {
		dto := RoughRunFileDTO{
			Path:          f.Path,
			ChangeType:    f.ChangeType,
			SizeBytes:     f.SizeBytes,
			OldSizeBytes:  f.OldSizeBytes,
			SHA256:        f.SHA256,
			IsBinary:      f.IsBinary,
			Truncated:     f.Truncated,
			ContentStored: f.ContentStored,
			StoredBytes:   f.StoredBytes,
			Additions:     f.Additions,
			Deletions:     f.Deletions,
		}
		if includeContents && !run.IsGit && f.ContentStored && !f.IsBinary && s.roughResults != nil && run.ArtifactsRelDir != "" && f.BlobName != "" && inlineBudget > 0 {
			if data, rerr := s.roughResults.ReadFileBlob(run.ArtifactsRelDir, f.BlobName); rerr == nil && len(data) <= inlineBudget {
				dto.Content = string(data)
				inlineBudget -= len(data)
			}
		}
		changes.Files = append(changes.Files, dto)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"run":     run,
		"output":  output,
		"changes": changes,
	})
}

func (s *Server) handleGetRoughTaskRunFile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	seq, err := strconv.Atoi(strings.TrimSpace(r.PathValue("seq")))
	if err != nil || seq <= 0 {
		writeError(w, http.StatusBadRequest, "seq must be a positive integer")
		return
	}
	filePath := r.URL.Query().Get("path")
	if filePath == "" {
		rawPath := r.PathValue("path")
		if unescaped, uerr := url.PathUnescape(rawPath); uerr == nil {
			filePath = unescaped
		} else {
			filePath = rawPath
		}
	}
	filePath = strings.TrimPrefix(filePath, "/")
	if filePath == "" {
		writeError(w, http.StatusBadRequest, "file path must not be empty")
		return
	}

	run, err := s.store.GetRoughTaskRun(r.Context(), id, seq)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	f, err := s.store.GetRoughTaskRunFile(r.Context(), run.ID, filePath)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	var data []byte
	if f.ContentStored && s.roughResults != nil && run.ArtifactsRelDir != "" && f.BlobName != "" {
		data, err = s.roughResults.ReadFileBlob(run.ArtifactsRelDir, f.BlobName)
		if err != nil {
			writeError(w, http.StatusNotFound, "captured file content is no longer available")
			return
		}
	}

	rawMode := r.URL.Query().Get("raw") == "1" || strings.EqualFold(r.URL.Query().Get("raw"), "true")
	if rawMode {
		if !f.ContentStored {
			writeError(w, http.StatusNotFound, "file content was not captured")
			return
		}
		base := sanitizeDownloadFilename(path.Base(f.Path))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, base))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	dto := RoughRunFileDTO{
		Path:          f.Path,
		ChangeType:    f.ChangeType,
		SizeBytes:     f.SizeBytes,
		OldSizeBytes:  f.OldSizeBytes,
		SHA256:        f.SHA256,
		IsBinary:      f.IsBinary,
		Truncated:     f.Truncated,
		ContentStored: f.ContentStored,
		StoredBytes:   f.StoredBytes,
		Additions:     f.Additions,
		Deletions:     f.Deletions,
	}
	if f.ContentStored && !f.IsBinary {
		dto.Content = string(data)
	}
	writeJSON(w, http.StatusOK, dto)
}

func sanitizeDownloadFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r < 0x7f && r != '"' && r != '\\' && r != '/' && r != ';' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" || out == "." || out == ".." {
		return "file.bin"
	}
	return out
}
