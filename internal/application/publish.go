package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/domain"
)

// VersionState — version state (for the publish response and idempotent retries).
type VersionState struct {
	VersionKey      string             `json:"version_key"`
	Status          string             `json:"status"`
	RecordCount     int64              `json:"record_count"`
	VersionChecksum string             `json:"version_checksum"`
	PublishedAt     pgtype.Timestamptz `json:"published_at"`
}

// UsableEmbeddingSQL checks the stored vector with pgvector's own cosine
// arithmetic. A zero or overflowing float32 squared norm gives NaN against
// itself, even when the distance to a different query vector looks finite.
const UsableEmbeddingSQL = "(e.embedding <=> e.embedding) <> 'NaN'::double precision"

// PublishVersion locks the version before checking invariants and computing
// the checksum. Triggers on its data acquire a conflicting shared lock.
func PublishVersion(ctx context.Context, pool *pgxpool.Pool, versionID pgtype.UUID) (VersionState, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return VersionState{}, fmt.Errorf("publish: begin: %w", err)
	}
	defer tx.Rollback(ctx) // no-op after Commit

	st, err := lockVersionState(ctx, tx, versionID)
	if err != nil {
		return VersionState{}, err
	}
	switch st.Status {
	case "published":
		return st, nil // idempotent retry: already published
	case "draft":
		// ok, publishing
	default:
		return VersionState{}, &domain.AppError{Code: domain.CodeConflict,
			Message: fmt.Sprintf("version %s in status %q cannot be published", st.VersionKey, st.Status)}
	}

	if err := checkPublishInvariants(ctx, tx, versionID); err != nil {
		return VersionState{}, err
	}
	if err := normalizeDraftHashes(ctx, tx, versionID); err != nil {
		return VersionState{}, fmt.Errorf("publish: normalize content hashes: %w", err)
	}
	count, checksum, err := versionChecksum(ctx, tx, versionID)
	if err != nil {
		return VersionState{}, err
	}
	err = tx.QueryRow(ctx,
		`UPDATE dataset_versions SET status = 'published', published_at = now(), record_count = $2, version_checksum = $3
		 WHERE id = $1 RETURNING published_at`,
		versionID, count, checksum).Scan(&st.PublishedAt)
	if err != nil {
		return VersionState{}, fmt.Errorf("publish: update: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return VersionState{}, fmt.Errorf("publish: commit: %w", err)
	}
	st.Status = "published"
	st.RecordCount = count
	st.VersionChecksum = checksum
	return st, nil
}

func lockVersionState(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID) (VersionState, error) {
	var st VersionState
	err := tx.QueryRow(ctx,
		`SELECT version_key, status, COALESCE(record_count, 0), COALESCE(version_checksum, ''), published_at
		 FROM dataset_versions WHERE id = $1 FOR UPDATE`, versionID).
		Scan(&st.VersionKey, &st.Status, &st.RecordCount, &st.VersionChecksum, &st.PublishedAt)
	if err == pgx.ErrNoRows {
		return VersionState{}, &domain.AppError{Code: domain.CodeNotFound, Message: "version not found"}
	}
	if err != nil {
		return VersionState{}, fmt.Errorf("publish: load version: %w", err)
	}
	return st, nil
}

// checkPublishInvariants — pre-publish checks:
//  1. group_key → one split: every version record matches the canonical
//     groups table mapping (UNIQUE(dataset_id, group_key)); a mismatch or
//     a missing groups row is an invariant violation.
//  2. Annotation and embedding references point to existing records
//     (guards against dangling references; FKs guarantee this in the
//     schema, but the check makes violations visible at publish level).
//  3. Stored embeddings have a usable norm for cosine search.
func checkPublishInvariants(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID) error {
	var mismatched int
	err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM records r
		JOIN dataset_versions v ON v.id = r.version_id
		LEFT JOIN groups g ON g.dataset_id = v.dataset_id AND g.group_key = r.group_key
		WHERE v.id = $1 AND (g.split IS DISTINCT FROM r.split)`, versionID).Scan(&mismatched)
	if err != nil {
		return fmt.Errorf("publish: group/split invariant: %w", err)
	}
	if mismatched > 0 {
		return &domain.AppError{Code: domain.CodeValidation,
			Message: fmt.Sprintf("group/split invariant violated: %d record(s) disagree with the groups mapping", mismatched)}
	}
	var dangling int
	err = tx.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM annotations a LEFT JOIN records r ON r.id = a.record_id WHERE r.id IS NULL)
		     + (SELECT count(*) FROM embeddings e LEFT JOIN records r ON r.id = e.record_id WHERE r.id IS NULL)`).Scan(&dangling)
	if err != nil {
		return fmt.Errorf("publish: reference invariant: %w", err)
	}
	if dangling > 0 {
		return &domain.AppError{Code: domain.CodeValidation,
			Message: fmt.Sprintf("reference invariant violated: %d dangling annotation/embedding reference(s)", dangling)}
	}
	var key, model string
	err = tx.QueryRow(ctx, `
		SELECT r.external_key, e.embedding_model FROM embeddings e JOIN records r ON r.id = e.record_id
		WHERE r.version_id = $1 AND NOT (`+UsableEmbeddingSQL+`) LIMIT 1`, versionID).Scan(&key, &model)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("publish: embedding norm: %w", err)
	}
	return domain.ValidationError("record %q model %q: embedding has an unusable cosine norm", key, model)
}

// Old writers preserved the caller's hex spelling. Normalize the locked
// draft and its numeric payload sources together so that an export can
// reproduce the checksum. Already published versions keep their original bytes.
func normalizeDraftHashes(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID) error {
	_, err := tx.Exec(ctx, `
		WITH mixed AS (
			SELECT id, content_hash FROM records
			WHERE version_id = $1 AND content_hash <> lower(content_hash)
		), old_sources AS (
			DELETE FROM record_payload_sources s USING mixed m
			WHERE (s.record_id, s.content_hash) = (m.id, m.content_hash)
			RETURNING s.record_id, s.content_hash, s.document
		), canonical_sources AS (
			INSERT INTO record_payload_sources (record_id, content_hash, document)
			SELECT record_id, lower(content_hash), document FROM old_sources
			ON CONFLICT (record_id, content_hash) DO NOTHING
		)
		UPDATE records r SET content_hash = lower(m.content_hash)
		FROM mixed m WHERE r.id = m.id`, versionID)
	return err
}

// versionChecksum verifies the payload that would be exported for each record
// before including its external_key|content_hash line in the version checksum.
func versionChecksum(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID) (int64, string, error) {
	rows, err := tx.Query(ctx, `
		SELECT external_key, group_key, split, payload, content_hash, needs_payload_check
		FROM readable_records WHERE version_id = $1 ORDER BY external_key COLLATE "C"`, versionID)
	if err != nil {
		return 0, "", fmt.Errorf("publish: checksum query: %w", err)
	}
	h := sha256.New()
	var count int64
	var key, group, split, storedHash string
	var payload []byte
	var needsSourceCheck bool
	_, err = pgx.ForEachRow(rows, []any{&key, &group, &split, &payload, &storedHash, &needsSourceCheck}, func() error {
		hash, err := domain.ContentHash(group, split, payload)
		if err != nil {
			return domain.ValidationError("record %q: cannot compute content_hash: %v", key, err)
		}
		if hash != storedHash {
			if needsSourceCheck {
				return domain.ValidationError("record %q needs its original JSON payload; re-import the source dataset before publishing", key)
			}
			return domain.ValidationError("record %q: content_hash mismatch: stored %s, computed %s", key, storedHash, hash)
		}
		fmt.Fprintf(h, "%s|%s\n", key, hash)
		count++
		return nil
	})
	if err != nil {
		return 0, "", fmt.Errorf("publish: checksum rows: %w", err)
	}
	return count, hex.EncodeToString(h.Sum(nil)), nil
}
