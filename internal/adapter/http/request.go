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
		if validation, ok := errors.AsType[*domain.AppError](err); ok {
			s.writeErr(w, validation)
			return false
		}
		// Decoder messages include Go type names, so request aliases retain their original types.
		writeBadRequest(w, "invalid JSON body: %v", err)
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		writeBadRequest(w, "unexpected data after JSON value")
		return false
	}
	return true
}
