package application

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/matvievsky/datahub/internal/domain"
)

// sampleItem — a sample record; canonical_label is required for stratified.
type sampleItem struct {
	recordItem
	CanonicalLabel *string `json:"canonical_label"`
}

func SampleStrategy(name string) (string, error) {
	switch name {
	case "", "random":
		return "random", nil
	case "stratified":
		return "stratified", nil
	default:
		return "", domain.ValidationError("strategy must be one of random/stratified")
	}
}

// Rank selection and row retrieval must see the same records and labels,
// including when a draft is being edited during the request.
func (s *Service) SampleRecords(ctx context.Context, versionID pgtype.UUID, split string, n int, strategy string, seed int64) ([]sampleItem, error) {
	items := make([]sampleItem, 0)
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.pool, opts, func(tx pgx.Tx) error {
		ids, err := SampleRecordIDs(ctx, tx, versionID, split, n, strategy, seed)
		if err != nil || len(ids) == 0 {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT r.id, r.external_key, r.group_key, r.split, r.payload, r.content_hash, r.created_at,
			       `+CanonicalLabelSQL+`
			FROM unnest($1::bigint[]) WITH ORDINALITY AS picked(id, ord)
			JOIN readable_records r ON r.id = picked.id
			ORDER BY picked.ord`, ids)
		if err != nil {
			return err
		}
		items, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (sampleItem, error) {
			var item sampleItem
			err := row.Scan(&item.ID, &item.ExternalKey, &item.GroupKey, &item.Split, &item.Payload,
				&item.ContentHash, &item.CreatedAt, &item.CanonicalLabel)
			return item, err
		})
		return err
	})
	return items, err
}
