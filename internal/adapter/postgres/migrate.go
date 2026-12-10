package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/golang-migrate/migrate/v4"
	migratepg "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/matvievsky/datahub/internal/migrations"
)

// Migrate applies migrations with golang-migrate: Up() to head, or Step(-1)
// when down is true. The SQL files are embedded in the binary.
func Migrate(ctx context.Context, url string, down bool) error {
	db, err := sql.Open("pgx", url)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	return MigrateDB(ctx, db, down)
}

// MigrateDB applies the embedded migrations using an existing connection pool.
func MigrateDB(ctx context.Context, db *sql.DB, down bool) error {
	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("migration source: %w", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migration connection: %w", err)
	}
	defer conn.Close()
	driver, err := migratepg.WithConnection(ctx, conn, &migratepg.Config{})
	if err != nil {
		return fmt.Errorf("migration driver: %w", err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "postgres", driver)
	if err != nil {
		return fmt.Errorf("migrate init: %w", err)
	}
	var runErr error
	if down {
		runErr = m.Steps(-1)
	} else {
		runErr = m.Up()
	}
	if errors.Is(runErr, migrate.ErrNoChange) {
		fmt.Println("migrations: already at head, no change")
		return nil
	}
	return runErr
}

// Version reports the current applied migration version ("0" for empty DB).
func Version(url string) (string, error) {
	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return "", err
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		return "", err
	}
	defer db.Close()
	driver, err := migratepg.WithInstance(db, &migratepg.Config{})
	if err != nil {
		return "", err
	}
	m, err := migrate.NewWithInstance("iofs", src, "postgres", driver)
	if err != nil {
		return "", err
	}
	ver, dirty, err := m.Version()
	if err != nil {
		if errors.Is(err, migrate.ErrNilVersion) {
			return "0 (no migrations applied)", nil
		}
		return "", err
	}
	return fmt.Sprintf("%d (dirty=%t)", ver, dirty), nil
}
