package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestITDerivesDatabaseWithoutChangingConnectionSettings(t *testing.T) {
	admin, target, err := itConnections("postgres://u:p%40ss@localhost:5544/project?sslmode=disable&application_name=it_runner&pool_max_conns=12", "feature_sandbox", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []*pgxpool.Config{admin, target} {
		c := cfg.ConnConfig
		if c.Port != 5544 || c.Host != "localhost" || c.User != "u" || c.Password != "p@ss" || c.TLSConfig != nil || c.RuntimeParams["application_name"] != "it_runner" || cfg.MaxConns != 12 {
			t.Fatal("deriving a database name changed connection or pool settings")
		}
	}
	if admin.ConnConfig.Database != "postgres" || target.ConnConfig.Database != "feature_sandbox" {
		t.Fatalf("admin database %q, test database %q", admin.ConnConfig.Database, target.ConnConfig.Database)
	}
}

func TestITRefusesUnsafeDatabaseBeforeConnecting(t *testing.T) {
	const working = "postgres://u@localhost:1/project?sslmode=disable"
	for _, tc := range []struct {
		name, base, db, admin, target, want string
	}{
		{"working URL supplied as test URL", working, "datahub_it", "", working, "IT_DATABASE_URL selects"},
		{"query overrides target path", working, "datahub_it", "", "postgres://u@localhost:1/datahub_it?dbname=project", "IT_DATABASE_URL selects"},
		{"working database requested for deletion", working, "project", "", "", "distinct working database"},
		{"working database has test suffix", "postgres://u@localhost:1/project_it", "project_it", "", "", "distinct working database"},
		{"target requested as admin", working, "datahub_it", "postgres://u@localhost:1/datahub_it", "", "IT_ADMIN_URL must select"},
		{"public API database", working, "datahub_test", "", "", "reserved"},
		{"identifier truncation", working, strings.Repeat("x", 61) + "_it", "", "", "up to 63 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, drop := range []bool{false, true} {
				_, err := prepareIT(context.Background(), tc.base, tc.db, tc.admin, tc.target, drop)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("drop=%t, want %q, got %v", drop, tc.want, err)
				}
			}
		})
	}
}

func TestITRejectsUnexpectedPhysicalDatabase(t *testing.T) {
	pool := requireIT(t)
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	// Simulate a proxy routing a second database alias to this test database.
	expected := "other_it"
	if pool.Config().ConnConfig.Database == expected {
		expected = "different_it"
	}
	_, target, err := itConnections("postgres://localhost/postgres", expected, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := target.AfterConnect(ctx, conn.Conn()); err == nil || !strings.Contains(err.Error(), "expected disposable database") {
		t.Fatalf("expected a refusal for a different physical database, got %v", err)
	}
}
