package http

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Курсорная пагинация GET /versions/{id}/records: keyset-курсор — base64url
// (RawURLEncoding, без паддинга) от строки "<created_at RFC3339Nano>|<id>".
//
// Курсор кодирует только позицию (created_at, id): limit и split в него не
// входят, поэтому один и тот же курсор валиден между страницами с разными
// limit/split. Пара (created_at, id) — tie-breaker для записей, вставленных
// одним батчем (одинаковый created_at).
//
// Функции экспортированы, чтобы интеграционные тесты (internal/integration)
// обходили страницы в том же формате, что и HTTP-адаптер.

// EncodeCursor кодирует keyset-курсор позиции записи (createdAt, id).
func EncodeCursor(createdAt time.Time, id int64) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(createdAt.Format(time.RFC3339Nano) + "|" + strconv.FormatInt(id, 10)))
}

// DecodeCursor декодирует keyset-курсор. Ошибка: пустая строка, битый
// base64, неверное число частей, невалидная дата или невалидный id.
func DecodeCursor(s string) (time.Time, int64, error) {
	if s == "" {
		return time.Time{}, 0, fmt.Errorf("cursor: empty string")
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("cursor: base64: %w", err)
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 2 {
		return time.Time{}, 0, fmt.Errorf("cursor: want <created_at>|<id>, got %d parts", len(parts))
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("cursor: created_at %q: %w", parts[0], err)
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("cursor: id %q: %w", parts[1], err)
	}
	return ts, id, nil
}
