// Package integration holds integration and concurrency tests for the
// DataHub application layer.
//
// make test-int selects the disposable database. Without integration settings,
// database-backed tests skip and unit tests can run without PostgreSQL.
package integration

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/matvievsky/datahub/internal/adapter/postgres"
	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

var itPool *pgxpool.Pool

var dropITDB = flag.Bool("drop-it-db", false, "drop the configured disposable integration database and exit")

func TestMain(m *testing.M) {
	flag.Parse()
	name, enabled := os.LookupEnv("DATAHUB_IT_DB")
	adminURL := os.Getenv("DATAHUB_IT_ADMIN_URL")
	targetURL := os.Getenv("DATAHUB_IT_DATABASE_URL")
	if enabled || adminURL != "" || targetURL != "" || *dropITDB {
		var err error
		itPool, err = prepareIT(context.Background(), os.Getenv("DATABASE_URL"), name, adminURL, targetURL, *dropITDB)
		if err != nil {
			fmt.Fprintf(os.Stderr, "integration: %v\n", err)
			os.Exit(1)
		}
		if *dropITDB {
			os.Exit(0)
		}
	}
	code := m.Run()
	if itPool != nil {
		itPool.Close()
	}
	os.Exit(code)
}

func itConnections(baseURL, name, adminURL, targetURL string) (admin, target *pgxpool.Config, err error) {
	if name == "" {
		name = "datahub_it"
	}
	// PostgreSQL identifiers longer than 63 bytes are silently truncated in DDL.
	if len(name) > 63 || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return nil, nil, fmt.Errorf("IT_DB must be a PostgreSQL identifier up to 63 bytes without NUL")
	}
	switch name {
	case "postgres", "template0", "template1", "datahub", "datahub_test":
		return nil, nil, fmt.Errorf("IT_DB %q is reserved for PostgreSQL or the application", name)
	}
	base, err := pgxpool.ParseConfig(baseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	if base.ConnConfig.Database == "" {
		base.ConnConfig.Database = base.ConnConfig.User
	}
	if base.ConnConfig.Database == name {
		return nil, nil, fmt.Errorf("DATABASE_URL selects the integration database %q; supply a distinct working database", name)
	}

	target = base.Copy()
	target.ConnConfig.Database = name
	if targetURL != "" {
		target, err = pgxpool.ParseConfig(targetURL)
		if err != nil {
			return nil, nil, fmt.Errorf("parse IT_DATABASE_URL: %w", err)
		}
		if target.ConnConfig.Database != name {
			return nil, nil, fmt.Errorf("IT_DATABASE_URL selects %q, expected disposable database %q", target.ConnConfig.Database, name)
		}
	}

	admin = target.Copy()
	admin.ConnConfig.Database = "postgres"
	if adminURL != "" {
		admin, err = pgxpool.ParseConfig(adminURL)
		if err != nil {
			return nil, nil, fmt.Errorf("parse IT_ADMIN_URL: %w", err)
		}
		if admin.ConnConfig.Database == name {
			return nil, nil, fmt.Errorf("IT_ADMIN_URL must select a database other than %q", name)
		}
	}

	// A proxy can route a requested database name to a different physical DB.
	// Only verified connections enter the pool used by migrations and TRUNCATE.
	target.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		return checkITDatabase(ctx, conn, name)
	}
	return admin, target, nil
}

func checkITDatabase(ctx context.Context, conn *pgx.Conn, expected string) error {
	var actual string
	if err := conn.QueryRow(ctx, `SELECT pg_catalog.current_database()`).Scan(&actual); err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("connected to %q, expected disposable database %q", actual, expected)
	}
	return nil
}

func prepareIT(ctx context.Context, baseURL, name, adminURL, targetURL string, drop bool) (*pgxpool.Pool, error) {
	admin, target, err := itConnections(baseURL, name, adminURL, targetURL)
	if err != nil {
		return nil, err
	}
	// An explicit working DSN can be a proxy alias for the target. Verify and
	// hold it through the operation so its database cannot be renamed or dropped.
	if baseURL != "" {
		workCfg, err := pgxpool.ParseConfig(baseURL)
		if err != nil {
			return nil, err
		}
		work, err := postgres.ConnectDatabase(ctx, workCfg.ConnConfig)
		if err != nil {
			return nil, fmt.Errorf("verify working database: %w", err)
		}
		defer work.Close(ctx)
	}

	admin.ConnConfig.RuntimeParams["application_name"] = "datahub-it-" + rand.Text()
	manager, err := postgres.ConnectDatabase(ctx, admin.ConnConfig)
	if err != nil {
		return nil, fmt.Errorf("admin connection: %w", err)
	}
	defer manager.Close(ctx)
	name = target.ConnConfig.Database
	if _, err := manager.Exec(ctx, "SELECT pg_catalog.pg_advisory_lock(pg_catalog.hashtextextended($1, 0))", "datahub-it:"+name); err != nil {
		return nil, err
	}

	id, err := postgres.ReadDatabaseIdentity(ctx, manager, name)
	created := false
	if errors.Is(err, pgx.ErrNoRows) {
		if err := verifyMissingITDatabase(ctx, target.ConnConfig, manager); err != nil {
			return nil, err
		}
		if drop {
			return nil, nil
		}
		id, err = postgres.CreateDisposableDatabase(ctx, manager, name, postgres.IntegrationDatabase)
		created = err == nil
	}
	if err != nil {
		return nil, err
	}
	if !id.IsFor(postgres.IntegrationDatabase) {
		return nil, fmt.Errorf("refusing unmarked integration database %q; choose an unused IT_DB", name)
	}

	// Check the target against this exact management session before DROP. For
	// setup, the same check catches different routes for the new database name.
	probe, err := pgx.ConnectConfig(ctx, target.ConnConfig)
	if err == nil {
		err = verifyITTarget(ctx, probe, manager, id, name)
		probe.Close(ctx)
	}
	if err != nil {
		if created {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			err = errors.Join(err, postgres.DropDisposableDatabase(cleanup, manager, name, id, postgres.IntegrationDatabase))
		}
		return nil, err
	}
	if drop {
		return nil, postgres.DropDisposableDatabase(ctx, manager, name, id, postgres.IntegrationDatabase)
	}
	// The pool outlives this management session. Check new connections with a
	// live manager so a failover or proxy cannot redirect migrations or TRUNCATE.
	target.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		adminConn, err := postgres.ConnectDatabase(ctx, admin.ConnConfig)
		if err != nil {
			return err
		}
		defer adminConn.Close(ctx)
		return verifyITTarget(ctx, conn, adminConn, id, name)
	}
	pool, err := pgxpool.NewWithConfig(ctx, target)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	if err := postgres.MigrateDB(ctx, db, false); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return pool, nil
}

// A backend PID and a random application_name are visible together only on
// the server currently running the management session.
func verifyITServer(ctx context.Context, conn, manager *pgx.Conn) error {
	var same bool
	err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_catalog.pg_stat_activity
		WHERE pid=$1 AND datname=$2 AND application_name=$3)`,
		manager.PgConn().PID(), manager.Config().Database, manager.Config().RuntimeParams["application_name"]).Scan(&same)
	if err == nil && !same {
		return fmt.Errorf("integration target and administrative connection reached different PostgreSQL servers")
	}
	return err
}

func verifyITTarget(ctx context.Context, conn, manager *pgx.Conn, expected postgres.DatabaseIdentity, name string) error {
	if err := verifyITServer(ctx, conn, manager); err != nil {
		return err
	}
	if err := checkITDatabase(ctx, conn, name); err != nil {
		return err
	}
	actual, err := postgres.ReadDatabaseIdentity(ctx, conn, name)
	if err == nil && actual != expected {
		return fmt.Errorf("integration database %q changed since verification", name)
	}
	return err
}

func verifyMissingITDatabase(ctx context.Context, target *pgx.ConnConfig, manager *pgx.Conn) error {
	conn, err := pgx.ConnectConfig(ctx, target)
	if err == nil {
		conn.Close(ctx)
		return fmt.Errorf("integration database %q is reachable but absent from the management server", target.Database)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "3D000" {
		return fmt.Errorf("verify absence of integration database %q: %w", target.Database, err)
	}
	// The target name cannot accept a connection yet. Use a maintenance database
	// on the target route to verify the server before creating anything. Target
	// and admin roles may have CONNECT on different maintenance databases.
	databases := []string{"postgres"}
	if adminDB := manager.Config().Database; adminDB != "postgres" {
		databases = append(databases, adminDB)
	}
	probe := target.Copy()
	for _, database := range databases {
		probe.Database = database
		conn, err = postgres.ConnectDatabase(ctx, probe)
		if err == nil {
			defer conn.Close(ctx)
			return verifyITServer(ctx, conn, manager)
		}
		if !errors.As(err, &pgErr) || (pgErr.Code != "42501" && pgErr.Code != "3D000") {
			return err
		}
	}
	return fmt.Errorf("cannot verify the target server through a maintenance database: %w", err)
}

// requireIT returns the integration-test pool or skips the test (env not
// set — a bare `go test ./...` stays green without Docker).
func requireIT(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if itPool == nil {
		t.Skip("integration tests disabled: set DATAHUB_IT_ADMIN_URL and DATAHUB_IT_DATABASE_URL (or run `make test-int`)")
	}
	return itPool
}

// resetDB clears all data tables in one statement (FK order is handled
// by CASCADE; RESTART IDENTITY resets identity sequences).
// Suite isolation: tests do not depend on execution order within the package.
func resetDB(t *testing.T) {
	t.Helper()
	pool := requireIT(t)
	ctx := context.Background()
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := checkITDatabase(ctx, tx.Conn(), pool.Config().ConnConfig.Database); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `TRUNCATE TABLE annotations, embeddings, records, dataset_versions, groups, datasets RESTART IDENTITY CASCADE`)
		return err
	})
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
}

func newDataset(t *testing.T, key string) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	err := itPool.QueryRow(context.Background(),
		`INSERT INTO datasets (dataset_key, name, description, task_type) VALUES ($1, $2, $3, $4) RETURNING id`,
		key, key, "integration test dataset", "text").Scan(&id)
	if err != nil {
		t.Fatalf("create dataset %q: %v", key, err)
	}
	return id
}

func newVersion(t *testing.T, datasetID pgtype.UUID, key string, number int) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	err := itPool.QueryRow(context.Background(),
		`INSERT INTO dataset_versions (dataset_id, version_key, version_number) VALUES ($1, $2, $3) RETURNING id`,
		datasetID, key, number).Scan(&id)
	if err != nil {
		t.Fatalf("create version %q: %v", key, err)
	}
	return id
}

// makeRecord builds a RecordInput with a valid canonical content_hash
// (domain.ContentHash — same algorithm as the importer and HTTP adapter).
func makeRecord(t *testing.T, versionKey, externalKey, groupKey, split, text string) domain.RecordInput {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	h, err := domain.ContentHash(groupKey, split, payload)
	if err != nil {
		t.Fatalf("content hash for %s: %v", externalKey, err)
	}
	return domain.RecordInput{
		VersionKey:  versionKey,
		ExternalKey: externalKey,
		GroupKey:    groupKey,
		Split:       split,
		ContentHash: h,
		Payload:     payload,
	}
}

// bulkUpsert runs RecordBulkUpsert in a separate transaction and behaves
// like the HTTP adapter: on conflict or error — full package rollback.
func bulkUpsert(t *testing.T, pool *pgxpool.Pool, datasetID, versionID pgtype.UUID, recs []domain.RecordInput) (application.UpsertCounts, error) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	counts, err := application.RecordBulkUpsert(ctx, tx, datasetID, versionID, recs)
	if err != nil {
		return counts, err
	}
	return counts, tx.Commit(ctx)
}

func countRows(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count query: %v", err)
	}
	return n
}

func uuidString(u pgtype.UUID) string {
	b := u.Bytes
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
