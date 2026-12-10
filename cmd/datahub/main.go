// Command datahub — the single DataHub service binary: HTTP API (serve),
// schema migrations (migrate), dataset import (import — phase 2), deterministic
// ML utilities (split, sample — phase 4) and performance benchmarks (bench —
// phase 5).
package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/spf13/cobra"

	"github.com/matvievsky/datahub/internal/adapter/http"
	"github.com/matvievsky/datahub/internal/adapter/postgres"
	"github.com/matvievsky/datahub/internal/config"
)

const version = "0.1.0"

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	root := &cobra.Command{
		Use:           "datahub",
		Short:         "DataHub — dataset storage and ML-data preparation service",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(
		serveCmd(cfg, log),
		migrateCmd(cfg, log),
		migrateVersionCmd(cfg),
		importCmd(cfg),
		replayCmd(cfg),
		splitCmd(cfg),
		sampleCmd(cfg),
		benchCmd(cfg),
	)

	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func serveCmd(cfg config.Config, log *slog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run the HTTP API",
		RunE: func(cmd *cobra.Command, _ []string) error {
			pool, err := postgres.NewPool(cmd.Context(), cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			return http.NewServer(pool, cfg, log).Run(cmd.Context())
		},
	}
}

func migrateCmd(cfg config.Config, log *slog.Logger) *cobra.Command {
	var down bool
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Apply migrations to head (from an empty database)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := postgres.Migrate(cmd.Context(), cfg.DatabaseURL, down); err != nil {
				return err
			}
			log.Info("migrations applied")
			return nil
		},
	}
	cmd.Flags().BoolVar(&down, "down", false, "revert the last migration step")
	return cmd
}

func migrateVersionCmd(cfg config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "migrate-version",
		Short: "Print the applied migration version",
		RunE: func(cmd *cobra.Command, _ []string) error {
			v, err := postgres.Version(cfg.DatabaseURL)
			if err != nil {
				return err
			}
			fmt.Println(v)
			return nil
		},
	}
}
