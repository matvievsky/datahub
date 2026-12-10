package main

import (
	"crypto/rand"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/adapter/postgres"
)

func TestParseBenchConnections(t *testing.T) {
	const workURL = "postgresql://alice@localhost:5555/work?sslmode=disable&application_name=datahub"
	const keywordDSN = "host=localhost port=5555 user=alice dbname=work sslmode=disable application_name=datahub"
	for _, dsn := range []string{workURL, keywordDSN} {
		cfg, err := parseBenchConnections(dsn, "", "")
		if err != nil {
			t.Fatal(err)
		}
		target := cfg.target.ConnConfig
		if cfg.work.Database != "work" || target.Database != "datahub_bench" || target.Port != 5555 ||
			target.Host != "localhost" || target.User != "alice" || target.RuntimeParams["application_name"] != "datahub" {
			t.Fatalf("incorrect derived target: %s@%s:%d/%s", target.User, target.Host, target.Port, target.Database)
		}
	}
	const quoted = `Bench "A"`
	cfg, err := parseBenchConnections(workURL, quoted, `host=elsewhere port=4444 user=bob dbname='Bench "A"' sslmode=disable`)
	if err != nil || cfg.target.ConnConfig.Database != quoted || cfg.target.ConnConfig.Host != "elsewhere" || cfg.target.ConnConfig.Port != 4444 {
		t.Fatalf("explicit benchmark target: %v", err)
	}

	for _, tc := range []struct{ name, url string }{
		{"work", ""}, {"datahub", ""}, {"datahub_test", ""}, {"postgres", ""},
		{"template0", ""}, {"template1", ""}, {strings.Repeat("x", 64), ""}, {"bad\x00name", ""},
		{"scratch", workURL}, {"scratch", "host=localhost dbname=something_else"},
	} {
		if _, err := parseBenchConnections(workURL, tc.name, tc.url); err == nil {
			t.Errorf("accepted name=%q url=%q", tc.name, tc.url)
		}
	}
}

// DATAHUB_BENCH_TEST_URL explicitly selects a test server with CREATEDB.
// Only databases created under fresh random names are removed by this test.
func TestBenchDatabaseLifecycle(t *testing.T) {
	workURL := os.Getenv("DATAHUB_BENCH_TEST_URL")
	if workURL == "" {
		t.Skip("set DATAHUB_BENCH_TEST_URL for PostgreSQL benchmark lifecycle tests")
	}
	ctx := t.Context()
	adminCfg, err := pgx.ParseConfig(workURL)
	if err != nil {
		t.Fatal(err)
	}
	adminCfg.Database = "postgres"
	admin, err := postgres.ConnectDatabase(ctx, adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	name := `bench test "` + rand.Text()
	quoted := pgx.Identifier{name}.Sanitize()
	t.Setenv("BENCH_DB", name)
	t.Setenv("BENCH_DATABASE_URL", "")
	if !t.Run("unmarked database retains its contents", func(t *testing.T) {
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+quoted+" TEMPLATE template0"); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := admin.Exec(ctx, "DROP DATABASE "+quoted); err != nil {
				t.Errorf("clean up test fixture: %v", err)
			}
		}()
		cfg := adminCfg.Copy()
		cfg.Database = name
		conn, err := postgres.ConnectDatabase(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, err = conn.Exec(ctx, "CREATE TABLE sentinel AS SELECT 19 AS value")
		conn.Close(ctx) // Nothing should block a DROP except the ownership check.
		if err != nil {
			t.Fatal(err)
		}
		for _, action := range []benchAction{benchSetup, benchRun, benchDrop} {
			err := withBenchDatabase(ctx, workURL, action, func(*pgxpool.Pool) error {
				t.Fatal("benchmark accessed an unmarked database")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "unmarked") {
				t.Fatalf("unmarked action %d: %v", action, err)
			}
		}
		conn, err = postgres.ConnectDatabase(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		var value int
		if err := conn.QueryRow(ctx, "SELECT value FROM sentinel").Scan(&value); err != nil || value != 19 {
			t.Fatalf("sentinel after refused benchmark operations: value=%d, error=%v", value, err)
		}
	}) {
		return
	}

	var first postgres.DatabaseIdentity
	defer func() {
		if t.Failed() {
			if err := withBenchDatabase(ctx, workURL, benchDrop, nil); err != nil {
				t.Errorf("clean up marked test database: %v", err)
			}
		}
	}()
	for _, action := range []benchAction{benchSetup, benchSetup, benchRun} {
		err := withBenchDatabase(ctx, workURL, action, func(pool *pgxpool.Pool) error {
			// Hold both connections so the pool must establish and verify a second backend.
			conn, err := pool.Acquire(ctx)
			if err != nil {
				return err
			}
			defer conn.Release()
			id, err := postgres.ReadDatabaseIdentity(ctx, pool, name)
			if err != nil {
				return err
			}
			if !id.IsFor(postgres.BenchmarkDatabase) || first.OID != 0 && id != first {
				t.Fatalf("benchmark database identity changed: %+v", id)
			}
			first = id
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := withBenchDatabase(ctx, workURL, benchDrop, nil); err != nil {
			t.Fatal(err)
		}
	}
}
