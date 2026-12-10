package application

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/domain"
)

// UpsertVersionRecords validates and writes a complete batch to a draft version.
func (s *Service) UpsertVersionRecords(ctx context.Context, version VersionRef, records []domain.RecordInput) (UpsertCounts, error) {
	if len(records) == 0 {
		return UpsertCounts{}, nil
	}
	for _, record := range records {
		if err := domain.ValidateRecord(record, nil); err != nil {
			return UpsertCounts{}, err
		}
	}
	return writeBatch(ctx, s.pool, func(tx pgx.Tx) (UpsertCounts, error) {
		return RecordBulkUpsert(ctx, tx, version.DatasetID, version.ID, records)
	})
}

// InsertVersionEmbeddings resolves record keys within the requested version and
// writes the validated batch atomically.
func (s *Service) InsertVersionEmbeddings(ctx context.Context, versionID pgtype.UUID, inputs []domain.EmbeddingInput) (UpsertCounts, error) {
	if len(inputs) == 0 {
		return UpsertCounts{}, nil
	}
	keys := make([]string, 0, len(inputs))
	seen := make(map[string]bool, len(inputs))
	for _, input := range inputs {
		if err := domain.ValidateEmbedding(input); err != nil {
			return UpsertCounts{}, err
		}
		if !seen[input.ExternalKey] {
			seen[input.ExternalKey] = true
			keys = append(keys, input.ExternalKey)
		}
	}
	idByKey, err := recordIDsByKey(ctx, s.pool, versionID, keys)
	if err != nil {
		return UpsertCounts{}, err
	}
	batch := make([]EmbeddingRow, 0, len(inputs))
	for _, input := range inputs {
		batch = append(batch, embeddingRow(idByKey[input.ExternalKey], input))
	}
	return writeBatch(ctx, s.pool, func(tx pgx.Tx) (UpsertCounts, error) {
		return EmbeddingBulkInsert(ctx, tx, batch)
	})
}

func recordIDsByKey(ctx context.Context, pool *pgxpool.Pool, versionID pgtype.UUID, keys []string) (map[string]int64, error) {
	rows, err := pool.Query(ctx,
		`SELECT id, external_key FROM records WHERE version_id = $1 AND external_key = ANY($2)`, versionID, keys)
	if err != nil {
		return nil, err
	}
	idByKey := make(map[string]int64, len(keys))
	var id int64
	var key string
	_, err = pgx.ForEachRow(rows, []any{&id, &key}, func() error {
		idByKey[key] = id
		return nil
	})
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, k := range keys {
		if _, ok := idByKey[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, &domain.AppError{Code: domain.CodeNotFound,
			Message: fmt.Sprintf("record(s) not found in version: %s", strings.Join(missing[:min(len(missing), 5)], ", "))}
	}
	return idByKey, nil
}

// CreateRecordAnnotation reports whether the annotation was newly created.
func (s *Service) CreateRecordAnnotation(ctx context.Context, recordID int64, input domain.AnnotationInput) (bool, error) {
	var status string
	err := s.pool.QueryRow(ctx,
		`SELECT r.external_key, v.status FROM records r
		 JOIN dataset_versions v ON v.id = r.version_id WHERE r.id = $1`, recordID).
		Scan(&input.ExternalKey, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, &domain.AppError{Code: domain.CodeNotFound, Message: "record not found"}
	}
	if err != nil {
		return false, err
	}
	if status != "draft" {
		return false, &domain.AppError{Code: domain.CodeConflict,
			Message: fmt.Sprintf("record belongs to a version in status %q; published versions are immutable", status)}
	}
	if err := domain.ValidateAnnotation(input); err != nil {
		return false, err
	}
	counts, err := writeBatch(ctx, s.pool, func(tx pgx.Tx) (UpsertCounts, error) {
		return AnnotationBulkInsert(ctx, tx, []AnnotationRow{annotationRow(recordID, input)})
	})
	return counts.Inserted > 0, err
}

func writeBatch(ctx context.Context, pool *pgxpool.Pool, write func(pgx.Tx) (UpsertCounts, error)) (UpsertCounts, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return UpsertCounts{}, err
	}
	defer tx.Rollback(ctx)
	counts, err := write(tx)
	if err != nil {
		return UpsertCounts{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return UpsertCounts{}, err
	}
	return counts, nil
}
