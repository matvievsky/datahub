package http

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/matvievsky/polygon/internal/application"
	"github.com/matvievsky/polygon/internal/domain"
)

// ---------------------------------------------------------------------------
// Формы ответов (контракт README.md «Контракт API для автоматических проверок»)
// ---------------------------------------------------------------------------

// recordItem — запись в ответах GET /versions/{id}/records, sample и export.
type recordItem struct {
	ID          int64           `json:"id"`
	ExternalKey string          `json:"external_key"`
	GroupKey    string          `json:"group_key"`
	Split       string          `json:"split"`
	Payload     json.RawMessage `json:"payload"`
	ContentHash string          `json:"content_hash"`
	CreatedAt   time.Time       `json:"created_at"`
}

// sampleItem — запись выборки; canonical_label обязателен для stratified.
type sampleItem struct {
	recordItem
	CanonicalLabel *string `json:"canonical_label"`
}

// exportItem — строка потокового экспорта JSONL.
type exportItem struct {
	ID          int64           `json:"id"`
	ExternalKey string          `json:"external_key"`
	GroupKey    string          `json:"group_key"`
	Split       string          `json:"split"`
	Payload     json.RawMessage `json:"payload"`
	ContentHash string          `json:"content_hash"`
}

// searchItem — результат векторного поиска.
type searchItem struct {
	ExternalKey string          `json:"external_key"`
	RecordID    int64           `json:"record_id"`
	Split       string          `json:"split"`
	Payload     json.RawMessage `json:"payload"`
	Score       float64         `json:"score"`
}

type splitCounts struct {
	Train int64 `json:"train"`
	Val   int64 `json:"val"`
	Test  int64 `json:"test"`
}

// statsVersion — версия в ответе GET /datasets/{id}/stats.
type statsVersion struct {
	VersionKey         string      `json:"version_key"`
	RecordsBySplit     splitCounts `json:"records_by_split"`
	AnnotatedRecords   int64       `json:"annotated_records"`
	AnnotationCoverage float64     `json:"annotation_coverage"`
}

// versionItem — версия в ответе GET /datasets/{id}/versions.
type versionItem struct {
	ID              string             `json:"id"`
	DatasetID       string             `json:"dataset_id"`
	VersionKey      string             `json:"version_key"`
	VersionNumber   int                `json:"version_number"`
	Status          string             `json:"status"`
	Author          string             `json:"author"`
	RecordCount     int64              `json:"record_count"`
	VersionChecksum string             `json:"version_checksum"`
	PublishedAt     pgtype.Timestamptz `json:"published_at"`
	CreatedAt       time.Time          `json:"created_at"`
}

// ---------------------------------------------------------------------------
// Общие помощники адаптера
// ---------------------------------------------------------------------------

// versionRef — разрешённая версия (id, датасет, статус).
type versionRef struct {
	ID        pgtype.UUID
	DatasetID pgtype.UUID
	Status    string
}

// resolveVersion проверяет идентификатор версии из пути/тела запроса:
// неизвестный id → 404, некорректный формат → 400 (через маппинг 22P02).
func (s *Server) resolveVersion(ctx context.Context, idStr string) (versionRef, error) {
	var ref versionRef
	err := s.pool.QueryRow(ctx,
		`SELECT id, dataset_id, status FROM dataset_versions WHERE id = $1::uuid`, idStr).
		Scan(&ref.ID, &ref.DatasetID, &ref.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return versionRef{}, &domain.AppError{Code: domain.CodeNotFound, Message: "version not found"}
	}
	if err != nil {
		return versionRef{}, err
	}
	return ref, nil
}

// requireDataset проверяет существование датасета: неизвестный id → 404.
func (s *Server) requireDataset(ctx context.Context, idStr string) error {
	var one int
	err := s.pool.QueryRow(ctx, `SELECT 1 FROM datasets WHERE id = $1::uuid`, idStr).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return &domain.AppError{Code: domain.CodeNotFound, Message: "dataset not found"}
	}
	return err
}

func (s *Server) writeErr(w http.ResponseWriter, err error) { writeError(w, s.log, err) }

// decodeJSON читает тело запроса; невалидный JSON → 400.
func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		writeBadRequest(w, "invalid JSON body: %v", err)
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// Датасеты и версии
// ---------------------------------------------------------------------------

// handleCreateDataset — POST /datasets: создать датасет (201, поле id).
func (s *Server) handleCreateDataset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DatasetKey  string `json:"dataset_key"`
		Name        string `json:"name"`
		Description string `json:"description"`
		TaskType    string `json:"task_type"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.DatasetKey) == "" {
		writeUnprocessable(w, "dataset_key is required")
		return
	}
	var id string
	var createdAt time.Time
	err := s.pool.QueryRow(r.Context(),
		`INSERT INTO datasets (dataset_key, name, description, task_type)
		 VALUES ($1, $2, $3, $4)
		 RETURNING id::text, created_at`,
		req.DatasetKey, req.Name, req.Description, req.TaskType).Scan(&id, &createdAt)
	if err != nil {
		s.writeErr(w, err) // дубликат dataset_key → 23505 → 409
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":          id,
		"dataset_key": req.DatasetKey,
		"name":        req.Name,
		"description": req.Description,
		"task_type":   req.TaskType,
		"created_at":  createdAt,
	})
}

// handleCreateVersion — POST /datasets/{id}/versions: создать draft-версию (201).
func (s *Server) handleCreateVersion(w http.ResponseWriter, r *http.Request) {
	datasetID := chi.URLParam(r, "datasetID")
	if err := s.requireDataset(r.Context(), datasetID); err != nil {
		s.writeErr(w, err)
		return
	}
	var req struct {
		VersionKey    string `json:"version_key"`
		VersionNumber int    `json:"version_number"`
		Author        string `json:"author"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.VersionKey) == "" {
		writeUnprocessable(w, "version_key is required")
		return
	}
	if req.VersionNumber < 1 {
		writeUnprocessable(w, "version_number must be >= 1")
		return
	}
	var id, versionKey, status, author string
	var versionNumber int
	err := s.pool.QueryRow(r.Context(),
		`INSERT INTO dataset_versions (dataset_id, version_key, version_number, status, author)
		 VALUES ($1::uuid, $2, $3, 'draft', $4)
		 RETURNING id::text, version_key, version_number, status, author`,
		datasetID, req.VersionKey, req.VersionNumber, req.Author).
		Scan(&id, &versionKey, &versionNumber, &status, &author)
	if err != nil {
		s.writeErr(w, err) // дубликат (dataset_id, version_key) → 409
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":             id,
		"dataset_id":     datasetID,
		"version_key":    versionKey,
		"version_number": versionNumber,
		"status":         status,
		"author":         author,
	})
}

// handleListVersions — GET /datasets/{id}/versions?status=: список версий
// датасета с необязательным фильтром по статусу.
func (s *Server) handleListVersions(w http.ResponseWriter, r *http.Request) {
	datasetID := chi.URLParam(r, "datasetID")
	if err := s.requireDataset(r.Context(), datasetID); err != nil {
		s.writeErr(w, err)
		return
	}
	statusFilter := r.URL.Query().Get("status")
	switch statusFilter {
	case "":
	case "draft", "published", "archived":
	default:
		writeUnprocessable(w, "status must be one of draft/published/archived")
		return
	}
	args := []any{datasetID}
	where := "dataset_id = $1::uuid"
	if statusFilter != "" {
		where += " AND status = $2"
		args = append(args, statusFilter)
	}
	query := fmt.Sprintf(`SELECT id::text, dataset_id::text, version_key, version_number, status, author,
		COALESCE(record_count, 0), COALESCE(version_checksum, ''), published_at, created_at
		FROM dataset_versions WHERE %s ORDER BY version_number`, where)
	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()
	out := make([]versionItem, 0)
	for rows.Next() {
		var it versionItem
		if err := rows.Scan(&it.ID, &it.DatasetID, &it.VersionKey, &it.VersionNumber, &it.Status,
			&it.Author, &it.RecordCount, &it.VersionChecksum, &it.PublishedAt, &it.CreatedAt); err != nil {
			s.writeErr(w, err)
			return
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dataset_id": datasetID, "versions": out})
}

// handleDatasetStats — GET /datasets/{id}/stats: агрегированная статистика
// по версиям (records_by_split, annotated_records, annotation_coverage).
func (s *Server) handleDatasetStats(w http.ResponseWriter, r *http.Request) {
	datasetID := chi.URLParam(r, "datasetID")
	if err := s.requireDataset(r.Context(), datasetID); err != nil {
		s.writeErr(w, err)
		return
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT v.version_key,
		       (SELECT count(*) FROM records r WHERE r.version_id = v.id AND r.split = 'train'),
		       (SELECT count(*) FROM records r WHERE r.version_id = v.id AND r.split = 'val'),
		       (SELECT count(*) FROM records r WHERE r.version_id = v.id AND r.split = 'test'),
		       (SELECT count(DISTINCT a.record_id) FROM annotations a
		        JOIN records r2 ON r2.id = a.record_id WHERE r2.version_id = v.id)
		FROM dataset_versions v
		WHERE v.dataset_id = $1::uuid
		ORDER BY v.version_number`, datasetID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()
	out := make([]statsVersion, 0)
	for rows.Next() {
		var sv statsVersion
		if err := rows.Scan(&sv.VersionKey, &sv.RecordsBySplit.Train, &sv.RecordsBySplit.Val,
			&sv.RecordsBySplit.Test, &sv.AnnotatedRecords); err != nil {
			s.writeErr(w, err)
			return
		}
		out = append(out, sv)
	}
	if err := rows.Err(); err != nil {
		s.writeErr(w, err)
		return
	}
	for i := range out {
		total := out[i].RecordsBySplit.Train + out[i].RecordsBySplit.Val + out[i].RecordsBySplit.Test
		if total > 0 {
			out[i].AnnotationCoverage = float64(out[i].AnnotatedRecords) / float64(total)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"dataset_id": datasetID, "versions": out})
}

// ---------------------------------------------------------------------------
// Записи версии
// ---------------------------------------------------------------------------

// handleRecordsBulk — POST /versions/{id}/records:bulk: пакетная загрузка
// записей через application.RecordBulkUpsert (идемпотентность по
// (version_id, external_key); конфликт content_hash → 409 и полный откат
// пакета в одной транзакции — частичных вставок нет).
func (s *Server) handleRecordsBulk(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if ref.Status != "draft" {
		s.writeErr(w, &domain.AppError{Code: domain.CodeConflict,
			Message: fmt.Sprintf("version is not editable in status %q; published versions are immutable", ref.Status)})
		return
	}
	var req struct {
		Records []domain.RecordInput `json:"records"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if len(req.Records) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"inserted": 0, "skipped": 0, "conflicts": []any{}})
		return
	}
	// Валидация §5 ТЗ до записи: канонический content_hash, split, payload.text,
	// инвариант group_key → один split по известным соответствиям таблицы groups.
	knownGroups, err := application.LoadKnownGroups(r.Context(), s.pool, ref.DatasetID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	for i := range req.Records {
		rec := req.Records[i]
		if err := domain.ValidateRecord(rec, knownGroups); err != nil {
			s.writeErr(w, err) // 422: пакет не записывается
			return
		}
		if _, ok := knownGroups[rec.GroupKey]; !ok {
			knownGroups[rec.GroupKey] = rec.Split
		}
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer tx.Rollback(r.Context()) // no-op после Commit
	counts, conflict, err := application.RecordBulkUpsert(r.Context(), tx, ref.DatasetID, ref.ID, req.Records)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if conflict != nil {
		// 409: пакет отклонён целиком (defer-откат), частичных вставок нет.
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": map[string]any{
				"code":    http.StatusConflict,
				"message": "bulk upsert conflict: content_hash mismatch for existing record(s); the whole package was rolled back",
			},
			"conflicts": conflict.Details,
		})
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"inserted":  counts.Inserted,
		"skipped":   counts.Skipped,
		"conflicts": []any{},
	})
}

// handleListRecords — GET /versions/{id}/records?split=&limit=&cursor=:
// записи с курсорной пагинацией (порядок created_at DESC, id DESC;
// keyset-курсор по паре (created_at, id) исключает дубли и пропуски).
func (s *Server) handleListRecords(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	q := r.URL.Query()

	limit := 100
	if ls := q.Get("limit"); ls != "" {
		parsed, perr := strconv.Atoi(ls)
		if perr != nil || parsed < 1 {
			writeBadRequest(w, "limit must be a positive integer")
			return
		}
		if parsed > 1000 {
			parsed = 1000
		}
		limit = parsed
	}
	split := q.Get("split")
	if split != "" && !domain.ValidSplits[split] {
		writeUnprocessable(w, "split must be one of train/val/test")
		return
	}

	var hasCursor bool
	var cursorTS time.Time
	var cursorID int64
	if cs := q.Get("cursor"); cs != "" {
		raw, derr := base64.RawURLEncoding.DecodeString(cs)
		if derr != nil {
			writeBadRequest(w, "invalid cursor")
			return
		}
		parts := strings.Split(string(raw), "|")
		if len(parts) != 2 {
			writeBadRequest(w, "invalid cursor")
			return
		}
		cursorTS, err = time.Parse(time.RFC3339Nano, parts[0])
		if err != nil {
			writeBadRequest(w, "invalid cursor")
			return
		}
		cursorID, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			writeBadRequest(w, "invalid cursor")
			return
		}
		hasCursor = true
	}

	args := []any{ref.ID}
	conds := []string{"version_id = $1"}
	if split != "" {
		args = append(args, split)
		conds = append(conds, fmt.Sprintf("split = $%d", len(args)))
	}
	if hasCursor {
		args = append(args, cursorTS, cursorID)
		conds = append(conds, fmt.Sprintf("(created_at, id) < ($%d, $%d)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	query := fmt.Sprintf(`SELECT id, external_key, group_key, split, payload, content_hash, created_at
		FROM records WHERE %s ORDER BY created_at DESC, id DESC LIMIT $%d`,
		strings.Join(conds, " AND "), len(args))

	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()

	items := make([]recordItem, 0, limit)
	for rows.Next() {
		var it recordItem
		var payload []byte
		if err := rows.Scan(&it.ID, &it.ExternalKey, &it.GroupKey, &it.Split,
			&payload, &it.ContentHash, &it.CreatedAt); err != nil {
			s.writeErr(w, err)
			return
		}
		it.Payload = json.RawMessage(payload)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		s.writeErr(w, err)
		return
	}

	var nextCursor *string
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		encoded := base64.RawURLEncoding.EncodeToString(
			[]byte(last.CreatedAt.Format(time.RFC3339Nano) + "|" + strconv.FormatInt(last.ID, 10)))
		nextCursor = &encoded
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": nextCursor})
}

// handleEmbeddingsBulk — POST /versions/{id}/embeddings:bulk: пакетная загрузка
// векторов через application.EmbeddingBulkInsert (идемпотентность по pair
// (record_id, embedding_model)); валидация §5: 384 конечных числа, ненулевой.
func (s *Server) handleEmbeddingsBulk(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if ref.Status != "draft" {
		s.writeErr(w, &domain.AppError{Code: domain.CodeConflict,
			Message: fmt.Sprintf("version is not editable in status %q; published versions are immutable", ref.Status)})
		return
	}
	var req struct {
		Embeddings []domain.EmbeddingInput `json:"embeddings"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if len(req.Embeddings) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"inserted": 0, "skipped": 0})
		return
	}
	for _, e := range req.Embeddings {
		if err := domain.ValidateEmbedding(e); err != nil {
			s.writeErr(w, err) // 422: пакет не записывается
			return
		}
	}
	// Разрешение external_key → record_id внутри версии; неизвестный ключ → 404.
	keys := make([]string, 0, len(req.Embeddings))
	seen := make(map[string]bool, len(req.Embeddings))
	for _, e := range req.Embeddings {
		if !seen[e.ExternalKey] {
			seen[e.ExternalKey] = true
			keys = append(keys, e.ExternalKey)
		}
	}
	idByKey := make(map[string]int64, len(keys))
	rows, err := s.pool.Query(r.Context(),
		`SELECT id, external_key FROM records WHERE version_id = $1 AND external_key = ANY($2)`,
		ref.ID, keys)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	for rows.Next() {
		var id int64
		var ek string
		if err := rows.Scan(&id, &ek); err != nil {
			rows.Close()
			s.writeErr(w, err)
			return
		}
		idByKey[ek] = id
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.writeErr(w, err)
		return
	}
	rows.Close()
	var missing []string
	for _, k := range keys {
		if _, ok := idByKey[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		preview := missing
		if len(preview) > 5 {
			preview = preview[:5]
		}
		s.writeErr(w, &domain.AppError{Code: domain.CodeNotFound,
			Message: fmt.Sprintf("record(s) not found in version: %s", strings.Join(preview, ", "))})
		return
	}
	out := make([]application.EmbeddingRow, 0, len(req.Embeddings))
	for _, e := range req.Embeddings {
		out = append(out, application.EmbeddingRow{
			RecordID:   idByKey[e.ExternalKey],
			Model:      e.EmbeddingModel,
			VectorText: application.FormatVector(e.Vector),
		})
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	counts, err := application.EmbeddingBulkInsert(r.Context(), tx, out)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"inserted": counts.Inserted, "skipped": counts.Skipped})
}

// handlePublishVersion — POST /versions/{id}:publish: атомарная публикация
// draft-версии через application.PublishVersion (инварианты → 422,
// повторная публикация идемпотентна, чужой статус → 409).
func (s *Server) handlePublishVersion(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	st, err := application.PublishVersion(r.Context(), s.pool, ref.ID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleVersionChecksum — GET /versions/{id}/checksum: контрольная сумма
// опубликованной версии (sha256 по "external_key|content_hash\n").
func (s *Server) handleVersionChecksum(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	var versionKey, status, checksum string
	var recordCount int64
	err = s.pool.QueryRow(r.Context(),
		`SELECT version_key, status, COALESCE(record_count, 0), COALESCE(version_checksum, '')
		 FROM dataset_versions WHERE id = $1`, ref.ID).
		Scan(&versionKey, &status, &recordCount, &checksum)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version_key":      versionKey,
		"status":           status,
		"record_count":     recordCount,
		"version_checksum": checksum,
	})
}

// ---------------------------------------------------------------------------
// Аннотации
// ---------------------------------------------------------------------------

// handleCreateAnnotation — POST /records/{id}/annotations: аннотация записи
// черновой версии (201). Валидация через domain.ValidateAnnotation
// (confidence ∈ [0,1]); запись опубликованной версии → 409.
func (s *Server) handleCreateAnnotation(w http.ResponseWriter, r *http.Request) {
	recordID, err := strconv.ParseInt(chi.URLParam(r, "recordID"), 10, 64)
	if err != nil || recordID < 1 {
		writeBadRequest(w, "record id must be a positive integer")
		return
	}
	var a domain.AnnotationInput
	if !s.decodeJSON(w, r, &a) {
		return
	}
	var externalKey, versionStatus string
	err = s.pool.QueryRow(r.Context(),
		`SELECT r.external_key, v.status FROM records r
		 JOIN dataset_versions v ON v.id = r.version_id WHERE r.id = $1`, recordID).
		Scan(&externalKey, &versionStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		s.writeErr(w, &domain.AppError{Code: domain.CodeNotFound, Message: "record not found"})
		return
	}
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if versionStatus != "draft" {
		s.writeErr(w, &domain.AppError{Code: domain.CodeConflict,
			Message: fmt.Sprintf("record belongs to a version in status %q; published versions are immutable", versionStatus)})
		return
	}
	a.ExternalKey = externalKey // запись берётся из пути, не из тела
	if err := domain.ValidateAnnotation(a); err != nil {
		s.writeErr(w, err) // 422
		return
	}
	var conf *string
	if len(a.Confidence) > 0 {
		text := a.Confidence.String()
		conf = &text
	}
	row := application.AnnotationRow{
		RecordID:       recordID,
		AnnotationKey:  a.AnnotationKey,
		AnnotationType: a.AnnotationType,
		Value:          a.Value,
		Annotator:      a.Annotator,
		Confidence:     conf,
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	if _, err := application.AnnotationBulkInsert(r.Context(), tx, []application.AnnotationRow{row}); err != nil {
		s.writeErr(w, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"status":         "created",
		"record_id":      recordID,
		"annotation_key": a.AnnotationKey,
	})
}

// ---------------------------------------------------------------------------
// Выборка, экспорт, поиск
// ---------------------------------------------------------------------------

// labeledRecord — запись выборки с канонической меткой (annotator_a).
type labeledRecord struct {
	item           recordItem
	CanonicalLabel *string
}

// handleSample — GET /versions/{id}/sample?split=&n=&strategy=&seed=:
// random или stratified выборка. Стратификация по канонической метке
// (annotator_a), квоты — метод наибольших остатков, при равенстве остатка
// порядок классов фиксируется по имени метки.
func (s *Server) handleSample(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	q := r.URL.Query()

	split := q.Get("split")
	if split != "" && !domain.ValidSplits[split] {
		writeUnprocessable(w, "split must be one of train/val/test")
		return
	}
	n := 10
	if ns := q.Get("n"); ns != "" {
		parsed, perr := strconv.Atoi(ns)
		if perr != nil || parsed < 1 || parsed > 10000 {
			writeBadRequest(w, "n must be an integer between 1 and 10000")
			return
		}
		n = parsed
	}
	strategy := q.Get("strategy")
	if strategy == "" {
		strategy = "random"
	}
	if strategy != "random" && strategy != "stratified" {
		writeUnprocessable(w, "strategy must be one of random/stratified")
		return
	}
	var seed int64
	if ss := q.Get("seed"); ss != "" {
		parsed, perr := strconv.ParseInt(ss, 10, 64)
		if perr != nil {
			writeBadRequest(w, "seed must be an integer")
			return
		}
		seed = parsed
	}

	args := []any{ref.ID}
	where := "r.version_id = $1"
	if split != "" {
		where += " AND r.split = $2"
		args = append(args, split)
	}
	query := fmt.Sprintf(`SELECT r.id, r.external_key, r.group_key, r.split, r.payload, r.content_hash, r.created_at,
		(SELECT a.value->>'label' FROM annotations a
		 WHERE a.record_id = r.id AND a.annotator = 'annotator_a' AND a.annotation_type = 'label'
		 ORDER BY a.annotation_key LIMIT 1)
		FROM records r WHERE %s ORDER BY r.id`, where)
	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()
	recs := make([]labeledRecord, 0)
	for rows.Next() {
		var lr labeledRecord
		var payload []byte
		var label pgtype.Text
		if err := rows.Scan(&lr.item.ID, &lr.item.ExternalKey, &lr.item.GroupKey, &lr.item.Split,
			&payload, &lr.item.ContentHash, &lr.item.CreatedAt, &label); err != nil {
			s.writeErr(w, err)
			return
		}
		lr.item.Payload = json.RawMessage(payload)
		if label.Valid {
			lr.CanonicalLabel = &label.String
		}
		recs = append(recs, lr)
	}
	if err := rows.Err(); err != nil {
		s.writeErr(w, err)
		return
	}

	rng := rand.New(rand.NewSource(seed))
	var sel []labeledRecord
	if strategy == "stratified" {
		sel = stratifiedSelect(recs, n, rng)
	} else {
		sel = randomSelect(recs, n, rng)
	}
	items := make([]sampleItem, 0, len(sel))
	for _, lr := range sel {
		items = append(items, sampleItem{recordItem: lr.item, CanonicalLabel: lr.CanonicalLabel})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":    items,
		"strategy": strategy,
		"n":        len(items),
	})
}

func randomSelect(recs []labeledRecord, n int, rng *rand.Rand) []labeledRecord {
	pool := make([]labeledRecord, len(recs))
	copy(pool, recs)
	rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	if n > len(pool) {
		n = len(pool)
	}
	return pool[:n]
}

// stratifiedSelect — stratified-выборка методом наибольших остатков:
// квота класса = floor(n * count_class / total), остаток n*count_class % total;
// недостающие места передаются классам с наибольшим остатком, при равенстве —
// по имени метки (пустая/отсутствующая метка сортируется первой по строке).
func stratifiedSelect(recs []labeledRecord, n int, rng *rand.Rand) []labeledRecord {
	total := len(recs)
	if n >= total {
		return randomSelect(recs, n, rng)
	}
	type stratum struct {
		key  string
		rem  int
		recs []labeledRecord
	}
	strata := make([]*stratum, 0, 8)
	index := make(map[string]*stratum, 8)
	for _, lr := range recs {
		key := ""
		if lr.CanonicalLabel != nil {
			key = *lr.CanonicalLabel
		}
		st, ok := index[key]
		if !ok {
			st = &stratum{key: key}
			index[key] = st
			strata = append(strata, st)
		}
		st.recs = append(st.recs, lr)
	}
	quotas := make([]int, len(strata))
	seats := n
	for i, st := range strata {
		quotas[i] = n * len(st.recs) / total
		st.rem = (n * len(st.recs)) % total
		seats -= quotas[i]
	}
	order := make([]int, len(strata))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool {
		sa, sb := strata[order[a]], strata[order[b]]
		if sa.rem != sb.rem {
			return sa.rem > sb.rem
		}
		return sa.key < sb.key
	})
	for i := 0; i < seats && i < len(order); i++ {
		quotas[order[i]]++
	}
	out := make([]labeledRecord, 0, n)
	for i, st := range strata {
		pool := make([]labeledRecord, len(st.recs))
		copy(pool, st.recs)
		rng.Shuffle(len(pool), func(a, b int) { pool[a], pool[b] = pool[b], pool[a] })
		take := quotas[i]
		if take > len(pool) {
			take = len(pool)
		}
		out = append(out, pool[:take]...)
	}
	rng.Shuffle(len(out), func(a, b int) { out[a], out[b] = out[b], out[a] })
	return out
}

// handleExport — GET /versions/{id}/export?format=jsonl&split=: потоковый
// экспорт записей (application/x-ndjson, одна JSON-запись на строку;
// весь датасет в память не загружается).
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	ref, err := s.resolveVersion(r.Context(), chi.URLParam(r, "versionID"))
	if err != nil {
		s.writeErr(w, err)
		return
	}
	q := r.URL.Query()
	format := q.Get("format")
	if format == "" {
		format = "jsonl"
	}
	if format != "jsonl" {
		writeBadRequest(w, "unsupported format %q: only jsonl is supported", format)
		return
	}
	split := q.Get("split")
	if split != "" && !domain.ValidSplits[split] {
		writeUnprocessable(w, "split must be one of train/val/test")
		return
	}
	args := []any{ref.ID}
	where := "version_id = $1"
	if split != "" {
		where += " AND split = $2"
		args = append(args, split)
	}
	query := fmt.Sprintf(`SELECT id, external_key, group_key, split, payload, content_hash
		FROM records WHERE %s ORDER BY id`, where)
	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	bw := bufio.NewWriterSize(w, 64*1024)
	enc := json.NewEncoder(bw)
	flushed := 0
	for rows.Next() {
		var it exportItem
		var payload []byte
		if err := rows.Scan(&it.ID, &it.ExternalKey, &it.GroupKey, &it.Split,
			&payload, &it.ContentHash); err != nil {
			s.log.Error("export: scan", "error", err)
			return
		}
		it.Payload = json.RawMessage(payload)
		if err := enc.Encode(it); err != nil {
			return // клиент отключился
		}
		flushed++
		if flushed%512 == 0 {
			if err := bw.Flush(); err != nil {
				return
			}
		}
	}
	if err := rows.Err(); err != nil {
		s.log.Error("export: rows", "error", err)
	}
	_ = bw.Flush()
}

// handleSearchSimilar — POST /search/similar: поиск похожих записей по
// вектору с фильтрами версии/split/model (фильтры применяются до
// формирования результата; score — cosine similarity, по убыванию).
func (s *Server) handleSearchSimilar(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VersionID      string    `json:"version_id"`
		Split          string    `json:"split"`
		EmbeddingModel string    `json:"embedding_model"`
		QueryVector    []float64 `json:"query_vector"`
		TopK           int       `json:"top_k"`
	}
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.VersionID) == "" {
		writeUnprocessable(w, "version_id is required")
		return
	}
	if err := domain.ValidateEmbedding(domain.EmbeddingInput{
		ExternalKey:    "search-query",
		EmbeddingModel: req.EmbeddingModel,
		Vector:         req.QueryVector,
	}); err != nil {
		s.writeErr(w, err) // 422: размерность/конечность/ненулевость вектора
		return
	}
	if req.Split != "" && !domain.ValidSplits[splitValid(req.Split)] {
		writeUnprocessable(w, "split must be one of train/val/test")
		return
	}
	topK := req.TopK
	if topK == 0 {
		topK = 10
	}
	if topK < 1 || topK > 1000 {
		writeBadRequest(w, "top_k must be between 1 and 1000")
		return
	}

	ref, err := s.resolveVersion(r.Context(), req.VersionID)
	if err != nil {
		s.writeErr(w, err)
		return
	}

	query := `SELECT r.external_key, r.id, r.split, r.payload, 1 - (e.embedding <=> $1::vector) AS score
		FROM embeddings e JOIN records r ON r.id = e.record_id
		WHERE e.embedding_model = $2 AND r.version_id = $3`
	args := []any{application.FormatVector(req.QueryVector), req.EmbeddingModel, ref.ID}
	n := 3
	if req.Split != "" {
		n++
		query += fmt.Sprintf(" AND r.split = $%d", n)
		args = append(args, req.Split)
	}
	n++
	query += fmt.Sprintf(" ORDER BY e.embedding <=> $1::vector LIMIT $%d", n)
	args = append(args, topK)

	rows, err := s.pool.Query(r.Context(), query, args...)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	defer rows.Close()
	items := make([]searchItem, 0)
	for rows.Next() {
		var it searchItem
		var payload []byte
		if err := rows.Scan(&it.ExternalKey, &it.RecordID, &it.Split, &payload, &it.Score); err != nil {
			s.writeErr(w, err)
			return
		}
		it.Payload = json.RawMessage(payload)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// splitValid — тождественная проверка членства в ValidSplits для формы
// "if !ValidSplits[x]" (разделяет валидацию и индексацию карты).
func splitValid(s string) string { return s }
