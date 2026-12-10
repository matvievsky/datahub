package http

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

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
	created, err := s.app.CreateRecordAnnotation(r.Context(), recordID, a)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	response := annotationResult{Status: "created", RecordID: recordID, AnnotationKey: a.AnnotationKey}
	if !created {
		response.Status = "skipped"
		writeJSON(w, http.StatusOK, response)
		return
	}
	writeJSON(w, http.StatusCreated, response)
}
