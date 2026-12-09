package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/polygon/internal/domain"
)

// VersionState — состояние версии (для ответа publish и идемпотентного повтора).
type VersionState struct {
	VersionKey      string             `json:"version_key"`
	Status          string             `json:"status"`
	RecordCount     int64              `json:"record_count"`
	VersionChecksum string             `json:"version_checksum"`
	PublishedAt     pgtype.Timestamptz `json:"published_at"`
}

// PublishVersion атомарно публикует draft-версию (общий сервис API и CLI):
//
//   - в одной транзакции: проверка инвариантов (group_key → один split;
//     ссылки аннотаций и эмбеддингов указывают на существующие записи),
//     расчёт record_count и version_checksum (sha256-hex по строкам
//     "external_key|content_hash\n", отсортированным по external_key)
//     и условный UPDATE ... SET status='published' WHERE status='draft';
//   - rowcount == 0 (версия уже опубликована) → идемпотентный повтор:
//     возвращается текущее состояние без ошибки;
//   - нарушенный инвариант → ошибка 422, версия не публикуется.
func PublishVersion(ctx context.Context, pool *pgxpool.Pool, versionID pgtype.UUID) (VersionState, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return VersionState{}, fmt.Errorf("publish: begin: %w", err)
	}
	defer tx.Rollback(ctx) // no-op после Commit

	st, err := loadVersionState(ctx, tx, versionID)
	if err != nil {
		return VersionState{}, err
	}
	switch st.Status {
	case "published":
		return st, nil // идемпотентный повтор: уже опубликована
	case "draft":
		// ок, публикуем
	default:
		return VersionState{}, &domain.AppError{Code: domain.CodeConflict,
			Message: fmt.Sprintf("version %s in status %q cannot be published", st.VersionKey, st.Status)}
	}

	if err := checkPublishInvariants(ctx, tx, versionID); err != nil {
		return VersionState{}, err
	}
	count, checksum, err := versionChecksum(ctx, tx, versionID)
	if err != nil {
		return VersionState{}, err
	}
	tag, err := tx.Exec(ctx,
		`UPDATE dataset_versions SET status = 'published', published_at = now(), record_count = $2, version_checksum = $3
		 WHERE id = $1 AND status = 'draft'`,
		versionID, count, checksum)
	if err != nil {
		return VersionState{}, fmt.Errorf("publish: update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// Конкурентная публикация между чтением и UPDATE: перечитать состояние.
		st2, err := loadVersionState(ctx, tx, versionID)
		if err != nil {
			return VersionState{}, err
		}
		return st2, nil // идемпотентный повтор
	}
	if err := tx.Commit(ctx); err != nil {
		return VersionState{}, fmt.Errorf("publish: commit: %w", err)
	}
	st.Status = "published"
	st.RecordCount = count
	st.VersionChecksum = checksum
	return st, nil
}

func loadVersionState(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID) (VersionState, error) {
	var st VersionState
	err := tx.QueryRow(ctx,
		`SELECT version_key, status, COALESCE(record_count, 0), COALESCE(version_checksum, ''), published_at
		 FROM dataset_versions WHERE id = $1`, versionID).
		Scan(&st.VersionKey, &st.Status, &st.RecordCount, &st.VersionChecksum, &st.PublishedAt)
	if err == pgx.ErrNoRows {
		return VersionState{}, &domain.AppError{Code: domain.CodeNotFound, Message: "version not found"}
	}
	if err != nil {
		return VersionState{}, fmt.Errorf("publish: load version: %w", err)
	}
	return st, nil
}

// checkPublishInvariants — проверки перед публикацией (§7 ТЗ):
//  1. group_key → один split: каждая запись версии совпадает с каноническим
//     отображением таблицы groups (UNIQUE(dataset_id, group_key));
//     расхождение или отсутствие строки groups — нарушение инварианта.
//  2. Ссылки аннотаций и эмбеддингов указывают на существующие записи
//     (защита от «висячих» ссылок; FK в схеме это гарантирует, но проверка
//     делает нарушение видимым на уровне публикации).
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
	return nil
}

// versionChecksum — record_count и version_checksum: sha256-hex по строкам
// "external_key|content_hash\n", отсортированным по external_key
// (COLLATE "C" — детерминированный байтовый порядок, воспроизводимый Python).
func versionChecksum(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID) (int64, string, error) {
	rows, err := tx.Query(ctx,
		`SELECT external_key, content_hash FROM records WHERE version_id = $1 ORDER BY external_key COLLATE "C"`, versionID)
	if err != nil {
		return 0, "", fmt.Errorf("publish: checksum query: %w", err)
	}
	h := sha256.New()
	var count int64
	if err := func() error {
		defer rows.Close()
		for rows.Next() {
			var ek, ch string
			if err := rows.Scan(&ek, &ch); err != nil {
				return err
			}
			h.Write([]byte(ek))
			h.Write([]byte("|"))
			h.Write([]byte(ch))
			h.Write([]byte("\n"))
			count++
		}
		return rows.Err()
	}(); err != nil {
		return 0, "", fmt.Errorf("publish: checksum rows: %w", err)
	}
	return count, hex.EncodeToString(h.Sum(nil)), nil
}
