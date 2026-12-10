package application

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/matvievsky/datahub/internal/domain"
)

// AnnotationRow — an annotation with its resolved version-record reference.
type AnnotationRow struct {
	RecordID       int64           `json:"record_id"`
	AnnotationKey  string          `json:"annotation_key"`
	AnnotationType string          `json:"annotation_type"`
	Value          json.RawMessage `json:"value"`
	Annotator      string          `json:"annotator"`
	Confidence     *string         `json:"confidence"` // text form of numeric; nil → NULL
}

// EmbeddingRow — an embedding with its resolved version-record reference.
type EmbeddingRow struct {
	RecordID   int64  `json:"record_id"`
	Model      string `json:"embedding_model"`
	VectorText string `json:"-"` // "[v1,v2,...]" text literal for the ::vector cast
}

func annotationRow(recordID int64, input domain.AnnotationInput) AnnotationRow {
	row := AnnotationRow{
		RecordID:       recordID,
		AnnotationKey:  input.AnnotationKey,
		AnnotationType: input.AnnotationType,
		Value:          input.Value,
		Annotator:      input.Annotator,
	}
	if input.Confidence != "" {
		confidence := input.Confidence.String()
		row.Confidence = &confidence
	}
	return row
}

func embeddingRow(recordID int64, input domain.EmbeddingInput) EmbeddingRow {
	return EmbeddingRow{RecordID: recordID, Model: input.EmbeddingModel, VectorText: FormatVector(input.Vector)}
}

// embeddingPair — unique (record_id, embedding_model) pair.
type embeddingPair struct {
	recordID int64
	model    string
}

const (
	annotationChunk = 1000
	embeddingChunk  = 200
	checkChunkSize  = 5000
)

// AnnotationBulkInsert inserts new keys and counts identical annotations as skipped.
// A reused key with different content rejects the caller's transaction.
func AnnotationBulkInsert(ctx context.Context, tx pgx.Tx, rows []AnnotationRow) (UpsertCounts, error) {
	var counts UpsertCounts
	for start := 0; start < len(rows); start += annotationChunk {
		chunk := rows[start:min(start+annotationChunk, len(rows))]
		inserted, err := insertAnnotationsChunk(ctx, tx, chunk)
		if err != nil {
			return UpsertCounts{}, err
		}
		counts.Inserted += inserted
		counts.Skipped += len(chunk) - inserted
	}
	return counts, nil
}

func insertAnnotationsChunk(ctx context.Context, tx pgx.Tx, rows []AnnotationRow) (int, error) {
	const input = `WITH incoming AS (
		SELECT (item->>'record_id')::bigint AS record_id, item->>'annotation_type' AS annotation_type,
		       item->>'annotation_key' AS annotation_key, item->'value' AS value,
		       item->>'annotator' AS annotator, (item->>'confidence')::numeric AS confidence
		FROM jsonb_array_elements($1::jsonb) AS batch(item)
	) `
	// Skip stored keys before INSERT so a replay against a published version
	// never fires its immutability trigger. The unique constraint handles races.
	tag, err := tx.Exec(ctx, input+`
		INSERT INTO annotations (record_id, annotation_type, annotation_key, value, annotator, confidence)
		SELECT record_id, annotation_type, annotation_key, value, annotator, confidence
		FROM incoming i
		WHERE NOT EXISTS (SELECT 1 FROM annotations a WHERE a.annotation_key = i.annotation_key)
		ORDER BY annotation_key
		ON CONFLICT (annotation_key) DO NOTHING`, rows)
	if err != nil {
		return 0, err
	}
	inserted := int(tag.RowsAffected())
	if inserted == len(rows) {
		return inserted, nil
	}

	// A fresh READ COMMITTED snapshot includes any concurrent winner of ON CONFLICT.
	var conflictKey string
	err = tx.QueryRow(ctx, input+`
		SELECT i.annotation_key
		FROM incoming i LEFT JOIN annotations a ON a.annotation_key = i.annotation_key
		WHERE (a.record_id, a.annotation_type, a.value, a.annotator, a.confidence)
		      IS DISTINCT FROM (i.record_id, i.annotation_type, i.value, i.annotator, i.confidence)
		ORDER BY i.annotation_key LIMIT 1`, rows).Scan(&conflictKey)
	if err == pgx.ErrNoRows {
		return inserted, nil
	}
	if err != nil {
		return 0, err
	}
	return 0, &domain.AppError{Code: domain.CodeConflict,
		Message: fmt.Sprintf("annotation key %q already has different content or belongs to another record", conflictKey)}
}

// EmbeddingBulkInsert bulk-inserts embeddings in the given transaction.
// Idempotent: existing (record_id, embedding_model) pairs (UNIQUE) are
// skipped. Insert is race-safe via
// ON CONFLICT (record_id, embedding_model) DO NOTHING; the vector is
// passed as text with an explicit ::vector cast.
func EmbeddingBulkInsert(ctx context.Context, tx pgx.Tx, rows []EmbeddingRow) (UpsertCounts, error) {
	if len(rows) == 0 {
		return UpsertCounts{}, nil
	}
	recordIDs := make([]int64, 0, len(rows))
	seenRec := make(map[int64]bool, len(rows))
	for _, r := range rows {
		if !seenRec[r.RecordID] {
			seenRec[r.RecordID] = true
			recordIDs = append(recordIDs, r.RecordID)
		}
	}
	existing, err := existingEmbeddings(ctx, tx, recordIDs)
	if err != nil {
		return UpsertCounts{}, err
	}
	inPkg := make(map[embeddingPair]bool, len(rows))
	var toInsert []EmbeddingRow
	for _, r := range rows {
		p := embeddingPair{r.RecordID, r.Model}
		if existing[p] || inPkg[p] {
			continue
		}
		inPkg[p] = true
		toInsert = append(toInsert, r)
	}
	var inserted int
	for start := 0; start < len(toInsert); start += embeddingChunk {
		end := min(start+embeddingChunk, len(toInsert))
		n, err := insertEmbeddingsChunk(ctx, tx, toInsert[start:end])
		if err != nil {
			return UpsertCounts{}, err
		}
		inserted += n
	}
	return UpsertCounts{Inserted: inserted, Skipped: len(rows) - inserted}, nil
}

func existingEmbeddings(ctx context.Context, tx pgx.Tx, recordIDs []int64) (map[embeddingPair]bool, error) {
	out := make(map[embeddingPair]bool, len(recordIDs))
	for start := 0; start < len(recordIDs); start += checkChunkSize {
		end := min(start+checkChunkSize, len(recordIDs))
		rows, err := tx.Query(ctx,
			`SELECT record_id, embedding_model FROM embeddings WHERE record_id = ANY($1::bigint[])`, recordIDs[start:end])
		if err != nil {
			return nil, err
		}
		if err := func() error {
			defer rows.Close()
			for rows.Next() {
				var id int64
				var m string
				if err := rows.Scan(&id, &m); err != nil {
					return err
				}
				out[embeddingPair{id, m}] = true
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func insertEmbeddingsChunk(ctx context.Context, tx pgx.Tx, rows []EmbeddingRow) (int, error) {
	var b strings.Builder
	args := make([]any, 0, len(rows)*3)
	b.WriteString("INSERT INTO embeddings (record_id, embedding_model, embedding) VALUES ")
	for i := range rows {
		if i > 0 {
			b.WriteByte(',')
		}
		base := len(args) + 1
		fmt.Fprintf(&b, "($%d,$%d,$%d::text::vector)", base, base+1, base+2)
		r := rows[i]
		args = append(args, r.RecordID, r.Model, r.VectorText)
	}
	b.WriteString(" ON CONFLICT (record_id, embedding_model) DO NOTHING")
	tag, err := tx.Exec(ctx, b.String(), args...)
	return int(tag.RowsAffected()), err
}
