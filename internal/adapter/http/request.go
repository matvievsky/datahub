package http

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/matvievsky/datahub/internal/domain"
)

// decodeJSON reads the request body; invalid JSON → 400.
func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		var validation *domain.AppError
		if errors.As(err, &validation) {
			s.writeErr(w, validation)
			return false
		}
		writeBadRequest(w, "invalid JSON body: %v", err)
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		writeBadRequest(w, "unexpected data after JSON value")
		return false
	}
	return true
}
