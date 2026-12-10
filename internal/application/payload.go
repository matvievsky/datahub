package application

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/domain"
)

// Only JSON numbers with a fraction or exponent can lose their Python type
// or the sign of zero in JSONB. A match inside a string just triggers a check.
var possibleJSONFloat = regexp.MustCompile(`[0-9][.eE]`)

// preservePayloadSources also handles exact replays of rows written before
// migration 3. It never changes the record or its published checksum.
func preservePayloadSources(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID, records []domain.RecordInput) error {
	inputs := make(map[string]domain.RecordInput)
	var keys []string
	for _, r := range records {
		if possibleJSONFloat.Match(r.Payload) {
			keys = append(keys, r.ExternalKey)
			inputs[r.ExternalKey] = r
		}
	}
	if len(keys) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT r.id, r.external_key, r.content_hash, r.payload
		FROM records r
		WHERE r.version_id = $1 AND r.external_key = ANY($2)
		  AND NOT EXISTS (SELECT 1 FROM record_payload_sources s
		                  WHERE s.record_id = r.id AND s.content_hash = r.content_hash)`, versionID, keys)
	if err != nil {
		return err
	}
	var ids []int64
	var hashes, sources []string
	var id int64
	var key, storedHash string
	var stored []byte
	_, err = pgx.ForEachRow(rows, []any{&id, &key, &storedHash, &stored}, func() error {
		input := inputs[key]
		hash, err := domain.ContentHash(input.GroupKey, input.Split, stored)
		if err != nil {
			return err
		}
		if !strings.EqualFold(hash, storedHash) {
			document, err := domain.CanonicalRecord(input.GroupKey, input.Split, input.Payload)
			if err != nil {
				return err
			}
			ids = append(ids, id)
			hashes = append(hashes, storedHash)
			sources = append(sources, string(document))
		}
		return nil
	})
	if err != nil || len(ids) == 0 {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO record_payload_sources (record_id, content_hash, document)
		SELECT id, hash, source::json FROM unnest($1::bigint[], $2::text[], $3::text[]) AS src(id, hash, source)
		ON CONFLICT (record_id, content_hash) DO NOTHING`, ids, hashes, sources)
	return err
}

// CheckLegacyExport finds unrecoverable legacy rows before the first JSONL
// line is sent. The partial index is empty on a fresh database.
func CheckLegacyExport(ctx context.Context, pool *pgxpool.Pool, versionID pgtype.UUID, split string) error {
	rows, err := pool.Query(ctx, `SELECT external_key, group_key, split, payload, content_hash
		FROM readable_records WHERE version_id=$1 AND needs_payload_check AND ($2='' OR split=$2)`, versionID, split)
	if err != nil {
		return err
	}
	var key, group, recordSplit, storedHash string
	var payload []byte
	_, err = pgx.ForEachRow(rows, []any{&key, &group, &recordSplit, &payload, &storedHash}, func() error {
		hash, err := domain.ContentHash(group, recordSplit, payload)
		if err != nil {
			return err
		}
		if !strings.EqualFold(hash, storedHash) {
			return &domain.AppError{Code: domain.CodeConflict,
				Message: fmt.Sprintf("record %q needs its original JSON payload; re-import the source dataset before exporting", key)}
		}
		return nil
	})
	return err
}
