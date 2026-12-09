package application

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/polygon/internal/domain"
)

// InvalidRow — отклонённая строка входного JSONL (отчёт CLI-импортёра).
type InvalidRow struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// VersionImportResult — состояние версии после импорта.
type VersionImportResult struct {
	VersionKey      string `json:"version_key"`
	Status          string `json:"status"`
	RecordCount     int64  `json:"record_count"`
	VersionChecksum string `json:"version_checksum,omitempty"`
}

// ImportReport — итог импорта каталога данных.
type ImportReport struct {
	DatasetKey  string                `json:"dataset_key"`
	Versions    []VersionImportResult `json:"versions"`
	Records     UpsertCounts          `json:"records"`
	Annotations UpsertCounts          `json:"annotations"`
	Embeddings  UpsertCounts          `json:"embeddings"`
	Invalid     []InvalidRow          `json:"invalid_rows"`
}

// PackageResult — результат применения replay-пакета к одной версии.
type PackageResult struct {
	VersionKey string          `json:"version_key"`
	Counts     UpsertCounts    `json:"counts"`
	Conflict   *ConflictResult `json:"-"`
}

const (
	recordFlushChunk     = 5000
	annotationFlushChunk = 1000
	embeddingFlushChunk  = 200
	scanMaxLine          = 8 << 20
)

// datasetSpec — описание датасета из datasets.json.
type datasetSpec struct {
	DatasetKey  string `json:"dataset_key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	TaskType    string `json:"task_type"`
}

// versionSpec — описание версии из datasets.json.
type versionSpec struct {
	VersionKey         string `json:"version_key"`
	DatasetKey         string `json:"dataset_key"`
	VersionNumber      int    `json:"version_number"`
	DesiredFinalStatus string `json:"desired_final_status"`
	Author             string `json:"author"`
}

type datasetsFile struct {
	Datasets []datasetSpec `json:"datasets"`
	Versions []versionSpec `json:"versions"`
}

// recordKey — ключ записи в отображении (version_key, external_key) → record_id.
type recordKey struct {
	VersionKey  string
	ExternalKey string
}

// ImportDataDir импортирует каталог данных (datasets.json + records/annotations/
// embeddings JSONL) в БД. Идемпотентен: повторный запуск не увеличивает
// количество строк (существующие ключи классифицируются как skipped).
//
// Порядок (ТЗ §6): datasets + версии как draft → records → маппинг
// (version_key, external_key) → record_id → annotations → embeddings →
// публикация версий с desired_final_status="published" (v1), остальные
// остаются draft (v2). Файлы обрабатываются потоково (по строкам/чанкам),
// весь файл в память не загружается.
func ImportDataDir(ctx context.Context, pool *pgxpool.Pool, dataDir string) (*ImportReport, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, "datasets.json"))
	if err != nil {
		return nil, fmt.Errorf("import: read datasets.json: %w", err)
	}
	var spec datasetsFile
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("import: parse datasets.json: %w", err)
	}
	if len(spec.Datasets) != 1 {
		return nil, fmt.Errorf("import: expected exactly 1 dataset in datasets.json, got %d", len(spec.Datasets))
	}
	ds := spec.Datasets[0]
	datasetID, versionIDs, err := ensureDatasetAndVersions(ctx, pool, ds, spec.Versions)
	if err != nil {
		return nil, err
	}
	knownGroups, err := loadKnownGroups(ctx, pool, datasetID)
	if err != nil {
		return nil, err
	}
	report := &ImportReport{DatasetKey: ds.DatasetKey}

	if err := importRecords(ctx, pool, datasetID, versionIDs, dataDir, knownGroups, &report.Invalid, &report.Records); err != nil {
		return nil, err
	}
	mapping, err := loadRecordMapping(ctx, pool, datasetID)
	if err != nil {
		return nil, err
	}
	if err := importAnnotations(ctx, pool, mapping, dataDir, &report.Invalid, &report.Annotations); err != nil {
		return nil, err
	}
	if err := importEmbeddings(ctx, pool, mapping, dataDir, &report.Invalid, &report.Embeddings); err != nil {
		return nil, err
	}
	for _, v := range spec.Versions {
		vid, ok := versionIDs[v.VersionKey]
		if !ok {
			continue
		}
		if v.DesiredFinalStatus == "published" {
			st, err := PublishVersion(ctx, pool, vid)
			if err != nil {
				return nil, fmt.Errorf("import: publish %s: %w", v.VersionKey, err)
			}
			report.Versions = append(report.Versions, VersionImportResult{
				VersionKey: v.VersionKey, Status: st.Status,
				RecordCount: st.RecordCount, VersionChecksum: st.VersionChecksum,
			})
			continue
		}
		var cnt int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM records WHERE version_id = $1`, vid).Scan(&cnt); err != nil {
			return nil, fmt.Errorf("import: count %s: %w", v.VersionKey, err)
		}
		report.Versions = append(report.Versions, VersionImportResult{
			VersionKey: v.VersionKey, Status: "draft", RecordCount: cnt,
		})
	}
	return report, nil
}

// ensureDatasetAndVersions идемпотентно создаёт датасет и версии (status='draft');
// существующие строки не изменяются (ON CONFLICT DO NOTHING).
func ensureDatasetAndVersions(ctx context.Context, pool *pgxpool.Pool, ds datasetSpec, versions []versionSpec) (pgtype.UUID, map[string]pgtype.UUID, error) {
	var datasetID pgtype.UUID
	err := pool.QueryRow(ctx,
		`INSERT INTO datasets (dataset_key, name, description, task_type) VALUES ($1,$2,$3,$4)
		 ON CONFLICT (dataset_key) DO NOTHING RETURNING id`,
		ds.DatasetKey, ds.Name, ds.Description, ds.TaskType).Scan(&datasetID)
	if err == pgx.ErrNoRows {
		err = pool.QueryRow(ctx, `SELECT id FROM datasets WHERE dataset_key = $1`, ds.DatasetKey).Scan(&datasetID)
	}
	if err != nil {
		return pgtype.UUID{}, nil, fmt.Errorf("import: dataset %s: %w", ds.DatasetKey, err)
	}
	versionIDs := make(map[string]pgtype.UUID, len(versions))
	for _, v := range versions {
		var vid pgtype.UUID
		err := pool.QueryRow(ctx,
			`INSERT INTO dataset_versions (dataset_id, version_key, version_number, status, author)
			 VALUES ($1,$2,$3,'draft',$4)
			 ON CONFLICT (dataset_id, version_key) DO NOTHING RETURNING id`,
			datasetID, v.VersionKey, v.VersionNumber, v.Author).Scan(&vid)
		if err == pgx.ErrNoRows {
			err = pool.QueryRow(ctx,
				`SELECT id FROM dataset_versions WHERE dataset_id = $1 AND version_key = $2`, datasetID, v.VersionKey).Scan(&vid)
		}
		if err != nil {
			return pgtype.UUID{}, nil, fmt.Errorf("import: version %s: %w", v.VersionKey, err)
		}
		versionIDs[v.VersionKey] = vid
	}
	return datasetID, versionIDs, nil
}

// loadKnownGroups — каноническое соответствие group_key → split из таблицы groups.
func loadKnownGroups(ctx context.Context, pool *pgxpool.Pool, datasetID pgtype.UUID) (map[string]string, error) {
	rows, err := pool.Query(ctx, `SELECT group_key, split FROM groups WHERE dataset_id = $1`, datasetID)
	if err != nil {
		return nil, fmt.Errorf("import: load groups: %w", err)
	}
	out := make(map[string]string)
	if err := func() error {
		defer rows.Close()
		for rows.Next() {
			var gk, sp string
			if err := rows.Scan(&gk, &sp); err != nil {
				return err
			}
			out[gk] = sp
		}
		return rows.Err()
	}(); err != nil {
		return nil, fmt.Errorf("import: load groups: %w", err)
	}
	return out, nil
}

// importRecords потоково читает records.jsonl, валидирует строки (§5 ТЗ),
// классифицирует через RecordBulkUpsert и вставляет чанками по версии.
// Конфликт в пакете → ошибка 409 (чанк откатывается целиком).
func importRecords(ctx context.Context, pool *pgxpool.Pool, datasetID pgtype.UUID, versionIDs map[string]pgtype.UUID,
	dataDir string, knownGroups map[string]string, invalid *[]InvalidRow, totals *UpsertCounts) error {
	f, err := os.Open(filepath.Join(dataDir, "records.jsonl"))
	if err != nil {
		return fmt.Errorf("import: open records.jsonl: %w", err)
	}
	defer f.Close()
	buffers := make(map[string][]domain.RecordInput)
	flush := func(vk string) error {
		buf := buffers[vk]
		if len(buf) == 0 {
			return nil
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("import: records %s: begin: %w", vk, err)
		}
		counts, conflict, err := RecordBulkUpsert(ctx, tx, datasetID, versionIDs[vk], buf)
		if err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("import: records %s: %w", vk, err)
		}
		if conflict != nil {
			tx.Rollback(ctx) // полный откат пакета: частичных вставок нет
			details := make([]domain.ConflictDetail, 0, len(conflict.Details))
			for _, d := range conflict.Details {
				details = append(details, domain.ConflictDetail{
					ExternalKey: d.ExternalKey, ExpectedHash: d.PackageHash, ActualHash: d.StoredHash,
				})
			}
			return domain.ConflictError(details)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("import: records %s: commit: %w", vk, err)
		}
		totals.Inserted += counts.Inserted
		totals.Skipped += counts.Skipped
		totals.Conflicts += counts.Conflicts
		buffers[vk] = nil
		return nil
	}
	line := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), scanMaxLine)
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var r domain.RecordInput
		if err := json.Unmarshal([]byte(text), &r); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "records.jsonl", Line: line, Kind: "parse", Reason: err.Error()})
			continue
		}
		if _, ok := versionIDs[r.VersionKey]; !ok {
			*invalid = append(*invalid, InvalidRow{File: "records.jsonl", Line: line, Kind: "unknown_version", Reason: r.VersionKey})
			continue
		}
		if err := domain.ValidateRecord(r, knownGroups); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "records.jsonl", Line: line, Kind: "invalid", Reason: err.Error()})
			continue
		}
		if _, ok := knownGroups[r.GroupKey]; !ok {
			knownGroups[r.GroupKey] = r.Split
		}
		buffers[r.VersionKey] = append(buffers[r.VersionKey], r)
		if len(buffers[r.VersionKey]) >= recordFlushChunk {
			if err := flush(r.VersionKey); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("import: scan records.jsonl: %w", err)
	}
	for vk := range buffers {
		if err := flush(vk); err != nil {
			return err
		}
	}
	return nil
}

// loadRecordMapping — отображение (version_key, external_key) → record_id
// для всех записей датасета (нужно для ссылок аннотаций и эмбеддингов).
func loadRecordMapping(ctx context.Context, pool *pgxpool.Pool, datasetID pgtype.UUID) (map[recordKey]int64, error) {
	rows, err := pool.Query(ctx,
		`SELECT v.version_key, r.external_key, r.id FROM records r
		 JOIN dataset_versions v ON v.id = r.version_id WHERE v.dataset_id = $1`, datasetID)
	if err != nil {
		return nil, fmt.Errorf("import: record mapping: %w", err)
	}
	out := make(map[recordKey]int64)
	if err := func() error {
		defer rows.Close()
		for rows.Next() {
			var vk, ek string
			var id int64
			if err := rows.Scan(&vk, &ek, &id); err != nil {
				return err
			}
			out[recordKey{vk, ek}] = id
		}
		return rows.Err()
	}(); err != nil {
		return nil, fmt.Errorf("import: record mapping: %w", err)
	}
	return out, nil
}

// importAnnotations потоково читает annotations.jsonl, валидирует, разрешает
// ссылку на запись и вставляет чанками (идемпотентно по annotation_key).
func importAnnotations(ctx context.Context, pool *pgxpool.Pool, mapping map[recordKey]int64,
	dataDir string, invalid *[]InvalidRow, totals *UpsertCounts) error {
	f, err := os.Open(filepath.Join(dataDir, "annotations.jsonl"))
	if err != nil {
		return fmt.Errorf("import: open annotations.jsonl: %w", err)
	}
	defer f.Close()
	buf := make([]AnnotationRow, 0, annotationFlushChunk)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("import: annotations: begin: %w", err)
		}
		counts, err := AnnotationBulkInsert(ctx, tx, buf)
		if err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("import: annotations: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("import: annotations: commit: %w", err)
		}
		totals.Inserted += counts.Inserted
		totals.Skipped += counts.Skipped
		buf = buf[:0]
		return nil
	}
	line := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), scanMaxLine)
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var a domain.AnnotationInput
		if err := json.Unmarshal([]byte(text), &a); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "annotations.jsonl", Line: line, Kind: "parse", Reason: err.Error()})
			continue
		}
		if err := domain.ValidateAnnotation(a); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "annotations.jsonl", Line: line, Kind: "invalid", Reason: err.Error()})
			continue
		}
		id, ok := mapping[recordKey{a.VersionKey, a.ExternalKey}]
		if !ok {
			*invalid = append(*invalid, InvalidRow{File: "annotations.jsonl", Line: line, Kind: "record_not_found",
				Reason: fmt.Sprintf("%s/%s", a.VersionKey, a.ExternalKey)})
			continue
		}
		var conf *string
		if len(a.Confidence) > 0 {
			s := a.Confidence.String()
			conf = &s
		}
		buf = append(buf, AnnotationRow{
			RecordID: id, AnnotationKey: a.AnnotationKey, AnnotationType: a.AnnotationType,
			Value: a.Value, Annotator: a.Annotator, Confidence: conf,
		})
		if len(buf) >= annotationFlushChunk {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("import: scan annotations.jsonl: %w", err)
	}
	return flush()
}

// importEmbeddings потоково читает embeddings.jsonl, валидирует (§5 ТЗ:
// 384 измерения, конечные числа, ненулевой вектор), разрешает ссылку на
// запись и вставляет чанками (идемпотентно по pair record_id+model).
func importEmbeddings(ctx context.Context, pool *pgxpool.Pool, mapping map[recordKey]int64,
	dataDir string, invalid *[]InvalidRow, totals *UpsertCounts) error {
	f, err := os.Open(filepath.Join(dataDir, "embeddings.jsonl"))
	if err != nil {
		return fmt.Errorf("import: open embeddings.jsonl: %w", err)
	}
	defer f.Close()
	buf := make([]EmbeddingRow, 0, embeddingFlushChunk)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("import: embeddings: begin: %w", err)
		}
		counts, err := EmbeddingBulkInsert(ctx, tx, buf)
		if err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("import: embeddings: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("import: embeddings: commit: %w", err)
		}
		totals.Inserted += counts.Inserted
		totals.Skipped += counts.Skipped
		buf = buf[:0]
		return nil
	}
	line := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), scanMaxLine)
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var e domain.EmbeddingInput
		if err := json.Unmarshal([]byte(text), &e); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "embeddings.jsonl", Line: line, Kind: "parse", Reason: err.Error()})
			continue
		}
		if err := domain.ValidateEmbedding(e); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "embeddings.jsonl", Line: line, Kind: "invalid", Reason: err.Error()})
			continue
		}
		id, ok := mapping[recordKey{e.VersionKey, e.ExternalKey}]
		if !ok {
			*invalid = append(*invalid, InvalidRow{File: "embeddings.jsonl", Line: line, Kind: "record_not_found",
				Reason: fmt.Sprintf("%s/%s", e.VersionKey, e.ExternalKey)})
			continue
		}
		buf = append(buf, EmbeddingRow{RecordID: id, Model: e.EmbeddingModel, VectorText: formatVector(e.Vector)})
		if len(buf) >= embeddingFlushChunk {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("import: scan embeddings.jsonl: %w", err)
	}
	return flush()
}

// formatVector — текстовый литерал вектора для каста ::vector
// (PostgreSQL vector_in принимает обычный десятичный формат).
func formatVector(v []float64) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = strconv.FormatFloat(x, 'f', -1, 64)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// ReplayFile применяет JSONL-пакет записей (поле version_key у каждой
// строки) к версиям. Каждая версия — один пакет в одной транзакции:
// любой конфликт → 409 + полный откат пакета (частичных вставок нет).
// Невалидные строки пакета → ошибка до применения.
func ReplayFile(ctx context.Context, pool *pgxpool.Pool, path string) ([]PackageResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("replay: open: %w", err)
	}
	defer f.Close()
	type versionPkg struct {
		rows []domain.RecordInput
	}
	pkgs := make(map[string]*versionPkg)
	var order []string
	line := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), scanMaxLine)
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var r domain.RecordInput
		if err := json.Unmarshal([]byte(text), &r); err != nil {
			return nil, fmt.Errorf("replay: %s:%d: parse: %w", path, line, err)
		}
		p := pkgs[r.VersionKey]
		if p == nil {
			p = &versionPkg{}
			pkgs[r.VersionKey] = p
			order = append(order, r.VersionKey)
		}
		p.rows = append(p.rows, r)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("replay: scan: %w", err)
	}

	var results []PackageResult
	for _, vk := range order {
		p := pkgs[vk]
		rows, err := pool.Query(ctx,
			`SELECT id, dataset_id FROM dataset_versions WHERE version_key = $1`, vk)
		if err != nil {
			return nil, fmt.Errorf("replay: resolve version: %w", err)
		}
		type verMatch struct {
			id        pgtype.UUID
			datasetID pgtype.UUID
		}
		var matches []verMatch
		if err := func() error {
			defer rows.Close()
			for rows.Next() {
				var m verMatch
				if err := rows.Scan(&m.id, &m.datasetID); err != nil {
					return err
				}
				matches = append(matches, m)
			}
			return rows.Err()
		}(); err != nil {
			return nil, fmt.Errorf("replay: resolve version: %w", err)
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("replay: version %q not found", vk)
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("replay: version_key %q is ambiguous across datasets", vk)
		}
		datasetID, versionID := matches[0].datasetID, matches[0].id

		knownGroups, err := loadKnownGroups(ctx, pool, datasetID)
		if err != nil {
			return nil, err
		}
		for _, r := range p.rows {
			if err := domain.ValidateRecord(r, knownGroups); err != nil {
				return nil, fmt.Errorf("replay: version %s: record %s: %w", vk, r.ExternalKey, err)
			}
			if _, ok := knownGroups[r.GroupKey]; !ok {
				knownGroups[r.GroupKey] = r.Split
			}
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("replay: begin: %w", err)
		}
		counts, conflict, err := RecordBulkUpsert(ctx, tx, datasetID, versionID, p.rows)
		if err != nil {
			tx.Rollback(ctx)
			return nil, fmt.Errorf("replay: version %s: %w", vk, err)
		}
		if conflict != nil {
			tx.Rollback(ctx) // 409: пакет отклонён целиком, частичных вставок нет
			results = append(results, PackageResult{VersionKey: vk, Counts: conflict.Counts, Conflict: conflict})
			continue
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("replay: commit: %w", err)
		}
		results = append(results, PackageResult{VersionKey: vk, Counts: counts})
	}
	return results, nil
}
