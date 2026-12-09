# DEMO.md — демонстрационный чеклист (ТЕСТОВОЕ ЗАДАНИЕ.md §15)

Все шаги §15 исполнены **вживую** на одноразовой БД `datahub_demo`
(создана через trust-сокет `docker compose exec db psql`, отделена от dev-БД
`datahub` и test-БД `datahub_test`). HTTP-шаги выполнялись против временного
инстанса сервиса на порту **8002** с DSN на `datahub_demo`:

```bash
DATABASE_URL="postgres://datahub@localhost:5432/datahub_demo?sslmode=disable" PORT=8002 ./bin/datahub serve &
```

Dev-сервис (:8000) и test-сервис (:8001) в демо не участвовали и не трогались.
В конце сессии: `DROP DATABASE datahub_demo`, временный инстанс остановлен
(см. раздел «Уборка»).

---

## Шаг 1. Запуск чистой базы через миграции и загрузка исходного датасета

```bash
# чистая БД (trust-сокет, без literal-пароля в команде)
docker compose exec -T db psql -U datahub -d postgres -c "DROP DATABASE IF EXISTS datahub_demo;" 
docker compose exec -T db psql -U datahub -d postgres -c "CREATE DATABASE datahub_demo;"

# миграции (golang-migrate, embedded)
DATABASE_URL="postgres://datahub@localhost:5432/datahub_demo?sslmode=disable" ./bin/datahub migrate

# импорт исходного датасета (seed 42, 50k записей)
DATABASE_URL="postgres://datahub@localhost:5432/datahub_demo?sslmode=disable" ./bin/datahub import --data data
```

**Фактический результат:**

```text
DROP DATABASE
NOTICE:  database "datahub_demo" does not exist, skipping
CREATE DATABASE
time=... level=INFO msg="migrations applied"

dataset: mlops_incidents
records:     inserted=50000 skipped=0 conflicts=0
annotations: inserted=35360 skipped=0
embeddings:  inserted=10000 skipped=0
version v1: published records=40000 checksum=84ec480a6d9fac4256ad4f0039963b1084f12e17c22dafb6b05b8bd6448636fd
version v2: draft records=10000

real  0m36.069s
```

v1 опубликована (40000 записей, canonical checksum `84ec480a…` — детерминирован,
совпадает с dev-БД), v2 — draft (10000).

## Шаг 2. Повторный импорт без дубликатов

```bash
DATABASE_URL="postgres://datahub@localhost:5432/datahub_demo?sslmode=disable" ./bin/datahub import --data data
```

**Фактический результат:**

```text
dataset: mlops_incidents
records:     inserted=0 skipped=50000 conflicts=0
annotations: inserted=0 skipped=35360
embeddings:  inserted=0 skipped=10000
version v1: published records=40000 checksum=84ec480a6d9fac4256ad4f0039963b1084f12e17c22dafb6b05b8bd6448636fd
version v2: draft records=10000
```

Все 50000/35360/10000 сущностей распознаны как идентичные (noop по
`content_hash`/уникальным ключам) — ни одной вставки, ни одного конфликта.
Импорт идемпотентен.

## Шаг 3. Конфликтный bulk-запрос и подтверждение полного rollback

Через временный инстанс (:8002) в draft-версию v2 отправлен bulk из двух
записей: (а) существующий ключ `EV-0000000` с **изменённым** payload и
корректным canonical-хэшем нового содержимого (⇒ настоящий конфликт, не
валидация), (б) полностью новая запись `EV-DEMO-ROLLBACK-001` с новым
group_key `INC-DEMO-ROLLBACK`.

```bash
curl -s -X POST http://127.0.0.1:8002/versions/<v2-id>/records:bulk \
  -H 'Content-Type: application/json' \
  -d '{"records":[{"external_key":"EV-0000000", ...изменённый payload...},
                  {"external_key":"EV-DEMO-ROLLBACK-001", ...новый...}]}'
```

**Фактический результат:**

```text
HTTP 409
{"error":{"code":409,"message":"bulk upsert conflict",
 "details":["record EV-0000000: external_key already exists with different content"]}}
```

**Проверка полного rollback** (trust-сокет, SQL):

```sql
SELECT count(*) FROM records r JOIN dataset_versions dv ON dv.id=r.version_id
 WHERE dv.version_key='v2';                          -- 10000 (без изменений)
SELECT count(*) FROM records WHERE external_key='EV-DEMO-ROLLBACK-001';  -- 0
SELECT count(*) FROM groups WHERE group_key='INC-DEMO-ROLLBACK';        -- 0
```

Новая запись и её группа **не выжили**: конфликтный bulk отклонён целиком,
транзакция откачена полностью (pre-check new/noop/conflict + вставка в одной
tx; уникальный индекс — финальный арбитр гонки).

## Шаг 4. Запрет изменения опубликованной версии

Три уровня защиты проверены на published-версии v1:

**4a. Bulk-записи в published v1 → 409:**

```text
POST /versions/<v1-id>/records:bulk
HTTP 409
{"error":{"code":409,"message":"version is not editable in status \"published\"; published versions are immutable"}}
```

**4b. Аннотация записи published v1 → 409:**

```text
POST /records/<v1-record-id>/annotations
HTTP 409
{"error":{"code":409,"message":"record belongs to a version in status \"published\"; published versions are immutable"}}
```

**4c. Прямой SQL-INSERT в published v1 (минует API) → ошибка БД:**

```sql
INSERT INTO records (version_id, external_key, ...) VALUES ('<v1-id>', 'EV-SQL-GUARD', ...);
-- ERROR:  published version is immutable
-- CONTEXT:  PL/pgSQL function datahub_guard_published_version() line 40 at RAISE
```

Row-level триггер `trg_records_published_guard` отклоняет запись даже в obход
API. Прямой `DELETE` записи published-версии likewise блокируется
(`published version is immutable`). Grace-поведение статусов: published →
archived допустимо, обратно — нет (`trg_dataset_versions_guard`).

## Шаг 5. Проверка единого split для group_key между версиями

Канонический mapping зафиксирован при первом импорте (first-writer-wins):
`INC-0000000 → train` (таблица `groups`, UNIQUE(dataset_id, group_key)).

**5a. Запись в v2 с тем же group_key, но другим split → 422:**

```text
POST /versions/<v2-id>/records:bulk  {external_key: "EV-DEMO-SPLIT-001", group_key: "INC-0000000", split: "val"}
HTTP 422
{"error":{"code":422,"message":"record EV-DEMO-SPLIT-001: group \"INC-0000000\" already has split \"train\", got \"val\" (group_key must map to exactly one split)"}}
```

**5b. Контроль — тот же group со каноническим split=train → 200:**

```text
POST /versions/<v2-id>/records:bulk  {external_key: "EV-DEMO-SPLIT-002", group_key: "INC-0000000", split: "train"}
HTTP 200 {"conflicts":[],"inserted":1,"skipped":0}
```

Гарантия §5 ТЗ: группа (инцидент) не «размазывается» между train/val/test на
разных версиях — утечка таргета между сплитами исключена на уровне записи.

## Шаг 6. Результаты SQL-агрегаций, пагинации и потокового экспорта

**6a. SQL-агрегации** — весь `queries.sql` (5 запросов) прогнан на
`datahub_demo` без ошибок. Запрос 1 (разбивка по версиям/сплитам):

```text
 version_key | split | records | annotated_records | annotated_pct
-------------+-------+---------+-------------------+---------------
 v1          | test  |    4028 |              2812 |         69.81
 v1          | train |   31964 |             22399 |         70.08
 v1          | val   |    4008 |              2789 |         69.59
 v2          | test  |     976 |               684 |         70.08
 v2          | train |    8105 |              5671 |         69.97
 v2          | val   |     920 |               645 |         70.11
(6 rows)
```

Differ v1↔v2 (запрос 3): `new_in_v2=1, gone_from_v1=30000,
changed_content=10000, unchanged=0` — ровно 10000 переопубликованных записей
v2 и 1 контрольная запись шага 5b, 30000 записей живут только в v1.
Статистика по annotations (запрос 2): 36 строк split×annotation_type.

**6b. Keyset-пагинация** (cursor, без OFFSET):

```text
GET /versions/<v1-id>/records?split=train&limit=3
items: [('EV-0039999','train'), ('EV-0039998','train'), ('EV-0039997','train')]
next_cursor: MjAyNi0xMi0wOVQxOTowMjoxMS4yODU4NjQrMDM6...

GET /versions/<v1-id>/records?split=train&limit=3&cursor=<next_cursor>
items: [('EV-0039996','train'), ('EV-0039991','train'), ('EV-0039990','train')]
next_cursor present: True
```

Страницы не пересекаются; пропуски в external_key — это записи других
сплитов, отфильтрованные до ранжирования (split — part of the ranking
contract, см. README «Контракт API»).

**6c. Потоковый экспорт** (NDJSON, server-side stream):

```text
GET /versions/<v1-id>/export?format=jsonl&split=train
Content-Type: application/x-ndjson
31964 строк (= точное число train-записей v1 из агрегации 6a)
fields: content_hash, external_key, group_key, id, payload, split
```

**6d. Статистика датасета** (SQL-агрегаты, без Redis):

```text
GET /datasets/<id>/stats
v1 {'train': 31964, 'val': 4008, 'test': 4028} annotated=28000 coverage=0.7
v2 {'train': 8105,  'val': 920,  'test': 976}  annotated=7000  coverage=0.6999
```

## Шаг 7. Векторный поиск с фильтрами и объяснение плана запроса

**Поиск через API** (запрос `query_inference_latency` из
`data/search_queries.jsonl`, фильтрация version+split+embedding_model,
top_k=5):

```text
POST /search/similar  {version_id: <v1-id>, split: "train", embedding_model: "synthetic-topic-v1", top_k: 5}
HTTP 200, expected_topic=inference_latency
  EV-0032634 score=0.978878 split=train
  EV-0006849 score=0.978479 split=train
  EV-0002964 score=0.978438 split=train
  EV-0033559 score=0.978394 split=train
  EV-0035509 score=0.978388 split=train
```

Топ-5 — записи темы inference_latency (очевидный ожидаемый топик запроса),
все из фильтра `split=train`.

**EXPLAIN (ANALYZE, BUFFERS) того же shape запроса** на `datahub_demo`:

```text
 Limit  (cost=551.37..580.21 rows=5 width=40) (actual time=71.596..72.881 rows=5.00 loops=1)
   Buffers: shared hit=1201
   ->  Nested Loop  (cost=551.37..37380.89 rows=6385 width=40) (actual time=71.595..72.876 rows=5.00 loops=1)
         ->  Index Scan using ix_embeddings_embedding_hnsw on embeddings e
               Order By: (embedding <=> '[0.0691979,...]'::vector)
               Filter: (embedding_model = 'synthetic-topic-v1'::text)
               Index Searches: 1
               Buffers: shared hit=1168
         ->  Index Scan using pk_records on records r
               Index Cond: (id = e.record_id)
               Filter: ((version_id = '<v1-id>') AND (split = 'train'))
               Rows Removed by Filter: 1
 Planning Time: 40.930 ms
 Execution Time: 73.052 ms
```

Чтение плана: HNSW-индекс `ix_embeddings_embedding_hnsw` отработал как
index scan с упорядочиванием по расстоянию (`Order By: embedding <=> query`,
`Index Searches: 1`); фильтры `embedding_model` (внутри индекса-скана) и
version/split (postfilter через Nested Loop по `pk_records`) применены после
ранжирования — postfilter-семантика, гарантированная контрактом. Хиты все в
shared buffers (disk-free), 73 мс на 10k векторов. Сводка по ef_search и
recall (0.38→0.84 при ef 10→400) — в BENCH.md; выбор планировщиком HNSW+
postfilter против seq scan разобран в EXPLAIN.md §9.

## Шаг 8. Запуск открытых pytest-проверок

Открытая сюита организатора (`tests/`, kit-файлы не редактировались) прогнана
через `make test-all` — полный прогон data+api против test-профиля (:8001,
отдельная БД `datahub_test`, `datahub_demo` не задействовалась):

```text
$ make test-all
DATAHUB_BASE_URL=http://127.0.0.1:8001 .venv/bin/pytest -q
.....                                                                    [100%]
5 passed in 0.17s
```

Собственные тесты (юнит, интеграционные против `datahub_it`, concurrency,
детерминизм split/sample) — `go test ./...` и `make test-int`; сводка в
README и PLAN.md (фаза 6).

## Уборка

```bash
# временный инстанс :8002 остановлен (kill по PID слушателя порта)
# одноразовая БД удалена:
docker compose exec -T db psql -U datahub -d postgres -c "DROP DATABASE datahub_demo;"
# остаток БД: datahub (dev, цела: 50000 records, v1 published checksum 84ec480a…),
#            datahub_test, datahub_it
```

Dev-БД и test-БД в демо не тронуты; после уборки health dev (:8000) и test
(:8001) — `{"db":true,"status":"ok"}`, `SELECT count(*) FROM records` в dev =
50000.
