# BENCH.md — Фаза 5: Производительность (DataHub)

Дата замеров: 2026-12-09. Инструментарий: подкоманда `datahub bench` (`cmd/datahub/bench.go`,
pgx v5, те же пул и SQL-формы, что в importer). Запуск: `make bench` (полный прогон) или
`./bin/datahub bench <bulk|ann|hnsw|filtered>`.

Все замеры выполнены в одноразовой БД `datahub_bench` (см. раздел «Воспроизводство»).
Каноническая dev-БД `datahub` и тестовая `datahub_test` не затрагивались; подкоманда `bench`
имеет guard и отказывается работать с ними (`protectedBenchDBs` = datahub, datahub_test,
postgres, template0, template1).

## 1. Оборудование

| Параметр | Значение |
|---|---|
| Host | Apple M4 Max, 12P + 4E (16 ядер), 48 GB RAM |
| ОС | macOS 27.2.1 (Build 26B131), Darwin 27.2.0 arm64 |
| СУБД | PostgreSQL 18.7 (Debian 18.7-1.pgdg13+5, aarch64) + pgvector 1.0.0 |
| Размещение БД | Docker Desktop (образ `pgvector/pgvector:pg18`), контейнер на том же хосте — замеры включают оверхед контейнера/VM |
| Диск | APFS, ~94 GiB свободно на момент замеров |

## 2. Конфигурация PostgreSQL

Значения из `SHOW`/`pg_settings` (дефолты образа, без тюнинга):

| Параметр | Значение | Примечание |
|---|---|---|
| shared_buffers | 128 MB (16384 × 8 kB) | |
| work_mem | 4 MB | |
| maintenance_work_mem | 64 MB (65536 kB) | В брифе фигурировал GUC `work_maintenance_work_mem` — в PostgreSQL 18 он не существует (`SHOW` → `ERROR: unrecognized configuration parameter`); фактическое имя — `maintenance_work_mem` |
| effective_cache_size | 4 GB (524288 × 8 kB) | |
| max_connections | 100 | |
| random_page_cost / seq_page_cost | 4 / 1 | |
| synchronous_commit | on | |
| wal_buffers | 4 MB (512 × 8 kB) | |
| max_parallel_workers_per_gather | 2 | используется exact-бейзлайном (Parallel Seq Scan) |
| hnsw.ef_search | 40 (дефолт pgvector) | менялся только session-level в sweep-секции |
| hnsw.iterative_scan | strict_order | |
| hnsw.max_scan_tuples | 20000 | бюджет обхода графа при пост-фильтрации |
| hnsw.scan_mem_multiplier | 1 | |

HNSW-индекс — из миграции 0001 (не пересоздавался):

```sql
CREATE INDEX ix_embeddings_embedding_hnsw ON public.embeddings USING hnsw (embedding vector_cosine_ops)
```

## 3. Датасет и одноразовая БД

- Генерация: `python3 generate_datahub_dataset.py --out data/bench --records 100000 --embeddings 100000 --seed 42`
- Состав: 100 000 записей (v1 published 80 000 / v2 draft 20 000), 100 000 эмбеддингов
  (384 измерения, модель `synthetic-topic-v1`), 70 722 аннотации; seed 42 → воспроизводимо побитово.
- `data/bench` (~471 MB) не коммитится (добавлен в `.gitignore` в этой фазе); воссоздаётся генератором.
- Жизненный цикл БД: `make bench-setup` (CREATE DATABASE через trust-сокет + миграции + импорт) →
  `make bench` → `make bench-drop` (DROP DATABASE после замеров). Пересоздание — той же командой `make bench-setup`.
- DSN подкоманды берётся из env (`BENCH_DATABASE_URL`, выводится в Makefile заменой имени БД в `DATABASE_URL`);
  креды не хардкодились.

## 4. Методология

- **Перцентили**: nearest-rank по отсортированной выборке, `rank = ceil(p/100 × n)` — без интерполяции.
- **Cold/warm**: итерации прогрева отбрасываются из процентилей; для ANN pass 1 — «cold» (кэш индекса не прогрет),
  passes 2+ — «warm».
- **ANN**: Top-10 cosine, оператор `<=>`, score = `1 − (embedding <=> q)` — та же форма запроса, что в HTTP-обработчике
  поиска, без JOIN (чистый замер БД-слоя):
  `SELECT id, 1 - (embedding <=> $1::vector) AS score FROM embeddings ORDER BY embedding <=> $1::vector LIMIT $2`.
  50 query-векторов детерминированно выбраны из корпуса (`id % stride = 0 ORDER BY id LIMIT 50`, stride = 2000);
  4 прогона × 50 запросов = 200 измерений.
- **recall@10**: точный поиск — brute force `ORDER BY embedding <=> q LIMIT 10` в транзакции с
  `SET LOCAL enable_indexscan = off, enable_indexonlyscan = off` (гарантированно без индекса);
  recall = |top-10 ANN ∩ top-10 exact| / 10, усреднение по 50 векторам.
- **ef_search sweep**: `SET hnsw.ef_search = 10/40/100/400`; на каждое значение — 1 прогрев + 2 замеренных
  прогона × 50 запросов.
- **Bulk**: `application.RecordBulkUpsert` (тот же путь, что у importer), пакет 10 000 записей;
  3 итерации прогрева (отброшены) + 25 замеренных итераций. Каждая итерация вставляет 10 000 новых записей
  (внешние ключи `bench-<iter>-<n>`), поэтому таблица records росла в ходе прогона (130k → 380k строк) —
  латентность снималась на интервале роста (см. динамику ниже).
- **Порядок секций в прогоне**: ann → hnsw → filtered → bulk; ANN/HNSW/filtered мерились на чистом корпусе
  100k/100k до начала bulk-вставок.

## 5. Результаты: bulk 10k записей

| Метрика | Значение |
|---|---|
| p50 | **441.0 ms** |
| p95 | **506.5 ms** |
| min / max | 258.4 / 513.3 ms |
| Прогрев (cold, отброшен) | p50 281.0 ms, p95 376.1 ms (n=3) |

Динамика по итерациям (таблица росла 130k → 380k записей): итерации 1–7 — 258–293 ms
(малая таблица, прогретый кэш); итерации 8–13 — 341→513 ms (рост table/index maintenance);
итерации 14–25 — 414–483 ms (плато). Прогрев был быстрее замеров, т.к. исполнялся на самом большом
(130k) состоянии таблицы до её роста.

**Против ориентира ТЗ (~5 c):** p50 быстрее примерно в 11 раз, p95 — в ~10 раз. Ориентир в ТЗ назван
«ориентиром для обсуждения, а не универсальным порогом»: на данной конфигурации (Docker on M4 Max,
pgvector-образ с дефолтным shared_buffers=128MB) пакет 10k загружается быстрее ориентира на порядок.

## 6. Результаты: ANN Top-10 по 100k + recall@10

| Поиск | p50 | p95 | n |
|---|---|---|---|
| Exact brute force (Parallel Seq Scan) | 16.86 ms | 24.55 ms | 50 |
| HNSW cold (pass 1) | 7.69 ms | 61.23 ms | 50 |
| HNSW warm (passes 2+) | **3.31 ms** | **4.87 ms** | 150 |
| HNSW все проходы | 3.68 ms | 30.31 ms | 200 |

- **recall@10 = 0.5240** (при ef_search=40; одинаково во всех 4 прогонах — запросы детерминированы).
- **Ускорение HNSW над точным поиском: 5.1x** по warm p50 (16.86 → 3.31 ms).
- Cold p95 (61.23 ms) заметно выше warm (4.87 ms) — первый проход читает страницы HNSW-индекса с диска
  (индекс не помещается в shared_buffers=128MB); с прогревом OS page cache латентность стабилизируется.
- **Против ориентира ТЗ (p95 ~200 ms):** warm p95 = 4.87 ms — запас ~40x; даже cold p95 (61.23 ms) укладывается
  в ориентир.

Планы (векторы заменены на `[<vec>]`):

```text
-- ANN без фильтра (HNSW используется):
Limit
  ->  Index Scan using ix_embeddings_embedding_hnsw on embeddings
        Order By: (embedding <=> '[<vec>]'::vector)

-- Exact-бейзлайн (enable_indexscan=off):
Limit
  ->  Gather Merge  (Workers Planned: 2)
        ->  Sort  (Sort Key: ((embedding <=> '[<vec>]'::vector)))
              ->  Parallel Seq Scan on embeddings
```

## 7. HNSW ef_search

`SET hnsw.ef_search`, Top-10, 50 запросов, 1 прогрев + 2 замеренных прогона на значение:

| ef_search | p50 | p95 | recall@10 |
|---|---|---|---|
| 10 | 0.93 ms | 1.23 ms | 0.3800 |
| 40 (дефолт) | 3.39 ms | 4.61 ms | 0.5240 |
| 100 | 6.47 ms | 8.62 ms | 0.6220 |
| 400 | 11.77 ms | 18.10 ms | 0.8420 |

Вывод: рост ef_search монотонно повышает и латентность, и recall — классический trade-off ANN.
От ef=10 до ef=400 латентность растёт в ~13 раз (p50 0.93 → 11.77 ms), recall@10 — с 0.38 до 0.84.
Даже ef=400 (p95 18.10 ms) остаётся на порядок быстрее ориентира ТЗ и в ~6 раз быстрее exact-поиска.

## 8. Почему recall@10 = 0.524, а не 1.0

Это свойство данных, а не дефект индекса. Проверено:

1. **Индекс используется** — EXPLAIN показывает `Index Scan using ix_embeddings_embedding_hnsw`
   (в т.ч. для literal-векторов; первичная подозрительность на «CTE-вектор не использует HNSW» была
   артефактом метода замера, а не системой).
2. **Дубликатов векторов в корпусе нет** (`dup_groups = 0`) — пересечения top-10 не искажены совпадающими векторами.
3. **Потерь точности при импорте нет** — векторы сериализуются `strconv.FormatFloat(x, 'f', -1, 64)`
   (точное round-trip представление float64).
4. **Причина — плотный кластер почти равных расстояний**: у одного query-вектора точные top-15 расстояний
   лежат в диапазоне 0.0372–0.0388 (позиции 2–15 отличаются <5%). Когда много кандидатов «эквивалентны»,
   жадный обход графа с ограниченным ef собирает иной подмножество, чем полная сортировка.

Подтверждение управляемостью: для того же вектора recall@10 = 3/10 при ef=40 и 7/10 при ef=400;
в среднем по 50 векторам — 0.38 → 0.524 → 0.622 → 0.842 (таблица раздела 7). Для продакшн-качества
recall достаточно поднять ef_search (ef≥400 даёт 0.84 при p95 18 ms) или сделать re-rank top-кандидатов
точным поиском.

## 9. Фильтрованный ANN: почему <K и когда seq scan

Замеры (published version + split=test + model=synthetic-topic-v1; K=10):

| Вариант | Результат | План |
|---|---|---|
| [A] version+split (~10% селектитивность) | 10/10 | HNSW + пост-фильтр через pk_records |
| [B] + group_key='INC-0000024' (группа = 4 строки) | **4/10** | record-driven: ix_records_group_key → Sort |
| [C] только split (составной индекс не пригоден без левого префикса) | 10/10 | HNSW + пост-фильтр через pk_records |
| [D] ef_search=10 + iterative_scan=off | **0/10** | HNSW вернул ~ef кандидатов, фильтр отверг всех |
| доп. `id % 99991 = 3` (2 совпадения на 100k) | **1/10** | HNSW + Filter (бюджет сканирования исчерпан) |
| доп. `id < 5000` (5% селектитивность) | 10/10 | HNSW + Filter |
| доп. `payload->>'topic' = ...` (неиндексируемый фильтр) | план остался HNSW | HNSW + пост-фильтр |

**Почему результат может быть <K:**

1. **Фильтр матчит меньше строк, чем K** — [B]: в группе всего 4 строки; планировщик переключается на
   record-driven план (индекс по group_key → точная сортировка кандидатов), HNSW не участвует, ответ точен
   но ограничен размером подмножества.
2. **Пост-фильтр + бюджет сканирования**: HNSW отдаёт кандидатов в порядке расстояния, фильтр применяется
   после извлечения; обход графа ограничен `hnsw.max_scan_tuples=20000`. При сверхселективном фильтре
   (`id % 99991 = 3` → 1 результат из K=10) бюджет исчерпывается раньше, чем набрано K совпадений.
3. **ef_search ограничивает пул кандидатов при `iterative_scan=off`** — [D]: HNSW вернул лишь ~10
   кандидатов в порядке расстояния, фильтр (селектидность ~10%) отверг всех → пустой результат.
   При `iterative_scan=strict_order` (дефолт) pgvector продолжает сканирование, пока не набрано K
   совпадений или не исчерпан бюджет сканирования — поэтому [A]/[C] дали полные 10/10.
4. **Селективность фильтра vs порядок сканирования**: при умеренной селективности (5% — `id < 5000`)
   K совпадений набирается в пределах бюджета; при экстремальной — нет.

**Почему/когда seq scan:**

- Замеренный exact-бейзлайн (`enable_indexscan=off`) — это и есть «seq scan ANN»:
  `Parallel Seq Scan on embeddings` + Sort по расстоянию, p50 16.86 ms (раздел 6). Т.е. без индекса
  запрос деградирует до полного перебора 100k векторов с сортировкой.
- В этой схеме планировщик **сохранял HNSW-план даже при неиндексируемых фильтрах** (`payload->>'topic'`,
  `id % N`): форма `ORDER BY embedding <=> q LIMIT K` позволяет индексу отдать порядок бесплатно,
  и пост-фильтр для планировщика дешевле, чем Seq Scan + сортировка 100k строк.
- Seq Scan + Sort возникает, когда: (1) индекс выключен/непригоден (exact-бейзлайн); (2) форма запроса
  не даёт HNSW преимущества порядка (нет ORDER BY + LIMIT по векторному оператору); (3) план управляется
  отфильтрованным подмножеством с сортировкой кандидатов (форма [B]) — и если бы на колонке фильтра
  (`group_key`) не было индекса `ix_records_group_key`, доступ к records был бы Seq Scan.
- **Деградация к seq-scan-подобию**: при сверхселективном фильтре и `strict_order` обход графа упирается
  в бюджет `max_scan_tuples=20000` — работа на запрос приближается к частичному скану таблицы, а recall
  остаётся низким (кейс `id % 99991`: 1 результат). Для таких фильтров нужен индекс на колонке фильтра
  или фильтрация подмножества с последующим точным поиском по нему (форма [B]).

Планы вариантов (векторы → `[<vec>]`):

```text
-- [A]/[C]: HNSW + пост-фильтр (iterative_scan=strict_order добирает до K):
Limit
  ->  Nested Loop
        ->  Index Scan using ix_embeddings_embedding_hnsw on embeddings e
              Order By: (embedding <=> '[<vec>]'::vector)
              Filter: (embedding_model = 'synthetic-topic-v1'::text)
        ->  Index Scan using pk_records on records r
              Index Cond: (id = e.record_id)
              Filter: ((version_id = '7e2ea67f-…'::uuid) AND (split = 'test'::text))   -- [A]
              -- [C]: Filter: (split = 'test'::text)

-- [B]: record-driven точный поиск по малому подмножеству (группа = 4 строки):
Limit
  ->  Sort  (Sort Key: ((e.embedding <=> '[<vec>]'::vector)))
        ->  Nested Loop
              ->  Index Scan using ix_records_group_key on records r
                    Index Cond: (group_key = 'INC-0000024'::text)
                    Filter: ((version_id = '7e2ea67f-…'::uuid) AND (split = 'test'::text))
              ->  Index Scan using uq_embeddings_record_id_embedding_model on embeddings e
                    Index Cond: ((record_id = r.id) AND (embedding_model = 'synthetic-topic-v1'::text))

-- сверхселективный фильтр: HNSW сохраняется, но результат <K:
Limit
  ->  Index Scan using ix_embeddings_embedding_hnsw on embeddings
        Order By: (embedding <=> '[<vec>]'::vector)
        Filter: ((id % '99991'::bigint) = 3)     -- 1 результат из K=10
```

## 10. Выводы

- **Bulk 10k**: p50 441 ms / p95 507 ms — ориентир ТЗ (~5 c) перевыполнен примерно на порядок на этой
  конфигурации; латентность растёт с размером таблицы (обслуживание индексов), плато ~440–480 ms.
- **ANN 100k Top-10**: warm p50 3.31 ms / p95 4.87 ms — запас ~40x против ориентира p95 ~200 ms;
  в 5.1x быстрее точного поиска. Cold-прогон (p95 61.23 ms) также укладывается в ориентир.
- **recall@10 = 0.524** при дефолтном ef_search=40 — следствие плотности корпуса (кластер почти равных
  расстояний), а не ошибки индекса или импорта; управляется через ef_search (0.38 → 0.84 при ef 10 → 400).
- **Рекомендация**: ef_search подбирать под SLA recall (ef≥100 для recall ≥0.62 при p95 <9 ms);
  для фильтрованного ANN учитывать пост-фильтр-семантику и бюджет max_scan_tuples; на селективные
  фильтры — индекс на колонке фильтра.

## 11. Воспроизводство

```bash
make bench-setup   # CREATE DATABASE datahub_bench (trust-сокет) + миграции + импорт data/bench
make bench         # полный прогон: ann → hnsw(ef sweep) → filtered → bulk
make bench-drop    # DROP DATABASE datahub_bench (БД одноразовая; пересоздание — bench-setup)
```

Датасет (если `data/bench` отсутствует — bench-setup сгенерирует его сам):

```bash
python3 generate_datahub_dataset.py --out data/bench --records 100000 --embeddings 100000 --seed 42
```

Отдельные секции: `./bin/datahub bench ann --queries 50 --ann-passes 4`,
`./bin/datahub bench hnsw --ef-search 10,40,100,400`,
`./bin/datahub bench bulk --bulk-size 10000 --bulk-iters 25 --bulk-warmup 3`,
`./bin/datahub bench filtered`. DSN передаётся через env (`BENCH_DATABASE_URL`), не через аргументы.