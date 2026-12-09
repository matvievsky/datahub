# DataHub — план реализации (тестовое задание)

Срок: 7 календарных дней. Репо: отдельный GitHub (public), стек: Go 1.27 + chi (v5) + pgx (v5), PostgreSQL 18 + pgvector, golang-migrate (embedded SQL), Docker Compose. Python (pytest) остаётся ТОЛЬКО для открытых black-box тестов (tests/) и генератора данных. Redis — НЕ используется (решение owner, 2026-12-08: в задании опционален, при масштабе ≤100k строк выигрыша нет; статистика — чистые SQL-агрегаты).

Решение по стеку (owner, 2026-12-08): API-сервис пишется на Go (chi v5 + pgx v5), НЕ Python/FastAPI; DDD/clean-architecture layout: `cmd/datahub` (cobra-сабкоманды: serve, migrate, migrate-version, import, bench) + `internal/{config, domain, application, adapter/postgres, adapter/http, migrations}`; миграции — golang-migrate с embedded SQL в `internal/migrations` (0001_init); PostgreSQL 18 + pgvector через docker-compose: `db` + `db-migrate` (one-shot) + `datahub` (порт 8000); профиль `test` (выключен по умолчанию): `datahub_test` БД (init-сервис) + `db-migrate-test` + `datahub-test` (127.0.0.1:8001, без кэша) — для открытых тестов; все команды запуска/тестов — в Makefile (up/up-test/down/build/migrate/serve/run/data/import/test/test-api/bench).

## Фаза 0 — Репо и скелет
- [ ] Отдельный GitHub-репо (public), `.gitignore`: без секретов, `.env`, venv, дампов, временных файлов
- [ ] `docker-compose.yml`: `pgvector/pgvector:pg18` (`db`) + `db-migrate` (one-shot, golang-migrate) + `datahub` (порт 8000); профиль `test`: init `datahub_test` + `db-migrate-test` + `datahub-test` (127.0.0.1:8001); Redis отсутствует (решение 2026-12-08)
- [ ] go.mod: chi v5, pgx v5, golang-migrate, cobra; Makefile: up/down/build/migrate/serve/run/import/test/test-api/bench; Python-венв только requirements-test.txt (pytest, requests, httpx) для открытых тестов
- [ ] Skeleton `cmd/datahub` (cobra: serve, migrate, migrate-version, import, bench) + `internal/{config, domain, application, adapter/postgres, adapter/http, migrations}`: `GET /health` (chi), запуск через compose
- [ ] Открытые `pytest -m data -q` — зелёные

## Фаза 1 — Модель данных и миграции (с чистой БД)
- [ ] Таблицы: `datasets`, `dataset_versions`, `records`, `annotations`, `embeddings`
  - FK + `UNIQUE(version_id, external_key)`; `UNIQUE(record_id, embedding_model)`
  - CHECK: `split IN (train,val,test)`; payload — JSONB-объект с непустым `text`; `confidence` [0,1]; вектор 384 конечных числа
  - `dataset_versions`: status (draft/published/archived), `record_count`, `version_checksum`, публикация
- [ ] Индексы: `(version_id, split, created_at DESC, id DESC)` — курсорная пагинация; HNSW `vector_cosine_ops`; `group_key`
- [ ] Инвариант group→split: таблица `groups(dataset_id, group_key, split)` c `UNIQUE(dataset_id, group_key)` — DB-level enforcement, race-safe
- [ ] Trigger: запрет INSERT/UPDATE/DELETE по записям/аннотациям/эмбеддингам опубликованной версии (409/423)
- [x] golang-migrate: одна миграционная цепочка с чистой БД — embedded SQL в `internal/migrations` (0001_init, включая `CREATE EXTENSION vector`). Статус: Go migrations ported from verified Alembic DDL; round-trip verification pending this run

## Фаза 2 — Домен + CLI-импортёр (ядро; Go: доменные сервисы `internal/domain` + `internal/application`, CLI `cmd/datahub import`)
- [x] Канонический `content_hash`: JSON `{group_key, split, payload}`, UTF-8, `ensure_ascii=False`, сортировка ключей, разделители `,,`:` без пробелов, `allow_nan=False`
- [x] `bulk_upsert` (общий сервис API и CLI):
  - new → insert; key+hash совпадает → noop (skipped); key+hash различаются → conflict
  - conflict → 409 + **полный rollback пакета** (одна транзакция, частичной вставки нет)
  - race-safe: `INSERT ... ON CONFLICT DO NOTHING` + post-check хэша (конфликт от параллельной вставки тоже 409 + rollback)
- [x] `publish` (общий сервис):
  - атомарный `draft → published`: `UPDATE ... WHERE id=$1 AND status='draft'`, rowcount==0 → идемпотентный повтор
  - в той же транзакции: `record_count` + контрольный хэш версии (sha256 по отсортированным `(external_key, content_hash)`)
  - предпубликационная проверка инвариантов (группы/split, ссылки аннотаций и эмбеддингов)
- [x] Валидация: все правила §5; 9 `invalid_examples.jsonl` отклоняются на доменном уровне (HTTP 400/422 — фаза 3)
- [x] CLI-импортёр: JSONL чанками, идемпотентный повторный запуск; records → (version_key, external_key)→record_id → annotations, embeddings; publish v1, v2 остаётся draft
- [x] `DATA_QUALITY.md`: sha256 по manifest, счётчики (записи/аннотации/векторы), group→split, конфликтующие канонические метки, покрываемость эмбеддингами

## Фаза 3 — API (контракт README; Go + chi v5, `internal/adapter/http`)
- [ ] `POST /datasets`, `POST /datasets/{id}/versions` (201)
- [ ] `POST /versions/{id}/records:bulk` (200: inserted/skipped/conflicts; 409 conflict), `POST /versions/{id}/embeddings:bulk` (200)
- [ ] `POST /versions/{id}:publish` (200, `status: published`, идемпотентно)
- [ ] `POST /records/{id}/annotations` (201; confidence [0,1]; в published → 409/423)
- [ ] `GET /versions/{id}/records?split=&limit=&cursor=` — keyset-пагинация `(created_at DESC, id DESC)`, `items` + `next_cursor` (base64-тап), без дублей и пропусков
- [ ] `GET /datasets/{id}/stats` — versions: `records_by_split`, `annotated_records`, `annotation_coverage` (чистые SQL-агрегаты; Redis — не используется по решению 2026-12-08)
- [ ] `GET /versions/{id}/sample?split=&n=&strategy=&seed=` — random + stratified по канонической метке (`annotator_a`); квоты — largest-remainder, при равенстве остатка — по имени метки; записи без разметки исключаются (задокументировать)
- [ ] `POST /search/similar` — cosine similarity, фильтры version+split до ранжирования, `top_k`, сортировка по убыванию
- [ ] `GET /versions/{id}/export?format=jsonl&split=` — `application/x-ndjson`, NDJSON-стриминг по server-side страницам (весь датасет в память не грузится), порядок воспроизводим

## Фаза 4 — queries.sql + ML-утилиты
- [ ] `queries.sql`: (1) записи по версиям/split + доля размеченных; (2) распределение классов (canonical label annotator_a) + конфликтующие; (3) diff v1/v2 по external_key (новые/исчезнувшие/изменённые по content_hash); (4) курсорная пагинация; (5) Top-K cosine с фильтрами (точный vs ANN)
- [ ] `EXPLAIN (ANALYZE, BUFFERS)` ×3 (пагинация, ANN-поиск, агрегация) + краткое объяснение планов
- [ ] Утилита train/val/test 80/10/10 по `group_key` (фиксированный seed; инцидент целиком в одной выборке; два запуска → идентичный результат)
- [ ] Утилита sampling: воспроизводимость random/stratified при одинаковых seed/параметрах

## Фаза 5 — Производительность
- [ ] Бенч-датасет: генератор `--records 100000 --embeddings 100000 --seed 42`
- [ ] Bulk 10k записей: p50/p95 (ориентир ~5 c)
- [ ] ANN-поиск по 100k: p50/p95 (ориентир ~200 ms), **recall@10 против точного поиска**
- [ ] HNSW: `ef_search`, поведение фильтрованного ANN (почему может быть <K результатов)
- [ ] Отчёт: оборудование, конфиг PostgreSQL, методология

## Фаза 6 — Собственные тесты
- [ ] Unit: канонический хэш, 9 invalid_examples, largest-remainder, кодирование курсоров
- [ ] Интеграция: идемпотентность bulk, rollback конфликтного пакета, иммутабельность published, group→split между версиями, пагинация (все записи, без дублей/пропусков), экспорт (порядок+содержимое), search (фильтры+сортировка), повторный импорт без дублей
- [ ] Concurrency: гонка publish (два запроса), параллельный bulk (без дублей, один выигравший)
- [ ] Открытые тесты: `pytest -q` (data + api) на отдельной тестовой БД

## Фаза 7 — Документация и сдача
- [ ] `README.md`: установка, миграции, импорт, запуск, тесты, регенерация данных (команды + seed)
- [ ] `DESIGN.md`: ER-диаграмма, ограничения, назначение индексов, транзакции, стратегия bulk-вставки, HNSW/ef_search, политика каскадов/удаления, принятые решения (включая трактовку zero-вектора, prefilter/postfilter)
- [ ] `DATA_QUALITY.md` + отчёт нагрузочного тестирования
- [ ] Демо-чеклист §15: чистая БД → миграции → импорт → повторный импорт → конфликтный bulk → запрет изменения published → group/split → SQL-агрегации/пагинация/экспорт → векторный поиск с планом → открытые тесты
- [ ] Финальный коммит; организатору — ссылка на репо + хэш/ветка

## Ключевые сложности (где проваливаются)
1. **Race-safe bulk с атомарным rollback**: pre-check (new/noop/conflict) + вставка — классический TOCTOU. Уникальный индекс как финальный арбитр, `ON CONFLICT DO NOTHING`, post-check хэша; конфликт от параллельной вставки → 409 + rollback всего пакета.
2. **group_key → один split во всех версиях**: межверсионный инвариант без декларативного ограничения → таблица `groups` c `UNIQUE(dataset_id, group_key)` (первый писатель выигрывает, второй — 422) + тесты.
3. **Атомарный publish**: условный UPDATE по status (rowcount — арбитр гонки), checksum+record_count в той же транзакции, идемпотентный повтор.
4. **Фильтрованный ANN**: фильтры version+split до ранжирования; HNSW + selective-фильтр может вернуть <K; замер recall@10 против точного; решение prefilter/postfilter — в DESIGN.md.
5. **Курсорная пагинация при равных `created_at`** (батч-вставка одной меткой времени): keyset `(created_at, id)` — id обязателен как tiebreaker.
6. **Байтовое точное соответствие canonical JSON**: любой отступ/порядок/`ensure_ascii` → ложные конфликты в bulk_replay.