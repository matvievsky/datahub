# DataHub — текущий статус

Состояние: Pivot на Go+chi+DDD закоммичен (b043352). Миграции 0001_init в Go (embedded SQL)
портированы из проверенного Alembic DDL; end-to-end верификация фаз 0/1 — в работе.

## Решения (owner, 2026-12-08)
- Redis — НЕ используется: stats = чистые SQL-агрегаты (в задании опционален; выигрыша при ≤100k нет).
- compose (default): `db` (pgvector:pg18, 127.0.0.1:5432) + `db-migrate` (one-shot) + `datahub` (127.0.0.1:8000).
- compose (профиль `test`): `datahub_test` БД (init-сервис) + `db-migrate-test` + `datahub-test` (127.0.0.1:8001) — открытые pytest гоняются против него (`make test-api`).
- Миграции: golang-migrate, embedded SQL, только с чистой БД; dev-БД одноразовая (down -v = reset).
- Данные: v1 40k published, v2 10k draft; bulk_replay (300) — только в v2.
- Генератор и открытые pytest — на хосте, в compose не поднимаются.

## Текущая работа (по шагам, каждый шаг — субагент, верификация+коммит — архитектор)
1. compose/Makefile по решениям (без Redis, профиль test) + верификация фаз 0/1 — ГОТОВО (чистая БД → mig 1 dirty=false, /health, pytest -m data, test-профиль на :8001; пароль ДСН нормализован на datahub)
2. Фаза 2: canonical hash + bulk_upsert + publish (application/domain) + CLI-импортёр + DATA_QUALITY
3. Фаза 3: HTTP API (контракт README)
4. Фаза 4: queries.sql + ML-утилиты (split 80/10/10, sampling) + 3×EXPLAIN
5. Фаза 5: bench (100k, bulk 10k, ANN p50/p95, recall@10, HNSW)
6. Фаза 6: собственные unit/integration/concurrency-тесты + открытые pytest на test-профиле
7. Фаза 7: README/DESIGN/DATA_QUALITY + демо-чеклист §15 + финальный коммит/push
