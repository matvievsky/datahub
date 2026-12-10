package postgres

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ConnectDatabase verifies the physical database selected by the server, even
// when a proxy rewrites the database name in the startup message.
func ConnectDatabase(ctx context.Context, cfg *pgx.ConnConfig) (*pgx.Conn, error) {
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var actual string
	err = conn.QueryRow(ctx, "SELECT pg_catalog.current_database()").Scan(&actual)
	expected := cfg.Database
	if expected == "" {
		expected = cfg.User
	}
	if err == nil && actual != expected {
		err = fmt.Errorf("connection requested %q but reached database %q", expected, actual)
	}
	if err != nil {
		conn.Close(ctx)
		return nil, err
	}
	return conn, nil
}

// Separate markers prevent one tool from claiming another tool's database.
type DisposablePurpose int

const (
	BenchmarkDatabase DisposablePurpose = iota
	IntegrationDatabase
)

func (p DisposablePurpose) markerPrefix() string {
	switch p {
	case BenchmarkDatabase:
		return "datahub-benchmark/v1:"
	case IntegrationDatabase:
		return "datahub-integration/v1:"
	default:
		panic("unknown disposable database purpose")
	}
}

// DatabaseIdentity identifies an instance of a disposable database in the catalog.
type DatabaseIdentity struct {
	OID    uint32
	Marker string
}

var markerSuffix = regexp.MustCompile("^[A-Z2-7]{26,}$")

func (id DatabaseIdentity) IsFor(purpose DisposablePurpose) bool {
	suffix, ok := strings.CutPrefix(id.Marker, purpose.markerPrefix())
	return ok && markerSuffix.MatchString(suffix)
}

type databaseRowReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func ReadDatabaseIdentity(ctx context.Context, conn databaseRowReader, name string) (DatabaseIdentity, error) {
	var id DatabaseIdentity
	err := conn.QueryRow(ctx, `SELECT oid, coalesce(pg_catalog.shobj_description(oid, 'pg_database'), '')
		FROM pg_catalog.pg_database WHERE datname=$1`, name).Scan(&id.OID, &id.Marker)
	return id, err
}

// CreateDisposableDatabase creates a new database owned by the specified tool.
// PostgreSQL cannot create a database and comment on it in one transaction.
// Publish a newly marked database under its final name only at commit.
func CreateDisposableDatabase(ctx context.Context, admin *pgx.Conn, name string, purpose DisposablePurpose) (DatabaseIdentity, error) {
	stage := "datahub_setup_" + rand.Text()
	quotedStage := pgx.Identifier{stage}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+quotedStage+" TEMPLATE template0"); err != nil {
		return DatabaseIdentity{}, err
	}
	marker := purpose.markerPrefix() + rand.Text() // Fixed prefix and base32, safe in a SQL literal.
	var id DatabaseIdentity
	err := pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "COMMENT ON DATABASE "+quotedStage+" IS '"+marker+"'"); err != nil {
			return err
		}
		var err error
		id, err = ReadDatabaseIdentity(ctx, tx, stage)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "ALTER DATABASE "+quotedStage+" RENAME TO "+pgx.Identifier{name}.Sanitize())
		return err
	})
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, cleanupErr := admin.Exec(cleanup, "DROP DATABASE "+quotedStage); cleanupErr != nil {
			return DatabaseIdentity{}, errors.Join(err, fmt.Errorf("clean up temporary database %q: %w", stage, cleanupErr))
		}
		return DatabaseIdentity{}, err
	}
	return id, nil
}

// DropDisposableDatabase verifies the OID and marker inside the rename transaction so even a concurrent
// replacement of the original name cannot turn into a DROP of somebody else's DB.
func DropDisposableDatabase(ctx context.Context, admin *pgx.Conn, name string, expected DatabaseIdentity, purpose DisposablePurpose) error {
	stage := "datahub_drop_" + rand.Text()
	quotedStage := pgx.Identifier{stage}.Sanitize()
	err := pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{name}.Sanitize()+" RENAME TO "+quotedStage); err != nil {
			return err
		}
		id, err := ReadDatabaseIdentity(ctx, tx, stage)
		if err != nil {
			return err
		}
		if id != expected || !id.IsFor(purpose) {
			return fmt.Errorf("disposable database %q changed since verification", name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = admin.Exec(ctx, "DROP DATABASE "+quotedStage)
	if err != nil {
		// Restore its public name so an operator can retry a failed drop.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, restoreErr := admin.Exec(cleanup, "ALTER DATABASE "+quotedStage+" RENAME TO "+pgx.Identifier{name}.Sanitize()); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore temporary database %q to %q: %w", stage, name, restoreErr))
		}
		return fmt.Errorf("drop failed, restored database %q: %w", name, err)
	}
	return nil
}
