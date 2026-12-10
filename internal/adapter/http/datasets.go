package http

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/matvievsky/datahub/internal/domain"
)

type splitCounts struct {
	Train int64 `json:"train"`
	Val   int64 `json:"val"`
	Test  int64 `json:"test"`
}

// statsVersion — a version in the GET /datasets/{id}/stats response.
type statsVersion struct {
	VersionKey         string      `json:"version_key"`
	RecordsBySplit     splitCounts `json:"records_by_split"`
	AnnotatedRecords   int64       `json:"annotated_records"`
	AnnotationCoverage float64     `json:"annotation_coverage"`
}

func (s *Server) datasetStatus(ctx context.Context, idStr string) (string, error) {
	var status string
	err := s.pool.QueryRow(ctx, `SELECT status FROM datasets WHERE id = $1::uuid`, idStr).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", &domain.AppError{Code: domain.CodeNotFound, Message: "dataset not found"}
	}
	return status, err
}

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
	status, err := s.datasetStatus(r.Context(), datasetID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT v.version_key,
		       (SELECT count(*) FROM records r WHERE r.version_id = v.id AND r.split = 'train'),
		       (SELECT count(*) FROM records r WHERE r.version_id = v.id AND r.split = 'val'),
		       (SELECT count(*) FROM records r WHERE r.version_id = v.id AND r.split = 'test'),
		       (SELECT count(DISTINCT a.record_id) FROM annotations a
		        JOIN records r2 ON r2.id = a.record_id WHERE r2.version_id = v.id)
		FROM dataset_versions v
		WHERE v.dataset_id = $1::uuid
		ORDER BY v.version_number`, datasetID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()
	out := make([]statsVersion, 0)
	for rows.Next() {
		var sv statsVersion
		if err := rows.Scan(&sv.VersionKey, &sv.RecordsBySplit.Train, &sv.RecordsBySplit.Val,
			&sv.RecordsBySplit.Test, &sv.AnnotatedRecords); err != nil {
			s.writeErr(w, err)
			return
		}
		out = append(out, sv)
	}
	if err := rows.Err(); err != nil {
		s.writeErr(w, err)
		return
	}
	for i := range out {
		total := out[i].RecordsBySplit.Train + out[i].RecordsBySplit.Val + out[i].RecordsBySplit.Test
		if total > 0 {
			out[i].AnnotationCoverage = float64(out[i].AnnotatedRecords) / float64(total)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"dataset_id": datasetID, "dataset_status": status, "versions": out})
}
