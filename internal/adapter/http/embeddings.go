package http

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/domain"
)

// handleEmbeddingsBulk — POST /versions/{id}/embeddings:bulk: bulk vector load
// via application.EmbeddingBulkInsert (idempotent on the
// (record_id, embedding_model) pair); validation: 384 finite numbers, non-zero.
func (s *Server) handleEmbeddingsBulk(w http.ResponseWriter, r *http.Request) {
	ref, err := s.app.ResolveEditableVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	var req struct {
		Embeddings []domain.EmbeddingInput `json:"embeddings"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	counts, err := s.app.InsertVersionEmbeddings(r.Context(), ref.ID, req.Embeddings)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"inserted": counts.Inserted, "skipped": counts.Skipped})
}
