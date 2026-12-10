package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/application"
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

type bulkConflictResponse struct {
	Error     errorDetail                 `json:"error"`
	Conflicts []application.ConflictEntry `json:"conflicts"`
}

// handleRecordsBulk — POST /versions/{id}/records:bulk: bulk record load via
// application.RecordBulkUpsert (idempotent on (version_id, external_key);
// content_hash conflict → 409 with full package rollback in one transaction
// — no partial inserts).
func (s *Server) handleRecordsBulk(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if ref.Status != "draft" {
		s.writeErr(w, &domain.AppError{Code: domain.CodeConflict,
			Message: fmt.Sprintf("version is not editable in status %q; published versions are immutable", ref.Status)})
		return
	}
	var req struct {
		Records []domain.RecordInput `json:"records"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if len(req.Records) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"inserted": 0, "skipped": 0, "conflicts": []any{}})
		return
	}
	for _, rec := range req.Records {
		if err := domain.ValidateRecord(rec, nil); err != nil {
			s.writeErr(w, err)
			return
		}
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer tx.Rollback(r.Context()) // no-op after Commit
	counts, err := application.RecordBulkUpsert(r.Context(), tx, ref.DatasetID, ref.ID, req.Records)
	if conflict, ok := errors.AsType[*application.BulkConflictError](err); ok {
		writeJSON(w, http.StatusConflict, bulkConflictResponse{
			Error: errorDetail{
				Code:    http.StatusConflict,
				Message: "bulk upsert conflict: different content_hash values for the same external_key; the whole package was rolled back",
			},
			Conflicts: conflict.Details,
		})
		return
	}
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"inserted":  counts.Inserted,
		"skipped":   counts.Skipped,
		"conflicts": []any{},
	})
}

// handleListRecords — GET /versions/{id}/records?split=&limit=&cursor=:
// records with keyset pagination (created_at DESC, id DESC;
// keyset cursor on (created_at, id) excludes duplicates and gaps).
func (s *Server) handleListRecords(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	q := r.URL.Query()

	limit := 100
	if ls := q.Get("limit"); ls != "" {
		parsed, perr := strconv.Atoi(ls)
		if perr != nil || parsed < 1 {
			writeBadRequest(w, "limit must be a positive integer")
			return
		}
		if parsed > 1000 {
			parsed = 1000
		}
		limit = parsed
	}
	split := q.Get("split")
	if split != "" && !domain.ValidSplits[split] {
		writeUnprocessable(w, "split must be one of train/val/test")
		return
	}

	var hasCursor bool
	var cursorTS time.Time
	var cursorID int64
	if cs := q.Get("cursor"); cs != "" {
		var derr error
		cursorTS, cursorID, derr = DecodeCursor(cs)
		if derr != nil {
			writeBadRequest(w, "invalid cursor")
			return
		}
		hasCursor = true
	}

	args := []any{ref.ID}
	conds := []string{"version_id = $1"}
	if split != "" {
		args = append(args, split)
		conds = append(conds, fmt.Sprintf("split = $%d", len(args)))
	}
	if hasCursor {
		args = append(args, cursorTS, cursorID)
		conds = append(conds, fmt.Sprintf("(created_at, id) < ($%d, $%d)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	query := fmt.Sprintf(`SELECT id, external_key, group_key, split, payload, content_hash, created_at
		FROM readable_records WHERE %s ORDER BY created_at DESC, id DESC LIMIT $%d`,
		strings.Join(conds, " AND "), len(args))

	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()

	items := make([]recordItem, 0, limit)
	for rows.Next() {
		var it recordItem
		var payload []byte
		if err := rows.Scan(&it.ID, &it.ExternalKey, &it.GroupKey, &it.Split,
			&payload, &it.ContentHash, &it.CreatedAt); err != nil {
			s.writeErr(w, err)
			return
		}
		it.Payload = json.RawMessage(payload)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		s.writeErr(w, err)
		return
	}

	var nextCursor *string
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		encoded := EncodeCursor(last.CreatedAt, last.ID)
		nextCursor = &encoded
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": nextCursor})
}
