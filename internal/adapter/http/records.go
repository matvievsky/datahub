package http

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

type bulkConflictResponse struct {
	Error     errorDetail                 `json:"error"`
	Conflicts []application.ConflictEntry `json:"conflicts"`
}

// handleRecordsBulk — POST /versions/{id}/records:bulk: bulk record load via
// application.RecordBulkUpsert (idempotent on (version_id, external_key);
// content_hash conflict → 409 with full package rollback in one transaction
// — no partial inserts).
func (s *Server) handleRecordsBulk(w http.ResponseWriter, r *http.Request) {
	ref, err := s.app.ResolveEditableVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	var req struct {
		Records []domain.RecordInput `json:"records"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	counts, err := s.app.UpsertVersionRecords(r.Context(), ref, req.Records)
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
	ref, err := s.app.ResolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	q := r.URL.Query()
	limit := 100
	if ls := q.Get("limit"); ls != "" {
		limit, err = strconv.Atoi(ls)
		if err != nil || limit < 1 {
			writeBadRequest(w, "limit must be a positive integer")
			return
		}
	}
	split := q.Get("split")
	if err := application.ValidateSplit(split); err != nil {
		s.writeErr(w, err)
		return
	}
	var after *application.RecordPosition
	if cs := q.Get("cursor"); cs != "" {
		ts, id, err := DecodeCursor(cs)
		if err != nil {
			writeBadRequest(w, "invalid cursor")
			return
		}
		after = &application.RecordPosition{CreatedAt: ts, ID: id}
	}
	page, err := s.app.ListRecords(r.Context(), ref.ID, split, limit, after)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	var nextCursor *string
	if page.Next != nil {
		encoded := EncodeCursor(page.Next.CreatedAt, page.Next.ID)
		nextCursor = &encoded
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": page.Items, "next_cursor": nextCursor})
}
