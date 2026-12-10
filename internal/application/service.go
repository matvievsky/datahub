// Package application implements DataHub's dataset operations for the API and CLI.
package application

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/domain"
)

type Service struct {
	pool *pgxpool.Pool
}

func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

func (s *Service) CheckDatabase(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return s.pool.Ping(ctx)
}

// UpsertCounts — result of classifying a bulk_upsert package.
type UpsertCounts struct {
	Inserted  int `json:"inserted"`
	Skipped   int `json:"skipped"`
	Conflicts int `json:"conflicts"`
}

// ConflictEntry — details of one key conflict.
type ConflictEntry struct {
	ExternalKey string `json:"external_key"`
	StoredHash  string `json:"stored_hash"`
	PackageHash string `json:"package_hash"`
}

// BulkConflictError identifies every record that disagrees with a stored or
// earlier in-package hash. The caller must roll back the transaction.
type BulkConflictError struct {
	Details []ConflictEntry
}

func (e *BulkConflictError) Error() string {
	details := make([]string, len(e.Details))
	for i, d := range e.Details {
		details[i] = fmt.Sprintf("%s: stored %s, package %s", d.ExternalKey, d.StoredHash, d.PackageHash)
	}
	return "bulk upsert conflict: " + strings.Join(details, "; ")
}

const recordInsertChunk = 2000

// RecordBulkUpsert inserts new records and skips identical replays. A key
// with two different content hashes rejects the whole package. The caller
// commits on success and rolls back on conflict or error.
func RecordBulkUpsert(ctx context.Context, tx pgx.Tx, datasetID, versionID pgtype.UUID, records []domain.RecordInput) (UpsertCounts, error) {
	return upsertRecordChunk(ctx, tx, datasetID, versionID, records, nil)
}

// The importer reports group mismatches per line. Those rows still participate
// in hash classification before their keys can be excluded from a successful import.
func upsertRecordChunk(ctx context.Context, tx pgx.Tx, datasetID, versionID pgtype.UUID, records []domain.RecordInput, excludedKeys map[string]bool) (UpsertCounts, error) {
	if len(records) == 0 {
		return UpsertCounts{}, nil
	}
	// Serialize record packages for this version before acquiring unique keys.
	// Records can then keep their input order, including for identity assignment.
	if _, err := tx.Exec(ctx, `SELECT id FROM dataset_versions WHERE id = $1 FOR NO KEY UPDATE`, versionID); err != nil {
		return UpsertCounts{}, err
	}
	keys := make([]string, len(records))
	for i, r := range records {
		keys[i] = r.ExternalKey
	}
	existing, err := existingRecordHashes(ctx, tx, versionID, keys)
	if err != nil {
		return UpsertCounts{}, err
	}
	counts := UpsertCounts{}
	var conflicts []ConflictEntry
	var toInsert []domain.RecordInput
	for _, r := range records {
		if old, ok := existing[r.ExternalKey]; ok {
			if strings.EqualFold(old, r.ContentHash) {
				counts.Skipped++
			} else {
				conflicts = append(conflicts, ConflictEntry{ExternalKey: r.ExternalKey, StoredHash: old, PackageHash: r.ContentHash})
			}
			continue
		}
		// Later occurrences of this new key must also match its first hash.
		existing[r.ExternalKey] = r.ContentHash
		toInsert = append(toInsert, r)
	}
	if len(conflicts) > 0 {
		counts.Conflicts = len(conflicts)
		return counts, &BulkConflictError{Details: conflicts}
	}
	if len(excludedKeys) > 0 {
		excluded := func(r domain.RecordInput) bool { return excludedKeys[r.ExternalKey] }
		records = slices.DeleteFunc(records, excluded)
		toInsert = slices.DeleteFunc(toInsert, excluded)
		counts.Skipped = len(records) - len(toInsert)
	}
	if len(toInsert) > 0 {
		if err := ensureGroups(ctx, tx, datasetID, toInsert); err != nil {
			return UpsertCounts{}, err
		}
		for start := 0; start < len(toInsert); start += recordInsertChunk {
			end := min(start+recordInsertChunk, len(toInsert))
			if err := insertRecordsChunk(ctx, tx, versionID, toInsert[start:end]); err != nil {
				return UpsertCounts{}, err
			}
		}
	}
	if err := preservePayloadSources(ctx, tx, versionID, records); err != nil {
		return UpsertCounts{}, err
	}
	counts.Inserted = len(toInsert)
	return counts, nil
}

func existingRecordHashes(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID, keys []string) (map[string]string, error) {
	rows, err := tx.Query(ctx, `SELECT external_key, content_hash FROM records
		WHERE version_id = $1 AND external_key = ANY($2::text[])`, versionID, keys)
	if err != nil {
		return nil, err
	}
	hashes := make(map[string]string, len(keys))
	var key, hash string
	_, err = pgx.ForEachRow(rows, []any{&key, &hash}, func() error {
		hashes[key] = hash
		return nil
	})
	return hashes, err
}

// ensureGroups claims new group keys and checks the winning split after any
// concurrent insert has committed.
func ensureGroups(ctx context.Context, tx pgx.Tx, datasetID pgtype.UUID, records []domain.RecordInput) error {
	seen := make(map[string]string, len(records))
	keys := make([]string, 0, len(records))
	splits := make([]string, 0, len(records))
	for _, r := range records {
		if split, ok := seen[r.GroupKey]; ok {
			if split != r.Split {
				return domain.ValidationError("group %q has both split %q and %q in the same package", r.GroupKey, split, r.Split)
			}
			continue
		}
		seen[r.GroupKey] = r.Split
		keys = append(keys, r.GroupKey)
		splits = append(splits, r.Split)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO groups (dataset_id, group_key, split)
		SELECT $1, group_key, split FROM unnest($2::text[], $3::text[]) AS p(group_key, split)
		ORDER BY group_key COLLATE "C"
		ON CONFLICT (dataset_id, group_key) DO NOTHING`, datasetID, keys, splits)
	if err != nil {
		return err
	}
	var key, claimed, requested string
	err = tx.QueryRow(ctx, `
		SELECT g.group_key, g.split, p.split
		FROM unnest($2::text[], $3::text[]) AS p(group_key, split)
		JOIN groups g ON g.dataset_id = $1 AND g.group_key = p.group_key
		WHERE g.split <> p.split LIMIT 1`, datasetID, keys, splits).Scan(&key, &claimed, &requested)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return domain.ValidationError("group %q already has split %q, got %q", key, claimed, requested)
}

// insertRecordsChunk — multi-row INSERT of records; payload is passed as
// text and cast to jsonb explicitly ($n::text::jsonb).
func insertRecordsChunk(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID, rows []domain.RecordInput) error {
	var b strings.Builder
	args := make([]any, 0, len(rows)*6)
	b.WriteString("INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash) VALUES ")
	for i := range rows {
		if i > 0 {
			b.WriteByte(',')
		}
		base := len(args) + 1
		fmt.Fprintf(&b, "($%d,$%d,$%d,$%d,$%d::text::jsonb,$%d)", base, base+1, base+2, base+3, base+4, base+5)
		args = append(args, versionID, rows[i].ExternalKey, rows[i].GroupKey, rows[i].Split, string(rows[i].Payload), strings.ToLower(rows[i].ContentHash))
	}
	_, err := tx.Exec(ctx, b.String(), args...)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "22P05" { // untranslatable_character
		return domain.ValidationError("record payload contains a character that cannot be stored in PostgreSQL JSONB")
	}
	return err
}
