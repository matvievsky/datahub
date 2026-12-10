package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/matvievsky/datahub/internal/domain"
)

// errorBody — the error envelope of a response (README.md, "Errors").
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Details []string `json:"details,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeBadRequest — malformed request (broken JSON, query param): 400.
func writeBadRequest(w http.ResponseWriter, format string, args ...any) {
	writeJSON(w, http.StatusBadRequest, errorBody{Error: errorDetail{
		Code:    http.StatusBadRequest,
		Message: fmt.Sprintf(format, args...),
	}})
}

// writeUnprocessable — validation rule violation: 422.
func writeUnprocessable(w http.ResponseWriter, format string, args ...any) {
	writeJSON(w, http.StatusUnprocessableEntity, errorBody{Error: errorDetail{
		Code:    http.StatusUnprocessableEntity,
		Message: fmt.Sprintf(format, args...),
	}})
}

func (s *Server) writeErr(w http.ResponseWriter, err error) { writeError(w, s.log, err) }

// writeError maps an error to an HTTP code per the contract:
// domain AppError carries a code (422/409/404); PostgreSQL errors map
// by SQLSTATE (uniqueness → 409, CHECK/FK/NOT NULL → 422, broken uuid → 400,
// immutability trigger → 409); anything else → 500.
func writeError(w http.ResponseWriter, log *slog.Logger, err error) {
	code, message, details := mapError(err)
	if code >= http.StatusInternalServerError {
		log.Error("request failed", "status", code, "error", err)
	}
	writeJSON(w, code, errorBody{Error: errorDetail{Code: code, Message: message, Details: details}})
}

func mapError(err error) (int, string, []string) {
	if appErr, ok := errors.AsType[*domain.AppError](err); ok {
		return appErr.Code, appErr.Message, appErr.Details
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case "23505": // unique_violation — key conflict
			return http.StatusConflict, pgErr.Message, nil
		case "23503", "23514", "23502": // FK / CHECK / NOT NULL — invalid data
			return http.StatusUnprocessableEntity, pgErr.Message, nil
		case "22P02": // invalid_text_representation — malformed identifier
			return http.StatusBadRequest, "invalid identifier format", nil
		case "P0001": // raise_exception — triggers (published-version immutability)
			return http.StatusConflict, pgErr.Message, nil
		default:
			return http.StatusInternalServerError, "internal server error", nil
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return http.StatusNotFound, "not found", nil
	}
	return http.StatusInternalServerError, "internal server error", nil
}
