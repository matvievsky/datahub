package http

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Keyset pagination for GET /versions/{id}/records: the cursor is base64url
// (RawURLEncoding, no padding) of "<created_at RFC3339Nano>|<id>".
//
// The cursor encodes only the position (created_at, id): limit and split are
// not part of it, so the same cursor is valid across pages with different
// limit/split. The (created_at, id) pair is the tie-breaker for records
// inserted in one batch (identical created_at).
//
// Exported so integration tests (internal/integration) walk pages in the
// same format as the HTTP adapter.

// EncodeCursor encodes a keyset cursor for a record position (createdAt, id).
func EncodeCursor(createdAt time.Time, id int64) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(createdAt.Format(time.RFC3339Nano) + "|" + strconv.FormatInt(id, 10)))
}

// DecodeCursor decodes a keyset cursor. Errors: empty string, broken
// base64, wrong part count, invalid date or invalid id.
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
