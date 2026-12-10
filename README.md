# DataHub — хранилище датасетов и подготовка ML-данных

Сервис хранения версионируемых датасетов (записи + аннотации + эмбеддинги) с
пакетной загрузкой, публикацией версий, аналитическими SQL-запросами,
воспроизводимой подготовкой train/val/test и выборок, курсорной пагинацией,
потоковым экспортом и векторным поиском (pgvector HNSW).

**Стек:** Go 1.27 + chi v5 + pgx v5, PostgreSQL 18 + pgvector, golang-migrate
(embedded SQL), Docker Compose. Два бинаря: `datahub-api` (HTTP-сервер) и
`datahub` (cobra CLI: миграции, импорт, split, bench). Python 3.11+ — только для
генератора
датасета и открытых black-box тестов (`tests/`). Redis не используется
(решение owner: при масштабе ≤100k строк выигрыша нет; статистика — чистые
SQL-агрегаты, см. [DESIGN.md](DESIGN.md)).

## Документация проекта

| Документ | Содержание |
|---|---|
| [DESIGN.md](DESIGN.md) | ER-диаграмма, ограничения, индексы, транзакции, bulk-стратегия, HNSW/ef_search, каскады, принятые решения |
| [DATA_QUALITY.md](DATA_QUALITY.md) | Отчёт о качестве данных: sha256 файлов, счётчики, group→split, конфликты меток, покрытость эмбеддингами |
| [BENCH.md](BENCH.md) | Отчёт нагрузочного тестирования: bulk 10k, ANN Top-10 по 100k, recall@10, HNSW ef_search, фильтрованный ANN |
| [EXPLAIN.md](EXPLAIN.md) | Планы `EXPLAIN (ANALYZE, BUFFERS)` для пагинации, векторного поиска и агрегаций |
| [DEMO.md](DEMO.md) | Демо-чеклист, исполненный вживую на одноразовой БД `datahub_demo` |
| [queries.sql](queries.sql) | 5 аналитических запросов с результатами на dev-БД |
| [PLAN.md](PLAN.md) | План реализации (исторический документ) |

## Требования

- **Docker Desktop** (docker compose v2) — PostgreSQL 18 + pgvector в контейнере;
- **Go 1.27+** — локальная сборка бинарей `bin/datahub` и `bin/datahub-api`;
- **Python 3.11+** — генератор датасета (только stdlib) и открытые тесты
  (`pytest`, `requests`); в репо есть готовое окружение `.venv`.

## Быстрый старт

```bash
make up        # собрать и поднять стек: db (PostgreSQL+pgvector) + datahub (:8000); миграции применяются при старте контейнера
make data      # сгенерировать датасет в ./data (50000 записей, 10000 эмбеддингов, seed 42)
make import    # импортировать ./data в БД (идемпотентно; v1 → published, v2 → draft)
```

Проверить: `curl http://127.0.0.1:8000/health`.

Порты (только loopback): PostgreSQL — `127.0.0.1:5432`, API — `127.0.0.1:8000`,
тестовый API (профиль `test`) — `127.0.0.1:8001`.

## Установка и окружение

```bash
# Python-окружение для генератора и открытых тестов
python3 -m venv .venv
.venv/bin/pip install -r requirements-test.txt   # pytest, requests (генератор — только stdlib)

# Go-бинари (кросс-проверка локальной сборки; в compose собирается образ сам)
make build-local        # -> bin/datahub + bin/datahub-api
```

Конфигурация — через окружение (см. [.env.example](.env.example) и
`internal/config/config.go`):

| Переменная | По умолчанию | Назначение |
|---|---|---|
| `DATABASE_URL` | `postgresql://datahub:datahub@127.0.0.1:5432/datahub` | DSN PostgreSQL (pgx) |
| `PORT` | `8000` | порт HTTP API (`datahub-api`) |
| `LOG_LEVEL` | `info` | `debug\|info\|warn\|error` |

Пароль БД нигде в командах не указывается literal-ом: DSN берётся из
`Makefile`-переменных
(`DATABASE_URL`, производные `IT_DATABASE_URL`, `BENCH_DATABASE_URL`) или из env.

## Миграции

Схема применяется golang-migrate из embedded SQL (`internal/migrations/0001_init`):
расширение `vector`, таблицы, identity, индексы, guard-триггеры.

```bash
make up               # миграции применяются при старте контейнера datahub (entrypoint: datahub migrate → datahub-api)
make migrate          # то же вручную: build-local + ./bin/datahub migrate (DSN из DATABASE_URL)
make migrate-version  # напечатать применённую версию миграции
make migrate-down     # откатить последний шаг
```

Миграции рассчитаны на чистую БД; dev-БД одноразовая — `make clean`
(`docker compose down -v`) полностью сбрасывает состояние.

## Генерация данных

```bash
make data   # = python3 generate_datahub_dataset.py --out ./data --records 50000 --embeddings 10000 --seed 42
```

Seed 42 фиксирует генерацию: два запуска дают байтово идентичные файлы.
Состав `data/`: `datasets.json` (датасет `mlops_incidents`, версии v1/v2),
`records.jsonl` (50000), `annotations.jsonl` (35360), `embeddings.jsonl`
(10000 векторов × 384), `bulk_replay.jsonl` (300 записей для демо идемпотентности
и конфликтов → v2), `invalid_examples.jsonl` (9 невалидных примеров — все
отклоняются доменном валидатором), `search_queries.jsonl` (6 запросов),
`manifest.json`. Файлы датасета gitignored — воспроизводятся генератором.

Нагрузочный набор (для [BENCH.md](BENCH.md)):

```bash
python3 generate_datahub_dataset.py --out data/bench --records 100000 --embeddings 100000 --seed 42
```

## Импорт

```bash
make import                          # = ./bin/datahub import --data ./data (DSN из DATABASE_URL)
./bin/datahub import --data ./data   # то же явно
make verify-replay                   # live-прогон bulk_replay.jsonl через REST на тест-стенде :8001
```

Импорт идемпотентен: повторный запуск даёт `inserted=0, skipped=<все>`.
После импорта: v1 — `published` (40000 записей, checksum), v2 — `draft`
(10000 записей). Отчёты о качестве — [DATA_QUALITY.md](DATA_QUALITY.md).
Сценарии из `bulk_replay.jsonl` прогоняются через REST-эндпоинт
`records:bulk` командой `make verify-replay` (hermetic: scratch-датасет на
тест-стенде, канонические данные не трогаются).

## Запуск

```bash
make up          # весь стек в docker compose (db + datahub :8000; миграции при старте контейнера)
make serve       # API на хосте, foreground (DSN из DATABASE_URL)
make run         # migrate + serve
make logs        # логи сервиса
make down        # остановить (том БД сохраняется); make clean — том удалить
```

Тестовый профиль (отдельная БД `datahub_test`, API на `127.0.0.1:8001`):

```bash
make up-test     # docker compose --profile test up --build -d
```

Dev-БД `datahub` — каноническая (50000/35360/10000, v1 published) и не
используется тестами; открытые pytest запускаются только против `:8001`.

## Тесты

| Команда | Что запускает | Требования |
|---|---|---|
| `make test` | Go unit-тесты (канонический хэш, валидация, largest-remainder, курсоры) | — |
| `make test-int` | Go integration + concurrency-тесты на одноразовой БД `datahub_it` (создаётся/пересоздаётся целью) | `make up` |
| `make test-api` | Открытые black-box API-тесты организатора против test-профиля `:8001` | `make up-test` |
| `make test-all` | Полная открытая сюита (data + api) против `:8001` | `make up-test` |

```bash
make test        # go test ./... (unit; integration skip-аются без env)
make test-int    # интеграция + гонки: DATAHUB_IT_* DSN на datahub_it
make test-all    # DATAHUB_BASE_URL=http://127.0.0.1:8001 .venv/bin/pytest -q  (5 passed)
```

Важно: голый `pytest -q` без `DATAHUB_BASE_URL` падает дефолтом на `:8000`
(dev-сервис и каноническая БД) и создаёт тестовые датасеты в dev-БД —
открытые тесты всегда запускайте через `make test-api` / `make test-all`
(или с `DATAHUB_BASE_URL=http://127.0.0.1:8001`). Каталог `tests/` — комплект
организатора, не редактируется.

Собственные тесты (unit + integration + concurrency, 20 функций) покрывают
идемпотентность bulk, откат конфликтного пакета, иммутабельность published,
group→split между версиями, пагинацию без дублей/пропусков, экспорт, поиск
и гонки publish/bulk. Планы запросов — [EXPLAIN.md](EXPLAIN.md).

## Регенерация данных и сброс

```bash
# Полный сброс состояния (том БД удаляется):
make clean            # docker compose down -v + rm -rf bin
make up data import   # пересоздать стек, перегенерировать (seed 42), импортировать заново

# Только данные (БД цела): повторный импорт идемпотентен (skipped=all);
# для «чистой» загрузки — TRUNCATE через trust-сокет:
docker compose exec -T db psql -U datahub -d datahub -c "TRUNCATE records, annotations, embeddings, groups, dataset_versions, datasets CASCADE"
make import
```

## Структура репозитория

```text
cmd/datahub/            операторский CLI: migrate, migrate-version, import, split, bench
cmd/datahub-api/        HTTP API server binary (основной процесс контейнера)
internal/config/        загрузка env-конфигурации
internal/domain/        канонический хэш, валидация, доменные ошибки
internal/application/   bulk_upsert, publish, импорт JSONL, sampling, split
internal/adapter/http/  chi-роутер: 14 маршрутов (контракт ниже)
internal/adapter/postgres/ пул pgx, запуск миграций
internal/migrations/    embedded SQL (golang-migrate): 0001_init
internal/integration/   integration + concurrency тесты (datahub_it)
tests/                  открытые black-box тесты организатора (pytest)
scripts/                smoke/verify SQL; verify_replay.py (live-прогон bulk_replay через REST)
data/                   датасет (gitignored; генератор + seed 42)
docker-compose.yml      db + api (:8000, миграции в entrypoint); профиль test: datahub_test (:8001)
Makefile                все команды запуска/тестов/бенчей
queries.sql, EXPLAIN.md, BENCH.md, DATA_QUALITY.md, DESIGN.md, DEMO.md
```

## CLI-справка

```bash
./bin/datahub-api                # HTTP API server (PORT, DATABASE_URL)
./bin/datahub migrate [--down]   # миграции
./bin/datahub migrate-version    # применённая версия миграции
./bin/datahub import --data DIR  # импорт каталога JSONL (идемпотентный)
./bin/datahub split --seed 42    # детерминированный train/val/test 80/10/10 по group_key (CSV)
./bin/datahub bench [bulk|ann|hnsw|filtered]   # нагрузочные замеры (см. BENCH.md; guard отклоняет dev/test БД)
```

`split` детерминирован: два запуска при одинаковом seed дают идентичный
результат (проверено юнит-тестами и end-to-end sha256). Выборка — через
REST `GET /versions/{id}/sample` (random/stratified, детерминирован по seed).

## Контракт API для автоматических проверок

Тесты являются black-box проверками: они не зависят от названий ORM-моделей и
внутренней структуры проекта. Для совместимости с тестами приложение поддерживает
следующие запросы и минимальные поля ответов.

### Полная таблица маршрутов (14)

| Метод | Маршрут | Назначение |
|---|---|---|
| GET | `/health` | healthcheck (открытые тесты) |
| POST | `/datasets` | создание датасета (201; дубликат `dataset_key` → 409) |
| POST | `/datasets/{datasetID}/versions` | создание версии (201, статус `draft`) |
| GET | `/datasets/{datasetID}/versions` | список версий датасета |
| GET | `/datasets/{datasetID}/stats` | статистика по версиям (SQL-агрегаты) |
| POST | `/versions/{versionID}/records:bulk` | пакетная загрузка записей (200; конфликт → 409 + rollback) |
| GET | `/versions/{versionID}/records` | записи с курсорной пагинацией (`split`, `limit`, `cursor`) |
| POST | `/versions/{versionID}/embeddings:bulk` | пакетная загрузка эмбеддингов (200) |
| POST | `/versions/{versionID}:publish` | публикация версии (200, идемпотентно) |
| GET | `/versions/{versionID}/checksum` | контрольный хэш версии |
| GET | `/versions/{versionID}/sample` | random/stratified выборка (`split`, `n`, `strategy`, `seed`) |
| GET | `/versions/{versionID}/export` | потоковый экспорт NDJSON (`format=jsonl`, `split`) |
| POST | `/records/{recordID}/annotations` | аннотация записи (201; published → 409) |
| POST | `/search/similar` | векторный поиск Top-K cosine с фильтрами version/split/model |

Ошибки: некорректные данные → `400`/`422` (пакет не записывается частично);
конфликты ключей и правки опубликованной версии → `409` (ТЗ допускает `423`
для заблокированной версии; реализация отдаёт `409`).

### Создание тестового пространства

`POST /datasets`

```json
{
  "dataset_key": "acceptance-unique-key",
  "name": "DataHub acceptance dataset",
  "description": "Temporary test dataset",
  "task_type": "classification"
}
```

Успешный ответ: HTTP `201`, JSON с полем `id`.

`POST /datasets/{dataset_id}/versions`

```json
{
  "version_key": "v1",
  "version_number": 1,
  "author": "acceptance-tests"
}
```

Успешный ответ: HTTP `201`, JSON с полями `id`, `version_key`, `status`.
Новая версия имеет статус `draft`.

### Пакетная загрузка записей

`POST /versions/{version_id}/records:bulk`

```json
{
  "records": [
    {
      "external_key": "record-001",
      "group_key": "group-001",
      "split": "train",
      "payload": {"text": "Example text", "language": "en"},
      "content_hash": "<sha256>"
    }
  ]
}
```

Хэш считается от канонического JSON-объекта `{"group_key": ..., "split": ..., "payload": ...}`:
UTF-8, `ensure_ascii=false`, сортировка ключей, разделители `,` и `:` без пробелов.

Успешный ответ: HTTP `200` и JSON с целочисленными полями `inserted`, `skipped`
и массивом `conflicts`. Повтор той же записи увеличивает `skipped`, но не `inserted`.
Конфликт содержимого существующего ключа возвращает HTTP `409`; весь пакет откатывается.

### Загрузка эмбеддингов

`POST /versions/{version_id}/embeddings:bulk`

```json
{
  "embeddings": [
    {
      "external_key": "record-001",
      "embedding_model": "test-model-v1",
      "vector": [0.0, 0.0, 0.0]
    }
  ]
}
```

В реальном запросе вектор содержит ровно 384 конечных числа. Нулевой вектор
для cosine-поиска отклоняется (422). Успешный ответ: HTTP `200`.

### Аннотации

`POST /records/{record_id}/annotations`

```json
{
  "annotation_type": "label",
  "annotation_key": "record-001:annotator-a",
  "value": {"label": "service_error"},
  "annotator": "annotator_a",
  "confidence": 0.9
}
```

Успешный ответ: HTTP `201`. Значение `confidence` должно быть в диапазоне
от 0 до 1 включительно.

### Публикация и неизменяемость

`POST /versions/{version_id}:publish`

Успешный ответ: HTTP `200`, JSON содержит `status: "published"`. Повторная
публикация возвращает идемпотентный успешный ответ. Изменение записей, аннотаций и эмбеддингов опубликованной версии
возвращает HTTP `409` (ТЗ допускает `423`; реализация — `409`; DB-level
guard-триггеры дублируют проверку на уровне схемы).

### Получение записей и курсорная пагинация

`GET /versions/{version_id}/records?split=train&limit=3&cursor=...`

Ответ: JSON с `items` (массив записей) и `next_cursor` (строка или `null`).
Каждый элемент содержит `id`, `external_key`, `group_key`, `split`, `payload`,
`content_hash`. Порядок стабилен: `created_at DESC, id DESC`; курсор исключает
дубли и пропуски между страницами (keyset по `(created_at, id)`).

### Статистика

`GET /datasets/{dataset_id}/stats`

Ответ содержит массив `versions`. Для каждой версии нужны поля:

- `version_key`;
- `records_by_split` — объект с количеством записей `train`, `val`, `test`;
- `annotated_records` — количество уникальных записей хотя бы с одной аннотацией;
- `annotation_coverage` — доля размеченных записей от 0 до 1.

Несколько аннотаций одной записи считаются одной размеченной записью.
Статистика — чистые SQL-агрегаты (Redis не используется).

### Stratified sampling

`GET /versions/{version_id}/sample?split=train&n=4&strategy=stratified&seed=42`

Ответ содержит `items`. Для stratified-выборки каждый элемент содержит
`canonical_label`. Канонической считается метка от `annotator_a`. Для округления
квот используется метод наибольших остатков; при равенстве остатка порядок
классов фиксируется по имени метки. Записи без разметки в stratified не попадают.

### Векторный поиск

`POST /search/similar`

```json
{
  "version_id": "<version-id>",
  "split": "train",
  "embedding_model": "test-model-v1",
  "query_vector": ["... 384 числа ..."],
  "top_k": 10
}
```

Ответ содержит `items` с `external_key` и `score`. `score` — cosine similarity;
результаты отсортированы по убыванию. Фильтры версии и split применяются до
формирования результата. Нулевой/размерности ≠384/неконечный вектор → 422.

### Потоковый экспорт

`GET /versions/{version_id}/export?format=jsonl&split=train`

Ответ — `application/x-ndjson`, одна JSON-запись на строку. Каждая строка
содержит как минимум `external_key`, `group_key`, `split`, `payload`,
`content_hash`. Стриминг по server-side страницам (весь датасет в память не
грузится), порядок воспроизводим (`ORDER BY id`).

## OpenAPI и интерактивная документация

Спека `openapi/openapi.yaml` генерится из Go-кода анализатором
[apispec](https://github.com/ehabterra/apispec) и руками не редактируется;
курация — через `openapi/apispec.yaml` (title, версия, servers, имена
операций и схем).

```bash
make spec         # регенерация openapi/openapi.yaml (нужен Go ≥1.27)
make spec-check   # проверка дрейфа: регенерация + diff с закоммиченным файлом
make hooks        # один раз: pre-commit хук, регенерирующий спеку
```

После `make hooks` хук `.githooks/pre-commit` автоматически регенерирует спеку,
если в коммит попадают Go-файлы (`*.go`, `go.mod`, `go.sum`), и пере-стейджит
результат. Режим строгий: при сбое генератора коммит блокируется — `go run`
офлайн работает из тёплого кэша модулей, поэтому сбой означает реально
сломанное состояние; аварийный выход — `git commit --no-verify`. Хуку нужны
`go` и `make` в PATH (коммиты из терминала).

Сервис отдаёт два auxiliary-маршрута (вне контракта ТЗ): `GET /openapi.yaml` —
тело спеки (`application/yaml`) и `GET /docs` — интерактивная документация
(Scalar, spec — `/openapi.yaml`). Коды, вычисляемые в рантайме в `mapError`
(404/409/422/500), статически анализатором неразрешимы, поэтому в спеке
задокументированы как ответ `default` с конвертом `errorBody`.

Ограничение генератора: сегменты маршрутов с двоеточием (`records:bulk`,
`:publish`) apispec рендерит как параметры `{bulk}`/`{publish}` с маркером
`x-warning` — конфиг-опции для path-маппера тула нет. Фактические URL — как
в контрактной таблице выше: с двоеточием.

## Что проверяют открытые тесты и чего они не проверяют

Пять открытых тестов (`tests/`) демонстрируют только отдельные сценарии:
идемпотентность загрузки, откат конфликтного пакета, неизменяемость
опубликованных версий, курсорную пагинацию и проверку датасета. Они не заменяют
собственные тесты кандидата и не означают, что прохождение предоставленных
проверок гарантирует приёмку. В частности, тесты не могут полностью проверить
наличие всех нужных индексов, качество схемы на уровне исходного SQL, объяснение
планов `EXPLAIN`, настройки HNSW и реальную производительность на другом
оборудовании. Эти части проверяются по миграциям, `queries.sql`, `DESIGN.md`,
`EXPLAIN.md`, `BENCH.md` и демонстрации ([DEMO.md](DEMO.md)).

## Сдача через GitHub

1. Отдельный GitHub-репозиторий (public) со всем исходным кодом, миграциями,
   конфигурацией, скриптами, открытыми и собственными тестами, `README.md`,
   `DESIGN.md`, `queries.sql` и результатами анализа качества данных.
2. Секреты, `.env`, venv, дампы и временные файлы не коммитятся; большие
   исходные JSONL воспроизводятся генератором (команды и seed — выше).
3. Организатору отправляются ссылка на репозиторий и идентификатор итогового
   коммита или ветки.
