package http

import (
	"net/http"

	"github.com/matvievsky/datahub/internal/application"
)

// handleSearchSimilar — POST /search/similar: find similar records by vector
// with version/split/model filters (filters applied before result formation;
// score — cosine similarity, descending).
func (s *Server) handleSearchSimilar(w http.ResponseWriter, r *http.Request) {
	var req application.SimilarityQuery
	if !s.decodeJSON(w, r, &req) {
		return
	}
	items, err := s.app.SearchSimilar(r.Context(), req)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
