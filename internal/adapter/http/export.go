package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

// exportItem — one line of the streaming JSONL export.
type exportItem struct {
	ID          int64           `json:"id"`
	ExternalKey string          `json:"external_key"`
	GroupKey    string          `json:"group_key"`
	Split       string          `json:"split"`
	Payload     json.RawMessage `json:"payload"`
	ContentHash string          `json:"content_hash"`
}

// handleExport — GET /versions/{id}/export?format=jsonl&split=: streaming
// export (application/x-ndjson, one JSON record per line;
// the dataset is never fully loaded into memory).
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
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
	if split != "" && !domain.ValidSplits[split] {
		writeUnprocessable(w, "split must be one of train/val/test")
		return
	}
	if err := application.CheckLegacyExport(r.Context(), s.pool, ref.ID, split); err != nil {
		s.writeExportError(w, err)
		return
	}
	args := []any{ref.ID}
	where := "version_id = $1"
	if split != "" {
		where += " AND split = $2"
		args = append(args, split)
	}
	query := fmt.Sprintf(`SELECT id, external_key, group_key, split, payload, content_hash
		FROM readable_records WHERE %s ORDER BY id`, where)
	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeExportError(w, err)
		return
	}
	defer rows.Close()

	w.Header().Set("Content-Type", "application/x-ndjson")
	var line bytes.Buffer
	enc := json.NewEncoder(&line)
	started := false
	for rows.Next() {
		var it exportItem
		var payload []byte
		if err = rows.Scan(&it.ID, &it.ExternalKey, &it.GroupKey, &it.Split,
			&payload, &it.ContentHash); err != nil {
			break
		}
		it.Payload = json.RawMessage(payload)
		if err = enc.Encode(it); err != nil {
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
	if err == nil {
		err = rows.Err()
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
