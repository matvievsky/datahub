package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/spf13/cobra"

	"github.com/matvievsky/datahub/internal/adapter/postgres"
	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/config"
)

type benchAction int

const (
	benchRun benchAction = iota
	benchSetup
	benchDrop
)

func benchSetupCmd(cfg config.Config) *cobra.Command {
	var data string
	cmd := &cobra.Command{
		Use: "setup", Short: "Create, migrate and import a disposable benchmark database", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			for _, file := range []string{"datasets.json", "records.jsonl", "annotations.jsonl", "embeddings.jsonl"} {
				if _, err := os.Stat(filepath.Join(data, file)); err != nil {
					return fmt.Errorf("benchmark input: %w", err)
				}
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Minute)
			defer cancel()
			return withBenchDatabase(ctx, cfg.DatabaseURL, benchSetup, func(pool *pgxpool.Pool) error {
				db := stdlib.OpenDBFromPool(pool)
				defer db.Close()
				if err := postgres.MigrateDB(ctx, db, false); err != nil {
					return err
				}
				report, err := application.ImportDataDir(ctx, pool, data)
				if err == nil {
					printImportReport(report)
				}
				return err
			})
		},
	}
	cmd.Flags().StringVar(&data, "data", "./data/bench", "benchmark dataset directory")
	return cmd
}

func benchDropCmd(cfg config.Config) *cobra.Command {
	return &cobra.Command{
		Use: "drop", Short: "Drop the marked benchmark database", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withBenchDatabase(cmd.Context(), cfg.DatabaseURL, benchDrop, nil)
		},
	}
}

type benchConnections struct {
	work   *pgx.ConnConfig
	target *pgxpool.Config
}

func parseBenchConnections(workURL, name, targetURL string) (benchConnections, error) {
	if name == "" {
		name = "datahub_bench"
	}
	if len(name) > 63 || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return benchConnections{}, fmt.Errorf("BENCH_DB must be a PostgreSQL identifier of at most 63 bytes")
	}
	switch name {
	case "datahub", "datahub_test", "datahub_it", "postgres", "template0", "template1":
		return benchConnections{}, fmt.Errorf("BENCH_DB %q is reserved", name)
	}
	base, err := pgxpool.ParseConfig(workURL)
	if err != nil {
		return benchConnections{}, fmt.Errorf("invalid DATABASE_URL: %w", err)
	}
	if base.ConnConfig.Database == "" {
		base.ConnConfig.Database = base.ConnConfig.User
	}
	if base.ConnConfig.Database == name {
		return benchConnections{}, fmt.Errorf("DATABASE_URL and BENCH_DB must select different databases")
	}
	target := base.Copy()
	target.ConnConfig.Database = name
	if targetURL != "" {
		target, err = pgxpool.ParseConfig(targetURL)
		if err != nil {
			return benchConnections{}, fmt.Errorf("invalid BENCH_DATABASE_URL: %w", err)
		}
		if target.ConnConfig.Database != name {
			return benchConnections{}, fmt.Errorf("BENCH_DATABASE_URL selects %q, expected BENCH_DB %q", target.ConnConfig.Database, name)
		}
	}
	return benchConnections{work: base.ConnConfig, target: target}, nil
}

func withBenchDatabase(ctx context.Context, workURL string, action benchAction, run func(*pgxpool.Pool) error) error {
	cfg, err := parseBenchConnections(workURL, os.Getenv("BENCH_DB"), os.Getenv("BENCH_DATABASE_URL"))
	if err != nil {
		return err
	}
	work, err := postgres.ConnectDatabase(ctx, cfg.work)
	if err != nil {
		return fmt.Errorf("verify working database: %w", err)
	}
	defer work.Close(ctx) // Keeps the checked working database from being renamed or dropped.

	name := cfg.target.ConnConfig.Database
	adminCfg := cfg.target.ConnConfig.Copy()
	adminCfg.Database = "postgres"
	// The witness is visible in pg_stat_activity only on the physical instance
	// serving this administrative connection. No privileged system query is needed.
	witness := "datahub-bench-" + rand.Text()
	adminCfg.RuntimeParams["application_name"] = witness
	admin, err := postgres.ConnectDatabase(ctx, adminCfg)
	if err != nil {
		return fmt.Errorf("verify benchmark management connection: %w", err)
	}
	defer admin.Close(ctx)
	var pid int32
	if err := admin.QueryRow(ctx, `SELECT pg_catalog.pg_backend_pid()
		WHERE pg_catalog.current_setting('application_name') = $1`, witness).Scan(&pid); err != nil {
		return fmt.Errorf("verify benchmark management session: %w", err)
	}
	if _, err := admin.Exec(ctx, "SELECT pg_catalog.pg_advisory_lock(pg_catalog.hashtextextended($1, 0))", "datahub-bench:"+name); err != nil {
		return err
	}

	id, err := postgres.ReadDatabaseIdentity(ctx, admin, name)
	created := false
	if errors.Is(err, pgx.ErrNoRows) {
		if action == benchRun {
			return fmt.Errorf("benchmark database %q is missing; run datahub bench setup", name)
		}
		// If a target is already reachable despite being absent from the admin
		// catalog, the two connections are routed to different databases/servers.
		probe, probeErr := pgx.ConnectConfig(ctx, cfg.target.ConnConfig)
		if probeErr == nil {
			probe.Close(ctx)
			return fmt.Errorf("target %q is reachable but absent from the management server", name)
		}
		var pgErr *pgconn.PgError
		if !errors.As(probeErr, &pgErr) || pgErr.Code != "3D000" {
			return fmt.Errorf("cannot verify absence of benchmark database %q: %w", name, probeErr)
		}
		if action == benchDrop {
			return nil
		}
		id, err = postgres.CreateDisposableDatabase(ctx, admin, name, postgres.BenchmarkDatabase)
		created = err == nil
	}
	if err != nil {
		return err
	}
	if !id.IsFor(postgres.BenchmarkDatabase) {
		return fmt.Errorf("refusing unmarked database %q; choose an unused BENCH_DB for setup", name)
	}

	cfg.target.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		var verified bool
		err := conn.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM pg_catalog.pg_database d
			WHERE d.datname=pg_catalog.current_database() AND d.datname=$1 AND d.oid=$2
			  AND pg_catalog.shobj_description(d.oid, 'pg_database')=$3
		) AND EXISTS (
			SELECT FROM pg_catalog.pg_stat_activity WHERE pid=$4 AND datname='postgres' AND application_name=$5
		)`, name, id.OID, id.Marker, pid, witness).Scan(&verified)
		if err != nil {
			return err
		}
		if !verified {
			return fmt.Errorf("benchmark connection did not reach marked database %q on the management server", name)
		}
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg.target)
	if err == nil {
		defer pool.Close()
		err = pool.Ping(ctx)
	}
	if err != nil {
		if created {
			if pool != nil {
				pool.Close()
			}
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err = errors.Join(err, postgres.DropDisposableDatabase(cleanup, admin, name, id, postgres.BenchmarkDatabase))
			cancel()
		}
		return fmt.Errorf("verify benchmark connection: %w", err)
	}
	if action == benchDrop {
		pool.Close() // PostgreSQL will refuse a rename while other users are connected.
		return postgres.DropDisposableDatabase(ctx, admin, name, id, postgres.BenchmarkDatabase)
	}
	return run(pool)
}
