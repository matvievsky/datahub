package application

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/matvievsky/datahub/internal/domain"
)

// recordItem — a record in GET /versions/{id}/records, sample and export responses.
type recordItem struct {
	ID          int64           `json:"id"`
	ExternalKey string          `json:"external_key"`
	GroupKey    string          `json:"group_key"`
	Split       string          `json:"split"`
	Payload     json.RawMessage `json:"payload"`
	ContentHash string          `json:"content_hash"`
	CreatedAt   time.Time       `json:"created_at"`
}

// RecordPosition identifies a row in descending (created_at, id) order.
type RecordPosition struct {
	CreatedAt time.Time
	ID        int64
}

type RecordPage struct {
	Items []recordItem
	Next  *RecordPosition
}

func (s *Service) ListRecords(ctx context.Context, versionID pgtype.UUID, split string, limit int, after *RecordPosition) (RecordPage, error) {
	if limit < 1 {
		return RecordPage{}, &domain.AppError{Code: domain.CodeBadRequest, Message: "limit must be a positive integer"}
	}
	args := []any{versionID}
	conds := []string{"version_id = $1"}
	if split != "" {
		args = append(args, split)
		conds = append(conds, fmt.Sprintf("split = $%d", len(args)))
	}
	if after != nil {
		args = append(args, after.CreatedAt, after.ID)
		conds = append(conds, fmt.Sprintf("(created_at, id) < ($%d, $%d)", len(args)-1, len(args)))
	}
	limit = min(limit, 1000)
	args = append(args, limit+1)
	query := fmt.Sprintf(`SELECT id, external_key, group_key, split, payload, content_hash, created_at
		FROM readable_records WHERE %s ORDER BY created_at DESC, id DESC LIMIT $%d`,
		strings.Join(conds, " AND "), len(args))
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return RecordPage{}, err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (recordItem, error) {
		var item recordItem
		var payload []byte
		err := row.Scan(&item.ID, &item.ExternalKey, &item.GroupKey, &item.Split, &payload, &item.ContentHash, &item.CreatedAt)
		item.Payload = payload
		return item, err
	})
	if err != nil {
		return RecordPage{}, err
	}
	page := RecordPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := items[limit-1]
		page.Next = &RecordPosition{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return page, nil
}
