package http

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/domain"
)

// handleCreateDataset — POST /datasets: create a dataset (201, id field).
func (s *Server) handleCreateDataset(w http.ResponseWriter, r *http.Request) {
	var req domain.DatasetInput
	if !s.decodeJSON(w, r, &req) {
		return
	}
	dataset, err := s.app.CreateDataset(r.Context(), req)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dataset)
}

// handleDatasetStats — GET /datasets/{id}/stats: aggregated per-version
// stats (records_by_split, annotated_records, annotation_coverage).
func (s *Server) handleDatasetStats(w http.ResponseWriter, r *http.Request) {
	datasetID := chi.URLParam(r, "datasetID")
	st, err := s.app.DatasetStats(r.Context(), datasetID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
