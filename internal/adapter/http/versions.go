package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

// versionItem — a version in the GET /datasets/{id}/versions response.
type versionItem struct {
	ID              string             `json:"id"`
	DatasetID       string             `json:"dataset_id"`
	VersionKey      string             `json:"version_key"`
	VersionNumber   int                `json:"version_number"`
	Status          string             `json:"status"`
	Author          string             `json:"author"`
	RecordCount     int64              `json:"record_count"`
	VersionChecksum string             `json:"version_checksum"`
	PublishedAt     pgtype.Timestamptz `json:"published_at"`
	CreatedAt       time.Time          `json:"created_at"`
}

// versionRef — a resolved version (id, dataset, status).
type versionRef struct {
	ID        pgtype.UUID
	DatasetID pgtype.UUID
	Status    string
}

// resolveVersion validates the version id from path/body:
// unknown id → 404, bad format → 400 (via 22P02 mapping).
func (s *Server) resolveVersion(ctx context.Context, idStr string) (versionRef, error) {
	var ref versionRef
	err := s.pool.QueryRow(ctx,
		`SELECT id, dataset_id, status FROM dataset_versions WHERE id = $1::uuid`, idStr).
		Scan(&ref.ID, &ref.DatasetID, &ref.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return versionRef{}, &domain.AppError{Code: domain.CodeNotFound, Message: "version not found"}
	}
	if err != nil {
		return versionRef{}, err
	}
	return ref, nil
}

// handleCreateVersion — POST /datasets/{id}/versions: create a draft version (201).
func (s *Server) handleCreateVersion(w http.ResponseWriter, r *http.Request) {
	datasetID := chi.URLParam(r, "datasetID")
	if _, err := application.DatasetStatus(r.Context(), s.pool, datasetID); err != nil {
		s.writeErr(w, err)
		return
	}
	var req struct {
		VersionKey    string `json:"version_key"`
		VersionNumber int    `json:"version_number"`
		Author        string `json:"author"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.VersionKey) == "" {
		writeUnprocessable(w, "version_key is required")
		return
	}
	if req.VersionNumber < 1 {
		writeUnprocessable(w, "version_number must be >= 1")
		return
	}
	var id, versionKey, status, author string
	var versionNumber int
	err := s.pool.QueryRow(r.Context(),
		`INSERT INTO dataset_versions (dataset_id, version_key, version_number, status, author)
		 VALUES ($1::uuid, $2, $3, 'draft', $4)
		 RETURNING id::text, version_key, version_number, status, author`,
		datasetID, req.VersionKey, req.VersionNumber, req.Author).
		Scan(&id, &versionKey, &versionNumber, &status, &author)
	if err != nil {
		s.writeErr(w, err) // duplicate (dataset_id, version_key) → 409
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":             id,
		"dataset_id":     datasetID,
		"version_key":    versionKey,
		"version_number": versionNumber,
		"status":         status,
		"author":         author,
	})
}

// handleListVersions — GET /datasets/{id}/versions?status=: list dataset
// versions with an optional status filter.
func (s *Server) handleListVersions(w http.ResponseWriter, r *http.Request) {
	datasetID := chi.URLParam(r, "datasetID")
	if _, err := application.DatasetStatus(r.Context(), s.pool, datasetID); err != nil {
		s.writeErr(w, err)
		return
	}
	statusFilter := r.URL.Query().Get("status")
	switch statusFilter {
	case "":
	case "draft", "published", "archived":
	default:
		writeUnprocessable(w, "status must be one of draft/published/archived")
		return
	}
	args := []any{datasetID}
	where := "dataset_id = $1::uuid"
	if statusFilter != "" {
		where += " AND status = $2"
		args = append(args, statusFilter)
	}
	query := fmt.Sprintf(`SELECT id::text, dataset_id::text, version_key, version_number, status, author,
		COALESCE(record_count, 0), COALESCE(version_checksum, ''), published_at, created_at
		FROM dataset_versions WHERE %s ORDER BY version_number`, where)
	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()
	out := make([]versionItem, 0)
	for rows.Next() {
		var it versionItem
		if err := rows.Scan(&it.ID, &it.DatasetID, &it.VersionKey, &it.VersionNumber, &it.Status,
			&it.Author, &it.RecordCount, &it.VersionChecksum, &it.PublishedAt, &it.CreatedAt); err != nil {
			s.writeErr(w, err)
			return
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dataset_id": datasetID, "versions": out})
}

// handlePublishVersion — POST /versions/{id}:publish: atomic publish of a draft
// version via application.PublishVersion (invariants → 422, re-publish is
// idempotent, foreign status → 409).
func (s *Server) handlePublishVersion(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	st, err := application.PublishVersion(r.Context(), s.pool, ref.ID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleVersionChecksum — GET /versions/{id}/checksum: checksum of the
// published version (sha256 over "external_key|content_hash\n").
func (s *Server) handleVersionChecksum(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	var versionKey, status, checksum string
	var recordCount int64
	err = s.pool.QueryRow(r.Context(),
		`SELECT version_key, status, COALESCE(record_count, 0), COALESCE(version_checksum, '')
		 FROM dataset_versions WHERE id = $1`, ref.ID).
		Scan(&versionKey, &status, &recordCount, &checksum)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version_key":      versionKey,
		"status":           status,
		"record_count":     recordCount,
		"version_checksum": checksum,
	})
}
