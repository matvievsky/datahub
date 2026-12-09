package application

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// AnnotationRow — аннотация с разрешённой ссылкой на запись версии.
type AnnotationRow struct {
	RecordID       int64           `json:"record_id"`
	AnnotationKey  string          `json:"annotation_key"`
	AnnotationType string          `json:"annotation_type"`
	Value          json.RawMessage `json:"value"`
	Annotator      string          `json:"annotator"`
	Confidence     *string         `json:"confidence"` // текстовое представление numeric; nil → NULL
}

// EmbeddingRow — эмбеддинг с разрешённой ссылкой на запись версии.
type EmbeddingRow struct {
	RecordID   int64  `json:"record_id"`
	Model      string `json:"embedding_model"`
	VectorText string `json:"-"` // текстовый литерал "[v1,v2,...]" для каста ::vector
}

// embeddingPair — уникальная пара (record_id, embedding_model).
type embeddingPair struct {
	recordID int64
	model    string
}

const (
	annotationChunk = 1000
	embeddingChunk  = 200
	checkChunkSize  = 5000
)

// AnnotationBulkInsert массово вставляет аннотации в переданной транзакции
// (вызывающий код коммитит или откатывает). Идемпотентно: существующие
// annotation_key (UNIQUE) пропускаются как skipped. Ссылка на запись
// разрешена вызывающим кодом (record_id); вставка race-safe через
// ON CONFLICT (annotation_key) DO NOTHING.
func AnnotationBulkInsert(ctx context.Context, tx pgx.Tx, rows []AnnotationRow) (UpsertCounts, error) {
	if len(rows) == 0 {
		return UpsertCounts{}, nil
	}
	keys := make([]string, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, r := range rows {
		if !seen[r.AnnotationKey] {
			seen[r.AnnotationKey] = true
			keys = append(keys, r.AnnotationKey)
		}
	}
	existing, err := existingAnnotationKeys(ctx, tx, keys)
	if err != nil {
		return UpsertCounts{}, err
	}
	counts := UpsertCounts{}
	inPkg := make(map[string]bool, len(rows))
	var toInsert []AnnotationRow
	for _, r := range rows {
		if existing[r.AnnotationKey] || inPkg[r.AnnotationKey] {
			counts.Skipped++
			continue
		}
		inPkg[r.AnnotationKey] = true
		toInsert = append(toInsert, r)
	}
	for start := 0; start < len(toInsert); start += annotationChunk {
		end := min(start+annotationChunk, len(toInsert))
		if err := insertAnnotationsChunk(ctx, tx, toInsert[start:end]); err != nil {
			return UpsertCounts{}, err
		}
	}
	counts.Inserted = len(toInsert)
	return counts, nil
}

func existingAnnotationKeys(ctx context.Context, tx pgx.Tx, keys []string) (map[string]bool, error) {
	out := make(map[string]bool, len(keys))
	for start := 0; start < len(keys); start += checkChunkSize {
		end := min(start+checkChunkSize, len(keys))
		rows, err := tx.Query(ctx,
			`SELECT annotation_key FROM annotations WHERE annotation_key = ANY($1::text[])`, keys[start:end])
		if err != nil {
			return nil, err
		}
		if err := func() error {
			defer rows.Close()
			for rows.Next() {
				var k string
				if err := rows.Scan(&k); err != nil {
					return err
				}
				out[k] = true
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func insertAnnotationsChunk(ctx context.Context, tx pgx.Tx, rows []AnnotationRow) error {
	if len(rows) == 0 {
		return nil
	}
	var b strings.Builder
	args := make([]any, 0, len(rows)*6)
	b.WriteString("INSERT INTO annotations (record_id, annotation_type, annotation_key, value, annotator, confidence) VALUES ")
	for i := range rows {
		if i > 0 {
			b.WriteByte(',')
		}
		base := len(args) + 1
		fmt.Fprintf(&b, "($%d,$%d,$%d,$%d::text::jsonb,$%d,$%d::text::numeric)",
			base, base+1, base+2, base+3, base+4, base+5)
		r := rows[i]
		args = append(args, r.RecordID, r.AnnotationType, r.AnnotationKey, string(r.Value), r.Annotator, r.Confidence)
	}
	b.WriteString(" ON CONFLICT (annotation_key) DO NOTHING")
	_, err := tx.Exec(ctx, b.String(), args...)
	return err
}

// EmbeddingBulkInsert массово вставляет эмбеддинги в переданной транзакции.
// Идемпотентно: существующие пары (record_id, embedding_model) (UNIQUE)
// пропускаются как skipped. Вставка race-safe через
// ON CONFLICT (record_id, embedding_model) DO NOTHING; вектор передаётся
// текстом с явным кастом ::vector.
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
	counts := UpsertCounts{}
	inPkg := make(map[embeddingPair]bool, len(rows))
	var toInsert []EmbeddingRow
	for _, r := range rows {
		p := embeddingPair{r.RecordID, r.Model}
		if existing[p] || inPkg[p] {
			counts.Skipped++
			continue
		}
		inPkg[p] = true
		toInsert = append(toInsert, r)
	}
	for start := 0; start < len(toInsert); start += embeddingChunk {
		end := min(start+embeddingChunk, len(toInsert))
		if err := insertEmbeddingsChunk(ctx, tx, toInsert[start:end]); err != nil {
			return UpsertCounts{}, err
		}
	}
	counts.Inserted = len(toInsert)
	return counts, nil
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

func insertEmbeddingsChunk(ctx context.Context, tx pgx.Tx, rows []EmbeddingRow) error {
	if len(rows) == 0 {
		return nil
	}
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
	_, err := tx.Exec(ctx, b.String(), args...)
	return err
}
