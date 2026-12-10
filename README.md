# DataHub — хранилище датасетов и подготовка ML-данных

Сервис хранения версионируемых датасетов (записи + аннотации + эмбеддинги) с
пакетной загрузкой, публикацией версий, аналитическими SQL-запросами,
воспроизводимой подготовкой train/val/test и выборок, курсорной пагинацией,
потоковым экспортом и векторным поиском (pgvector HNSW).

**Стек:** Go 1.27 + chi v5 + pgx v5, PostgreSQL 18 + pgvector, golang-migrate
(embedded SQL), Docker Compose. Два бинаря: `datahub-api` (HTTP-сервер) и
`datahub` (cobra CLI: миграции, импорт, split, bench). Python 3.11+ — только для
генератора
датасета и открытых black-box тестов (`tests/`). Redis не используется:
при масштабе ≤100k строк выигрыша в скорости нет, статистика — чистые
SQL-агрегаты, см. [DESIGN.md](DESIGN.md).

## Документация проекта

| Документ | Содержание |
|---|---|
| [DESIGN.md](DESIGN.md) | ER-диаграмма, ограничения, индексы, транзакции, bulk-стратегия, HNSW/ef_search, каскады, принятые решения |
| [DATA_QUALITY.md](DATA_QUALITY.md) | Отчёт о качестве данных: sha256 файлов, счётчики, group→split, конфликты меток, покрытость эмбеддингами |
| [BENCH.md](BENCH.md) | Отчёт нагрузочного тестирования: bulk 10k, ANN Top-10 по 100k, recall@10, HNSW ef_search, фильтрованный ANN |
| [EXPLAIN.md](EXPLAIN.md) | Планы `EXPLAIN (ANALYZE, BUFFERS)` для пагинации, векторного поиска и агрегаций |
| [queries.sql](queries.sql) | 5 аналитических запросов с результатами на dev-БД |

По умолчанию SQL-отчёты используют датасет `mlops_incidents`. Для другого
датасета передайте его ключ при запуске, например
`docker compose exec -T db psql -U datahub -d datahub -v dataset_key=another_dataset < queries.sql`.

## Быстрый старт

Из корня свежего клона выполните команды по порядку. Понадобятся Docker с
Compose v2, Make, Go 1.27+ и Python 3.11+ с модулем `venv`. По умолчанию
PostgreSQL занимает порт 5432, основной API — 8000, тестовый API — 8001.
Все три порта привязаны к `127.0.0.1`.

```bash
python3 -m venv .venv
.venv/bin/python -m pip install -r requirements-test.txt
make data

make up
make migrate-version
make import
make import

make up-test
make test
make test-int
make test-all
make verify-replay
```

Оба запуска Compose ждут успешного ответа `/health` соответствующего API.
Если сервисы не станут готовы за 180 секунд, Make завершится ошибкой.
Первый импорт в пустую БД добавляет 50 000 записей, 35 360 аннотаций и 10 000
эмбеддингов. При повторном импорте эти же количества переходят в `skipped`,
а все счётчики `inserted` равны нулю. `make test-all` запускает все пять
публичных тестов, а `make verify-replay` проверяет повторную загрузку через REST.

## Настройки окружения

Конфигурация — через окружение (см. [.env.example](.env.example) и
`internal/config/config.go`):

| Переменная | По умолчанию | Назначение |
|---|---|---|
| `DATABASE_URL` | `postgresql://datahub:datahub@127.0.0.1:5432/datahub` | DSN PostgreSQL (pgx) |
| `BENCH_DB` | `datahub_bench` | Имя отдельной БД, которую создаёт `make bench-setup` |
| `BENCH_DATABASE_URL` | Параметры подключения из `DATABASE_URL` с именем `BENCH_DB` | Необязательное отдельное подключение к БД бенчмарка |
| `PORT` | `8000` | порт HTTP API (`datahub-api`) |
| `LOG_LEVEL` | `info` | `debug\|info\|warn\|error` |

Для всех команд бенчмарка `DATABASE_URL` указывает на рабочую БД.
Для замеров подготовьте одноразовую БД командой `make bench-setup`.
Порядок запуска и очистки описан в [BENCH.md](BENCH.md#11-воспроизводство).

## Миграции

При старте контейнера API команда `datahub migrate` применяет миграции из
`internal/migrations/` к БД, указанной в `DATABASE_URL`. Для ручного применения
используйте `make migrate`, для просмотра версии — `make migrate-version`,
для отката одного шага — `make migrate-down`.

## Генерация данных

`make data` запускает Python-генератор с seed 42. Два запуска дают байтово идентичные файлы.
Состав `data/`: `datasets.json` (датасет `mlops_incidents`, версии v1/v2),
`records.jsonl` (50000), `annotations.jsonl` (35360), `embeddings.jsonl`
(10000 векторов × 384), `bulk_replay.jsonl` (300 записей для демо идемпотентности
и конфликтов → v2), `invalid_examples.jsonl` (9 невалидных примеров — все
отклоняются доменным валидатором), `search_queries.jsonl` (6 запросов),
`manifest.json`. Файлы датасета gitignored — воспроизводятся генератором.

Нагрузочный набор (для [BENCH.md](BENCH.md)):

```bash
python3 generate_datahub_dataset.py --out data/bench --records 100000 --embeddings 100000 --seed 42
```

## Импорт

`make import` собирает CLI и читает файлы из `./data`. Для другого каталога
передайте `DATA=/путь/к/данным`. При первом импорте в пустую БД версия v1
публикуется (40 000 записей), а v2 остаётся черновиком (10 000 записей).
При повторном импорте отчёт показывает фактический статус каждой версии.
Если v2 уже опубликовали через API, в отчёте будут `published` и её checksum.
Счётчики по версиям приведены в [DATA_QUALITY.md](DATA_QUALITY.md).

CLI обрабатывает записи каждой версии чанками до 5 000 строк. Если у одного
`external_key` обнаружились разные хэши, импорт завершается ошибкой и весь
текущий чанк откатывается. Предыдущие успешно записанные чанки сохраняются.
После исправления конфликтующей строки можно повторить импорт того же файла.

## Запуск

`make logs` показывает логи API. Для запуска API на хосте есть
`make serve` и `make run` (с предварительной миграцией).
Основной API работает с БД `datahub`, тестовый профиль — с `datahub_test`.
Для остановки стека с сохранением тома используйте `make down`.

## Тесты

| Команда | Что запускает | Требования |
|---|---|---|
| `make test` | Go unit-тесты (канонический хэш, валидация, перемешивание по seed, курсоры) | — |
| `make test-int` | Интеграционные тесты и проверки гонок. Создают `datahub_it` при первом запуске и очищают её таблицы перед тестами | PostgreSQL из `make up` или отдельный сервер с pgvector |
| `make test-int-drop` | Удаляет одноразовую базу интеграционных тестов | Тот же сервер и параметры, что у `make test-int` |
| `make test-api` | Четыре публичных API-теста на данных, которые создают сами тесты | `.venv` с зависимостями, `make up-test` |
| `make test-all` | Все пять публичных тестов данных и API | `.venv` с зависимостями, `make data`, `make up-test` |

`make verify-replay` отправляет сценарии из `data/bulk_replay.jsonl` в
`records:bulk` на тестовом API и создаёт для проверки отдельный датасет.

`make test-int` по умолчанию создаёт `datahub_it` на сервере из `DATABASE_URL`.
Для другого сервера укажите `IT_DATABASE_URL` с именем базы из `IT_DB`.
Административное подключение по умолчанию идёт в `postgres` на выбранном тестовом
сервере. Можно задать `IT_ADMIN_URL` с отдельными учётными данными того же сервера.

При создании тесты ставят на БД метку. Перед использованием и удалением они
проверяют сервер, фактическое имя и метку базы. Если имя занято прежней тестовой
БД без метки, выберите свободное имя, например `IT_DB=feature_it`. Для удаления
передайте `make test-int-drop` те же параметры, что и при создании.

Чтобы включить регрессионный тест с двумя серверами, задайте
`DATAHUB_IT_SECOND_SERVER_URL` при запуске `make test-int`. Для этого теста
понадобятся два разных экземпляра PostgreSQL с правом создавать базы.

По умолчанию `make test-api`, `make test-all` и `make verify-replay` используют
`http://127.0.0.1:8001`. Для другого тестового стенда задайте `DATAHUB_BASE_URL`.
При прямом запуске pytest без этой переменной запросы идут на порт 8000.

Собственные модульные, интеграционные и конкурентные тесты покрывают
идемпотентность bulk, откат конфликтного пакета, иммутабельность published,
group→split между версиями, пагинацию без дублей/пропусков, экспорт, поиск
и гонки publish/bulk. Планы запросов — [EXPLAIN.md](EXPLAIN.md).

## Полный сброс

`make clean` удаляет том PostgreSQL со всеми базами Compose и каталог `bin/`.
Для восстановления стенда выполните команды быстрого старта начиная с `make data`.

## Структура репозитория

```text
cmd/datahub/            операторский CLI: migrate, migrate-version, import, split, bench
cmd/datahub-api/        HTTP API server binary (основной процесс контейнера)
internal/config/        загрузка env-конфигурации
internal/domain/        канонический хэш, валидация, доменные ошибки
internal/application/   bulk_upsert, publish, импорт JSONL, sampling, split
internal/adapter/http/  chi-роутер: 14 маршрутов (контракт ниже)
internal/adapter/postgres/ пул pgx, запуск миграций
internal/migrations/    embedded SQL (golang-migrate)
internal/integration/   integration + concurrency тесты (datahub_it)
tests/                  открытые black-box тесты организатора (pytest)
scripts/                verify_replay.py (live-прогон bulk_replay через REST)
data/                   датасет (gitignored; генератор + seed 42)
docker-compose.yml      db + api (:8000, миграции в entrypoint); профиль test: datahub_test (:8001)
Makefile                все команды запуска/тестов/бенчей
generate_datahub_dataset.py  генератор синтетического датасета (запуск из корня репозитория)
queries.sql, EXPLAIN.md, BENCH.md, DATA_QUALITY.md, DESIGN.md
```

## CLI-справка

```bash
./bin/datahub-api                # HTTP API server (PORT, DATABASE_URL)
./bin/datahub migrate [--down]   # миграции
./bin/datahub migrate-version    # применённая версия миграции
./bin/datahub import --data DIR  # импорт каталога JSONL (идемпотентный)
./bin/datahub split --dataset mlops_incidents --seed 42    # train/val/test по group_key (CSV)
./bin/datahub bench [bulk|ann|hnsw]   # нагрузочные замеры на подготовленной одноразовой БД
```

`split` считает группы по всем версиям выбранного датасета. При одном датасете
флаг `--dataset` можно опустить. Добавление записей в другой датасет сохраняет
прежний CSV для тех же исходных данных и seed. Выборка — через
REST `GET /versions/{id}/sample` (random/stratified, детерминирован по seed).

## Контракт API для автоматических проверок

Тесты являются black-box проверками: они не зависят от названий ORM-моделей и
внутренней структуры проекта. Для совместимости с тестами приложение поддерживает
следующие запросы и минимальные поля ответов.

В запросах с JSON-телом ожидается одно значение. После него допустимы только
пробельные символы. Второе значение или посторонние байты приводят к HTTP 400
до сохранения данных.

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

При создании можно передать статус датасета `active` или `archived`.
По умолчанию создаётся активный датасет. API возвращает HTTP `201` с полями
`id` и `status`. В файле импорта `datasets.json` действуют те же значения.
Повторный импорт сохраняет текущий статус датасета.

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
Буквы в переданном SHA-256 могут быть в любом регистре. Новые записи сохраняют
хэш в нижнем регистре.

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
      "vector": [1.0, 0.0, 0.0]
    }
  ]
}
```

Массив выше сокращён. API принимает ровно 384 числовых компоненты. Значение
`null` в массиве недопустимо. После перевода в формат pgvector сумма квадратов
должна быть конечной и больше нуля. Эти же правила действуют для поискового
вектора. Успешная загрузка возвращает HTTP `200`. Счётчик `inserted` включает
фактически добавленные векторы. Если два запроса одновременно загружают одну
пару записи и модели, один получает вставку, другой — `skipped`.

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

В черновой версии новая аннотация получает HTTP `201` и `status: "created"`.
Точный повтор для той же записи получает HTTP `200` и `status: "skipped"`.
Если ключ уже принадлежит другой записи или отличаются тип, значение, автор
либо `confidence`, сервис возвращает HTTP `409`. Допустимый диапазон
`confidence` — от 0 до 1 включительно.

### Публикация и неизменяемость

`POST /versions/{version_id}:publish`

Успешный ответ: HTTP `200`, JSON содержит `status: "published"`. Повторная
публикация возвращает идемпотентный успешный ответ. Изменение записей, аннотаций и эмбеддингов опубликованной версии
возвращает HTTP `409` (ТЗ допускает `423`; реализация — `409`; DB-level
guard-триггеры дублируют проверку на уровне схемы). PostgreSQL также отклоняет
удаление опубликованной версии и её датасета. Эта защита сохраняется после
архивирования версии.

### Получение записей и курсорная пагинация

`GET /versions/{version_id}/records?split=train&limit=3&cursor=...`

Ответ: JSON с `items` (массив записей) и `next_cursor` (строка или `null`).
Каждый элемент содержит `id`, `external_key`, `group_key`, `split`, `payload`,
`content_hash`. Порядок стабилен: `created_at DESC, id DESC`; курсор исключает
дубли и пропуски между страницами (keyset по `(created_at, id)`).

### Статистика

`GET /datasets/{dataset_id}/stats`

Ответ содержит статус датасета в поле `dataset_status` и статистику по каждой
версии в массиве `versions`. Поля элемента массива перечислены ниже.

- `version_key`;
- `records_by_split` — объект с количеством записей `train`, `val`, `test`;
- `annotated_records` — количество уникальных записей хотя бы с одной аннотацией;
- `annotation_coverage` — доля размеченных записей от 0 до 1.

Несколько аннотаций одной записи считаются одной размеченной записью.
Статистика — чистые SQL-агрегаты (Redis не используется).

### Stratified sampling

`GET /versions/{version_id}/sample?split=train&n=4&strategy=stratified&seed=42`

Ответ содержит `items`, стратегию и фактическое число записей `n`. В обеих
стратегиях поле `canonical_label` содержит метку первой по `annotation_key`
аннотации типа `label` от `annotator_a`, либо `null`.
Для `stratified` квоты рассчитываются методом наибольших остатков. При
равных остатках приоритет у метки, которая идёт первой в побайтовой сортировке.
Пустая метка и отсутствие метки образуют одну группу. В ответе сохраняется
исходное значение поля — `""` или `null`. При тех же данных и seed состав
и порядок записей воспроизводятся.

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
Публикация старого черновика с непригодным для cosine-поиска эмбеддингом
возвращает 422 с ключом записи и именем модели. При поиске по уже опубликованным
версиям такие эмбеддинги исключаются из результата.

### Потоковый экспорт

`GET /versions/{version_id}/export?format=jsonl&split=train`

Ответ — `application/x-ndjson`, одна JSON-запись на строку. Каждая строка
содержит как минимум `external_key`, `group_key`, `split`, `payload`,
`content_hash`. Сервер читает и отправляет записи в порядке `id`.
При внутреннем сбое чтения до первой строки клиент получает HTTP 500 с JSON.
Если сбой произошёл после начала передачи, сервер прерывает поток. Клиенту следует
проверять успешное завершение чтения перед использованием файла.

Если у записи, загруженной до миграции 0003, JSONB изменил представление числа
и хэш расходится, экспорт вернёт HTTP 409 до начала передачи. Повторный
`datahub import` с исходным JSONL восстанавливает выгрузку этой записи.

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

В путях `/versions/{versionID}/records:bulk`,
`/versions/{versionID}/embeddings:bulk` и `/versions/{versionID}:publish`
клиент подставляет только `versionID`. Тест сверяет пути, HTTP-методы и
параметры опубликованной спецификации с роутером.

## Что проверяют открытые тесты и чего они не проверяют

Пять открытых тестов (`tests/`) демонстрируют только отдельные сценарии:
идемпотентность загрузки, откат конфликтного пакета, неизменяемость
опубликованных версий, курсорную пагинацию и проверку датасета. Они не заменяют
собственные тесты кандидата и не означают, что прохождение предоставленных
проверок гарантирует приёмку. В частности, тесты не могут полностью проверить
наличие всех нужных индексов, качество схемы на уровне исходного SQL, объяснение
планов `EXPLAIN`, настройки HNSW и реальную производительность на другом
оборудовании. Эти части проверяются по миграциям, `queries.sql`, `DESIGN.md`,
`EXPLAIN.md` и `BENCH.md`.

## Сдача через GitHub

1. Отдельный GitHub-репозиторий (public) со всем исходным кодом, миграциями,
   конфигурацией, скриптами, открытыми и собственными тестами, `README.md`,
   `DESIGN.md`, `queries.sql` и результатами анализа качества данных.
2. Секреты, `.env`, venv, дампы и временные файлы не коммитятся; большие
   исходные JSONL воспроизводятся генератором (команды и seed — выше).
3. Организатору отправляются ссылка на репозиторий и идентификатор итогового
   коммита или ветки.
