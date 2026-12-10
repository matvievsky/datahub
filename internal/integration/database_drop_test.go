package integration

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestITDefaultAdminFollowsExplicitTarget(t *testing.T) {
	const work = "postgresql://dev@work:5432/project"
	const target = "postgresql://runner@tests:5544/feature_it?sslmode=disable"
	admin, _, err := itConnections(work, "feature_it", "", target)
	if err != nil {
		t.Fatal(err)
	}
	cfg := admin.ConnConfig
	if cfg.Host != "tests" || cfg.Port != 5544 || cfg.User != "runner" || cfg.Database != "postgres" || cfg.TLSConfig != nil {
		t.Errorf("unexpected management connection: %s@%s:%d/%s", cfg.User, cfg.Host, cfg.Port, cfg.Database)
	}
}

// Set DATABASE_URL and DATAHUB_IT_SECOND_SERVER_URL to two disposable PostgreSQL
// servers with CREATEDB and pgvector. Only a fresh random database name is used.
func TestITDropUsesTargetServer(t *testing.T) {
	base := os.Getenv("DATABASE_URL")
	second := os.Getenv("DATAHUB_IT_SECOND_SERVER_URL")
	if second == "" {
		t.Skip("set DATAHUB_IT_SECOND_SERVER_URL for the two-server drop test")
	}
	if base == "" {
		t.Fatal("DATABASE_URL must select the first disposable server")
	}
	name := "drop_it_$" + rand.Text()
	firstAdmin := dropTestURL(t, base, "postgres")
	secondAdmin := dropTestURL(t, second, "postgres")
	target := dropTestURL(t, second, name)
	ctx := t.Context()
	first := openDropTestServer(t, firstAdmin, name)
	other := openDropTestServer(t, secondAdmin, name)
	for _, drop := range []bool{false, true} {
		pool, err := prepareIT(ctx, base, name, firstAdmin, target, drop)
		if pool != nil {
			pool.Close()
		}
		if err == nil || databaseOID(t, first, name) != 0 || databaseOID(t, other, name) != 0 {
			t.Fatalf("mismatched servers with no fixture (drop=%t): expected refusal and two absent databases", drop)
		}
	}
	primaryPool, err := prepareIT(ctx, base, name, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	primaryPool.Close()
	if databaseOID(t, other, name) != 0 {
		t.Fatal("the test requires two distinct PostgreSQL servers")
	}
	secondPool, err := prepareIT(ctx, base, name, secondAdmin, target, false)
	if err != nil {
		t.Fatal(err)
	}
	secondPool.Close()
	firstOID, secondOID := databaseOID(t, first, name), databaseOID(t, other, name)
	if firstOID == 0 || secondOID == 0 {
		t.Fatal("expected a disposable database on each server")
	}

	// Both copies belong to the test harness. A marker or database name alone
	// does not prove that the management session is on the target server.
	if _, err := prepareIT(ctx, base, name, firstAdmin, target, true); err == nil {
		t.Error("drop with the wrong explicit management server succeeded")
	}
	if databaseOID(t, first, name) != firstOID || databaseOID(t, other, name) != secondOID {
		t.Fatal("drop with mismatched servers changed a database")
	}
	for range 2 {
		if _, err := prepareIT(ctx, base, name, "", target, true); err != nil {
			t.Fatal(err)
		}
		if databaseOID(t, first, name) != firstOID || databaseOID(t, other, name) != 0 {
			t.Fatal("drop must remove only the database on the explicit target server")
		}
	}

	// Someone else reuses the old name after the test database was dropped.
	if _, err := other.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	replacement := databaseOID(t, other, name)
	if _, err := prepareIT(ctx, base, name, "", target, true); err == nil {
		t.Error("drop accepted a database created outside the test harness")
	}
	if databaseOID(t, other, name) != replacement || databaseOID(t, first, name) != firstOID {
		t.Fatal("drop changed the replacement or the same-named database on the other server")
	}
}

func dropTestURL(t *testing.T, raw, name string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("use a PostgreSQL URL for each drop test server")
	}
	u.Path = "/" + name
	q := u.Query()
	q.Del("dbname")
	u.RawQuery = q.Encode()
	return u.String()
}

func openDropTestServer(t *testing.T, url, name string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if databaseOID(t, conn, name) != 0 {
		t.Fatal("fixture database name already exists")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()); err != nil {
			t.Errorf("clean up drop test: %v", err)
		}
	})
	return conn
}

func databaseOID(t *testing.T, conn *pgx.Conn, name string) int64 {
	t.Helper()
	var oid int64
	err := conn.QueryRow(t.Context(), `SELECT coalesce((SELECT oid::bigint FROM pg_database WHERE datname=$1), 0)`, name).Scan(&oid)
	if err != nil {
		t.Fatal(err)
	}
	return oid
}
