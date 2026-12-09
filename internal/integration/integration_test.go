package integration

// Фаза 6 (PLAN.md «Собственные тесты», интеграция): поведение прикладного
// слоя на реальной БД — идемпотентность bulk, откат конфликтного пакета,
// иммутабельность published, group→split между версиями, keyset-пагинация,
// экспорт, векторный поиск, повторный импорт.
//
// Пагинация/экспорт/поиск проверяются через настоящие HTTP-обработчики
// in-process (httptest.Server): реальный роутер, без внешнего порта —
// флакки port-forward'а не возникают, HTTP-контракт дополнительно покрыт
// открытыми pytest.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	httpadapter "github.com/matvievsky/polygon/internal/adapter/http"
	"github.com/matvievsky/polygon/internal/application"
	"github.com/matvievsky/polygon/internal/config"
	"github.com/matvievsky/polygon/internal/domain"
)

// apiServer поднимает настоящий роутер in-process (httptest — без внешнего
// порта; логи гасятся, чтобы не засорять вывод тестов).
func apiServer(t *testing.T, pool *pgxpool.Pool) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httpadapter.NewServer(pool, config.Config{}, log)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	return ts
}

func doGet(t *testing.T, url string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, body
}

func doPost(t *testing.T, url string, payload any) (*http.Response, []byte) {
	t.Helper()
	buf, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	resp, err := http.Post(url, "application/json", strings.NewReader(string(buf)))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, body
}

func recordID(t *testing.T, pool *pgxpool.Pool, versionID pgtype.UUID, externalKey string) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(context.Background(),
		`SELECT id FROM records WHERE version_id = $1 AND external_key = $2`, versionID, externalKey).Scan(&id)
	if err != nil {
		t.Fatalf("record id %s: %v", externalKey, err)
	}
	return id
}

// ---------------------------------------------------------------------------
// 1. Идемпотентность bulk: повторный тот же пакет → skipped=N, inserted=0,
//    conflicts=0, БД не растёт.
// ---------------------------------------------------------------------------

func TestBulkIdempotent(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "it-idempotent")
	v1 := newVersion(t, ds, "v1", 1)

	const n = 50
	recs := make([]domain.RecordInput, 0, n)
	for i := 0; i < n; i++ {
		recs = append(recs, makeRecord(t, "v1", fmt.Sprintf("k%03d", i), fmt.Sprintf("G%02d", i%5), "train", fmt.Sprintf("incident %d", i)))
	}

	counts, conflict, err := bulkUpsert(t, pool, ds, v1, recs)
	if err != nil || conflict != nil {
		t.Fatalf("first bulk: err=%v conflict=%v", err, conflict)
	}
	if counts.Inserted != n || counts.Skipped != 0 || counts.Conflicts != 0 {
		t.Fatalf("first bulk counts = %+v, want inserted=%d", counts, n)
	}
	if got := countRows(t, pool, `SELECT count(*) FROM records WHERE version_id = $1`, v1); got != n {
		t.Fatalf("rows = %d, want %d", got, n)
	}

	// Повторный тот же пакет: все ключи classified как skipped, записей нет.
	counts, conflict, err = bulkUpsert(t, pool, ds, v1, recs)
	if err != nil || conflict != nil {
		t.Fatalf("second bulk: err=%v conflict=%v", err, conflict)
	}
	if counts.Inserted != 0 || counts.Skipped != n || counts.Conflicts != 0 {
		t.Fatalf("second bulk counts = %+v, want inserted=0 skipped=%d conflicts=0", counts, n)
	}
	if got := countRows(t, pool, `SELECT count(*) FROM records WHERE version_id = $1`, v1); got != n {
		t.Fatalf("rows after repeat = %d, want %d (no duplicates)", got, n)
	}
}

// ---------------------------------------------------------------------------
// 2. Rollback конфликтного пакета: любой конфликт → 0 вставок из всего пакета.
// ---------------------------------------------------------------------------

func TestBulkConflictRollsBackWholePackage(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "it-conflict")
	v1 := newVersion(t, ds, "v1", 1)

	base := []domain.RecordInput{
		makeRecord(t, "v1", "k1", "G1", "train", "one"),
		makeRecord(t, "v1", "k2", "G2", "train", "two"),
		makeRecord(t, "v1", "k3", "G3", "test", "three"),
	}
	if _, _, err := bulkUpsert(t, pool, ds, v1, base); err != nil {
		t.Fatalf("seed bulk: %v", err)
	}
	storedK2 := base[1].ContentHash

	// Пакет: k1/k3 без изменений (skipped), k2 с другим содержимым
	// (конфликт), k4 новая. Любой конфликт → откат всего пакета.
	conflicting := append(append([]domain.RecordInput{}, base[0]),
		makeRecord(t, "v1", "k2", "G2", "train", "two MODIFIED"),
		base[2],
		makeRecord(t, "v1", "k4", "G4", "val", "four"),
	)
	counts, conflict, err := bulkUpsert(t, pool, ds, v1, conflicting)
	if err != nil {
		t.Fatalf("conflict bulk: %v", err)
	}
	if conflict == nil {
		t.Fatal("expected ConflictResult, got nil")
	}
	if len(conflict.Details) != 1 || conflict.Details[0].ExternalKey != "k2" {
		t.Fatalf("conflict details = %+v, want exactly k2", conflict.Details)
	}
	if counts.Conflicts != 1 || counts.Skipped != 2 || counts.Inserted != 0 {
		t.Fatalf("counts = %+v, want conflicts=1 skipped=2 inserted=0", counts)
	}
	// Полный откат: k4 отсутствует, хэш k2 не изменился, всего 3 строки.
	if got := countRows(t, pool, `SELECT count(*) FROM records WHERE version_id = $1`, v1); got != 3 {
		t.Fatalf("rows = %d, want 3 (package rolled back)", got)
	}
	if got := countRows(t, pool, `SELECT count(*) FROM records WHERE version_id = $1 AND external_key = 'k4'`, v1); got != 0 {
		t.Fatal("k4 present after rollback")
	}
	var stored string
	if err := pool.QueryRow(context.Background(),
		`SELECT content_hash FROM records WHERE version_id = $1 AND external_key = 'k2'`, v1).Scan(&stored); err != nil {
		t.Fatalf("stored k2: %v", err)
	}
	if !strings.EqualFold(stored, storedK2) {
		t.Errorf("k2 hash changed: %s != %s", stored, storedK2)
	}
}

// ---------------------------------------------------------------------------
// 3. Иммутабельность published: после publish bulk/annotations/embeddings →
//    ошибка (триггеры БД); идентичный пакет (только skipped) проходит.
// ---------------------------------------------------------------------------

func TestPublishedVersionImmutable(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := context.Background()
	ds := newDataset(t, "it-immutable")
	v1 := newVersion(t, ds, "v1", 1)

	recs := make([]domain.RecordInput, 0, 5)
	for i := 0; i < 5; i++ {
		recs = append(recs, makeRecord(t, "v1", fmt.Sprintf("k%d", i), fmt.Sprintf("G%d", i), "train", fmt.Sprintf("text %d", i)))
	}
	if _, _, err := bulkUpsert(t, pool, ds, v1, recs); err != nil {
		t.Fatalf("bulk: %v", err)
	}

	st, err := application.PublishVersion(ctx, pool, v1)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if st.Status != "published" || st.RecordCount != 5 || len(st.VersionChecksum) != 64 {
		t.Fatalf("published state = %+v", st)
	}

	// Идемпотентный re-publish: без ошибки, состояние не меняется.
	st2, err := application.PublishVersion(ctx, pool, v1)
	if err != nil {
		t.Fatalf("re-publish: %v", err)
	}
	if st2.Status != "published" || st2.VersionChecksum != st.VersionChecksum {
		t.Fatalf("re-publish state = %+v (want published/%s)", st2, st.VersionChecksum)
	}

	// Новая запись в published-версию → триггер БД отклоняет.
	newRec := makeRecord(t, "v1", "k-new", "G-new", "train", "should fail")
	if _, _, err := bulkUpsert(t, pool, ds, v1, []domain.RecordInput{newRec}); err == nil {
		t.Fatal("bulk into published version succeeded, want trigger error")
	} else if !strings.Contains(err.Error(), "immutable") {
		t.Errorf("bulk error = %v, want 'published version is immutable'", err)
	}

	// Идентичный пакет (все skipped, записи нет) — на уровне приложения проходит.
	counts, conflict, err := bulkUpsert(t, pool, ds, v1, recs)
	if err != nil || conflict != nil {
		t.Fatalf("identical bulk: err=%v conflict=%v", err, conflict)
	}
	if counts.Inserted != 0 || counts.Skipped != 5 {
		t.Fatalf("identical bulk counts = %+v, want 0/5", counts)
	}

	// Аннотация в запись published-версии → триггер.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	_, err = application.AnnotationBulkInsert(ctx, tx, []application.AnnotationRow{{
		RecordID:       recordID(t, pool, v1, "k0"),
		AnnotationKey:  "a-imm",
		AnnotationType: "label",
		Value:          json.RawMessage(`{"label":"x"}`),
		Annotator:      "it",
	}})
	tx.Rollback(ctx)
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Errorf("annotation insert error = %v, want 'published version is immutable'", err)
	}

	// Эмбеддинг в запись published-версии → триггер.
	vec := make([]float64, domain.EmbeddingDimension)
	vec[0] = 1
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	_, err = application.EmbeddingBulkInsert(ctx, tx, []application.EmbeddingRow{{
		RecordID:   recordID(t, pool, v1, "k0"),
		Model:      "m1",
		VectorText: application.FormatVector(vec),
	}})
	tx.Rollback(ctx)
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Errorf("embedding insert error = %v, want 'published version is immutable'", err)
	}

	// Прямой SQL: UPDATE/DELETE записи и откат статуса версии — под триггером.
	if _, err := pool.Exec(ctx, `UPDATE records SET split = 'val' WHERE version_id = $1 AND external_key = 'k0'`, v1); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Errorf("record update error = %v, want trigger error", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM records WHERE version_id = $1 AND external_key = 'k0'`, v1); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Errorf("record delete error = %v, want trigger error", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE dataset_versions SET status = 'draft' WHERE id = $1`, v1); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Errorf("version status revert error = %v, want trigger error", err)
	}

	// Состояние цело: 5 записей, версия published с тем же checksum.
	if got := countRows(t, pool, `SELECT count(*) FROM records WHERE version_id = $1`, v1); got != 5 {
		t.Fatalf("rows = %d, want 5", got)
	}
	var status, checksum string
	if err := pool.QueryRow(ctx, `SELECT status, COALESCE(version_checksum, '') FROM dataset_versions WHERE id = $1`, v1).Scan(&status, &checksum); err != nil {
		t.Fatalf("version state: %v", err)
	}
	if status != "published" || checksum != st.VersionChecksum {
		t.Fatalf("final state = %s/%s, want published/%s", status, checksum, st.VersionChecksum)
	}
}

// ---------------------------------------------------------------------------
// 4. group→split между версиями: first-writer-wins; валидация и publish
//    отклоняют смену split для уже занятой группы.
// ---------------------------------------------------------------------------

func TestGroupSplitFirstWriterWins(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := context.Background()
	ds := newDataset(t, "it-groupsplit")
	v1 := newVersion(t, ds, "v1", 1)
	v2 := newVersion(t, ds, "v2", 2)

	// v1: группа G1 → train (first writer).
	if _, _, err := bulkUpsert(t, pool, ds, v1, []domain.RecordInput{
		makeRecord(t, "v1", "k1", "G1", "train", "one"),
		makeRecord(t, "v1", "k2", "G1", "train", "two"),
	}); err != nil {
		t.Fatalf("v1 bulk: %v", err)
	}

	// Валидация с известными группами отклоняет G1 → val (422).
	known, err := application.LoadKnownGroups(ctx, pool, ds)
	if err != nil {
		t.Fatalf("load known groups: %v", err)
	}
	if known["G1"] != "train" {
		t.Fatalf("known groups G1 = %q, want train", known["G1"])
	}
	bad := makeRecord(t, "v2", "k3", "G1", "val", "three")
	err = domain.ValidateRecord(bad, known)
	if err == nil {
		t.Fatal("ValidateRecord accepted G1→val, want 422")
	}
	if appErr, ok := err.(*domain.AppError); !ok || appErr.Code != domain.CodeValidation {
		t.Errorf("error = %v (%T), want AppError 422", err, err)
	}

	// Обход прикладной валидации: прямая SQL-вставка G1→val в v2. Publish
	// обязан отклонить (group/split invariant), groups-маппинг остаётся
	// first-writer-wins (train).
	if _, err := pool.Exec(ctx,
		`INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash)
		 VALUES ($1, 'k3', 'G1', 'val', $2::jsonb, $3)`,
		v2, string(bad.Payload), bad.ContentHash); err != nil {
		t.Fatalf("raw insert: %v", err)
	}
	_, err = application.PublishVersion(ctx, pool, v2)
	if err == nil {
		t.Fatal("publish accepted G1→val record, want invariant violation")
	}
	if appErr, ok := err.(*domain.AppError); !ok || appErr.Code != domain.CodeValidation {
		t.Errorf("publish error = %v (%T), want AppError 422", err, err)
	} else if !strings.Contains(appErr.Message, "group/split invariant") {
		t.Errorf("publish message = %q, want group/split invariant", appErr.Message)
	}

	// groups: G1 по-прежнему train (first-writer-wins); v2 осталась draft.
	var gsplit string
	if err := pool.QueryRow(ctx, `SELECT split FROM groups WHERE dataset_id = $1 AND group_key = 'G1'`, ds).Scan(&gsplit); err != nil {
		t.Fatalf("groups lookup: %v", err)
	}
	if gsplit != "train" {
		t.Errorf("groups G1 split = %q, want train", gsplit)
	}
	var v2status string
	if err := pool.QueryRow(ctx, `SELECT status FROM dataset_versions WHERE id = $1`, v2).Scan(&v2status); err != nil {
		t.Fatalf("version lookup: %v", err)
	}
	if v2status != "draft" {
		t.Errorf("v2 status = %q, want draft", v2status)
	}

	// Исправляем запись (G1 → train) — publish проходит.
	if _, err := pool.Exec(ctx, `UPDATE records SET split = 'train' WHERE version_id = $1 AND external_key = 'k3'`, v2); err != nil {
		t.Fatalf("fix record: %v", err)
	}
	st, err := application.PublishVersion(ctx, pool, v2)
	if err != nil {
		t.Fatalf("publish after fix: %v", err)
	}
	if st.Status != "published" || st.RecordCount != 1 || len(st.VersionChecksum) != 64 {
		t.Fatalf("published state = %+v", st)
	}
}

// ---------------------------------------------------------------------------
// 5. Keyset-пагинация: все записи без дублей и пропусков; tie-break по id
//    (created_at одинаковый — одна транзакция вставки).
// ---------------------------------------------------------------------------

func TestKeysetPaginationComplete(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := context.Background()
	ds := newDataset(t, "it-pagination")
	v1 := newVersion(t, ds, "v1", 1)

	const total = 250
	recs := make([]domain.RecordInput, 0, total)
	for i := 0; i < total; i++ {
		recs = append(recs, makeRecord(t, "v1", fmt.Sprintf("k%03d", i), fmt.Sprintf("G%02d", i%7), "train", fmt.Sprintf("incident %d", i)))
	}
	if _, _, err := bulkUpsert(t, pool, ds, v1, recs); err != nil {
		t.Fatalf("bulk: %v", err)
	}
	// Одна транзакция вставки → created_at у всех записей одинаковый:
	// пагинация проверяется чистым tie-break по id (created_at DESC, id DESC).

	ts := apiServer(t, pool)
	base := ts.URL + "/versions/" + uuidString(v1) + "/records"

	walk := func(query string) ([]int64, []string) {
		t.Helper()
		var ids []int64
		var keys []string
		seen := map[int64]bool{}
		cursor := ""
		pages := 0
		for {
			u := base + "?" + query
			if cursor != "" {
				u += "&cursor=" + cursor
			}
			resp, body := doGet(t, u)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			var page struct {
				Items []struct {
					ID          int64  `json:"id"`
					ExternalKey string `json:"external_key"`
				} `json:"items"`
				NextCursor *string `json:"next_cursor"`
			}
			if err := json.Unmarshal(body, &page); err != nil {
				t.Fatalf("decode: %v (%s)", err, body)
			}
			pages++
			for _, it := range page.Items {
				if seen[it.ID] {
					t.Fatalf("duplicate id %d across pages", it.ID)
				}
				seen[it.ID] = true
				ids = append(ids, it.ID)
				keys = append(keys, it.ExternalKey)
			}
			if page.NextCursor == nil {
				break
			}
			cursor = *page.NextCursor
			if pages > total+5 {
				t.Fatalf("pagination did not converge (query %q)", query)
			}
		}
		return ids, keys
	}

	for _, limit := range []string{"limit=100", "limit=37", "limit=1000"} {
		ids, keys := walk(limit)
		if len(ids) != total {
			t.Fatalf("%s: collected %d, want %d", limit, len(ids), total)
		}
		// Без пропусков: набор ключей == набор вставленных.
		got := map[string]bool{}
		for _, k := range keys {
			got[k] = true
		}
		for i := 0; i < total; i++ {
			if !got[fmt.Sprintf("k%03d", i)] {
				t.Fatalf("%s: missing key k%03d", limit, i)
			}
		}
		// Порядок: created_at одинаков → id строго убывает (tie-break).
		for i := 1; i < len(ids); i++ {
			if ids[i-1] <= ids[i] {
				t.Fatalf("%s: order broken at %d: %d <= %d", limit, i, ids[i-1], ids[i])
			}
		}
	}

	// Фильтр split: 50 записей → val, остальные train; пагинация под фильтром
	// полна (tie-break внутри фильтрованной выборки).
	if _, err := pool.Exec(ctx, `UPDATE records SET split = 'val' WHERE version_id = $1 AND external_key < 'k050'`, v1); err != nil {
		t.Fatalf("split update: %v", err)
	}
	ids, _ := walk("limit=7&split=val")
	if len(ids) != 50 {
		t.Fatalf("split=val: collected %d, want 50", len(ids))
	}
	ids, _ = walk("limit=7&split=train")
	if len(ids) != 200 {
		t.Fatalf("split=train: collected %d, want 200", len(ids))
	}

	// Битый курсор → 400.
	resp, body := doGet(t, base+"?cursor=zzz")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("broken cursor: status %d (%s), want 400", resp.StatusCode, body)
	}
}

// ---------------------------------------------------------------------------
// 6. Экспорт: NDJSON, порядок по id (возрастание), содержимое = канон
//    (пересчёт хэша из экспортированных полей совпадает со stored).
// ---------------------------------------------------------------------------

func TestExportOrderAndCanonicalContent(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "it-export")
	v1 := newVersion(t, ds, "v1", 1)

	recs := []domain.RecordInput{
		makeRecord(t, "v1", "k3", "G1", "train", "text three"),
		makeRecord(t, "v1", "k1", "G1", "train", "text one"),
		makeRecord(t, "v1", "k2", "G2", "val", "text two"),
		makeRecord(t, "v1", "k5", "G3", "test", "text five"),
		makeRecord(t, "v1", "k4", "G2", "val", "text four"),
	}
	if _, _, err := bulkUpsert(t, pool, ds, v1, recs); err != nil {
		t.Fatalf("bulk: %v", err)
	}
	byKey := map[string]domain.RecordInput{}
	for _, r := range recs {
		byKey[r.ExternalKey] = r
	}

	ts := apiServer(t, pool)
	url := ts.URL + "/versions/" + uuidString(v1) + "/export"

	resp, body := doGet(t, url+"?format=jsonl")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "x-ndjson") {
		t.Errorf("Content-Type = %q, want application/x-ndjson", ct)
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != len(recs) {
		t.Fatalf("lines = %d, want %d", len(lines), len(recs))
	}
	type exported struct {
		ID          int64           `json:"id"`
		ExternalKey string          `json:"external_key"`
		GroupKey    string          `json:"group_key"`
		Split       string          `json:"split"`
		Payload     json.RawMessage `json:"payload"`
		ContentHash string          `json:"content_hash"`
	}
	var prevID int64
	wantOrder := []string{"k3", "k1", "k2", "k5", "k4"} // порядок вставки == ORDER BY id
	for i, ln := range lines {
		var it exported
		if err := json.Unmarshal([]byte(ln), &it); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		if it.ID <= prevID {
			t.Fatalf("line %d: id %d not ascending (prev %d)", i, it.ID, prevID)
		}
		prevID = it.ID
		if it.ExternalKey != wantOrder[i] {
			t.Errorf("line %d: key %q, want %q", i, it.ExternalKey, wantOrder[i])
		}
		// Содержимое = канон: хэш, пересчитанный из экспортированных полей,
		// совпадает со stored (побайтово с tests/helpers.py).
		want, err := domain.ContentHash(it.GroupKey, it.Split, it.Payload)
		if err != nil {
			t.Fatalf("line %d: recompute hash: %v", i, err)
		}
		if want != it.ContentHash {
			t.Errorf("line %d: hash %s != recomputed %s", i, it.ContentHash, want)
		}
		// Payload семантически равен вставленному (jsonb меняет порядок ключей).
		var gotMap, wantMap map[string]any
		if err := json.Unmarshal(it.Payload, &gotMap); err != nil {
			t.Fatalf("line %d payload: %v", i, err)
		}
		if err := json.Unmarshal(byKey[it.ExternalKey].Payload, &wantMap); err != nil {
			t.Fatalf("line %d seed payload: %v", i, err)
		}
		if !reflect.DeepEqual(gotMap, wantMap) {
			t.Errorf("line %d: payload %s != inserted %s", i, it.Payload, byKey[it.ExternalKey].Payload)
		}
	}

	// Фильтр split.
	resp, body = doGet(t, url+"?format=jsonl&split=val")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("split export: status %d", resp.StatusCode)
	}
	lines = strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 2 {
		t.Fatalf("split=val: lines = %d, want 2", len(lines))
	}
	for i, ln := range lines {
		var it exported
		if err := json.Unmarshal([]byte(ln), &it); err != nil {
			t.Fatalf("split=val line %d: %v", i, err)
		}
		if it.Split != "val" {
			t.Errorf("split=val line %d: split %q", i, it.Split)
		}
	}

	// Неподдерживаемый формат → 400.
	resp, _ = doGet(t, url+"?format=csv")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("format=csv: status %d, want 400", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// 7. Векторный поиск: фильтры version/split/model, сортировка score desc.
// ---------------------------------------------------------------------------

func TestSearchSimilarFiltersAndOrder(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := context.Background()
	ds := newDataset(t, "it-search")
	v1 := newVersion(t, ds, "v1", 1)
	v2 := newVersion(t, ds, "v2", 2)

	if _, _, err := bulkUpsert(t, pool, ds, v1, []domain.RecordInput{
		makeRecord(t, "v1", "s-train", "G1", "train", "train record"),
		makeRecord(t, "v1", "s-val", "G2", "val", "val record"),
		makeRecord(t, "v1", "s-mix", "G3", "train", "mix record"),
	}); err != nil {
		t.Fatalf("v1 bulk: %v", err)
	}
	if _, _, err := bulkUpsert(t, pool, ds, v2, []domain.RecordInput{
		makeRecord(t, "v2", "s-v2", "G4", "train", "v2 record"),
	}); err != nil {
		t.Fatalf("v2 bulk: %v", err)
	}

	basis := func(i int) []float64 {
		v := make([]float64, domain.EmbeddingDimension)
		v[i] = 1
		return v
	}
	mix := basis(0)
	mix[1] = 1

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	_, err = application.EmbeddingBulkInsert(ctx, tx, []application.EmbeddingRow{
		{RecordID: recordID(t, pool, v1, "s-train"), Model: "m1", VectorText: application.FormatVector(basis(0))},
		{RecordID: recordID(t, pool, v1, "s-train"), Model: "m2", VectorText: application.FormatVector(basis(0))},
		{RecordID: recordID(t, pool, v1, "s-val"), Model: "m1", VectorText: application.FormatVector(basis(1))},
		{RecordID: recordID(t, pool, v1, "s-mix"), Model: "m1", VectorText: application.FormatVector(mix)},
		{RecordID: recordID(t, pool, v2, "s-v2"), Model: "m1", VectorText: application.FormatVector(basis(0))},
	})
	if err != nil {
		tx.Rollback(ctx)
		t.Fatalf("embeddings: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	ts := apiServer(t, pool)
	type item struct {
		ExternalKey string  `json:"external_key"`
		RecordID    int64   `json:"record_id"`
		Split       string  `json:"split"`
		Score       float64 `json:"score"`
	}
	search := func(body map[string]any) []item {
		t.Helper()
		resp, b := doPost(t, ts.URL+"/search/similar", body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("search: status %d: %s", resp.StatusCode, b)
		}
		var out struct {
			Items []item `json:"items"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("search decode: %v", err)
		}
		return out.Items
	}

	q := basis(0)
	// Без фильтров (кроме обязательных version+model): 3 записи v1, score
	// убывает; s-train ≈ 1.0, s-mix ≈ 0.707, s-val ≈ 0.
	items := search(map[string]any{"version_id": uuidString(v1), "embedding_model": "m1", "query_vector": q, "top_k": 10})
	if len(items) != 3 {
		t.Fatalf("unfiltered: items = %d, want 3", len(items))
	}
	if items[0].ExternalKey != "s-train" || items[0].Score < 0.99 {
		t.Errorf("top item = %+v, want s-train with score ~1", items[0])
	}
	if items[1].ExternalKey != "s-mix" || items[1].Score < 0.6 || items[1].Score > 0.85 {
		t.Errorf("second item = %+v, want s-mix with score ~0.707", items[1])
	}
	if items[2].ExternalKey != "s-val" || items[2].Score > 0.1 {
		t.Errorf("third item = %+v, want s-val with score ~0", items[2])
	}
	for i := 1; i < len(items); i++ {
		if items[i-1].Score < items[i].Score {
			t.Errorf("scores not descending at %d", i)
		}
	}

	// Фильтр version: только записи v2.
	items = search(map[string]any{"version_id": uuidString(v2), "embedding_model": "m1", "query_vector": q, "top_k": 10})
	if len(items) != 1 || items[0].ExternalKey != "s-v2" {
		t.Errorf("version filter: %+v, want only s-v2", items)
	}

	// Фильтр split: только val.
	items = search(map[string]any{"version_id": uuidString(v1), "embedding_model": "m1", "query_vector": q, "split": "val", "top_k": 10})
	if len(items) != 1 || items[0].ExternalKey != "s-val" {
		t.Errorf("split filter: %+v, want only s-val", items)
	}

	// Фильтр модели эмбеддингов: только m2.
	items = search(map[string]any{"version_id": uuidString(v1), "embedding_model": "m2", "query_vector": q, "top_k": 10})
	if len(items) != 1 || items[0].ExternalKey != "s-train" {
		t.Errorf("model filter: %+v, want only s-train (m2)", items)
	}

	// top_k ограничивает выдачу.
	items = search(map[string]any{"version_id": uuidString(v1), "embedding_model": "m1", "query_vector": q, "top_k": 2})
	if len(items) != 2 {
		t.Errorf("top_k=2: items = %d, want 2", len(items))
	}
}

// ---------------------------------------------------------------------------
// 8. Повторный импорт датасета без дублей: counts не меняются.
// ---------------------------------------------------------------------------

func TestReimportDatasetNoDuplicates(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := context.Background()
	dir := t.TempDir()

	dsJSON := `{"datasets":[{"dataset_key":"it-reimport","name":"IT Reimport","description":"integration","task_type":"text"}],` +
		`"versions":[` +
		`{"version_key":"v1","dataset_key":"it-reimport","version_number":1,"desired_final_status":"published","author":"it"},` +
		`{"version_key":"v2","dataset_key":"it-reimport","version_number":2,"desired_final_status":"","author":"it"}` +
		`]}`
	if err := os.WriteFile(filepath.Join(dir, "datasets.json"), []byte(dsJSON), 0o600); err != nil {
		t.Fatalf("write datasets.json: %v", err)
	}

	splits := []string{"train", "val", "test"}
	var recBuf, annBuf, embBuf strings.Builder
	for i := 0; i < 20; i++ {
		vk := "v1"
		if i >= 15 {
			vk = "v2"
		}
		ek := fmt.Sprintf("k%03d", i)
		r := makeRecord(t, vk, ek, fmt.Sprintf("g%02d", i), splits[i%3], fmt.Sprintf("record %d", i))
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal record: %v", err)
		}
		recBuf.Write(line)
		recBuf.WriteByte('\n')
		if i < 5 {
			a, err := json.Marshal(map[string]any{
				"version_key": vk, "external_key": ek,
				"annotation_key": fmt.Sprintf("a%d", i), "annotation_type": "label",
				"value": map[string]any{"label": "pos"}, "annotator": "it",
				"confidence": json.Number("0.9"),
			})
			if err != nil {
				t.Fatalf("marshal annotation: %v", err)
			}
			annBuf.Write(a)
			annBuf.WriteByte('\n')

			vec := make([]float64, domain.EmbeddingDimension)
			vec[i] = 1
			e, err := json.Marshal(map[string]any{
				"version_key": vk, "external_key": ek,
				"embedding_model": "m1", "vector": vec,
			})
			if err != nil {
				t.Fatalf("marshal embedding: %v", err)
			}
			embBuf.Write(e)
			embBuf.WriteByte('\n')
		}
	}
	for name, content := range map[string]string{
		"records.jsonl":     recBuf.String(),
		"annotations.jsonl": annBuf.String(),
		"embeddings.jsonl":  embBuf.String(),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	rep1, err := application.ImportDataDir(ctx, pool, dir)
	if err != nil {
		t.Fatalf("import 1: %v", err)
	}
	if len(rep1.Invalid) != 0 {
		t.Fatalf("import 1 invalid rows: %v", rep1.Invalid)
	}
	if rep1.Records.Inserted != 20 || rep1.Records.Skipped != 0 {
		t.Fatalf("import 1 records = %+v, want 20/0", rep1.Records)
	}
	if rep1.Annotations.Inserted != 5 || rep1.Embeddings.Inserted != 5 {
		t.Fatalf("import 1 content = %+v / %+v, want 5 / 5", rep1.Annotations, rep1.Embeddings)
	}
	var v1sum string
	for _, v := range rep1.Versions {
		switch v.VersionKey {
		case "v1":
			if v.Status != "published" || v.RecordCount != 15 || len(v.VersionChecksum) != 64 {
				t.Fatalf("v1 = %+v, want published/15/checksum", v)
			}
			v1sum = v.VersionChecksum
		case "v2":
			if v.Status != "draft" || v.RecordCount != 5 {
				t.Fatalf("v2 = %+v, want draft/5", v)
			}
		}
	}

	// Второй прогон: дублей нет, counts не меняются.
	rep2, err := application.ImportDataDir(ctx, pool, dir)
	if err != nil {
		t.Fatalf("import 2: %v", err)
	}
	if len(rep2.Invalid) != 0 {
		t.Fatalf("import 2 invalid rows: %v", rep2.Invalid)
	}
	if rep2.Records.Inserted != 0 || rep2.Records.Skipped != 20 {
		t.Fatalf("import 2 records = %+v, want 0/20", rep2.Records)
	}
	if rep2.Annotations.Inserted != 0 || rep2.Annotations.Skipped != 5 {
		t.Fatalf("import 2 annotations = %+v, want 0/5", rep2.Annotations)
	}
	if rep2.Embeddings.Inserted != 0 || rep2.Embeddings.Skipped != 5 {
		t.Fatalf("import 2 embeddings = %+v, want 0/5", rep2.Embeddings)
	}
	for name, want := range map[string]int64{
		"records": 20, "annotations": 5, "embeddings": 5,
	} {
		if got := countRows(t, pool, "SELECT count(*) FROM "+name); got != want {
			t.Errorf("table %s: %d rows, want %d", name, got, want)
		}
	}
	for _, v := range rep2.Versions {
		if v.VersionKey == "v1" && (v.Status != "published" || v.VersionChecksum != v1sum) {
			t.Errorf("v1 after reimport = %+v, want published/%s", v, v1sum)
		}
	}
}
