package application

import (
	"context"
	"encoding/json"
	"iter"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// exportItem — one line of the streaming JSONL export.
type exportItem struct {
	ID          int64           `json:"id"`
	ExternalKey string          `json:"external_key"`
	GroupKey    string          `json:"group_key"`
	Split       string          `json:"split"`
	Payload     json.RawMessage `json:"payload"`
	ContentHash string          `json:"content_hash"`
}

// ExportRecords streams records in ID order and releases the connection when iteration stops.
func (s *Service) ExportRecords(ctx context.Context, versionID pgtype.UUID, split string) iter.Seq2[exportItem, error] {
	return func(yield func(exportItem, error) bool) {
		rows, err := s.exportRows(ctx, versionID, split)
		if err != nil {
			yield(exportItem{}, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var item exportItem
			var payload []byte
			if err := rows.Scan(&item.ID, &item.ExternalKey, &item.GroupKey, &item.Split, &payload, &item.ContentHash); err != nil {
				yield(exportItem{}, err)
				return
			}
			item.Payload = payload
			if !yield(item, nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(exportItem{}, err)
		}
	}
}

// Check legacy payloads before exposing the first record to the caller.
func (s *Service) exportRows(ctx context.Context, versionID pgtype.UUID, split string) (pgx.Rows, error) {
	if err := ValidateSplit(split); err != nil {
		return nil, err
	}
	if err := CheckLegacyExport(ctx, s.pool, versionID, split); err != nil {
		return nil, err
	}
	query := `SELECT id, external_key, group_key, split, payload, content_hash FROM readable_records WHERE version_id = $1`
	args := []any{versionID}
	if split != "" {
		query += " AND split = $2"
		args = append(args, split)
	}
	return s.pool.Query(ctx, query+" ORDER BY id", args...)
}
