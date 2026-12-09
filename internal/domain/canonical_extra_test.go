package domain

// Фаза 6 (PLAN.md «Собственные тесты», unit): расширение покрытия
// канонического хэша — независимость от порядка ключей (CanonicalJSON
// сортирует ключи), сохранение non-ASCII (ensure_ascii=False), чувствительность
// хэша к group/split/payload и запрет NaN/Inf (аналог allow_nan=False).

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestCanonicalJSONKeyOrderIndependent(t *testing.T) {
	// Типы значения — json.Number (результат ParseJSON/UseNumber), как в
	// реальных payload: CanonicalJSON принимает nil/bool/string/json.Number/
	// float64/int64/[]any/map[string]any.
	m := map[string]any{"z": json.Number("1"), "a": map[string]any{"y": json.Number("2"), "b": []any{json.Number("3"), json.Number("1")}}}
	first, err := CanonicalJSON(m)
	if err != nil {
		t.Fatalf("CanonicalJSON: %v", err)
	}
	// Go рандомизирует итерацию по картам; канонический вывод обязан
	// побайтово стабилен между вызовами.
	for i := 0; i < 50; i++ {
		got, err := CanonicalJSON(m)
		if err != nil {
			t.Fatalf("CanonicalJSON #%d: %v", i, err)
		}
		if string(got) != string(first) {
			t.Fatalf("iteration %d: %s != %s", i, got, first)
		}
	}
	if !strings.HasPrefix(string(first), `{"a":`) {
		t.Errorf("keys not sorted: %s", first)
	}
}

func TestContentHashKeyOrderAndUnicode(t *testing.T) {
	h1, err := ContentHash("g", "train", json.RawMessage(`{"b":2,"a":1,"text":"t"}`))
	if err != nil {
		t.Fatalf("hash 1: %v", err)
	}
	h2, err := ContentHash("g", "train", json.RawMessage(`{"text":"t","a":1,"b":2}`))
	if err != nil {
		t.Fatalf("hash 2: %v", err)
	}
	if h1 != h2 {
		t.Errorf("key order affects hash: %s != %s", h1, h2)
	}
	// Non-ASCII не экранируется (Python ensure_ascii=False): каноническая
	// форма содержит сырые UTF-8 байты и не содержит \u-escape'ов.
	canon, err := CanonicalJSON(map[string]any{"text": "привет 🌍"})
	if err != nil {
		t.Fatalf("CanonicalJSON: %v", err)
	}
	if !strings.Contains(string(canon), "привет") {
		t.Errorf("non-ASCII escaped: %s", canon)
	}
	if strings.Contains(string(canon), `\u`) {
		t.Errorf("unexpected \\u escape: %s", canon)
	}
}

func TestContentHashSensitivity(t *testing.T) {
	p := json.RawMessage(`{"text":"t"}`)
	base, err := ContentHash("g", "train", p)
	if err != nil {
		t.Fatalf("base: %v", err)
	}
	again, err := ContentHash("g", "train", p)
	if err != nil || again != base {
		t.Fatalf("hash not stable: %v / %s != %s", err, again, base)
	}
	alt := map[string][2]string{
		"split": {"g", "val"},
		"group": {"h", "train"},
	}
	for name, a := range alt {
		h, err := ContentHash(a[0], a[1], p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if h == base {
			t.Errorf("hash insensitive to %s", name)
		}
	}
	hp, err := ContentHash("g", "train", json.RawMessage(`{"text":"t2"}`))
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	if hp == base {
		t.Errorf("hash insensitive to payload")
	}
}

func TestCanonicalJSONRejectsNonFinite(t *testing.T) {
	for _, v := range []any{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := CanonicalJSON(v); err == nil {
			t.Errorf("CanonicalJSON(%v) = nil error, want error (allow_nan=False)", v)
		}
	}
}
