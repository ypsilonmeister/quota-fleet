package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/artifacts"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/sqlitero"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func runArtifacts(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "prune" {
		if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
			fmt.Fprintln(stdout, "Usage: quota-fleet artifacts prune [--config fleet.yaml] [--db PATH] [--dry-run] [--json]")
			return 0
		}
		fmt.Fprintln(stderr, "Usage: quota-fleet artifacts prune [--config fleet.yaml] [--db PATH] [--dry-run] [--json]")
		return 1
	}

	fs := flag.NewFlagSet("artifacts prune", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		cfgPath string
		dbPath  string
		dryRun  bool
		asJSON  bool
	)
	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to fleet.yaml (shorthand)")
	fs.StringVar(&dbPath, "db", "", "override SQLite database path")
	fs.BoolVar(&dryRun, "dry-run", false, "evaluate and report without modifying files or state")
	fs.BoolVar(&asJSON, "json", false, "output structured JSON")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "artifacts prune accepts no positional arguments")
		return 1
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "artifacts prune failed: %v\n", err)
		return 1
	}
	if dbPath == "" {
		dbPath = cfg.DBPath()
	}
	stateDir := config.EffectiveArtifactStateDir(cfg, dbPath)

	db, err := sqlitero.Open(dbPath, true)
	if err != nil {
		fmt.Fprintf(stderr, "artifacts prune failed to open db %q: %v\n", dbPath, err)
		return 1
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := store.VerifyArtifactRetentionSchema(ctx, db); err != nil {
		fmt.Fprintf(stderr, "artifacts prune failed: %v\n", err)
		return 1
	}
	instID, err := store.QueryMetaInstanceID(ctx, db)
	if err != nil {
		fmt.Fprintf(stderr, "artifacts prune failed: verify instance_id: %v\n", err)
		return 1
	}
	if strings.TrimSpace(instID) != strings.TrimSpace(cfg.InstanceID) {
		fmt.Fprintf(stderr, "artifacts prune failed: database instance_id %q does not match config instance_id %q\n", instID, cfg.InstanceID)
		return 1
	}

	tr := adapter.NewRoutingTransport(
		adapter.NewSSHTransport(adapter.SSHTransportOptions{}),
		adapter.NewLocalTransport(adapter.LocalTransportOptions{}),
	)
	logger := log.New(stderr, "quota-fleet: ", log.LstdFlags)

	rep, err := artifacts.RunSweep(ctx, artifacts.SweepOptions{
		Config:    cfg,
		DB:        db,
		Transport: tr,
		StateDir:  stateDir,
		Mode:      config.ArtifactModeEnforce,
		DryRun:    dryRun,
		Logger:    logger,
	})
	if err != nil {
		fmt.Fprintf(stderr, "artifacts prune failed: %v\n", err)
		return 1
	}

	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(stderr, "artifacts prune failed to encode json: %v\n", err)
			return 1
		}
	} else {
		prefix := "artifacts prune"
		if dryRun {
			prefix = "artifacts prune (dry-run)"
		}
		fmt.Fprintf(stdout, "%s: evaluated=%d protected=%d kept=%d compressed_jobs=%d compressed_files=%d deleted_jobs=%d skipped=%d reclaimed_bytes=%d errors=%d\n",
			prefix,
			rep.Result.EvaluatedJobs,
			rep.Result.ProtectedJobs,
			rep.Result.KeptJobs,
			rep.Result.CompressedJobs,
			rep.Result.CompressedFiles,
			rep.Result.DeletedJobs,
			rep.Result.SkippedJobs,
			rep.Result.ReclaimedBytes,
			rep.Result.Errors,
		)
		fmt.Fprintf(stdout, "  inventory: total_bytes=%d files=%d jobs=%d compressed_files=%d\n",
			rep.Inventory.Total.TotalBytes,
			rep.Inventory.Total.FileCount,
			rep.Inventory.Total.JobDirCount,
			rep.Inventory.Total.CompressedFileCount,
		)
	}
	if rep.Result.Errors > 0 {
		return 1
	}
	return 0
}
