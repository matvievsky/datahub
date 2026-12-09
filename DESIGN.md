# DESIGN.md — архитектура и схема данных DataHub

Документ проектирования: ER-диаграмма, ограничения, назначение индексов,
транзакционная модель, стратегия bulk-вставки, HNSW/ef_search, политика
каскадов и принятые решения. Источник схемы — `internal/migrations/0001_init.up.sql`
(PostgreSQL 18 + pgvector). Планы выполнения — [EXPLAIN.md](EXPLAIN.md),
замеры производительности — [BENCH.md](BENCH.md), качество данных — [DATA_QUALITY.md](DATA_QUALITY.md).

## 1. ER-диаграмма

```mermaid
erDiagram
    datasets ||--o{ dataset_versions : "versioned"
    datasets ||--o{ groups : "owns group-to-split"
    dataset_versions ||--o{ records : "contains"
    records ||--o{ annotations : "labeled by"
    records ||--o{ embeddings : "vectorized by"

    datasets {
        uuid id PK
        text dataset_key UK
        text name
        text description
        text task_type
        timestamptz created_at
        timestamptz updated_at
    }
    dataset_versions {
        uuid id PK
        uuid dataset_id FK
        text version_key "UK with dataset_id"
        int version_number
        text status "draft published archived"
        text author
        timestamptz published_at
        bigint record_count
        char64 version_checksum
        timestamptz created_at
        timestamptz updated_at
    }
    groups {
        bigint id PK
        uuid dataset_id FK
        text group_key "UK with dataset_id"
        text split "train val test"
    }
    records {
        bigint id PK
        uuid version_id FK
        text external_key "UK with version_id"
        text group_key
        text split "train val test"
        jsonb payload "object with non-empty text"
        char64 content_hash "sha256 hex"
        timestamptz created_at
    }
    annotations {
        uuid id PK
        bigint record_id FK
        text annotation_type
        text annotation_key UK
        jsonb value
        text annotator
        numeric confidence "0 to 1"
        timestamptz created_at
    }
    embeddings {
        bigint id PK
        bigint record_id FK
        text embedding_model "UK with record_id"
        vector_384 embedding
        timestamptz created_at
    }
```

Связи и их FK-поведение (все — `ON DELETE CASCADE`, см. раздел 7):

- `datasets → dataset_versions` (`dataset_id`), `datasets → groups` (`dataset_id`);
- `dataset_versions → records` (`version_id`);
- `records → annotations` (`record_id`), `records → embeddings` (`record_id`).

Идентичность записей внутри версии — `(version_id, external_key)`; аннотация
уникальна по глобальному `annotation_key`; эмбеддинг уникален по паре
`(record_id, embedding_model)`.

## 2. Ограничения (constraints)

### CHECK

| Ограничение | Таблица | Правило |
|---|---|---|
| `ck_records_split` | records | `split IN ('train','val','test')` |
| `ck_records_payload_text` | records | payload — JSON-объект (`jsonb_typeof='object'`), поле `text` — строка, непустая после TRIM |
| `ck_groups_split` | groups | `split IN ('train','val','test')` |
| `ck_annotations_confidence` | annotations | `confidence >= 0 AND confidence <= 1` (NULL допускается) |
| `ck_embeddings_dims` | embeddings | `vector_dims(embedding) = 384` (фиксированная размерность) |
| `ck_dataset_versions_status` | dataset_versions | `status IN ('draft','published','archived')` |

Конечность и ненулевость вектора (NaN/Inf/zero → отклонение) проверяются
доменным валидатором `domain.ValidateEmbedding` (HTTP 422) — CHECK-выражением
в PostgreSQL это выразить дороже, чем валидацией на входе.

### UNIQUE

| Ограничение | Назначение |
|---|---|
| `uq_datasets_dataset_key` | идемпотентность создания датасета (дубликат → 409) |
| `uq_dataset_versions_dataset_id_version_key` | одна версия `version_key` на датасет |
| `uq_records_version_id_external_key` | ключ записи уникален внутри версии; **финальный арбитр гонки bulk-вставки** (цель `ON CONFLICT`) |
| `uq_embeddings_record_id_embedding_model` | один вектор на пару (запись, модель); идемпотентная загрузка эмбеддингов |
| `uq_annotations_annotation_key` | идемпотентная загрузка аннотаций (цель `ON CONFLICT (annotation_key) DO NOTHING`) |
| `uq_groups_dataset_id_group_key` | **DB-level инвариант «group_key → один split» между версиями**: race-safe first-writer-wins |

### Триггеры (immutability)

- `datahub_version_is_immutable(uuid)` — STABLE-функция: версия published или
  имеет `published_at`;
- `trg_records_published_guard`, `trg_annotations_published_guard`,
  `trg_embeddings_published_guard` — BEFORE INSERT/UPDATE/DELETE: запись в
  опубликованную версию запрещена (`RAISE 'published version is immutable'`).
  HTTP-слой проверяет статус заранее (409), триггер — последний арбитр на уровне
  БД (даже прямой SQL-запись в published-версию невозможна);
- `trg_dataset_versions_guard` — BEFORE UPDATE: published-версию нельзя
  перевести обратно в draft; проставляет `updated_at`;
- `trg_datasets_set_updated_at` — сопровождает `updated_at` датасета.

## 3. Индексы и назначение каждого

| Индекс | Тип | Назначение |
|---|---|---|
| PK по `id` каждой таблицы | btree | физический идентификатор; tiebreaker курсорной пагинации |
| `uq_records_version_id_external_key` | btree UNIQUE | арбитр bulk-вставки: `ON CONFLICT (version_id, external_key) DO NOTHING` + post-check хэша; race-safe идемпотентность |
| `ix_records_version_split_cursor (version_id, split, created_at DESC, id DESC)` | btree составной | точная форма keyset-пагинации `GET /versions/{id}/records?split=&cursor=`: индекс отдаёт порядок `(created_at DESC, id DESC)` без Sort; `id DESC` обязателен как tiebreaker при равных `created_at` (батч-вставка одной меткой времени). EXPLAIN.md §2a: индексный путь; без фильтра split составной индекс не пригоден (нет левого префикса) — EXPLAIN.md §2b |
| `ix_records_group_key` | btree | выборка/фильтрация записей по `group_key`: record-driven план фильтрованного ANN для малых подмножеств (BENCH.md §9, вариант [B]: 4 строки группы → точный поиск без HNSW), групповая аналитика |
| `ix_annotations_record_id` | btree | coverage-агрегации: `EXISTS`-проб на запись без fan-out (queries.sql §1, `GET /stats`), поиск аннотаций записи |
| `ix_dataset_versions_dataset_id` | btree | список версий датасета, джойны stats/импорта по `dataset_id` |
| `ix_embeddings_embedding_hnsw` | **HNSW `vector_cosine_ops`** | ANN Top-K cosine (`POST /search/similar`, queries.sql §5): граф обхода в порядке расстояния; поведение `ef_search`/`max_scan_tuples` — раздел 6 и BENCH.md §7/§9 |
| UNIQUE-индексы `uq_*` (прочие) | btree UNIQUE | дедупликация + цели `ON CONFLICT DO NOTHING` (аннотации, эмбеддинги, группы, датасеты, версии) |

HNSW-индекс создаётся один раз миграцией (`CREATE INDEX ... USING hnsw
(embedding vector_cosine_ops)`); opclass cosine выбран под семантику
`1 - (embedding <=> q)` из контракта поиска. Параметры (`ef_search`,
`iterative_scan`, `max_scan_tuples`) — session/cluster GUC, не часть схемы;
замеры — BENCH.md §2, §7.

## 4. Транзакции

### bulk_upsert записей (API `records:bulk` и CLI `replay`) — одна транзакция на пакет

1. **Pre-check** существующих ключей версии (чанками по 5000, `external_key = ANY($2::text[])`)
   и классификация: новый ключ → insert; ключ+хэш совпадают → skipped (noop);
   ключ есть, хэш отличается → conflict.
2. Любой конфликт на этом шаге → `ConflictResult` (HTTP 409), вставка не
   выполняется вовсе.
3. `ensureGroups`: строки `(dataset_id, group_key, split)` — `ON CONFLICT DO NOTHING`.
4. Вставка записей multi-row чанками по 2000 — `ON CONFLICT (version_id, external_key) DO NOTHING`.
5. **Post-check**: каждый ключ пакета снова читается и сверяется по хэшу.
   Конфликт, обнаруженный здесь (параллельная вставка того же ключа с другим
   хэшем), → 409.
6. HTTP-handler коммитит только при отсутствии конфликтов; при любом конфликте
   `defer tx.Rollback` — **частичных вставок нет** (требование ТЗ §6;
   подтверждено интеграционным тестом отката конфликтного пакета).

**Гонка (TOCTOU) и арбитр.** Два параллельных пакета с одним ключом и разными
хэшами проходят pre-check одновременно; уникальный индекс
`uq_records_version_id_external_key` пропускает ровно одного победителя
(второй — `ON CONFLICT DO NOTHING`), а post-check проигравшего видит чужой
хэш → 409 + откат. Уникальный индекс — финальный арбитр; приложение не
конкурирует за блокировки.

### publish версии — атомарно, одна транзакция

- загрузка состояния: `published` → идемпотентный повтор (текущее состояние,
  без ошибки); `archived` → 409;
- в той же транзакции: проверка инвариантов (каждая запись согласована с
  каноническим отображением `groups`; ссылки аннотаций/эмбеддингов разрешены),
  расчёт `record_count` и `version_checksum` (sha256-hex по строкам
  `external_key|content_hash\n`, отсортированным по `external_key`);
- условный `UPDATE ... SET status='published', published_at=now() WHERE id=$1
  AND status='draft'` — **rowcount — арбитр гонки**: параллельный второй
  publish получает rowcount=0 и трактуется как идемпотентный повтор (concurrency-тест:
  два гонящихся publish → ровно одна публикация, оба ответа 200/published).

### Импорт JSONL (CLI)

Потоковая обработка по чанкам-транзакциям: records — 5000, annotations — 1000,
embeddings — 200 на транзакцию; каждый чанк атомарен (конфликтный чанк
откатывается целиком). Пакет `replay` применяется как единая package-транзакция
(конфликт → полный откат пакета, сообщение `409 ... package rolled back`).

## 5. Стратегия bulk-вставки

- **Потоковый ввод**: `bufio.Scanner` по JSONL (`scanMaxLine = 8 MiB`), весь
  файл в память не грузится; строка → доменная валидация (§5 ТЗ) → буфер чанка.
- **Multi-row INSERT** с позиционными параметрами, чанки: записи — 2000
  (вставка) / 5000 (проверка хэшей), аннотации — 1000, эмбеддинги — 200
  (вектор передаётся текстовым литералом `[v1,...]` с кастом `::vector`;
  payload — текстом с кастом `$n::text::jsonb`).
- **`ON CONFLICT DO NOTHING` + post-check** вместо `INSERT ... RETURNING`-сверки:
  вставка идемпотентна и race-safe (раздел 4), а хэш-сверка после вставки
  ловит конфликты, возникшие уже после pre-check.
- **Результат** (BENCH.md §5): bulk 10k записей — p50 441 ms / p95 507 ms
  (ориентир ТЗ ~5 с).

## 6. HNSW и ef_search

Индекс: `ix_embeddings_embedding_hnsw USING hnsw (embedding vector_cosine_ops)`.
Дефолты pgvector (BENCH.md §2): `ef_search=40`, `iterative_scan=strict_order`,
`max_scan_tuples=20000`.

### ef_search sweep (BENCH.md §7, Top-10 по 100k, 50 запросов)

| ef_search | p50 | p95 | recall@10 |
|---|---|---|---|
| 10 | 0.93 ms | 1.23 ms | 0.3800 |
| 40 (дефолт) | 3.39 ms | 4.61 ms | 0.5240 |
| 100 | 6.47 ms | 8.62 ms | 0.6220 |
| 400 | 11.77 ms | 18.10 ms | 0.8420 |

Рост ef_search монотонно повышает и латентность (~13× от ef=10 до ef=400),
и recall (0.38 → 0.84) — классический trade-off ANN. Рекомендация: ef_search
подбирать под SLA recall (ef≥100 даёт recall ≥0.62 при p95 <9 ms); recall@10
= 0.524 при дефолтном ef=40 — следствие плотности корпуса (кластер почти
равных расстояний), а не ошибки индекса (BENCH.md §8).

### Фильтрованный ANN: postfilter-семантика (BENCH.md §9)

Форма запроса `ORDER BY embedding <=> q LIMIT K` с фильтрами version/split/
model: планировщик сохраняет HNSW-план и применяет скалярные фильтры **после**
извлечения кандидатов (postfilter), поскольку индекс отдаёт порядок
бесплатно, а Seq Scan + сортировка 100k строк дороже. При
`iterative_scan=strict_order` обход графа продолжается, пока не набрано K
совпадений или не исчерпан бюджет `hnsw.max_scan_tuples=20000`.

Следствия (замерено):

- умеренная селективность (~10%, version+split) → полные K/10 результатов;
- сверхселективный фильтр (`id % 99991 = 3` → 2 совпадения на 100k) → **1/10**:
  бюджет сканирования исчерпывается раньше, чем набрано K;
- `ef_search=10` + `iterative_scan=off` → **0/10**: HNSW вернул лишь ~ef
  кандидатов, фильтр отверг всех;
- малое подмножество (группа = 4 строки по `group_key`) → планировщик
  переключается на record-driven план (`ix_records_group_key` → Sort):
  ответ точен, но ограничен размером подмножества.

Для сверхселективных фильтров нужен индекс на колонке фильтра или фильтрация
подмножества с последующим точным поиском по нему. Когда Seq Scan возникает:
индекс выключен/непригоден (exact-бейзлайн — `Parallel Seq Scan` + Sort,
p50 16.86 ms), либо форма запроса не даёт HNSW преимущества порядка.

## 7. Политика каскадов и удаления

Все FK схемы объявлены `ON DELETE CASCADE` (Migration 0001, честно как есть):

```
datasets ─CASCADE→ dataset_versions ─CASCADE→ records ─CASCADE→ annotations
   │                                                      └─CASCADE→ embeddings
   └─CASCADE→ groups
```

Удаление датасета КАСКАДНО уносит версии, записи, аннотации, эмбеддинги и
groups. Иммутабельность опубликованных версий защищена не FK, а row-level
триггерами `trg_*_published_guard` — и здесь важно честное разграничение
(проверено вживую на одноразовой БД):

1. **Прямой DML по строкам опубликованной версии блокируется.** `DELETE FROM
   records WHERE version_id = <published>` (а также INSERT/UPDATE по
   annotations/embeddings) падает с `published version is immutable` —
   триггер `datahub_guard_published_version()` находит версию в статусе
   `published` и отклоняет операцию. Это основной барьер: API-хендлеры
   дублируют проверку до записи.
2. **Каскадное удаление родительской ветки триггером НЕ блокируется.**
   `DELETE FROM dataset_versions` / `DELETE FROM datasets` для опубликованной
   версии проходит: во время FK-каскада строка `dataset_versions` удаляется
   первой, и когда триггер на records проверяет
   `datahub_version_is_immutable(version_id)`, версия уже отсутствует в
   таблице → проверка возвращает false → каскад уносит всё дерево.

Итог: published-версия immutably от **прикладного** DML (API и прямой SQL по
детям), но не от **административного** каскада по родителю. Это осознанная
граница: API удаления сущностей не предоставляет вовсе (среди 14 маршрутов
DELETE-маршрутов нет), каскад достижим только прямым SQL администратора БД —
такая операция равносильна осознанному wipe датасета. Альтернатива
(`BEFORE DELETE` на `dataset_versions` с проверкой статуса) отклонена как
избыточная: она не добавляет protection от действий с прямым доступом к БД
(админ может `DROP TABLE`), а ценой становится невозможность легитимного
удаления draft-датасета без обходных трюков. Прикладная согласованность
гарантируется иначе: аннотации/эмбеддинги ссылаются только на существующие
записи (FK + проверка при publish), осиротевших ссылок не возникает.

## 8. Принятые решения

### Zero-вектор → 422 (отклонение, не нормализация)

Cosine similarity для нулевого вектора математически не определена (норма 0 —
деление на нулевую норму; pgvector вернул бы вырожденное расстояние).
Альтернативы отклонены: (а) подставлять нулевой вектор — молча портило бы
результаты поиска; (б) нормализовать — меняла бы семантику данных («embedding
какой есть»). Решение: `domain.ValidateEmbedding` отклоняет zero/NaN/Inf и
размерность ≠384 с HTTP 422 (контракт README: «Нулевой вектор для
cosine-поиска отклоняется»). Проверено открытыми тестами и юнит-тестами.

### Prefilter vs postfilter

Prefilter (сначала сужать множество, потом ANN) планировщиком не выбирается:
форма `ORDER BY embedding <=> q LIMIT K` даёт HNSW отдачу порядка бесплатно,
и пост-фильтр для планировщика дешевле Seq Scan + сортировки (BENCH.md §9).
Цена — possibility <K результатов при сверхселективных фильтрах (бюджет
`max_scan_tuples`). Осознанный компромисс: для known-селективных фильтров
(группа) применяется record-driven план с точным поиском по подмножеству;
для фильтрованного ANN documented-semantics — «фильтры применяются до
формирования результата» (контракт), а не «до обхода графа».

### Redis — не используется

Решение owner (2026-12-08): в задании Redis опционален; при масштабе ≤100k
строк выигрыша от кэша нет, а слой инвалидации — линая сложность. Статистика
(`GET /datasets/{id}/stats`) — чистые SQL-агрегаты (LATERAL + EXISTS, без
fan-out аннотаций; план — EXPLAIN.md §1). Compose без Redis-сервиса.

### Test-профиль — отдельная БД

Открытые тесты организатора создают временные датасеты, которые не удаляются
автоматически, поэтому им нужен изолированный стек: профиль `test` compose
поднимает БД `datahub_test` + API на `127.0.0.1:8001` (`make up-test`).
Каноническая dev-БД `datahub` (:8000) тестами не трогается; запуск открытых
тестов — только через `make test-api` / `make test-all` (голый pytest
дефолтlt-ится на :8000 — pitfall, задокументирован в README).

### Канонический content_hash — побайтовая совместимость с Python

`content_hash` = sha256-hex от канонического JSON `{group_key, split, payload}`:
UTF-8, `ensure_ascii=False` (non-ASCII не экранируются), сортировка ключей
лексикографически, разделители `,` и `:` без пробелов, `allow_nan=False`
(NaN/Inf запрещены). Эквивалент Python:
`json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode("utf-8")`.
Go-реализация (`internal/domain/canonical.go`) воспроизводит float repr
round-trip и целые через произвольную точность (`json.Number`); parity с
`tests/helpers.py` проверен юнит-тестами. Любой отступ/порядок/`ensure_ascii`
дал бы ложные конфликты в bulk_replay — поэтому формат зафиксирован побайтово.
Версионный checksum: sha256-hex по строкам `external_key|content_hash\n`,
отсортированным по `external_key`.

### Group → split: first-writer-wins на уровне БД

Инвариант «group_key принадлежит ровно одному split во всех версиях»
невыразим декларативным FK/CHECK (межверсионный). Решение: таблица `groups`
с `UNIQUE(dataset_id, group_key)` — первая вставленная пара (group, split)
становится канонической (`ON CONFLICT DO NOTHING`), subsequent-записи с тем же
group_key и другим split отклоняются валидатором (HTTP 422, `ValidateRecord`
по `LoadKnownGroups`) и проверкой инварианта при publish (422). Race-safe:
арбитр — уникальный индекс, а не application-level проверка.

### Курсорная пагинация — keyset `(created_at DESC, id DESC)`

Батч-вставка присваивает записям одну метку времени, поэтому `created_at`
alone не гарантирует стабильный порядок; `id` обязателен как tiebreaker.
Курсор — base64-тапл `(created_at, id)`, исключает дубли и пропуски между
страницами (интеграционный тест: полное прохождение所有 записей версии).
Составной индекс `ix_records_version_split_cursor` покрывает точную форму
запроса без Sort.

### OpenAPI-спека — генерация из кода (apispec)

Контракт не пишется руками: `openapi/openapi.yaml` генерится из HTTP-хендлеров
анализатором apispec (`make spec`, дрейф — `make spec-check`), курация — через
`openapi/apispec.yaml`. Сервис аддитивно отдаёт `GET /openapi.yaml` и `GET /docs`
(Scalar) — маршруты вне контрактной таблицы ТЗ. Коды, вычисляемые в рантайме в
`mapError` (404/409/422/500), представлены как `default` с конвертом `errorBody`
— статически анализатором они неразрешимы.
