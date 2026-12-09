-- ============================================================================
-- queries.sql — аналитические запросы DataHub (ТП §8).
--
-- Окружение: PostgreSQL 18 + pgvector, dev-БД `datahub`:
--   50000 записей / 35360 аннотаций / 10000 эмбеддингов (размерность 384);
--   v1 — published (40000 записей), v2 — draft (10000 записей);
--   таблица groups: 10000 групп со split (first-writer-wins при импорте).
--
-- Все запросы read-only (только SELECT; никаких INSERT/UPDATE/DELETE/TRUNCATE).
-- Запуск:
--   docker compose exec -T db psql -U datahub -d datahub < queries.sql
--   (или psql -f queries.sql к БД datahub)
--
-- Результаты каждого запроса на dev-БД приведены в комментариях под текстом
-- запроса (проверено 2026-12-09). Планы выполнения трёх запросов
-- (курсорная пагинация, векторный поиск, агрегация) с EXPLAIN (ANALYZE, BUFFERS)
-- и краткими пояснениями — в EXPLAIN.md.
-- ============================================================================


-- ----------------------------------------------------------------------------
-- Запрос 1. Число записей по версиям и split; доля записей, имеющих хотя бы
-- одну аннотацию (coverage разметки).
--
-- Почему LATERAL + EXISTS, а не LEFT JOIN annotations: у одной записи может
-- быть несколько аннотаций (annotator_a + annotator_b — 360 таких записей),
-- и LEFT JOIN продублировал бы строки записей, раздув count(*) (на dev-БД
-- это дало бы 50360 строк вместо 50000). EXISTS делает один проб индексного
-- скана ix_annotations_record_id на запись и не даёт fan-out.
--
-- Результат (dev-БД):
--   version|split|records|annotated_records|annotated_pct
--   v1     |test |    4028 |              2812 |         69.81
--   v1     |train|   31964 |             22399 |         70.08
--   v1     |val  |    4008 |              2789 |         69.59
--   v2     |test |     976 |               684 |         70.08
--   v2     |train|    8104 |              5671 |         69.98
--   v2     |val  |     920 |               645 |         70.11
--   (всего размечено 35000 из 50000 записей = 70.0%, см. DATA_QUALITY.md)
-- ----------------------------------------------------------------------------
SELECT v.version_key,
       r.split,
       count(*)                                              AS records,
       count(*) FILTER (WHERE h.has_annotation)              AS annotated_records,
       round(100.0 * count(*) FILTER (WHERE h.has_annotation) / count(*), 2)
           AS annotated_pct
FROM dataset_versions v
JOIN records r ON r.version_id = v.id
JOIN LATERAL (
    SELECT EXISTS (SELECT 1 FROM annotations a WHERE a.record_id = r.id)
        AS has_annotation
) h ON TRUE
GROUP BY v.version_key, r.split
ORDER BY v.version_key, r.split;


-- ----------------------------------------------------------------------------
-- Запрос 2. Распределение классов по версии и split.
--
-- Каноническая метка записи — label от annotator_a (тип label, первый по
-- annotation_key; та же логика, что в GET /versions/{id}/sample). Записи без
-- такой метки в распределение не входят (INNER JOIN отсёк 15000 записей без
-- аннотации annotator_a; доля аннотированных — запрос 1).
--
-- Результат (dev-БД), version|split|label|records:
--   v1|train: inference_latency 6938, data_quality 5580, gpu_memory 4004,
--             service_error 2637, training_instability 2181, data_drift 1059
--   v1|val:   inference_latency 806, data_quality 736, gpu_memory 499,
--             service_error 348, training_instability 271, data_drift 129
--   v1|test:  inference_latency 886, data_quality 657, gpu_memory 440,
--             service_error 345, training_instability 321, data_drift 163
--   v2|train: inference_latency 1772, data_quality 1400, gpu_memory 983,
--             service_error 736, training_instability 528, data_drift 252
--   v2|val:   data_quality 189, inference_latency 178, gpu_memory 119,
--             service_error 85, training_instability 51, data_drift 23
--   v2|test:  inference_latency 193, data_quality 171, gpu_memory 109,
--             training_instability 98, service_error 75, data_drift 38
-- ----------------------------------------------------------------------------
SELECT v.version_key,
       r.split,
       a.value->>'label' AS label,
       count(*)          AS records
FROM records r
JOIN dataset_versions v ON v.id = r.version_id
JOIN annotations a
  ON a.record_id = r.id
 AND a.annotator = 'annotator_a'
 AND a.annotation_type = 'label'
GROUP BY v.version_key, r.split, a.value->>'label'
ORDER BY v.version_key, r.split, count(*) DESC, a.value->>'label';


-- ----------------------------------------------------------------------------
-- Запрос 2b. Записи с конфликтующими метками: у записи более одного различного
-- значения label среди ВСЕХ аннотаторов (annotator_a + annotator_b).
-- Конфликт — это расхождение аннотаторов, а не дубликат одной метки.
--
-- Результат (dev-БД):
--   всего:     206 конфликтующих записей
--   по версиям: v1 — 166, v2 — 40
--   (у каждой записи максимум одна метка annotator_a, поэтому каноническая
--    метка всегда определена однозначно; см. DATA_QUALITY.md)
-- ----------------------------------------------------------------------------
SELECT v.version_key,
       count(*) AS conflicting_records
FROM records r
JOIN dataset_versions v ON v.id = r.version_id
WHERE (SELECT count(DISTINCT a.value->>'label')
       FROM annotations a
       WHERE a.record_id = r.id
         AND a.annotation_type = 'label') > 1
GROUP BY v.version_key
ORDER BY v.version_key;


-- ----------------------------------------------------------------------------
-- Запрос 3. Сравнение версий v1 и v2 по external_key: новые / исчезнувшие /
-- изменившиеся записи. Изменение определяется по каноническому content_hash
-- (SHA-256 канонического JSON {group_key, split, payload}, ТЗ §5): одинаковый
-- external_key при разных content_hash — это изменённое содержимое.
--
-- Результат (dev-БД):
--   new_in_v2|gone_from_v1|changed_content|unchanged
--            0|        30000|           10000|         0
--   Интерпретация: v2 (draft, 10000 записей) повторяет 10000 external_key из
--   v1, но содержимое payload изменено у всех общих ключей (content_hash
--   различается); 30000 записей v1 в v2 отсутствуют; полностью новых ключей
--   в v2 нет.
-- ----------------------------------------------------------------------------
WITH v1 AS (
    SELECT external_key, content_hash
    FROM records
    WHERE version_id = (SELECT id FROM dataset_versions WHERE version_key = 'v1')
),
v2 AS (
    SELECT external_key, content_hash
    FROM records
    WHERE version_id = (SELECT id FROM dataset_versions WHERE version_key = 'v2')
)
SELECT
    (SELECT count(*) FROM v2
      WHERE external_key NOT IN (SELECT external_key FROM v1))       AS new_in_v2,
    (SELECT count(*) FROM v1
      WHERE external_key NOT IN (SELECT external_key FROM v2))       AS gone_from_v1,
    (SELECT count(*) FROM v1 JOIN v2 USING (external_key)
      WHERE v1.content_hash <> v2.content_hash)                      AS changed_content,
    (SELECT count(*) FROM v1 JOIN v2 USING (external_key)
      WHERE v1.content_hash =  v2.content_hash)                      AS unchanged;


-- ----------------------------------------------------------------------------
-- Запрос 4. Курсорная (keyset) пагинация: стабильный порядок
-- created_at DESC, id DESC; страница = LIMIT N, курсор = (created_at, id)
-- последней строки предыдущей страницы.
--
-- Почему глубокий OFFSET плохо подходит для больших таблиц (ТЗ §8):
-- OFFSET N заставляет БД прочитать и отбросить N строк на КАЖДЫЙ запрос
-- страницы — стоимость растёт линейно с номером страницы (на dev-БД
-- OFFSET 39000 LIMIT 100 — seq scan + сортировка ~40k строк, ~84 мс,
-- см. EXPLAIN.md). Keyset-пагинация ищет позицию курсора напрямую: при
-- фиксированном split используется индекс ix_records_version_split_cursor
-- (version_id, split, created_at DESC, id DESC) — ~3 мс независимо от глубины.
-- Кроме того, OFFSET-пагинация «плывёт» при конкурентных вставках/удалениях
-- (строки смещаются между страницами — дубликаты и пропуски), keyset — нет.
--
-- Результат (dev-БД), страница 1 (top-5):
--   id   | external_key |  group_key  | split |          created_at
--   90101| EV-0039999   | INC-0009999 | train | 2026-12-09 08:14:15.693568+00
--   90100| EV-0039998   | INC-0009999 | train | 2026-12-09 08:14:15.693568+00
--   90099| EV-0039997   | INC-0009999 | train | 2026-12-09 08:14:15.693568+00
--   90098| EV-0039996   | INC-0009999 | train | 2026-12-09 08:14:15.693568+00
--   90097| EV-0039995   | INC-0009998 | test  | 2026-12-09 08:14:15.693568+00
--   (все created_at совпадают: запись шла одним пакетом импорта, поэтому
--    порядок внутри «одного времени» задаёт tie-breaker id DESC)
--
-- Страница 2 по курсору = последняя строка страницы 1
-- (created_at '2026-12-09 08:14:15.693568+00', id 90002) — первая строка
-- 90001 | EV-0039899 | INC-0009974 | train (проверено).
--
-- В приложении курсор передаётся bind-параметрами $1 (created_at), $2 (id);
-- ниже — буквальные значения из прогона на dev-БД как пример.
-- ----------------------------------------------------------------------------

-- Страница 1 (без курсора):
SELECT id, external_key, group_key, split, created_at
FROM records
WHERE version_id = (SELECT id FROM dataset_versions WHERE version_key = 'v1')
ORDER BY created_at DESC, id DESC
LIMIT 100;

-- Страница N (по курсору — последней строке предыдущей страницы):
SELECT id, external_key, group_key, split, created_at
FROM records
WHERE version_id = (SELECT id FROM dataset_versions WHERE version_key = 'v1')
  AND (created_at, id) < ('2026-12-09 08:14:15.693568+00'::timestamptz, 90002::bigint)
ORDER BY created_at DESC, id DESC
LIMIT 100;


-- ----------------------------------------------------------------------------
-- Запрос 5. Top-K поиск по косинусной близости (pgvector, оператор <=> —
-- косинусное РАССТОЯНИЕ; similarity = 1 - distance). Фильтры: версия (v1)
-- и split (train). Вектор запроса — первый эмбеддинг по id (детерминированно;
-- в проде вектор приходит из запроса к API).
--
-- Точный поиск с фильтрами (запрос 5a): план — Seq Scan records (фильтр
-- split='train': 40068 строк по всем версиям) → Hash Join с dataset_versions
-- (v1) → 31964 записи → Nested Loop: 31964 индексных пробэ embeddings по
-- uq_embeddings_record_id_embedding_model (у 6394 из них есть эмбеддинг) →
-- top-N heapsort → LIMIT 10. Execution Time 26.7 мс (тёплый кэш; на холодном
-- прогоне ~169 мс), Buffers: shared hit=74191. HNSW-индекс не используется:
-- при selektivном фильтре (v1+train ≈ 64% таблицы) ANN-поиск с пост-фильтром
-- не гарантирует ровно K ответов, а планировщик считает точный поиск
-- предсказуемее (подробнее — EXPLAIN.md; настройка ef_search и recall@K —
-- фаза 5, ТЗ §13).
--
-- Результат (dev-БД), top-10, id|external_key|split|similarity:
--   50106|EV-0000004|train|1                       (сам вектор запроса)
--   87016|EV-0036914|train|0.9629016805559902
--   76791|EV-0026689|train|0.9617324758092312
--   50826|EV-0000724|train|0.9611029957738927
--   63076|EV-0012974|train|0.9610383200954895
--   53706|EV-0003604|train|0.9608547377841101
--   69776|EV-0019674|train|0.9606080961046228
--   85796|EV-0035694|train|0.9605450320406272
--   53076|EV-0002974|train|0.9604005503773858
--   74181|EV-0024079|train|0.9602211690080863
--
-- ANN-поиск без фильтров (запрос 5b): форма со скалярным подзапросом в
-- ORDER BY активирует HNSW-индекс ix_embeddings_embedding_hnsw (Index Scan,
-- Order By: embedding <=> (InitPlan).col1) — Execution Time 0.43 мс (тёплый
-- кэш; на холодном прогоне ~5.9 мс), Buffers: shared hit=991 — против точного
-- поиска с фильтрами 26.7 мс / 74191 буферов.
-- Сравнение сортировки (по id): ANN top-10 без фильтров = 50106, 87016,
-- 76791, 98796, 50826, 63076, 53706, 69776, 85796, 53076 — тот же порядок по
-- similarity, что у точного поиска (5a), плюс запись 98796 (EV-0008694, v2,
-- train, similarity 0.9614934634717305), вставленная на 4-е место: её
-- отсекает фильтр v1+train, а из top-10 выпадает EV-0024079 (0.96022).
-- Т.е. фильтры обрезают ANN-порядок, не изменяя его.
--
-- Деталь pgvector: форма CTE+JOIN (JOIN q ON TRUE, как в 5a) HNSW не
-- активирует — выражение расстояния зависит от join-колонки и не выталкивается
-- в индекс; план вырождается в Seq Scan + top-N heapsort (~4.8 мс). Для
-- активации индекса расстояние в ORDER BY должно быть вычислимо до скана:
-- скалярный подзапрос или bind-параметр (API POST /search/similar передаёт
-- вектор как $1::vector — семантика константы та же).
-- ----------------------------------------------------------------------------

-- 5a. Точный поиск Top-K с фильтрами по версии и split:
WITH q AS (
    SELECT embedding FROM embeddings ORDER BY id LIMIT 1
)
SELECT r.id,
       r.external_key,
       r.split,
       1 - (e.embedding <=> q.embedding) AS similarity
FROM embeddings e
JOIN records r ON r.id = e.record_id
JOIN dataset_versions v ON v.id = r.version_id AND v.version_key = 'v1'
JOIN q ON TRUE
WHERE r.split = 'train'
ORDER BY e.embedding <=> q.embedding
LIMIT 10;

-- 5b. ANN Top-K без фильтров (сравнение порядка; план — HNSW):
SELECT e.record_id,
       1 - (e.embedding <=> (SELECT embedding FROM embeddings ORDER BY id LIMIT 1)) AS similarity
FROM embeddings e
ORDER BY e.embedding <=> (SELECT embedding FROM embeddings ORDER BY id LIMIT 1)
LIMIT 10;