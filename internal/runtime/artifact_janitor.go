package runtime

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/artifacts"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// ArtifactJanitor periodically compresses and removes expired run artifacts.
type ArtifactJanitor struct {
	store     *store.Store
	transport adapter.Transport
	config    *config.Config
	stateDir  string
	now       func() time.Time
	logger    *log.Logger
}

// NewArtifactJanitor constructs an ArtifactJanitor.
func NewArtifactJanitor(st *store.Store, tr adapter.Transport, cfg *config.Config, stateDir string, now func() time.Time, logger *log.Logger) *ArtifactJanitor {
	if logger == nil {
		logger = log.Default()
	}
	return &ArtifactJanitor{
		store:     st,
		transport: tr,
		config:    cfg,
		stateDir:  stateDir,
		now:       now,
		logger:    logger,
	}
}

func (j *ArtifactJanitor) settings() config.ArtifactsConfig {
	if j == nil || j.config == nil {
		return config.ArtifactsConfig{}
	}
	return j.config.Artifacts
}

// Enabled reports whether periodic artifact retention sweeps should run.
func (j *ArtifactJanitor) Enabled() bool {
	if j == nil || j.config == nil {
		return false
	}
	return j.settings().EffectiveMode() != config.ArtifactModeOff
}

// Run sweeps immediately at start and then every artifacts.sweep_interval.
func (j *ArtifactJanitor) Run(ctx context.Context) error {
	if !j.Enabled() {
		return nil
	}
	ticker := time.NewTicker(j.settings().EffectiveSweepInterval())
	defer ticker.Stop()
	for {
		_, _ = j.Sweep(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Sweep executes a single artifact retention pass according to artifacts.mode.
func (j *ArtifactJanitor) Sweep(ctx context.Context) (artifacts.SweepReport, error) {
	if !j.Enabled() {
		return artifacts.SweepReport{}, nil
	}
	rep, err := artifacts.RunSweep(ctx, artifacts.SweepOptions{
		Config:    j.config,
		Store:     j.store,
		Transport: j.transport,
		StateDir:  j.stateDir,
		Mode:      j.settings().EffectiveMode(),
		Now:       j.now,
		Logger:    j.logger,
	})
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, artifacts.ErrLockBusy) {
			j.logger.Printf("artifact retention sweep: %v", err)
		}
		return rep, err
	}
	if rep.Result.CompressedFiles > 0 || rep.Result.DeletedJobs > 0 || rep.Result.Errors > 0 {
		j.logger.Printf("artifact retention sweep (%s): compressed_jobs=%d compressed_files=%d deleted_jobs=%d skipped=%d reclaimed_bytes=%d errors=%d",
			rep.Mode, rep.Result.CompressedJobs, rep.Result.CompressedFiles, rep.Result.DeletedJobs, rep.Result.SkippedJobs, rep.Result.ReclaimedBytes, rep.Result.Errors)
	}
	return rep, nil
}
