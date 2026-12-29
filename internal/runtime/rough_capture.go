package runtime

import (
	"context"
	"fmt"
	"log"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func roughTaskConfig(cfg *config.Config) config.RoughTasksConfig {
	if cfg == nil {
		return config.RoughTasksConfig{}
	}
	return cfg.RoughTasks
}

// captureRoughBaseline captures the pre-run git tree or non-git manifest ONCE per
// rough_task_runs row (skipped on quota-wait retries where baseline_captured is already 1).
func captureRoughBaseline(ctx context.Context, cfg *config.Config, st *store.Store, ad adapter.Adapter, results *rough.ResultsStore, job *store.Job, logger *log.Logger) {
	if job == nil || job.RoughTaskID == "" || job.RoughRunSeq <= 0 {
		return
	}
	run, err := st.GetRoughTaskRun(ctx, job.RoughTaskID, job.RoughRunSeq)
	if err != nil {
		if ctx.Err() == nil && logger != nil {
			logger.Printf("launcher rough baseline lookup for job #%d: %v", job.ID, err)
		}
		return
	}
	if run.BaselineCaptured {
		// Preserve pre-run baseline across quota-wait retries (design.md §5.2 item 5).
		return
	}
	provider, ok := ad.(adapter.RoughCaptureProvider)
	if !ok {
		return
	}
	rcfg := roughTaskConfig(cfg)
	baseline, err := provider.CaptureRoughBaseline(ctx, job, rcfg.EffectiveMaxTrackedFiles())
	if err != nil {
		if ctx.Err() == nil && logger != nil {
			logger.Printf("launcher rough baseline capture for job #%d: %v", job.ID, err)
		}
		_ = st.RecordRoughRunBaseline(ctx, store.RecordRoughRunBaselineParams{
			RunID:        run.ID,
			CaptureError: fmt.Sprintf("baseline capture failed: %v", err),
		})
		return
	}
	var capErr string = baseline.CaptureError
	if !baseline.IsGit && results != nil && run.ArtifactsRelDir != "" {
		if werr := results.WritePreManifest(run.ArtifactsRelDir, baseline.PreManifest); werr != nil {
			capErr = fmt.Sprintf("write pre-manifest: %v", werr)
		}
	}
	if err := st.RecordRoughRunBaseline(ctx, store.RecordRoughRunBaselineParams{
		RunID:             run.ID,
		IsGit:             baseline.IsGit,
		GitBaseHead:       baseline.GitBaseHead,
		GitPreTree:        baseline.GitPreTree,
		DiffMode:          baseline.DiffMode,
		ManifestTruncated: baseline.ManifestTruncated,
		CaptureError:      capErr,
	}); err != nil && ctx.Err() == nil && logger != nil {
		logger.Printf("launcher rough baseline record for job #%d: %v", job.ID, err)
	}
}

// captureRoughPostRun captures agent output text and git diff or non-git changed files &
// contents into ResultsStore and records metadata in SQLite.
func captureRoughPostRun(ctx context.Context, cfg *config.Config, st *store.Store, ad adapter.Adapter, results *rough.ResultsStore, job *store.Job, logger *log.Logger) error {
	if job == nil || job.RoughTaskID == "" || job.RoughRunSeq <= 0 {
		return nil
	}
	run, err := st.GetRoughTaskRun(ctx, job.RoughTaskID, job.RoughRunSeq)
	if err != nil {
		return fmt.Errorf("load rough run: %w", err)
	}
	provider, ok := ad.(adapter.RoughCaptureProvider)
	if !ok {
		return nil
	}
	rcfg := roughTaskConfig(cfg)
	relDir := run.ArtifactsRelDir
	if relDir == "" {
		relDir = rough.RunRelDir(job.RoughTaskID, job.RoughRunSeq)
	}

	var preManifest []rough.ManifestEntry
	if !run.IsGit && results != nil {
		if entries, found, rerr := results.ReadPreManifest(relDir); rerr == nil && found {
			preManifest = entries
		}
	}

	res, err := provider.CaptureRoughPostRun(ctx, job, adapter.RoughPostRunOptions{
		IsGit:            run.IsGit,
		GitBaseHead:      run.GitBaseHead,
		GitPreTree:       run.GitPreTree,
		PreManifest:      preManifest,
		MaxOutputBytes:   rcfg.EffectiveMaxOutputBytes(),
		MaxDiffBytes:     rcfg.EffectiveMaxDiffBytes(),
		MaxFileBytes:     rcfg.EffectiveMaxFileBytes(),
		MaxRunFilesBytes: rcfg.EffectiveMaxRunFilesBytes(),
		MaxTrackedFiles:  rcfg.EffectiveMaxTrackedFiles(),
	})
	if err != nil {
		return err
	}

	var (
		outputBytes int
		outputTrunc bool
		diffBytes   int
		diffTrunc   bool
		capErr      = res.CaptureError
	)
	if results != nil {
		if ob, ot, werr := results.WriteOutput(relDir, res.OutputRaw, rcfg.EffectiveMaxOutputBytes()); werr != nil {
			capErr = appendCaptureErr(capErr, fmt.Sprintf("write output: %v", werr))
		} else {
			outputBytes, outputTrunc = ob, ot
		}
		if res.IsGit && len(res.DiffRaw) > 0 {
			if db, dt, werr := results.WriteDiff(relDir, res.DiffRaw, rcfg.EffectiveMaxDiffBytes()); werr != nil {
				capErr = appendCaptureErr(capErr, fmt.Sprintf("write diff: %v", werr))
			} else {
				diffBytes, diffTrunc = db, dt
			}
		}
	} else {
		outputBytes = len(res.OutputRaw)
		diffBytes = len(res.DiffRaw)
	}

	fileRows := make([]store.RoughTaskRunFile, 0, len(res.Files))
	for idx, f := range res.Files {
		row := store.RoughTaskRunFile{
			RunID:         run.ID,
			Path:          f.Path,
			ChangeType:    f.ChangeType,
			SizeBytes:     f.SizeBytes,
			OldSizeBytes:  f.OldSizeBytes,
			SHA256:        f.SHA256,
			IsBinary:      f.IsBinary,
			Truncated:     f.Truncated,
			ContentStored: false,
			Additions:     f.Additions,
			Deletions:     f.Deletions,
		}
		if !res.IsGit && f.ContentStored && results != nil {
			blobName, werr := results.WriteFileBlob(relDir, idx, f.SHA256, f.Data)
			if werr != nil {
				capErr = appendCaptureErr(capErr, fmt.Sprintf("write blob %s: %v", f.Path, werr))
			} else {
				row.ContentStored = true
				row.StoredBytes = int64(len(f.Data))
				row.BlobName = blobName
			}
		}
		fileRows = append(fileRows, row)
	}

	if err := st.RecordRoughRunCapture(ctx, store.RecordRoughRunCaptureParams{
		RunID:             run.ID,
		IsGit:             res.IsGit,
		GitPostHead:       res.GitPostHead,
		GitPostTree:       res.GitPostTree,
		GitCommits:        res.GitCommits,
		DiffStat:          res.DiffStat,
		DiffMode:          res.DiffMode,
		OutputBytes:       outputBytes,
		OutputTruncated:   outputTrunc,
		DiffBytes:         diffBytes,
		DiffTruncated:     diffTrunc,
		ManifestTruncated: res.ManifestTruncated,
		CaptureError:      capErr,
		Files:             fileRows,
	}); err != nil {
		return err
	}

	if results != nil && rcfg.EffectiveMaxRunsRetained() > 0 {
		if perr := results.PruneOldRuns(job.RoughTaskID, rcfg.EffectiveMaxRunsRetained()); perr != nil && logger != nil {
			logger.Printf("prune old rough results for %s: %v", job.RoughTaskID, perr)
		}
	}
	return nil
}

func appendCaptureErr(existing, extra string) string {
	if existing == "" {
		return extra
	}
	return existing + "; " + extra
}
