package http

// Фаза 6 (PLAN.md «Собственные тесты», unit): кодирование курсоров
// keyset-пагинации. Курсор кодирует только позицию (created_at, id) —
// limit и split в него не входят, поэтому один и тот же курсор валиден
// между страницами с разными limit/split (edge из PLAN.md: «курсор с
// чужим limit/split»).

import (
	"encoding/base64"
	"math"
	"strings"
	"testing"
	"time"
)

func TestEncodeDecodeCursorRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		ts   time.Time
		id   int64
	}{
		{"epoch-ish", time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), 1},
		{"nanoseconds", time.Date(2026, 12, 9, 15, 4, 5, 123456789, time.UTC), 42},
		{"offset zone", time.Date(2026, 12, 9, 15, 4, 5, 999999999, time.FixedZone("MSK", 3*3600)), 9007199254740993},
		{"max int64", time.Date(1999, 12, 31, 23, 59, 59, 5, time.UTC), math.MaxInt64},
		{"zero id", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			enc := EncodeCursor(c.ts, c.id)
			ts, id, err := DecodeCursor(enc)
			if err != nil {
				t.Fatalf("DecodeCursor(%q): %v", enc, err)
			}
			if !ts.Equal(c.ts) {
				t.Errorf("ts = %v, want %v", ts, c.ts)
			}
			if id != c.id {
				t.Errorf("id = %d, want %d", id, c.id)
			}
			// Повторное кодирование из декодированных значений побайтово
			// идентично (стабильность курсора между страницами).
			if got := EncodeCursor(ts, id); got != enc {
				t.Errorf("re-encode = %q, want %q", got, enc)
			}
		})
	}
}

func TestEncodeCursorURLSafeNoPadding(t *testing.T) {
	enc := EncodeCursor(time.Date(2026, 12, 9, 12, 0, 0, 5, time.UTC), 777)
	if strings.ContainsAny(enc, "+/=") {
		t.Errorf("cursor %q contains non-URL-safe characters or padding", enc)
	}
}

func TestDecodeCursorRejectsMalformed(t *testing.T) {
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	cases := map[string]string{
		"empty":       "",
		"not-base64":  "not-base64!!!",
		"one-part":    b64("onlyone"),
		"three-parts": b64("2024-01-01T00:00:00Z|5|extra"),
		"bad-date":    b64("not-a-date|5"),
		"bad-id":      b64("2024-01-01T00:00:00Z|abc"),
		"id-overflow": b64("2024-01-01T00:00:00Z|99999999999999999999999"),
		"empty-parts": b64("|"),
	}
	for name, s := range cases {
		if _, _, err := DecodeCursor(s); err == nil {
			t.Errorf("%s: DecodeCursor(%q) = nil error, want error", name, s)
		}
	}
}

func TestCursorCarriesPositionOnly(t *testing.T) {
	// Edge из PLAN.md: курсор не содержит limit/split, поэтому валиден
	// между страницами с разными параметрами. Payload — ровно
	// "<RFC3339Nano>|<id>", без лишних полей.
	ts := time.Date(2026, 12, 9, 12, 0, 0, 500, time.UTC)
	enc := EncodeCursor(ts, 777)
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := ts.Format(time.RFC3339Nano) + "|777"
	if string(raw) != want {
		t.Errorf("cursor payload = %q, want %q (position only, no limit/split)", raw, want)
	}
	if n := strings.Count(string(raw), "|"); n != 1 {
		t.Errorf("separator count = %d, want 1", n)
	}
}
