# DataHub — текущий статус

Состояние: фазы 0/1 (compose без Redis + test-профиль, d7d7240) и фаза 2 (domain/application/CLI/DATA_QUALITY)
— реализованы, верифицированы end-to-end и закоммичены.

## Решения (owner, 2026-12-08)
- Redis — НЕ используется: stats = чистые SQL-агрегаты (в задании опционален; выигрыша при ≤100k нет).
- compose (default): `db` (pgvector:pg18, 127.0.0.1:5432) + `db-migrate` (one-shot) + `datahub` (127.0.0.1:8000).
- compose (профиль `test`): `datahub_test` БД (init-сервис) + `db-migrate-test` + `datahub-test` (127.0.0.1:8001) — открытые pytest гоняются против него (`make test-api`).
- Миграции: golang-migrate, embedded SQL, только с чистой БД; dev-БД одноразовая (down -v = reset).
- Данные: v1 40k published, v2 10k draft; bulk_replay (300) — только в v2.
- Генератор и открытые pytest — на хосте, в compose не поднимаются.

## Текущая работа (по шагам, каждый шаг — субагент, верификация+коммит — архитектор)
1. compose/Makefile по решениям (без Redis, профиль test) + верификация фаз 0/1 — ГОТОВО (чистая БД → mig 1 dirty=false, /health, pytest -m data, test-профиль на :8001; пароль ДСН нормализован на datahub)
2. Фаза 2: canonical hash + bulk_upsert + publish (application/domain) + CLI-импортёр + DATA_QUALITY — ГОТОВО (верифицировано архитектором: 50000/35360/10000; v1 published record_count=40000 checksum=84ec480a…; v2 draft; повторный импорт inserted=0/skipped=all; hash parity с tests/helpers.py; go test 6 passed; invalid_examples 9/9)
3. Фаза 3: HTTP API (контракт README) — ГОТОВО (верифицировано архитектором: открытые pytest 4 passed против :8001; 8/8 маршрутов контракта README + 6 доп.; build/vet/test/gofmt green; dev-БД не тронута; Makefile test-api переведён на .venv/bin/pytest)
4. Фаза 4: queries.sql + ML-утилиты (split 80/10/10, sampling) + 3×EXPLAIN — ГОТОВО (верифицировано архитектором: queries.sql 5 запросов EXIT=0 end-to-end против dev-БД; split×2 и sample random/stratified×2 → идентичные sha256; 12 юнит-тестов детерминизма; EXPLAIN.md — 6 планов; открытые pytest 4/4 после рефакторинга handlers)
5. Фаза 5: bench (100k, bulk 10k, ANN p50/p95, recall@10, HNSW) — ГОТОВО (верифицировано: bulk p50 441ms/p95 507ms; ANN warm p50 3.31ms/p95 4.87ms + exact 16.86ms; recall@10 0.524@ef40 → 0.842@ef400, объяснение плотного кластера расстояний; guard отклоняет dev/test БД; BENCH.md 269 строк; dev-БД цела 50000/35360/10000; datahub_bench одноразовая; pytest 4/4)
6. Фаза 6: собственные unit/integration/concurrency-тесты + открытые pytest на test-профиле — ГОТОВО (верифицировано: 20 новых тест-функций (unit 10 + integration 8 + concurrency 2), go test без env зелёный (skip), make test-int с нуля ok (DROP/CREATE datahub_it + миграции + 43 passed), -race ok, открытые pytest 5/5; курсоры вынесены в cursor.go (handlers -19/+3); dev-БД восстановлена в канон 50000/35360/10000, v1 checksum 84ec480a…)
7. Фаза 7: README/DESIGN/DATA_QUALITY + демо-чеклист §15 + финальный коммит/push
