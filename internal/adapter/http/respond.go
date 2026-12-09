package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/matvievsky/polygon/internal/domain"
)

// errorBody — конверт ошибки ответа (README.md, раздел «Ошибки»).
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

// writeBadRequest — некорректный запрос (битый JSON, параметр запроса): 400.
func writeBadRequest(w http.ResponseWriter, format string, args ...any) {
	writeJSON(w, http.StatusBadRequest, errorBody{Error: errorDetail{
		Code:    http.StatusBadRequest,
		Message: fmt.Sprintf(format, args...),
	}})
}

// writeUnprocessable — нарушение правил валидации (§5 ТЗ): 422.
func writeUnprocessable(w http.ResponseWriter, format string, args ...any) {
	writeJSON(w, http.StatusUnprocessableEntity, errorBody{Error: errorDetail{
		Code:    http.StatusUnprocessableEntity,
		Message: fmt.Sprintf(format, args...),
	}})
}

// writeError маппит ошибку в HTTP-код по контракту:
// доменная AppError несёт код (422/409/404); ошибки PostgreSQL маппятся
// по SQLSTATE (уникальность → 409, CHECK/FK/NOT NULL → 422, битый uuid → 400,
// триггер неизменяемости → 409); прочее → 500.
func writeError(w http.ResponseWriter, log *slog.Logger, err error) {
	code, message, details := mapError(err)
	if code >= http.StatusInternalServerError {
		log.Error("request failed", "status", code, "error", err)
	}
	writeJSON(w, code, errorBody{Error: errorDetail{Code: code, Message: message, Details: details}})
}

func mapError(err error) (int, string, []string) {
	var appErr *domain.AppError
	if errors.As(err, &appErr) {
		return appErr.Code, appErr.Message, appErr.Details
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation — конфликт ключей
			return http.StatusConflict, pgErr.Message, nil
		case "23503", "23514", "23502": // FK / CHECK / NOT NULL — некорректные данные
			return http.StatusUnprocessableEntity, pgErr.Message, nil
		case "22P02": // invalid_text_representation — некорректный идентификатор
			return http.StatusBadRequest, "invalid identifier format", nil
		case "P0001": // raise_exception — триггеры (неизменяемость опубликованной версии)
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
