package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"os"

	"github.com/mvaldes14/nerv/internal/config"
	"github.com/mvaldes14/nerv/internal/housekeeping"
	"github.com/mvaldes14/nerv/internal/store"
)

func runRetention(ctx context.Context, args []string, cfg config.Config, logger *slog.Logger) error {
	if len(args) == 0 || (args[0] != "status" && args[0] != "run") {
		return errors.New("usage: nerv retention status | nerv retention run [--dry-run]")
	}
	fs := flag.NewFlagSet("retention "+args[0], flag.ContinueOnError)
	var dryRun bool
	if args[0] == "run" {
		fs.BoolVar(&dryRun, "dry-run", false, "report current eligibility without deleting data")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("retention commands do not take positional arguments")
	}
	if args[0] == "run" && !dryRun && !cfg.Retention.Enabled {
		return housekeeping.ErrDisabled
	}

	// No schema migration, DBOS launch/recovery, or application startup on
	// administrative commands. The database must already be initialized.
	postgres, err := store.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer postgres.Close()
	svc := housekeeping.Service{Policy: cfg.Retention, Store: postgres, Logger: logger}
	var report housekeeping.Report
	if args[0] == "status" {
		report, err = svc.Status(ctx)
	} else {
		report, err = svc.Run(ctx, dryRun)
	}
	if report.AsOf.IsZero() {
		return err
	}
	// On partial failure, print the committed counts and return a nonzero exit.
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return errors.Join(err, enc.Encode(report))
}
