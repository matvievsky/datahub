// Package application содержит прикладные сервисы DataHub (Фаза 2):
// bulk_upsert записей, атомарную публикацию версий и массовую вставку
// аннотаций и эмбеддингов. Сервисы общие для HTTP API и CLI-импортёра.
package application

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/matvievsky/polygon/internal/domain"
)

// UpsertCounts — результат классификации пакета bulk_upsert.
type UpsertCounts struct {
	Inserted  int `json:"inserted"`
	Skipped   int `json:"skipped"`
	Conflicts int `json:"conflicts"`
}

// ConflictEntry — детализация одного конфликта ключей.
type ConflictEntry struct {
	ExternalKey string `json:"external_key"`
	StoredHash  string `json:"stored_hash"`
	PackageHash string `json:"package_hash"`
}

// ConflictResult — ошибка уровня application (код 409): пакет отклонён
// целиком. Вызывающий код обязан откатить транзакцию — частичных вставок нет.
type ConflictResult struct {
	Counts  UpsertCounts    `json:"counts"`
	Details []ConflictEntry `json:"details"`
}

func (e *ConflictResult) Error() string {
	return fmt.Sprintf("bulk upsert conflict: %d record(s) with mismatching content_hash", len(e.Details))
}

const (
	recordInsertChunk = 2000
	recordCheckChunk  = 5000
)

// RecordBulkUpsert — race-safe пакетная вставка записей одной версии.
//
// Классификация по (version_id, external_key, content_hash):
//
//   - новый ключ → insert;
//   - ключ и хэш совпадают → skipped (noop);
//   - ключ есть, хэш отличается → conflict.
//
// Любой конфликт → ConflictResult (409): пакет отклоняется целиком,
// вызывающий код откатывает транзакцию (частичных вставок нет).
// Вставка race-safe: INSERT ... ON CONFLICT (version_id, external_key)
// DO NOTHING + post-check хэшей. В той же транзакции проставляются
// строки таблицы groups (dataset_id, group_key, split).
func RecordBulkUpsert(ctx context.Context, tx pgx.Tx, datasetID, versionID pgtype.UUID, records []domain.RecordInput) (UpsertCounts, *ConflictResult, error) {
	if len(records) == 0 {
		return UpsertCounts{}, nil, nil
	}
	keys := make([]string, 0, len(records))
	seenKey := make(map[string]bool, len(records))
	for _, r := range records {
		if !seenKey[r.ExternalKey] {
			seenKey[r.ExternalKey] = true
			keys = append(keys, r.ExternalKey)
		}
	}
	// 1. Предпроверка существующих ключей: классификация до вставок.
	existing, err := existingRecordHashes(ctx, tx, versionID, keys)
	if err != nil {
		return UpsertCounts{}, nil, err
	}
	counts := UpsertCounts{}
	var conflicts []ConflictEntry
	inPkg := make(map[string]bool, len(records))
	var toInsert []domain.RecordInput
	for _, r := range records {
		if old, ok := existing[r.ExternalKey]; ok {
			if strings.EqualFold(old, r.ContentHash) {
				counts.Skipped++
			} else {
				counts.Conflicts++
				conflicts = append(conflicts, ConflictEntry{ExternalKey: r.ExternalKey, StoredHash: old, PackageHash: r.ContentHash})
			}
			continue
		}
		if inPkg[r.ExternalKey] {
			counts.Skipped++ // дубликат ключа внутри пакета
			continue
		}
		inPkg[r.ExternalKey] = true
		toInsert = append(toInsert, r)
	}
	if len(conflicts) > 0 {
		c := UpsertCounts{Skipped: counts.Skipped, Conflicts: len(conflicts)}
		return c, &ConflictResult{Counts: c, Details: conflicts}, nil
	}
	if len(toInsert) == 0 {
		return counts, nil, nil
	}
	// 2. Группы пакета: (dataset_id, group_key, split) — ON CONFLICT DO NOTHING.
	if err := ensureGroups(ctx, tx, datasetID, toInsert); err != nil {
		return UpsertCounts{}, nil, err
	}
	// 3. Вставка записей чанками (race-safe).
	for start := 0; start < len(toInsert); start += recordInsertChunk {
		end := min(start+recordInsertChunk, len(toInsert))
		if err := insertRecordsChunk(ctx, tx, versionID, toInsert[start:end]); err != nil {
			return UpsertCounts{}, nil, err
		}
	}
	// 4. Post-check: каждый ключ пакета присутствует с ожидаемым хэшем
	//    (защита от гонки: параллельная вставка того же ключа с другим хэшем).
	insertedKeys := make([]string, 0, len(toInsert))
	for _, r := range toInsert {
		insertedKeys = append(insertedKeys, r.ExternalKey)
	}
	after, err := existingRecordHashes(ctx, tx, versionID, insertedKeys)
	if err != nil {
		return UpsertCounts{}, nil, err
	}
	for _, r := range toInsert {
		got, ok := after[r.ExternalKey]
		if !ok {
			return UpsertCounts{}, nil, fmt.Errorf("record %s: missing after insert", r.ExternalKey)
		}
		if !strings.EqualFold(got, r.ContentHash) {
			conflicts = append(conflicts, ConflictEntry{ExternalKey: r.ExternalKey, StoredHash: got, PackageHash: r.ContentHash})
		}
	}
	if len(conflicts) > 0 {
		c := UpsertCounts{Skipped: counts.Skipped, Conflicts: len(conflicts)}
		return c, &ConflictResult{Counts: c, Details: conflicts}, nil
	}
	counts.Inserted = len(toInsert)
	return counts, nil, nil
}

// existingRecordHashes — карта external_key → content_hash для существующих
// записей версии (чанками, чтобы не упираться в лимит параметров).
func existingRecordHashes(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID, keys []string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for start := 0; start < len(keys); start += recordCheckChunk {
		end := min(start+recordCheckChunk, len(keys))
		rows, err := tx.Query(ctx,
			`SELECT external_key, content_hash FROM records WHERE version_id = $1 AND external_key = ANY($2::text[])`,
			versionID, keys[start:end])
		if err != nil {
			return nil, err
		}
		if err := func() error {
			defer rows.Close()
			for rows.Next() {
				var k, h string
				if err := rows.Scan(&k, &h); err != nil {
					return err
				}
				out[k] = h
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ensureGroups проставляет строки groups для пакета записей
// (UNIQUE(dataset_id, group_key) → ON CONFLICT DO NOTHING).
func ensureGroups(ctx context.Context, tx pgx.Tx, datasetID pgtype.UUID, records []domain.RecordInput) error {
	type pair struct{ groupKey, split string }
	seen := make(map[pair]bool, len(records))
	pairs := make([]pair, 0, len(records))
	for _, r := range records {
		p := pair{r.GroupKey, r.Split}
		if !seen[p] {
			seen[p] = true
			pairs = append(pairs, p)
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	var b strings.Builder
	args := make([]any, 0, len(pairs)*2+1)
	args = append(args, datasetID)
	b.WriteString("INSERT INTO groups (dataset_id, group_key, split) VALUES ")
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte(',')
		}
		kIdx := len(args) + 1
		fmt.Fprintf(&b, "($1,$%d,$%d)", kIdx, kIdx+1)
		args = append(args, p.groupKey, p.split)
	}
	b.WriteString(" ON CONFLICT (dataset_id, group_key) DO NOTHING")
	_, err := tx.Exec(ctx, b.String(), args...)
	return err
}

// insertRecordsChunk — multi-row INSERT записей; payload передаётся
// текстом и приводится к jsonb явным кастом ($n::text::jsonb).
func insertRecordsChunk(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID, rows []domain.RecordInput) error {
	if len(rows) == 0 {
		return nil
	}
	var b strings.Builder
	args := make([]any, 0, len(rows)*6)
	b.WriteString("INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash) VALUES ")
	for i := range rows {
		if i > 0 {
			b.WriteByte(',')
		}
		base := len(args) + 1
		fmt.Fprintf(&b, "($%d,$%d,$%d,$%d,$%d::text::jsonb,$%d)", base, base+1, base+2, base+3, base+4, base+5)
		args = append(args, versionID, rows[i].ExternalKey, rows[i].GroupKey, rows[i].Split, string(rows[i].Payload), rows[i].ContentHash)
	}
	b.WriteString(" ON CONFLICT (version_id, external_key) DO NOTHING")
	_, err := tx.Exec(ctx, b.String(), args...)
	return err
}
