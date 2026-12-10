package http

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/matvievsky/datahub/internal/application"
)

// handleSample — GET /versions/{id}/sample?split=&n=&strategy=&seed=:
// random or stratified sample. Stratification by canonical label
// (annotator_a), largest-remainder quotas, ties broken by label name.
func (s *Server) handleSample(w http.ResponseWriter, r *http.Request) {
	ref, err := s.app.ResolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	q := r.URL.Query()

	split := q.Get("split")
	if err := application.ValidateSplit(split); err != nil {
		s.writeErr(w, err)
		return
	}
	n := 10
	if ns := q.Get("n"); ns != "" {
		parsed, perr := strconv.Atoi(ns)
		if perr != nil || parsed < 1 || parsed > 10000 {
			writeBadRequest(w, "n must be an integer between 1 and 10000")
			return
		}
		n = parsed
	}
	strategy, err := application.SampleStrategy(q.Get("strategy"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	var seed int64
	if ss := q.Get("seed"); ss != "" {
		parsed, perr := strconv.ParseInt(ss, 10, 64)
		if perr != nil {
			writeBadRequest(w, "seed must be an integer")
			return
		}
		seed = parsed
	}

	items, err := s.app.SampleRecords(r.Context(), ref.ID, split, n, strategy, seed)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":    items,
		"strategy": strategy,
		"n":        len(items),
	})
}
