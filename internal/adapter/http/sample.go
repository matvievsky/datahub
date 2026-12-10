package http

import (
	"context"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

// sampleItem — a sample record; canonical_label is required for stratified.
type sampleItem struct {
	recordItem
	CanonicalLabel *string `json:"canonical_label"`
}

// handleSample — GET /versions/{id}/sample?split=&n=&strategy=&seed=:
// random or stratified sample. Stratification by canonical label
// (annotator_a), largest-remainder quotas, ties broken by label name.
func (s *Server) handleSample(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	q := r.URL.Query()

	split := q.Get("split")
	if split != "" && !domain.ValidSplits[split] {
		writeUnprocessable(w, "split must be one of train/val/test")
		return
	}
	n := 10
	if ns := q.Get("n"); ns != "" {
		parsed, perr := strconv.Atoi(ns)
		if perr != nil || parsed < 1 || parsed > 10000 {
			writeBadRequest(w, "n must be an integer between 1 and 10000")
			return
		}
		n = parsed
	}
	strategy := q.Get("strategy")
	if strategy == "" {
		strategy = "random"
	}
	if strategy != "random" && strategy != "stratified" {
		writeUnprocessable(w, "strategy must be one of random/stratified")
		return
	}
	var seed int64
	if ss := q.Get("seed"); ss != "" {
		parsed, perr := strconv.ParseInt(ss, 10, 64)
		if perr != nil {
			writeBadRequest(w, "seed must be an integer")
			return
		}
		seed = parsed
	}

	items, err := s.sampleItems(r.Context(), ref.ID, split, n, strategy, seed)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":    items,
		"strategy": strategy,
		"n":        len(items),
	})
}

// Rank selection and row retrieval must see the same records and labels,
// including when a draft is being edited during the request.
func (s *Server) sampleItems(ctx context.Context, versionID pgtype.UUID, split string, n int, strategy string, seed int64) ([]sampleItem, error) {
	items := make([]sampleItem, 0)
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.pool, opts, func(tx pgx.Tx) error {
		ids, err := application.SampleRecordIDs(ctx, tx, versionID, split, n, strategy, seed)
		if err != nil || len(ids) == 0 {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT r.id, r.external_key, r.group_key, r.split, r.payload, r.content_hash, r.created_at,
			       `+application.CanonicalLabelSQL+`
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
