# DATA_QUALITY.md — качество данных DataHub (датасет `mlops_incidents`)

Отчёт сформирован после end-to-end импорта (`./bin/datahub import --data data`) и проверен
прямыми SQL-агрегатами через trust-socket (`docker compose exec -T db psql`). Все числа —
фактические, из БД и из `data/manifest.json`.

## 1. Целостность файлов (sha256)

Хэши вычислены над файлами в `data/` и **совпадают с `data/manifest.json.files_sha256`** (7/7):

| Файл | sha256 |
|---|---|
| datasets.json | `fe85e4436a033c5fabc63eb73ed5e7067418eccb61f1838b6885b2b8eb134453` |
| records.jsonl | `a929cb05d4eff9ce4f5c18eaa163ca2ea4b8828c64b4ad0c47e1920340dba7da` |
| annotations.jsonl | `7a3030a1459486ddace503524615a8989d87ca8519f4b5e9adb1c6f7dee3955e` |
| embeddings.jsonl | `3ae8aa1e0ab69ff7883a472cb2c4bc8b6026edf39415487a457c050c6c77ff00` |
| bulk_replay.jsonl | `71eb6b50bef549522fd3453eaa15c9fcbf666b735903c97349dbdc0fa2731a39` |
| invalid_examples.jsonl | `2b96d314ff516076816894971419425489f45312a15f239f3efc72d16e4782f4` |
| search_queries.jsonl | `089ce7ec416464e561e433a7348b09c410c2a44b0a88d0e8ba4c35a9f7365b2e` |

## 2. Счётчики после импорта (факт в БД)

| Таблица | Всего | v1 (published) | v2 (draft) |
|---|---|---|---|
| records | 50000 | 40000 | 10000 |
| annotations | 35360 | 28290 | 7070 |
| embeddings | 10000 | 8000 | 2000 |
| groups | 10000 | — (общие для версий) | — |

- Идентификаторы: записи `EV-%07d`, группы `INC-%07d`; аннотации/эмбеддинги ссылаются на record_id
  через резолв `(version_key, external_key)`.
- Записей с невалидной схемой при импорте не выявлено (invalid=0); 9 заведомо невалидных примеров
  из `invalid_examples.jsonl` отклоняются валидатором домена (юнит-тест `TestValidateInvalidExamples`, 9/9).
- `content_hash` каждой записи пересчитан каноническим алгоритмом и сверен с Python-эталон
  (`tests/helpers.py:content_hash`): расхождений 0.

## 3. Распределение group → split

Каждая группа отображена ровно в один split (инвариант `UNIQUE(dataset_id, group_key)`):

| split | групп |
|---|---|
| train | 7991 |
| val | 1002 |
| test | 1007 |

Записи по версиям и split'ам: v1 — train 31964 / val 4008 / test 4028; v2 — train 8104 / val 920 / test 976.
Групп с несколькими split'ами: 0 (cross-version split leak отсутствует).

## 4. Аннотации и конфликтующие канонические метки

- Проаннотировано записей: **35000 из 50000 (70%)**; на запись — максимум 2 аннотации.
- Аннотаторы: `annotator_a` — 35000, `annotator_b` — 360 (перекрёстная валидация).
- **Конфликтующие канонические метки (annotator_a vs annotator_b): 206 записей** — у этих записей
  метка второго аннотатора отличается от канонической (`annotator_a`); в БД хранятся обе,
  разрешение конфликта — на стороне consuming-кода.
- Распределение канонических меток (`annotator_a`): inference_latency 10773, data_quality 8733,
  gpu_memory 6154, service_error 4226, training_instability 3450, data_drift 1664.
- Дубликатов ключей аннотаций: 0 (`UNIQUE(annotation_key)` соблюдён).

## 5. Покрытость записей эмбеддингами

- Эмбеддингов: 10000 (модель `synthetic-topic-v1`, размерность 384, pgvector, HNSW/cosine).
- Покрыtie записей: **10000 из 50000 (20%)** — v1: 8000/40000 (20%), v2: 2000/10000 (20%).
- Аномалий нет: все векторы размерности 384, нулевых/ненормируемых векторов 0.
- Эмбеддинги — синтетические (не семантические): покрываемость и метрики поиска трактуются
  как структурные, не как качество представления данных.

## 6. Bulk-upsert (bulk_replay.jsonl, 300 записей → v2)

Прогон: `make verify-replay` — REST `records:bulk` на тест-стенде :8001
(hermetic: scratch-датасет создаётся скриптом, канонические данные не мутируются).

Ожидаемое manifest'ом и фактическое поведение сервиса bulk_upsert:

| Блок | Ожидалось | Факт |
|---|---|---|
| 100 identical (тот же external_key+content_hash) | skipped | skipped=100, inserted=0 |
| 100 new (новые external_key `NEW-*`) | inserted | inserted=100 |
| 100 conflicting (тот же ключ, иной хэш) | conflict | conflicts=100 → 409 |

- Микс-пакет (все 300) отклонён с кодом **409** и **полным откатом** (одна транзакция):
  partial-вставок нет, счётчики записей не изменились.
- Повторный запуск identical/new-блоков идемпотентен: повтор даёт skipped, COUNT не растёт.

## 7. Версии и публикация

- **v1 = published**: record_count=40000, version_checksum=`84ec480a6d9fac4256ad4f0039963b1084f12e17c22dafb6b05b8bd6448636fd`
  (sha256-hex по строкам `external_key|content_hash\n`, отсортированным по external_key;published
  версия immutable — guard-триггер БД).
- **v2 = draft**: 10000 записей, publish не выполнялся (по условию задачи).
- Повторный publish идемпотентен (условный `UPDATE ... WHERE status='draft'`).

## 8. Примечания

- Все проверки выполнены на dev-БД (PostgreSQL 18 + pgvector) после `TRUNCATE ... CASCADE`
  и свежего импорта; числа воспроизводимы командой импорта + SQL из раздела 2,
  сценарии раздела 6 — `make verify-replay`.
- Данные синтетические (генератор в репо); расхождения хэшей между файлом и БД при импорте: 0.
