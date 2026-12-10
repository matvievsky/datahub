// Command datahub — the DataHub operator CLI: schema migrations (migrate,
// migrate-version), dataset import (import), deterministic ML utilities
// (split) and performance benchmarks (bench). The HTTP API server is a
// separate binary: cmd/datahub-api.
package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/spf13/cobra"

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
		Short:         "DataHub operator CLI: migrations, import, split, bench",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(
		migrateCmd(cfg, log),
		migrateVersionCmd(cfg),
		importCmd(cfg),
		splitCmd(cfg),
		benchCmd(cfg),
	)

	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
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
