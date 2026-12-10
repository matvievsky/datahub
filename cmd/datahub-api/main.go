// Command datahub-api — the DataHub HTTP API server binary: serves the REST
// API (chi router) against PostgreSQL. Schema migrations are applied by the
// operator CLI (`datahub migrate`) before the server starts (docker
// entrypoint), so this binary only serves.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/matvievsky/datahub/internal/adapter/http"
	"github.com/matvievsky/datahub/internal/adapter/postgres"
	"github.com/matvievsky/datahub/internal/config"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	pool, err := postgres.NewPool(context.Background(), cfg.DatabaseURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer pool.Close()

	// Run handles SIGINT/SIGTERM itself and performs a graceful shutdown.
	if err := http.NewServer(pool, cfg, log).Run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
