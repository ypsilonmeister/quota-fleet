package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/backup"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func runBackup(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cfgPath string
	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", cfgPath, "path to fleet.yaml (shorthand)")
	dbPath := fs.String("db", "", "override SQLite database path")
	keep := fs.Int("keep", 7, "number of backup generations to retain")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() != 0 || *keep < 1 {
		fmt.Fprintln(stderr, "backup requires a positive --keep count and accepts no positional arguments")
		return 1
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "backup failed: %v\n", err)
		return 1
	}
	if *dbPath == "" {
		*dbPath = cfg.DBPath()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	snapshot, err := backup.Create(ctx, *dbPath, cfg.InstanceID, *keep)
	if err != nil {
		fmt.Fprintf(stderr, "backup failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Backup %s completed at %s\n", snapshot.Path, snapshot.CompletedAt.Format(time.RFC3339Nano))
	return 0
}
