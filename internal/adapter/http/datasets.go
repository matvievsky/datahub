package http

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

// handleCreateDataset — POST /datasets: create a dataset (201, id field).
func (s *Server) handleCreateDataset(w http.ResponseWriter, r *http.Request) {
	var req domain.DatasetInput
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.DatasetKey) == "" {
		writeUnprocessable(w, "dataset_key is required")
		return
	}
	var id, status string
	var createdAt time.Time
	err := s.pool.QueryRow(r.Context(),
		`INSERT INTO datasets (dataset_key, name, description, task_type, status)
		 VALUES ($1, $2, $3, $4, $5)
		 RETURNING id::text, status, created_at`,
		req.DatasetKey, req.Name, req.Description, req.TaskType, req.InitialStatus()).Scan(&id, &status, &createdAt)
	if err != nil {
		s.writeErr(w, err) // duplicate dataset_key → 23505 → 409
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":          id,
		"dataset_key": req.DatasetKey,
		"name":        req.Name,
		"description": req.Description,
		"task_type":   req.TaskType,
		"status":      status,
		"created_at":  createdAt,
	})
}

// handleDatasetStats — GET /datasets/{id}/stats: aggregated per-version
// stats (records_by_split, annotated_records, annotation_coverage).
func (s *Server) handleDatasetStats(w http.ResponseWriter, r *http.Request) {
	datasetID := chi.URLParam(r, "datasetID")
	st, err := application.GetDatasetStats(r.Context(), s.pool, datasetID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
