# DataHub — сводка исходного замысла

> План реализации полностью выполнен; чек-лист устарел и сжат в конспект.
> Полная история решений — в git; текущее состояние проекта — в README.md и DESIGN.md.

**Замысел.** Take-home проект: backend-хранилище ML-датасетов — записи, аннотации,
эмбеддинги — с версионированием (draft/published), публикацией с контрольным хэшем,
поиском по близости, выборками и экспортом.

**Стек (решение owner, 2026-12-08).** Go 1.27 + chi v5 + pgx v5; PostgreSQL 18 + pgvector;
golang-migrate (embedded SQL); Docker Compose; cobra CLI (`serve`, `migrate`,
`migrate-version`, `import`, `bench`, `split`); Python — только
открытые black-box pytest и генератор данных. Clean-архитектура: `cmd/datahub` +
`internal/{config, domain, application, adapter/{http, postgres}, migrations}`.
Redis изначально допускался как опция — в итоге **не используется** (решение owner).

**Разделы плана (все выполнены).**
0. Репо, скелет cmd/internal, compose, `GET /health`.
1. Модель данных: 5 таблиц (`datasets`, `dataset_versions`, `records`, `annotations`,
   `embeddings`), unique/FK/CHECK-ограничения, индексы под курсорную пагинацию и ANN
   (HNSW, `vector_cosine_ops`), таблица `groups` для race-safe инварианта group→split,
   триггер иммутабельности опубликованной версии.
2. Домен + CLI-импортёр: канонический `content_hash`, race-safe `bulk_upsert`
   (конфликт → 409 + полный rollback пакета), атомарный `publish`
   (record_count + version_checksum в той же транзакции, идемпотентный повтор).
3. API: 12 контрактных маршрутов README — datasets/versions, records:bulk,
   embeddings:bulk, :publish, annotations, keyset-пагинация, stats, sample
   (random/stratified, largest-remainder), search/similar (cosine), export NDJSON.
4. `queries.sql` (5 аналитических запросов) + EXPLAIN ANALYZE (6 планов, EXPLAIN.md)
   + ML-утилиты `split` (train/val/test 80/10/10 по group_key) и `sample`.
5. Производительность: BENCH.md — bulk 10k, ANN по 100k, recall@10 против точного
   поиска, настройка HNSW `ef_search`.
6. Тесты: unit (канонический хэш, split/sampling, курсоры), integration (живой
   Postgres: идемпотентность, rollback, иммутабельность, гонки), открытые pytest.
7. Документация (README, DESIGN, DATA_QUALITY, DEMO, BENCH, EXPLAIN) и сдача.

**Ключевые сложности (где проваливаются):**
1. Race-safe bulk: уникальный индекс как финальный арбитр, `ON CONFLICT DO NOTHING`
   + post-check хэша; конфликт от параллельной вставки → 409 + rollback всего пакета.
2. group_key → один split во всех версиях: `groups(dataset_id, group_key)` UNIQUE,
   first-writer-wins, второй писатель получает 422.
3. Атомарный publish: условный UPDATE по status (rowcount — арбитр гонки), checksum
   и record_count в той же транзакции.
4. Фильтрованный ANN: фильтры version/split до ранжирования; HNSW с селективным
   фильтром может вернуть <K; recall@10 замеряется против точного поиска.
5. Курсорная пагинация при равных `created_at` (батч-вставка): keyset
   `(created_at DESC, id DESC)`, id обязателен как tiebreaker.
6. Байтовое точное соответствие canonical JSON: сортировка ключей, `ensure_ascii=False`,
   разделители без пробелов — иначе ложные конфликты при повторной загрузке.

**Статус.** Публичное репо github.com/matvievsky/datahub. Frozen-основа сдачи — `a8d8735`;
поверх неё: OpenAPI-контракт (генерация apispec, `/docs`, `/openapi.yaml`), упрощение
compose до `db` + `datahub` (+ test-профиль) с migrate-on-start, pre-commit хук
регенерации спеки, переименование проекта в `datahub`, срезка demo-команд CLI
(`sample`, `replay`) — сценарии bulk_replay проверяются через REST (`make verify-replay`),
и разделение на два бинаря: `datahub-api` (HTTP-сервер) и `datahub` (операторский
CLI: миграции, импорт, split, bench).
Проект функционально завершён; далее — только инженерная гигиена.
