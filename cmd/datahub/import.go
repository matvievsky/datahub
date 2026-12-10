package main

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/matvievsky/datahub/internal/adapter/postgres"
	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/config"
)

// importCmd — CLI importer of dataset JSONL files (Phase 2, spec §6).
// The DSN comes from configuration (environment), not command arguments.
func importCmd(cfg config.Config) *cobra.Command {
	var dataDir string
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import JSONL dataset files (records, annotations, embeddings) — idempotent",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Minute)
			defer cancel()
			pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			report, err := application.ImportDataDir(ctx, pool, dataDir)
			if report != nil {
				printImportReport(report)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&dataDir, "data", "data", "directory with datasets.json and JSONL files")
	return cmd
}

func printImportReport(r *application.ImportReport) {
	fmt.Printf("dataset: %s\n", r.DatasetKey)
	fmt.Printf("records:     inserted=%d skipped=%d conflicts=%d\n",
		r.Records.Inserted, r.Records.Skipped, r.Records.Conflicts)
	fmt.Printf("annotations: inserted=%d skipped=%d\n", r.Annotations.Inserted, r.Annotations.Skipped)
	fmt.Printf("embeddings:  inserted=%d skipped=%d\n", r.Embeddings.Inserted, r.Embeddings.Skipped)
	for _, v := range r.Versions {
		if v.VersionChecksum != "" {
			fmt.Printf("version %s: %s records=%d checksum=%s\n", v.VersionKey, v.Status, v.RecordCount, v.VersionChecksum)
			continue
		}
		fmt.Printf("version %s: %s records=%d\n", v.VersionKey, v.Status, v.RecordCount)
	}
	if len(r.Invalid) > 0 {
		fmt.Printf("invalid rows: %d\n", len(r.Invalid))
		limit := len(r.Invalid)
		if limit > 20 {
			limit = 20
		}
		for _, ir := range r.Invalid[:limit] {
			fmt.Printf("  %s:%d [%s] %s\n", ir.File, ir.Line, ir.Kind, ir.Reason)
		}
		if len(r.Invalid) > limit {
			fmt.Printf("  ... and %d more\n", len(r.Invalid)-limit)
		}
	}
}

// replayCmd — applying a JSONL records package (bulk replay): idempotent
// retry (identical → skipped), new keys (→ inserted) and conflicts
// (→ 409 + full package rollback). Demonstrates the §6 scenarios.
func replayCmd(cfg config.Config) *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "replay",
		Short: "Replay a bulk records JSONL package (idempotency / conflict demo)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
			defer cancel()
			pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			results, err := application.ReplayFile(ctx, pool, file)
			hadConflict := false
			for _, res := range results {
				fmt.Printf("version %s: inserted=%d skipped=%d conflicts=%d\n",
					res.VersionKey, res.Counts.Inserted, res.Counts.Skipped, res.Counts.Conflicts)
				if res.Conflict != nil {
					hadConflict = true
					fmt.Printf("  409: %v (package rolled back, no partial inserts)\n", res.Conflict)
				}
			}
			if err != nil {
				return err
			}
			if hadConflict {
				return fmt.Errorf("replay: package rejected with conflicts (409)")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "path to bulk replay JSONL file")
	_ = cmd.MarkFlagRequired("file")
	return cmd
}
