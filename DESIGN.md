# DESIGN.md — архитектура и схема данных DataHub

Документ проектирования: ER-диаграмма, ограничения, назначение индексов,
транзакционная модель, стратегия bulk-вставки, HNSW/ef_search, политика
каскадов и принятые решения. Источник схемы — SQL-миграции в `internal/migrations/`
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
        text status "active archived"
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
| `ck_datasets_status` | datasets | `status IN ('active','archived')`, по умолчанию `active` |
| `ck_dataset_versions_status` | dataset_versions | `status IN ('draft','published','archived')` |

Статус датасета описывает набор целиком. Каждая версия проходит свой цикл
публикации. При обновлении до миграции 0005 существующие датасеты получают
статус `active`. Повторный импорт сохраняет статус существующего датасета.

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

- `datahub_version_is_immutable(uuid)` берёт на строку версии `FOR SHARE`
  и проверяет статус и `published_at`. Начиная с миграции 0002 функция
  объявлена `VOLATILE`, поскольку она блокирует строку.
- `trg_records_published_guard`, `trg_annotations_published_guard`,
  `trg_embeddings_published_guard` — BEFORE INSERT/UPDATE/DELETE: запись в
  опубликованную версию запрещена (`RAISE 'published version is immutable'`).
  Прикладной сервис проверяет статус заранее (409), триггер — последний арбитр на уровне
  БД (даже прямой SQL-запись в published-версию невозможна);
- Триггеры на строке `dataset_versions` запрещают очищать дату публикации,
  возвращать опубликованную версию в черновик и удалять её (раздел 7).
- `trg_datasets_set_updated_at` — сопровождает `updated_at` датасета.

## 3. Индексы и назначение каждого

| Индекс | Тип | Назначение |
|---|---|---|
| PK по `id` каждой таблицы | btree | физический идентификатор; tiebreaker курсорной пагинации |
| `uq_records_version_id_external_key` | btree UNIQUE | уникальность ключа внутри версии и поиск существующих записей перед вставкой |
| `ix_records_version_split_cursor (version_id, split, created_at DESC, id DESC)` | btree составной | При заданных версии и split индекс отдаёт строки в порядке курсора. Для страниц по всем split PostgreSQL дополнительно сортирует записи по `created_at DESC, id DESC`. Второй ключ однозначно упорядочивает строки одного пакета с общей меткой времени. Фактический план приведён в [EXPLAIN.md](EXPLAIN.md). |
| `ix_records_group_key` | btree | выборка/фильтрация записей по `group_key`: record-driven план фильтрованного ANN для малых подмножеств (BENCH.md, вариант [B]: 4 строки группы → точный поиск без HNSW), групповая аналитика |
| `ix_annotations_record_id` | btree | coverage-агрегации: `EXISTS`-проб на запись без fan-out (queries.sql, `GET /stats`), поиск аннотаций записи |
| `ix_dataset_versions_dataset_id` | btree | список версий датасета, джойны stats/импорта по `dataset_id` |
| `ix_embeddings_embedding_hnsw` | **HNSW `vector_cosine_ops`** | ANN Top-K cosine (`POST /search/similar`, queries.sql): граф обхода в порядке расстояния; поведение `ef_search`/`max_scan_tuples` — раздел 6 и BENCH.md |
| UNIQUE-индексы `uq_*` (прочие) | btree UNIQUE | дедупликация + цели `ON CONFLICT DO NOTHING` (аннотации, эмбеддинги, группы, датасеты, версии) |

HNSW-индекс создаётся один раз миграцией (`CREATE INDEX ... USING hnsw
(embedding vector_cosine_ops)`); opclass cosine выбран под семантику
`1 - (embedding <=> q)` из контракта поиска. Параметры (`ef_search`,
`iterative_scan`, `max_scan_tuples`) — session/cluster GUC, не часть схемы;
замеры — BENCH.md.

## 4. Транзакции

### bulk_upsert записей (API `records:bulk`) — одна транзакция на пакет

1. Транзакция берёт на версию `FOR NO KEY UPDATE` и читает существующие
   ключи по условию `external_key = ANY($2::text[])`. Новые записи идут
   на вставку, существующие с совпадающим хэшем считаются повторами.
   Расхождение хэшей означает конфликт. При повторе нового ключа внутри
   пакета сравнивается хэш его первого вхождения.
2. Любой конфликт на этом шаге → `BulkConflictError` с ключами и хэшами (HTTP 409), вставка не
   выполняется вовсе.
3. `ensureGroups` вставляет новые группы в порядке ключей через
   `ON CONFLICT DO NOTHING`. Следующий запрос в той же транзакции сравнивает
   запрошенные split с сохранёнными, включая результаты параллельной загрузки.
   Расхождение откатывает пакет с HTTP 422.
4. Сервис вставляет новые записи пакетами по 2000. Все писатели держат
   блокировку версии, поэтому хэши остаются актуальными до коммита.
5. Прикладной сервис фиксирует транзакцию после успешной записи всего пакета.

Пакеты для одной версии последовательно получают блокировку и читают уже
сохранённые ключи. Это сохраняет порядок вставки внутри пакета и исключает
встречный захват уникальных ключей. Разные версии могут загружаться
параллельно. Для них общий порядок вставки групп исключает встречный захват
ключей групп. В `inserted` входит фактическое число добавленных строк.

### publish версии — атомарно, одна транзакция

- Публикация читает строку версии с `FOR UPDATE`. Триггеры при изменении
  записей, аннотаций и эмбеддингов берут на эту строку `FOR SHARE` до
  завершения своей транзакции. Публикация дожидается начатых изменений. Новые
  изменения после освобождения блокировки видят опубликованный статус.
- Для черновика публикация проверяет соответствие записей таблице `groups`,
  ссылки аннотаций и эмбеддингов и пригодность векторов для косинусного поиска.
  Для каждой записи сервис заново вычисляет канонический хэш по `group_key`,
  `split` и содержимому для экспорта. При расхождении с `content_hash` API
  возвращает HTTP 422, версия остаётся черновиком. После успешной проверки
  в той же транзакции сервис сохраняет
  `record_count`, `published_at` и `version_checksum` (SHA-256 по строкам
  `external_key|content_hash\n`, отсортированным по `external_key`).
- Второй запрос публикации получает сохранённое состояние после завершения
  первого. Для архивированной версии API возвращает 409.

### Импорт JSONL (CLI)

Потоковая обработка по чанкам-транзакциям: records — 5000, annotations — 1000,
embeddings — 200 на транзакцию; каждый чанк атомарен (конфликтный чанк
откатывается целиком).

## 5. Стратегия bulk-вставки

- **Потоковый ввод**: `bufio.Scanner` по JSONL (`scanMaxLine = 8 MiB`), весь
  файл в память не грузится; строка → доменная валидация → буфер чанка.
- **Multi-row INSERT** с позиционными параметрами, чанки: записи — 2000
  на вставку, аннотации — 1000, эмбеддинги — 200
  (вектор передаётся текстовым литералом `[v1,...]` с кастом `::vector`;
  payload — текстом с кастом `$n::text::jsonb`).
- Раздел 4 описывает порядок блокировок и проверки уникальных ключей.
  В [BENCH.md](BENCH.md) приведены результаты пакетных вставок на этой реализации.

## 6. HNSW и ef_search

Индекс: `ix_embeddings_embedding_hnsw USING hnsw (embedding vector_cosine_ops)`.
Дефолты pgvector (BENCH.md): `ef_search=40`, `iterative_scan=strict_order`,
`max_scan_tuples=20000`.

### ef_search sweep (BENCH.md, Top-10 по 100k, 50 запросов)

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
равных расстояний), а не ошибки индекса (BENCH.md).

### Фильтрованный ANN: postfilter-семантика (BENCH.md)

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

Черновик можно удалить со всеми его записями, аннотациями и эмбеддингами.
Для датасета, содержащего только черновики, внешние ключи также удаляют
дочерние версии и группы.

После публикации PostgreSQL проверяет строку версии перед каждым удалением,
в том числе при каскадном удалении её датасета. Статус `published` или
сохранённая дата `published_at` приводят к откату всего оператора. Если в
датасете есть и опубликованная версия, и черновик, обе версии сохраняются.
Архивирование опубликованной версии сохраняет дату публикации и защиту.
Публикация и удаление блокируют одну строку версии, поэтому конкурентное
удаление учитывает результат завершившейся публикации.

## 8. Принятые решения

### Векторы для косинусного поиска

Импорт, пакетная загрузка и поиск проверяют все 384 компоненты. При округлении
к `float32` каждая должна дать конечное число. В этой же точности pgvector
суммирует квадраты компонент для косинусного расстояния. Вектор отклоняется,
если сумма обнулилась или переполнилась. Перед публикацией PostgreSQL проверяет
расстояние каждого сохранённого вектора до себя. Если результат равен `NaN`,
API возвращает 422 с ключом записи и именем модели, а версия остаётся черновиком.
Поиск по историческим публикациям исключает такие векторы и проверяет расстояние
до вектора запроса перед выдачей результатов.

### Prefilter vs postfilter

Prefilter (сначала сужать множество, потом ANN) планировщиком не выбирается:
форма `ORDER BY embedding <=> q LIMIT K` даёт HNSW отдачу порядка бесплатно,
и пост-фильтр для планировщика дешевле Seq Scan + сортировки (BENCH.md).
Цена — possibility <K результатов при сверхселективных фильтрах (бюджет
`max_scan_tuples`). Этот компромисс приемлем: для known-селективных фильтров
(группа) применяется record-driven план с точным поиском по подмножеству;
для фильтрованного ANN documented-semantics — «фильтры применяются до
формирования результата» (контракт), а не «до обхода графа».

### Redis — не используется

Redis опционален в задании; при масштабе ≤100k строк выигрыша от кэша нет,
а слой инвалидации — лишняя сложность. Статистика
(`GET /datasets/{id}/stats`) — чистые SQL-агрегаты (LATERAL + EXISTS, без
fan-out аннотаций; план — EXPLAIN.md). Compose без Redis-сервиса.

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
PostgreSQL хранит payload в JSONB. При записи чисел он может превратить `1e16`
в целое число или потерять знак `-0.0`. Если это меняет канонический хэш,
сервис сохраняет канонический JSON записи в `record_payload_sources` в той же транзакции.
Ограничение CHECK сверяет SHA-256 документа с хэшем записи.
Список записей, выборка, поиск и экспорт читают payload через `readable_records`.
Для данных, загруженных до миграции 0003, повторный импорт исходного JSONL
восстанавливает представление чисел по сохранённому хэшу, в том числе для
опубликованных версий. Перед выгрузкой старых строк сервис сверяет хэши.
Если хэш расходится, экспорт возвращает HTTP 409 до отправки первой строки JSONL.
Для восстановления нужен исходный payload.

Контрольная сумма версии вычисляется как SHA-256 по строкам
`external_key|content_hash\n`, отсортированным по `external_key`. Новые записи
хранят шестнадцатеричный хэш в нижнем регистре. При публикации старого черновика
в той же транзакции нормализуются хэши записей и их исходных JSON. Ранее
опубликованные версии сохраняют исходное написание хэшей в экспорте, поэтому
из их выгрузок по-прежнему можно воспроизвести уже выданные контрольные суммы.
SQL-запрос для сравнения версий также приводит хэши к нижнему регистру.

### Group → split: first-writer-wins на уровне БД

В таблице `groups` ограничение `UNIQUE(dataset_id, group_key)` закрепляет
первый split группы. Пакет создаёт недостающие группы через `ON CONFLICT
DO NOTHING` и в той же транзакции сверяет каждый запрошенный split с
сохранённым. При расхождении весь пакет откатывается с HTTP 422.
Перед публикацией сервис повторно сверяет записи версии с таблицей `groups`.

### Выборка по seed

`GET /versions/{id}/sample` работает в одной транзакции `REPEATABLE READ`.
PostgreSQL считает подходящие записи и, для стратификации, размеры групп.
Сервис выбирает позиции в прежнем порядке `rand.Shuffle`. Полные записи
и их JSON загружаются только для выбранных ID.

При небольшой выборке из более чем 65 536 кандидатов последовательность
обменов хранится во временном файле (8 байт на обмен). Сервис читает его
блоками в обратном порядке, чтобы восстановить исходные позиции выбранных
записей. Для стратификации этот предел применяется к каждой группе отдельно.
Содержимое записей во временный файл не попадает.

### Курсорная пагинация — keyset `(created_at DESC, id DESC)`

При пакетной вставке несколько записей получают одну метку времени.
Поле `id` задаёт порядок записей с одинаковым `created_at`. Курсор кодирует
оба значения в base64. Интеграционный тест проходит все страницы версии
и проверяет отсутствие пропусков и дублей.

При фиксированных версии и `split` индекс `ix_records_version_split_cursor`
позволяет читать строки в порядке `created_at DESC, id DESC` без сортировки.
Для страницы по всем `split` PostgreSQL выбирает и сортирует строки версии.
План обеих страниц приведён в [EXPLAIN.md, Q4](EXPLAIN.md#q4-две-страницы-по-курсору).

### OpenAPI-спека — генерация из кода (apispec)

`make spec` строит `openapi/openapi.yaml` из HTTP-обработчиков с помощью apispec
и восстанавливает буквальные суффиксы `:bulk` и `:publish` в путях. Команда
`make spec-check` повторяет генерацию и сравнивает результат с файлом в репозитории.
Тест маршрутов сверяет методы, пути и обязательные параметры с Chi.
Сервис также отдаёт `GET /openapi.yaml` и `GET /docs`
(Scalar) — маршруты вне контрактной таблицы ТЗ. Вызовы `domain.ValidationError`
документируются как 422 с телом `errorBody`. Для ошибок, код которых
`mapError` определяет во время выполнения, используется ответ `default`.
