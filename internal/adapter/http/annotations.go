package http

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

type annotationResult struct {
	Status        string `json:"status"`
	RecordID      int64  `json:"record_id"`
	AnnotationKey string `json:"annotation_key"`
}

// handleCreateAnnotation — POST /records/{id}/annotations: annotate a record
// from a draft version. A new annotation returns 201, an identical replay
// returns 200, and a conflicting annotation key or immutable version returns 409.
func (s *Server) handleCreateAnnotation(w http.ResponseWriter, r *http.Request) {
	recordID, err := strconv.ParseInt(chi.URLParam(r, "recordID"), 10, 64)
	if err != nil || recordID < 1 {
		writeBadRequest(w, "record id must be a positive integer")
		return
	}
	var a domain.AnnotationInput
	if !s.decodeJSON(w, r, &a) {
		return
	}
	var externalKey, versionStatus string
	err = s.pool.QueryRow(r.Context(),
		`SELECT r.external_key, v.status FROM records r
		 JOIN dataset_versions v ON v.id = r.version_id WHERE r.id = $1`, recordID).
		Scan(&externalKey, &versionStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		s.writeErr(w, &domain.AppError{Code: domain.CodeNotFound, Message: "record not found"})
		return
	}
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if versionStatus != "draft" {
		s.writeErr(w, &domain.AppError{Code: domain.CodeConflict,
			Message: fmt.Sprintf("record belongs to a version in status %q; published versions are immutable", versionStatus)})
		return
	}
	a.ExternalKey = externalKey // record taken from the path, not the body
	if err := domain.ValidateAnnotation(a); err != nil {
		s.writeErr(w, err) // 422
		return
	}
	var conf *string
	if len(a.Confidence) > 0 {
		text := a.Confidence.String()
		conf = &text
	}
	row := application.AnnotationRow{
		RecordID:       recordID,
		AnnotationKey:  a.AnnotationKey,
		AnnotationType: a.AnnotationType,
		Value:          a.Value,
		Annotator:      a.Annotator,
		Confidence:     conf,
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	counts, err := application.AnnotationBulkInsert(r.Context(), tx, []application.AnnotationRow{row})
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.writeErr(w, err)
		return
	}
	response := annotationResult{Status: "created", RecordID: recordID, AnnotationKey: a.AnnotationKey}
	if counts.Inserted == 0 {
		response.Status = "skipped"
		writeJSON(w, http.StatusOK, response)
		return
	}
	writeJSON(w, http.StatusCreated, response)
}
