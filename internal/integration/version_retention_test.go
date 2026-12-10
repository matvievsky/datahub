package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

func requireRetentionError(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "published version is immutable" {
		t.Fatalf("expected publication guard, got %v", err)
	}
}

func TestDeleteVersionRetention(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := t.Context()
	ds := newDataset(t, "delete-version")
	draft := newVersion(t, ds, "v1", 1)
	published := newVersion(t, ds, "v2", 2)
	for _, v := range []pgtype.UUID{draft, published} {
		record := makeRecord(t, "", "one", "g", "train", "retained data")
		if _, err := bulkUpsert(t, pool, ds, v, []domain.RecordInput{record}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := application.PublishVersion(ctx, pool, published); err != nil {
		t.Fatal(err)
	}

	for _, status := range []string{"published", "archived"} {
		t.Run(status, func(t *testing.T) {
			if status == "archived" {
				if _, err := pool.Exec(ctx, "UPDATE dataset_versions SET status='archived' WHERE id=$1", published); err != nil {
					t.Fatal(err)
				}
			}
			_, err := pool.Exec(ctx, "UPDATE dataset_versions SET status='archived', published_at=NULL WHERE id=$1", published)
			requireRetentionError(t, err)
			_, err = pool.Exec(ctx, "DELETE FROM dataset_versions WHERE id=$1", published)
			requireRetentionError(t, err)
			_, err = pool.Exec(ctx, "DELETE FROM datasets WHERE id=$1", ds)
			requireRetentionError(t, err)
			if got := countRows(t, pool, `SELECT count(*) FROM records r JOIN dataset_versions v ON v.id=r.version_id
				JOIN datasets d ON d.id=v.dataset_id WHERE d.id=$1`, ds); got != 2 {
				t.Fatalf("failed cascade left %d records across the two versions", got)
			}
		})
	}

	if _, err := pool.Exec(ctx, "DELETE FROM dataset_versions WHERE id=$1", draft); err != nil {
		t.Fatalf("delete draft: %v", err)
	}
	if got := countRows(t, pool, "SELECT count(*) FROM records WHERE version_id=$1", draft); got != 0 {
		t.Fatalf("draft cascade left %d records", got)
	}
}

func TestConcurrentDatasetDeletionAndPublication(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	for _, first := range []string{"publish", "delete"} {
		t.Run(first+" first", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ds := newDataset(t, first)
			v := newVersion(t, ds, "v1", 1)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			done := make(chan error, 1)
			if first == "publish" {
				// Hold the publication UPDATE open so the cascading DELETE starts
				// with a snapshot in which the version is still a draft.
				if _, err := tx.Exec(ctx, "UPDATE dataset_versions SET status='published', published_at=now() WHERE id=$1", v); err != nil {
					t.Fatal(err)
				}
				go func() {
					_, err := pool.Exec(ctx, "DELETE FROM datasets WHERE id=$1", ds)
					done <- err
				}()
			} else {
				if _, err := tx.Exec(ctx, "DELETE FROM datasets WHERE id=$1", ds); err != nil {
					t.Fatal(err)
				}
				go func() {
					_, err := application.PublishVersion(ctx, pool, v)
					done <- err
				}()
			}
			waitForLockWait(t, ctx, pool, tx.Conn().PgConn().PID())
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if first == "publish" {
				requireRetentionError(t, err)
				if n := countRows(t, pool, "SELECT count(*) FROM dataset_versions WHERE id=$1 AND status='published'", v); n != 1 {
					t.Fatal("published version disappeared")
				}
			} else {
				var appErr *domain.AppError
				if !errors.As(err, &appErr) || appErr.Code != domain.CodeNotFound {
					t.Fatalf("publish after cascade: %v", err)
				}
			}
		})
	}
}
