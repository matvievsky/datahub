// Package integration содержит интеграционные и конкурентные тесты
// прикладного слоя DataHub (фаза 6, PLAN.md «Собственные тесты»).
//
// Тесты выполняются против ОТДЕЛЬНОЙ базы datahub_it: TestMain берёт admin
// DSN из env DATAHUB_IT_ADMIN_URL (создаёт БД при отсутствии), применяет
// встроенные миграции к DATAHUB_IT_DATABASE_URL и открывает пул. Без env все
// тесты пропускаются, поэтому голый `go test ./...` остаётся зелёным без
// Docker (цель make test-int; dev-базы datahub и datahub_test не трогаются).
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/polygon/internal/adapter/postgres"
	"github.com/matvievsky/polygon/internal/application"
	"github.com/matvievsky/polygon/internal/domain"
)

var itPool *pgxpool.Pool

func TestMain(m *testing.M) {
	adminURL := os.Getenv("DATAHUB_IT_ADMIN_URL")
	dbURL := os.Getenv("DATAHUB_IT_DATABASE_URL")
	if adminURL == "" || dbURL == "" {
		fmt.Fprintln(os.Stderr, "integration: DATAHUB_IT_ADMIN_URL/DATAHUB_IT_DATABASE_URL not set — tests skip (run `make test-int`)")
		os.Exit(m.Run())
	}
	ctx := context.Background()

	dbName := dbURL[strings.LastIndex(dbURL, "/")+1:]
	if q := strings.IndexByte(dbName, '?'); q >= 0 {
		dbName = dbName[:q]
	}

	adminPool, err := postgres.NewPool(ctx, adminURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration: admin pool: %v\n", err)
		os.Exit(1)
	}
	var exists bool
	if err := adminPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, dbName).Scan(&exists); err != nil {
		fmt.Fprintf(os.Stderr, "integration: check database %q: %v\n", dbName, err)
		os.Exit(1)
	}
	if !exists {
		if _, err := adminPool.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
			fmt.Fprintf(os.Stderr, "integration: create database %q: %v\n", dbName, err)
			os.Exit(1)
		}
	}
	adminPool.Close()

	if err := postgres.Migrate(ctx, dbURL, false); err != nil {
		fmt.Fprintf(os.Stderr, "integration: migrate: %v\n", err)
		os.Exit(1)
	}
	itPool, err = postgres.NewPool(ctx, dbURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration: pool: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	itPool.Close()
	os.Exit(code)
}

// requireIT возвращает пул интеграционных тестов или пропускает тест (env не
// задан — голый `go test ./...` остаётся зелёным без Docker).
func requireIT(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if itPool == nil {
		t.Skip("integration tests disabled: set DATAHUB_IT_ADMIN_URL and DATAHUB_IT_DATABASE_URL (or run `make test-int`)")
	}
	return itPool
}

// resetDB очищает все data-таблицы одним statement (FK-порядок обеспечивает
// CASCADE; RESTART IDENTITY сбрасывает identity-последовательности).
// Изоляция suite'ов: тесты не зависят от порядка выполнения внутри пакета.
func resetDB(t *testing.T) {
	t.Helper()
	pool := requireIT(t)
	if _, err := pool.Exec(context.Background(),
		`TRUNCATE TABLE annotations, embeddings, records, dataset_versions, groups, datasets RESTART IDENTITY CASCADE`); err != nil {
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

// makeRecord собирает RecordInput с валидным каноническим content_hash
// (domain.ContentHash — тот же алгоритм, что у импортёра и HTTP-адаптера).
func makeRecord(t *testing.T, versionKey, externalKey, groupKey, split, text string) domain.RecordInput {
	t.Helper()
	payload := json.RawMessage(fmt.Sprintf(`{"text":%q}`, text))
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

// bulkUpsert выполняет RecordBulkUpsert в отдельной транзакции и ведёт себя
// как HTTP-адаптер: при конфликте или ошибке — полный откат пакета.
func bulkUpsert(t *testing.T, pool *pgxpool.Pool, datasetID, versionID pgtype.UUID, recs []domain.RecordInput) (application.UpsertCounts, *application.ConflictResult, error) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	counts, conflict, err := application.RecordBulkUpsert(ctx, tx, datasetID, versionID, recs)
	if err != nil {
		tx.Rollback(ctx)
		return counts, conflict, err
	}
	if conflict != nil {
		tx.Rollback(ctx) // пакет отклонён целиком: частичных вставок нет
		return counts, conflict, nil
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return counts, conflict, nil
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
