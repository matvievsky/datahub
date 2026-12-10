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

// importCmd — CLI importer of dataset JSONL files.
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
