// Package domain содержит доменную логику DataHub: канонический хэш
// записей и правила валидации импортируемых данных (Фаза 2).
package domain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// ParseJSON декодирует произвольный JSON, сохраняя числовые литералы
// (json.Number), как это делает Python json.loads. Возвращает ошибку,
// если после значения идут лишние данные.
func ParseJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("parse json: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("parse json: trailing data after value")
	}
	return v, nil
}

// ContentHash вычисляет канонический content_hash записи: SHA-256 (hex)
// от канонического JSON объекта {group_key, split, payload}.
// Канонический JSON побайтово эквивалентен Python:
//
//	json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
//
// (эталон: tests/helpers.py, функция content_hash).
func ContentHash(groupKey, split string, payloadRaw json.RawMessage) (string, error) {
	payload, err := ParseJSON(payloadRaw)
	if err != nil {
		return "", fmt.Errorf("content_hash: payload: %w", err)
	}
	canon, err := CanonicalJSON(map[string]any{"group_key": groupKey, "split": split, "payload": payload})
	if err != nil {
		return "", fmt.Errorf("content_hash: %w", err)
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// CanonicalJSON сериализует значение в канонический JSON:
// ключи объектов отсортированы лексикографически, разделители —
// запятая и двоеточие без пробелов, non-ASCII символы не экранируются,
// числа печатаются так же, как в Python (целые — без изменений через
// произвольную точность, float — краткая round-trip форма repr).
// NaN/Inf запрещены (аналог allow_nan=False).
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

// writeCanonicalNumber печатает число, воспроизводя Python:
// целые литералы (без '.' и 'e/E') нормализуются через big.Int
// (произвольная точность, "-0" → "0"), остальные трактуются как float
// и печатаются repr-совместимо.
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

// isPythonIntLiteral — литерал целого в синтаксисе JSON (знак + цифры,
// без '.' и экспоненты): Python json.loads трактует его как int.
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

// formatPythonFloat печатает float64 так же, как Python repr():
// краткая round-trip форма; scientific-нотация при exponent < -4
// или >= 16; целые значения в фиксированной форме получают суффикс ".0"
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
		// Научная нотация: формат Go 'e' совпадает с Python
		// ("1e+16", "1.5e-05": знак и минимум две цифры экспоненты).
		if neg {
			return "-" + sci, nil
		}
		return sci, nil
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	point := exp + 1 // количество цифр до десятичной точки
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

// writeJSONString печатает строку с экранированием как Python
// json.dumps(ensure_ascii=False): кавычки и обратный слэш, короткие
// escape-последовательности для управляющих символов < 0x20
// (\b \f \n \r \t, остальные — \u00XX), non-ASCII символы — как есть.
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
