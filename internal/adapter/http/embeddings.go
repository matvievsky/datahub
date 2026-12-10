package http

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

// handleEmbeddingsBulk — POST /versions/{id}/embeddings:bulk: bulk vector load
// via application.EmbeddingBulkInsert (idempotent on the
// (record_id, embedding_model) pair); validation: 384 finite numbers, non-zero.
func (s *Server) handleEmbeddingsBulk(w http.ResponseWriter, r *http.Request) {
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
		Embeddings []domain.EmbeddingInput `json:"embeddings"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if len(req.Embeddings) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"inserted": 0, "skipped": 0})
		return
	}
	for _, e := range req.Embeddings {
		if err := domain.ValidateEmbedding(e); err != nil {
			s.writeErr(w, err) // 422: package not written
			return
		}
	}
	// Resolve external_key → record_id within the version; unknown key → 404.
	keys := make([]string, 0, len(req.Embeddings))
	seen := make(map[string]bool, len(req.Embeddings))
	for _, e := range req.Embeddings {
		if !seen[e.ExternalKey] {
			seen[e.ExternalKey] = true
			keys = append(keys, e.ExternalKey)
		}
	}
	idByKey := make(map[string]int64, len(keys))
	rows, err := s.pool.Query(r.Context(),
		`SELECT id, external_key FROM records WHERE version_id = $1 AND external_key = ANY($2)`,
		ref.ID, keys)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	for rows.Next() {
		var id int64
		var ek string
		if err := rows.Scan(&id, &ek); err != nil {
			rows.Close()
			s.writeErr(w, err)
			return
		}
		idByKey[ek] = id
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.writeErr(w, err)
		return
	}
	rows.Close()
	var missing []string
	for _, k := range keys {
		if _, ok := idByKey[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		preview := missing
		if len(preview) > 5 {
			preview = preview[:5]
		}
		s.writeErr(w, &domain.AppError{Code: domain.CodeNotFound,
			Message: fmt.Sprintf("record(s) not found in version: %s", strings.Join(preview, ", "))})
		return
	}
	out := make([]application.EmbeddingRow, 0, len(req.Embeddings))
	for _, e := range req.Embeddings {
		out = append(out, application.EmbeddingRow{
			RecordID:   idByKey[e.ExternalKey],
			Model:      e.EmbeddingModel,
			VectorText: application.FormatVector(e.Vector),
		})
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	counts, err := application.EmbeddingBulkInsert(r.Context(), tx, out)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"inserted": counts.Inserted, "skipped": counts.Skipped})
}
