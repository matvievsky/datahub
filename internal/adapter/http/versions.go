package http

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/application"
)

// handleCreateVersion — POST /datasets/{id}/versions: create a draft version (201).
func (s *Server) handleCreateVersion(w http.ResponseWriter, r *http.Request) {
	datasetID := chi.URLParam(r, "datasetID")
	if _, err := s.app.DatasetStatus(r.Context(), datasetID); err != nil {
		s.writeErr(w, err)
		return
	}
	var req application.VersionInput
	if !s.decodeJSON(w, r, &req) {
		return
	}
	version, err := s.app.CreateVersion(r.Context(), datasetID, req)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, version)
}

// handleListVersions — GET /datasets/{id}/versions?status=: list dataset
// versions with an optional status filter.
func (s *Server) handleListVersions(w http.ResponseWriter, r *http.Request) {
	datasetID := chi.URLParam(r, "datasetID")
	status := r.URL.Query().Get("status")
	versions, err := s.app.ListVersions(r.Context(), datasetID, status)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, versions)
}

// handlePublishVersion — POST /versions/{id}:publish: atomic publish of a draft
// version via application.PublishVersion (invariants → 422, re-publish is
// idempotent, foreign status → 409).
func (s *Server) handlePublishVersion(w http.ResponseWriter, r *http.Request) {
	state, err := s.app.PublishVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

// handleVersionChecksum — GET /versions/{id}/checksum: checksum of the
// published version (sha256 over "external_key|content_hash\n").
func (s *Server) handleVersionChecksum(w http.ResponseWriter, r *http.Request) {
	checksum, err := s.app.GetVersionChecksum(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, checksum)
}
