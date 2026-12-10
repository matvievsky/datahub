package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/domain"
)

// handleExport — GET /versions/{id}/export?format=jsonl&split=: streaming
// export (application/x-ndjson, one JSON record per line;
// the dataset is never fully loaded into memory).
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	ref, err := s.app.ResolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	q := r.URL.Query()
	format := q.Get("format")
	if format == "" {
		format = "jsonl"
	}
	if format != "jsonl" {
		writeBadRequest(w, "unsupported format %q: only jsonl is supported", format)
		return
	}
	split := q.Get("split")
	w.Header().Set("Content-Type", "application/x-ndjson")
	var line bytes.Buffer
	enc := json.NewEncoder(&line)
	started := false
	for record, rowErr := range s.app.ExportRecords(r.Context(), ref.ID, split) {
		if rowErr != nil {
			err = rowErr
			break
		}
		if err = enc.Encode(record); err != nil {
			break
		}
		if _, err := line.WriteTo(w); err != nil {
			panic(http.ErrAbortHandler)
		}
		if !started {
			started = true
			if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				panic(http.ErrAbortHandler)
			}
		}
	}
	if err != nil {
		if !started {
			s.writeExportError(w, err)
			return
		}
		// A normal return would make a partial JSONL file look complete.
		s.log.Error("export interrupted", "error", err)
		panic(http.ErrAbortHandler)
	}
	if !started {
		w.WriteHeader(http.StatusOK) // successful empty export
	}
}

// Preflight can reject a legacy payload with 409. Errors reading stored
// rows are server failures even if their SQLSTATE denotes invalid input.
func (s *Server) writeExportError(w http.ResponseWriter, err error) {
	if appErr, ok := errors.AsType[*domain.AppError](err); ok {
		s.writeErr(w, appErr)
		return
	}
	s.log.Error("export failed", "error", err)
	writeJSON(w, http.StatusInternalServerError, errorBody{Error: errorDetail{
		Code: http.StatusInternalServerError, Message: "internal server error",
	}})
}
