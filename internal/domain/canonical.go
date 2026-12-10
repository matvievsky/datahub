// Package domain holds DataHub domain logic: canonical record hashing and
// validation rules for imported data.
package domain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// ParseJSON decodes arbitrary JSON preserving numeric literals (json.Number),
// like Python json.loads. Errors if trailing data follows the value.
func ParseJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("parse json: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("parse json: trailing data after value")
	}
	return v, nil
}

// ContentHash computes the canonical record content_hash: SHA-256 (hex) of
// the canonical JSON object {group_key, split, payload}.
// The canonical JSON is byte-equivalent to Python:
//
//	sorted keys; separators (",", ":"); ensure_ascii=False;
//	numbers as in Python repr (see CanonicalJSON).
//
// Reference: tests/helpers.py, content_hash function.
func ContentHash(groupKey, split string, payloadRaw json.RawMessage) (string, error) {
	canon, err := CanonicalRecord(groupKey, split, payloadRaw)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// CanonicalRecord returns the exact bytes covered by content_hash.
func CanonicalRecord(groupKey, split string, payloadRaw json.RawMessage) ([]byte, error) {
	payload, err := ParseJSON(payloadRaw)
	if err != nil {
		return nil, fmt.Errorf("content_hash: payload: %w", err)
	}
	return CanonicalJSON(map[string]any{"group_key": groupKey, "split": split, "payload": payload})
}

// CanonicalJSON serializes a value to canonical JSON: object keys sorted
// lexicographically, separators are comma and colon without spaces,
// non-ASCII characters are not escaped, numbers print like Python
// (ints unchanged via arbitrary precision, floats — shortest round-trip
// repr form). NaN/Inf are rejected (allow_nan=False analogue).
func CanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeCanonical(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonical(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		writeJSONString(buf, x)
	case json.Number:
		return writeCanonicalNumber(buf, x.String())
	case float64:
		s, err := formatPythonFloat(x)
		if err != nil {
			return err
		}
		buf.WriteString(s)
		return nil
	case int64:
		buf.WriteString(strconv.FormatInt(x, 10))
		return nil
	case []any:
		buf.WriteByte('[')
		for i, el := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, el); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(buf, k)
			buf.WriteByte(':')
			if err := writeCanonical(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	default:
		return fmt.Errorf("canonical json: unsupported type %T", v)
	}
	return nil
}

// writeCanonicalNumber prints a number reproducing Python: integer literals
// (no '.' and no 'e/E') normalize via big.Int (arbitrary precision,
// "-0" → "0"), the rest are treated as float and print repr-compatible.
func writeCanonicalNumber(buf *bytes.Buffer, lit string) error {
	if isPythonIntLiteral(lit) {
		n, ok := new(big.Int).SetString(lit, 10)
		if !ok {
			return fmt.Errorf("canonical json: invalid integer literal %q", lit)
		}
		buf.WriteString(n.String())
		return nil
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil {
		return fmt.Errorf("canonical json: invalid number literal %q: %w", lit, err)
	}
	s, err := formatPythonFloat(f)
	if err != nil {
		return err
	}
	buf.WriteString(s)
	return nil
}

// isPythonIntLiteral — an integer literal in JSON syntax (sign + digits,
// no '.' and no exponent): Python json.loads treats it as int.
func isPythonIntLiteral(lit string) bool {
	s := strings.TrimPrefix(lit, "-")
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// formatPythonFloat prints float64 like Python repr(): shortest round-trip
// form; scientific notation when exponent < -4 or >= 16; whole values in
// fixed notation get a ".0" suffix
// (repr(100.0) == "100.0", repr(1e16) == "1e+16").
func formatPythonFloat(f float64) (string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", fmt.Errorf("canonical json: NaN/Inf numbers are not allowed")
	}
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	neg := strings.HasPrefix(sci, "-")
	if neg {
		sci = sci[1:]
	}
	ePos := strings.IndexByte(sci, 'e')
	if ePos < 0 {
		return "", fmt.Errorf("canonical json: bad float form %q", sci)
	}
	digits := strings.Replace(sci[:ePos], ".", "", 1)
	exp, err := strconv.Atoi(sci[ePos+1:])
	if err != nil {
		return "", fmt.Errorf("canonical json: bad exponent in %q: %w", sci, err)
	}
	if exp < -4 || exp >= 16 {
		// Scientific notation: Go's 'e' format matches Python
		// ("1e+16", "1.5e-05": sign and at least two exponent digits).
		if neg {
			return "-" + sci, nil
		}
		return sci, nil
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	point := exp + 1 // number of digits before the decimal point
	switch {
	case point <= 0:
		b.WriteString("0.")
		b.WriteString(strings.Repeat("0", -point))
		b.WriteString(digits)
	case point >= len(digits):
		b.WriteString(digits)
		b.WriteString(strings.Repeat("0", point-len(digits)))
		b.WriteString(".0")
	default:
		b.WriteString(digits[:point])
		b.WriteByte('.')
		b.WriteString(digits[point:])
	}
	return b.String(), nil
}

// writeJSONString prints a string escaped like Python
// json.dumps(ensure_ascii=False): quotes and backslash, short
// escape sequences for control chars < 0x20
// (\b \f \n \r \t, others — \u00XX), non-ASCII as-is.
func writeJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}
