package domain

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// Коды ошибок прикладного уровня (соответствуют HTTP-кодам из README).
const (
	CodeValidation = 422 // невалидные данные: пакет не записывается
	CodeConflict   = 409 // конфликт ключей / попытка правки опубликованной версии
	CodeNotFound   = 404 // сущность не найдена
)

// AppError — ошибка прикладного уровня с HTTP-кодом.
type AppError struct {
	Code    int
	Message string
	Details []string
}

func (e *AppError) Error() string {
	if len(e.Details) == 0 {
		return fmt.Sprintf("[%d] %s", e.Code, e.Message)
	}
	return fmt.Sprintf("[%d] %s: %s", e.Code, e.Message, strings.Join(e.Details, "; "))
}

// ValidationError — невалидные данные (422).
func ValidationError(format string, args ...any) *AppError {
	return &AppError{Code: CodeValidation, Message: fmt.Sprintf(format, args...)}
}

// ConflictError — конфликт (409): ключ уже существует с другим содержимым.
func ConflictError(conflicts []ConflictDetail) *AppError {
	details := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		details = append(details, fmt.Sprintf("%s: stored %s, package %s", c.ExternalKey, c.ActualHash, c.ExpectedHash))
	}
	return &AppError{Code: CodeConflict, Message: "bulk upsert conflict", Details: details}
}

// ConflictDetail — описание одного конфликта ключей.
type ConflictDetail struct {
	ExternalKey  string
	ExpectedHash string // хэш из пакета
	ActualHash   string // хэш существующей записи
}

// EmbeddingDimension — фиксированная размерность векторов (схема: vector(384)).
const EmbeddingDimension = 384

// ValidSplits — допустимые значения split (CHECK-ограничение схемы).
var ValidSplits = map[string]bool{"train": true, "val": true, "test": true}

// RecordInput — запись из JSONL-потока импорта (или HTTP-пакета).
type RecordInput struct {
	VersionKey  string          `json:"version_key"`
	ExternalKey string          `json:"external_key"`
	GroupKey    string          `json:"group_key"`
	Split       string          `json:"split"`
	ContentHash string          `json:"content_hash"`
	Payload     json.RawMessage `json:"payload"`
}

// AnnotationInput — аннотация из JSONL-потока.
type AnnotationInput struct {
	VersionKey     string          `json:"version_key"`
	ExternalKey    string          `json:"external_key"`
	AnnotationKey  string          `json:"annotation_key"`
	AnnotationType string          `json:"annotation_type"`
	Value          json.RawMessage `json:"value"`
	Annotator      string          `json:"annotator"`
	Confidence     json.Number     `json:"confidence"` // может отсутствовать (nil)
}

// EmbeddingInput — эмбеддинг из JSONL-потока.
type EmbeddingInput struct {
	VersionKey     string    `json:"version_key"`
	ExternalKey    string    `json:"external_key"`
	EmbeddingModel string    `json:"embedding_model"`
	Vector         []float64 `json:"vector"`
}

// ValidateRecord проверяет запись по правилам §5 ТЗ:
// обязательные поля, split из {train,val,test}, payload — JSON-объект
// с непустым текстовым полем text, content_hash — корректный SHA-256
// от канонического JSON {group_key, split, payload}, а также инвариант
// «group_key → один split» по уже известным соответствиям (таблица groups
// и более ранние записи пакетов/импорта).
func ValidateRecord(r RecordInput, knownGroups map[string]string) error {
	if strings.TrimSpace(r.ExternalKey) == "" {
		return ValidationError("record: external_key is required")
	}
	if strings.TrimSpace(r.GroupKey) == "" {
		return ValidationError("record %s: group_key is required", r.ExternalKey)
	}
	if !ValidSplits[r.Split] {
		return ValidationError("record %s: split %q is not one of train/val/test", r.ExternalKey, r.Split)
	}
	payload, err := ParseJSON(r.Payload)
	if err != nil {
		return ValidationError("record %s: payload: %v", r.ExternalKey, err)
	}
	obj, ok := payload.(map[string]any)
	if !ok {
		return ValidationError("record %s: payload must be a JSON object", r.ExternalKey)
	}
	text, ok := obj["text"].(string)
	if !ok || strings.TrimSpace(text) == "" {
		return ValidationError("record %s: payload.text must be a non-empty string", r.ExternalKey)
	}
	if len(r.ContentHash) != 64 || !isHex(r.ContentHash) {
		return ValidationError("record %s: content_hash must be 64 hex characters", r.ExternalKey)
	}
	want, err := ContentHash(r.GroupKey, r.Split, r.Payload)
	if err != nil {
		return ValidationError("record %s: content_hash: %v", r.ExternalKey, err)
	}
	if !strings.EqualFold(want, r.ContentHash) {
		return ValidationError("record %s: content_hash mismatch: declared %s, computed %s", r.ExternalKey, r.ContentHash, want)
	}
	if knownGroups != nil {
		if sp, ok := knownGroups[r.GroupKey]; ok && sp != r.Split {
			return ValidationError("record %s: group %q already has split %q, got %q (group_key must map to exactly one split)", r.ExternalKey, r.GroupKey, sp, r.Split)
		}
	}
	return nil
}

// ValidateAnnotation проверяет аннотацию: обязательные ключевые поля,
// корректный JSON value и confidence в диапазоне [0, 1] (правила §5 ТЗ,
// CHECK-ограничение ck_annotations_confidence).
func ValidateAnnotation(a AnnotationInput) error {
	if strings.TrimSpace(a.AnnotationKey) == "" {
		return ValidationError("annotation: annotation_key is required")
	}
	if strings.TrimSpace(a.AnnotationType) == "" {
		return ValidationError("annotation %s: annotation_type is required", a.AnnotationKey)
	}
	if strings.TrimSpace(a.ExternalKey) == "" {
		return ValidationError("annotation %s: external_key is required", a.AnnotationKey)
	}
	if strings.TrimSpace(a.Annotator) == "" {
		return ValidationError("annotation %s: annotator is required", a.AnnotationKey)
	}
	if len(a.Value) == 0 {
		return ValidationError("annotation %s: value is required", a.AnnotationKey)
	}
	if _, err := ParseJSON(a.Value); err != nil {
		return ValidationError("annotation %s: value: %v", a.AnnotationKey, err)
	}
	if len(a.Confidence) > 0 {
		c, err := a.Confidence.Float64()
		if err != nil {
			return ValidationError("annotation %s: confidence: %v", a.AnnotationKey, err)
		}
		if math.IsNaN(c) || math.IsInf(c, 0) || c < 0 || c > 1 {
			return ValidationError("annotation %s: confidence %s is outside [0, 1]", a.AnnotationKey, a.Confidence.String())
		}
	}
	return nil
}

// ValidateEmbedding проверяет эмбеддинг: размерность ровно 384,
// все компоненты конечны, нулевой вектор отклоняется (правила §5 ТЗ;
// CHECK-ограничение ck_embeddings_dims и требование конечных чисел).
func ValidateEmbedding(e EmbeddingInput) error {
	if strings.TrimSpace(e.ExternalKey) == "" {
		return ValidationError("embedding: external_key is required")
	}
	if strings.TrimSpace(e.EmbeddingModel) == "" {
		return ValidationError("embedding %s: embedding_model is required", e.ExternalKey)
	}
	if len(e.Vector) != EmbeddingDimension {
		return ValidationError("embedding %s: vector must have %d dimensions, got %d", e.ExternalKey, EmbeddingDimension, len(e.Vector))
	}
	var nonZero bool
	for _, v := range e.Vector {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return ValidationError("embedding %s: vector must contain only finite numbers", e.ExternalKey)
		}
		if v != 0 {
			nonZero = true
			break
		}
	}
	if !nonZero {
		return ValidationError("embedding %s: zero vector is rejected", e.ExternalKey)
	}
	return nil
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return false
	}
	return true
}
