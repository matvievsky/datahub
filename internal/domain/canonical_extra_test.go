package domain

// Unit test: extra coverage of canonical hashing
// — key-order independence (CanonicalJSON sorts keys), non-ASCII preserved
// (ensure_ascii=False), hash sensitivity to group/split/payload and
// NaN/Inf rejection (allow_nan=False analogue).

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestParseJSONRequiresEndOfInput(t *testing.T) {
	for _, raw := range []string{`{"text":"ok"}]`, `1}`, `{} {}`, `{"text":"ok"}invalid`} {
		if _, err := ParseJSON([]byte(raw)); err == nil {
			t.Errorf("accepted trailing data in %q", raw)
		}
	}
	got, err := ParseJSON([]byte("1 \r\n\t"))
	if err != nil || got != json.Number("1") {
		t.Errorf("number followed by whitespace: got %v, %v", got, err)
	}
}

func TestCanonicalJSONKeyOrderIndependent(t *testing.T) {
	// Value types — json.Number (result of ParseJSON/UseNumber), as in
	// real payloads: CanonicalJSON accepts nil/bool/string/json.Number/
	// float64/int64/[]any/map[string]any.
	m := map[string]any{"z": json.Number("1"), "a": map[string]any{"y": json.Number("2"), "b": []any{json.Number("3"), json.Number("1")}}}
	first, err := CanonicalJSON(m)
	if err != nil {
		t.Fatalf("CanonicalJSON: %v", err)
	}
	// Go randomizes map iteration; canonical output must be
	// byte-stable across calls.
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
	// Non-ASCII is not escaped (Python ensure_ascii=False): the canonical
	// form contains raw UTF-8 bytes and no \u-escapes.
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
