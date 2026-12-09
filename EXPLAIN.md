# EXPLAIN (ANALYZE, BUFFERS) — DataHub, фаза 4 (ТП §8)

**Окружение**: PostgreSQL 18 + pgvector (Docker, контейнер `polygon-db-1`), dev-БД `datahub`:
50000 записей / 35360 аннотаций / 10000 эмбеддингов (vector(384)); v1 — published (40000),
v2 — draft (10000). Дата прогонов: 2026-12-09. Все запросы — read-only.

**Кэш**: время — повторные прогоны (тёплый кэш); первые (холодные) прогоны в 3–10 раз
медленнее — значения холодного прогона указаны в скобках. Во всех планах Buffers —
`shared hit`, физических чтений нет (данные помещаются в shared_buffers).

**Индексы** (миграция `0001_init.up.sql`, фаза 1 — в фазе 4 **не создавались**; настройка
HNSW (ef_search, recall@K) — фаза 5, ТЗ §13):
- `ix_records_version_split_cursor` ON records (version_id, split, created_at DESC, id DESC)
- `ix_annotations_record_id` ON annotations (record_id)
- `uq_embeddings_record_id_embedding_model` ON embeddings (record_id, embedding_model) — UNIQUE
- `ix_embeddings_embedding_hnsw` ON embeddings USING hnsw (embedding vector_cosine_ops)
- `ix_dataset_versions_key` ON dataset_versions (dataset_id, version_key)

Настройки планировщика не трогали, типы сканирования не отключали (ТП §8: «Не отключайте
типы сканирования только ради красивого плана»). Все планы ниже — выбор планировщика по умолчанию.

---

## 1. Агрегация — coverage по версиям и split (queries.sql, запрос 1)

```text
 Sort  (cost=434902.47..434903.82 rows=540 width=85) (actual time=33.221..33.222 rows=6.00 loops=1)
   Sort Key: v.version_key, r.split
   Sort Method: quicksort  Memory: 25kB
   Buffers: shared hit=843
   ->  HashAggregate  (cost=434865.81..434877.96 rows=540 width=85) (actual time=33.194..33.198 rows=6.00 loops=1)
         Group Key: v.version_key, r.split
         Batches: 1  Memory Usage: 49kB
         Buffers: shared hit=840
         ->  Hash Join  (cost=14.46..3490.81 rows=50000 width=45) (actual time=5.253..12.786 rows=50000.00 loops=1)
               Hash Cond: (r.version_id = v.id)
               Buffers: shared hit=642
               ->  Index Only Scan using ix_records_version_split_cursor on records r  (cost=0.41..3342.41 rows=50000 width=29) (actual time=0.025..3.300 rows=50000.00 loops=1)
                     Heap Fetches: 0
                     Index Searches: 1
                     Buffers: shared hit=641
               ->  Hash  (cost=11.80..11.80 rows=180 width=48) (actual time=5.217..5.217 rows=2.00 loops=1)
                     Buckets: 1024  Batches: 1  Memory Usage: 9kB
                     Buffers: shared hit=1
                     ->  Seq Scan on dataset_versions v  (cost=0.00..11.80 rows=180 width=48) (actual time=5.211..5.211 rows=2.00 loops=1)
                           Buffers: shared hit=1
         SubPlan 2
           ->  Index Only Scan using ix_annotations_record_id on annotations a  (cost=0.29..926.69 rows=35360 width=8) (actual time=0.012..1.554 rows=35360.00 loops=1)
                 Heap Fetches: 0
                 Index Searches: 1
                 Buffers: shared hit=99
         SubPlan 4
           ->  Index Only Scan using ix_annotations_record_id on annotations a_1  (cost=0.29..926.69 rows=35360 width=8) (actual time=0.004..1.338 rows=35360.00 loops=1)
                 Heap Fetches: 0
                 Index Searches: 1
                 Buffers: shared hit=99
 Planning:
   Buffers: shared hit=398
 Planning Time: 0.540 ms
 JIT:
   Functions: 33
   Options: Inlining false, Optimization false, Expressions true, Deforming true
   Timing: Generation 0.593 ms (Deform 0.141 ms), Inlining 0.000 ms, Optimization 0.264 ms, Emission 6.087 ms, Total 6.943 ms
 Execution Time: 42.798 ms
```

**Пояснение.**
- `Index Only Scan ix_records_version_split_cursor` по records: 50000 строк, `Heap Fetches: 0`
  (version_id, split, id целиком в индексе — heap не читается), Buffers: 641.
- `Hash Join` с dataset_versions (2 строки) по version_id — hash-сторона крошечная (9kB).
- Проверка «есть аннотация» выполняется через `Index Only Scan ix_annotations_record_id`
  (по 35360 строк, `Heap Fetches: 0`, по 99 буферов); в плане два таких SubPlan —
  планировщик развёл decorrelating-варианты LATERAL/EXISTS и FILTER агрегации. Оба дешёвы:
  индекс покрывающий, heap не читается.
- `HashAggregate` в памяти (49kB, Batches: 1), финальный `quicksort` 6 строк (25kB).
- JIT: 33 функции, 6.9 мс — заметный overhead для короткого запроса; для этого класса
  агрегаций разумно понизить `jit_above_cost` (не делал — дефолтные настройки).
- Planning Time: 0.540 ms; **Execution Time: 42.798 ms** (холодный прогон — 109.9 мс).
  Buffers: shared hit=843.
- Почему LATERAL EXISTS, а не LEFT JOIN annotations: у одной записи может быть две
  аннотации (annotator_a + annotator_b — 360 таких записей), и LEFT JOIN продублировал бы
  строки записей, раздув count(*) (на dev-БД — 50360 вместо 50000). EXISTS — один проб
  индекса на запись, без fan-out.

---

## 2. Курсорная пагинация (queries.sql, запрос 4)

### 2a. Keyset с фильтром split='train' — индексный путь

```text
 Limit  (cost=12.66..73.17 rows=100 width=44) (actual time=0.015..0.074 rows=100.00 loops=1)
   Buffers: shared hit=16
   InitPlan 1
     ->  Seq Scan on dataset_versions  (cost=0.00..12.25 rows=1 width=16) (actual time=0.003..0.003 rows=1.00 loops=1)
           Filter: (version_key = 'v1'::text)
           Rows Removed by Filter: 1
           Buffers: shared hit=1
   ->  Index Scan using ix_records_version_split_cursor on records  (cost=0.41..8470.80 rows=13999 width=44) (actual time=0.014..0.069 rows=100.00 loops=1)
         Index Cond: ((version_id = (InitPlan 1).col1) AND (split = 'train'::text) AND (ROW(created_at, id) < ROW('2026-12-09 08:14:15.693568+00'::timestamp with time zone, '90002'::bigint)))
         Index Searches: 1
         Buffers: shared hit=16
 Planning:
   Buffers: shared hit=18
 Planning Time: 0.070 ms
 Execution Time: 0.087 ms
```

- `Index Scan ix_records_version_split_cursor`; в `Index Cond` вошёл
  `version_id = ... AND split = 'train' AND ROW(created_at, id) < ROW(курсор)` —
  row-value comparison нативно поддерживается B-tree-индексом.
- **Нет узла Sort**: индекс уже отдаёт строки в нужном порядке
  (created_at DESC, id DESC) при фиксированных (version_id, split).
- `Index Searches: 1`, Buffers: shared hit=16, **Execution Time: 0.087 ms** —
  стоимость не зависит от глубины курсора: первая страница и трёхсотая равны.

### 2b. Keyset без фильтра split — последовательное сканирование

```text
 Limit  (cost=5419.23..5419.48 rows=100 width=44) (actual time=16.527..16.533 rows=100.00 loops=1)
   Buffers: shared hit=3869
   InitPlan 1
     ->  Seq Scan on dataset_versions  (cost=0.00..12.25 rows=1 width=16) (actual time=0.001..0.001 rows=1.00 loops=1)
           Filter: (version_key = 'v1'::text)
           Rows Removed by Filter: 1
           Buffers: shared hit=1
   ->  Sort  (cost=5406.98..5450.81 rows=17530 width=44) (actual time=16.526..16.529 rows=100.00 loops=1)
         Sort Key: records.created_at DESC, records.id DESC
         Sort Method: top-N heapsort  Memory: 39kB
         Buffers: shared hit=3869
         ->  Seq Scan on records  (cost=0.00..4737.00 rows=17530 width=44) (actual time=0.004..8.522 rows=39900.00 loops=1)
               Filter: ((version_id = (InitPlan 1).col1) AND (ROW(created_at, id) < ROW('2026-12-09 08:14:15.693568+00'::timestamp with time zone, '90002'::bigint)))
               Rows Removed by Filter: 10100
               Buffers: shared hit=3863
 Planning Time: 0.034 ms
 Execution Time: 16.540 ms
```

- Нет условия равенства по `split` → индекс не может обеспечить порядок: после префикса
  version_id идёт колонка split, а колонки сортировки — после неё.
- `Seq Scan records` (39900 строк после курсорного фильтра, `Rows Removed by Filter: 10100`)
  + `top-N heapsort` (39kB). Buffers: shared hit=3869, **Execution Time: 16.540 ms**
  (холодный прогон — ~125 мс).

### 2c. Глубокий OFFSET 39000 LIMIT 100 — сравнение «почему OFFSET плохо» (ТП §8)

```text
 Limit  (cost=6387.96..6387.96 rows=1 width=44) (actual time=15.219..15.225 rows=100.00 loops=1)
   Buffers: shared hit=3863
   InitPlan 1
     ->  Seq Scan on dataset_versions  (cost=0.00..12.25 rows=1 width=16) (actual time=0.002..0.002 rows=1.00 loops=1)
           Filter: (version_key = 'v1'::text)
           Rows Removed by Filter: 1
           Buffers: shared hit=1
   ->  Sort  (cost=6313.21..6375.71 rows=25000 width=44) (actual time=13.608..14.496 rows=39100.00 loops=1)
         Sort Key: records.created_at DESC, records.id DESC
         Sort Method: quicksort  Memory: 3837kB
         Buffers: shared hit=3863
         ->  Seq Scan on records  (cost=0.00..4487.00 rows=25000 width=44) (actual time=0.006..3.903 rows=40000.00 loops=1)
               Filter: (version_id = (InitPlan 1).col1)
               Rows Removed by Filter: 10000
               Buffers: shared hit=3863
 Planning Time: 0.046 ms
 Execution Time: 15.422 ms
```

- `Seq Scan` 40000 строк (v1) + **полная** сортировка `quicksort` (Memory: 3837kB —
  не top-N: OFFSET вынуждает материализовать всё отсортированное множество), затем
  пропуск 39000 строк и выдача 100 (`Sort` actual rows=39100 — Limit выбрал ровно
  столько и остановился).
- **Execution Time: 15.422 ms** (по прогонам 15–84 мс в зависимости от состояния кэша),
  Buffers: shared hit=3863.

### Выводы по пагинации

| Вариант | План | Buffers | Время (тёплый) |
|---|---|---|---|
| keyset + split='train' | Index Scan, без сортировки | 16 | 0.087 ms |
| keyset, без split | Seq Scan + top-N heapsort | 3869 | 16.5 ms |
| OFFSET 39000, без split | Seq Scan + quicksort 3.8MB | 3863 | 15.4 ms |

- **Стоимость OFFSET растёт линейно с номером страницы**: к последней странице
  (39000/40000) это уже полный скан + полная сортировка множества; стоимость первой и
  последней страницы одинакова. Keyset с индексом — O(LIMIT) вне зависимости от глубины
  (0.087 ms — план 2a).
- **OFFSET нестабилен при конкурентной записи**: вставленные/удалённые до курсора строки
  сдвигают окно — между страницами появляются дубликаты и пропуски. Keyset по
  (created_at, id) стабилен: курсор — абсолютная позиция в порядке.
- Почему в 2b/2c нет индекса: составной индекс начинается с (version_id, split, ...) —
  без равенства по split ORDER BY created_at DESC, id DESC им не обслуживается.
  Отдельный (version_id, created_at DESC, id DESC) это исправил бы, но минимум индексов
  осознанный (write amplification); Seq Scan + top-N на 40k строк приемлем (16 мс),
  на миллионах строк такой индекс добавили бы.

---

## 3. Векторный поиск Top-K cosine (queries.sql, запрос 5)

### 3a. Точный поиск с фильтрами v1+train (Q5a)

```text
 Limit  (cost=4724.04..4724.07 rows=10 width=40) (actual time=26.663..26.665 rows=10.00 loops=1)
   Buffers: shared hit=74191
   ->  Sort  (cost=4724.04..4724.15 rows=44 width=40) (actual time=26.663..26.665 rows=10.00 loops=1)
         Sort Key: ((e.embedding <=> embeddings.embedding))
         Sort Method: top-N heapsort  Memory: 26kB
         Buffers: shared hit=74191
         ->  Nested Loop  (cost=12.83..4723.09 rows=44 width=40) (actual time=0.023..25.892 rows=6394.00 loops=1)
               Buffers: shared hit=74188
               ->  Limit  (cost=0.29..0.51 rows=1 width=1552) (actual time=0.009..0.010 rows=1.00 loops=1)
                     Buffers: shared hit=3
                     ->  Index Scan using pk_embeddings on embeddings  (cost=0.29..2273.28 rows=10000 width=1552) (actual time=0.009..0.009 rows=1.00 loops=1)
                           Index Searches: 1
                           Buffers: shared hit=3
               ->  Nested Loop  (cost=12.55..4721.80 rows=44 width=1568) (actual time=0.012..24.113 rows=6394.00 loops=1)
                     Buffers: shared hit=74185
                     ->  Hash Join  (cost=12.26..4606.54 rows=222 width=24) (actual time=0.008..7.460 rows=31964.00 loops=1)
                           Hash Cond: (r.version_id = v.id)
                           Buffers: shared hit=3863
                           ->  Seq Scan on records r  (cost=0.00..4487.00 rows=39928 width=40) (actual time=0.002..4.523 rows=40068.00 loops=1)
                                 Filter: (split = 'train'::text)
                                 Rows Removed by Filter: 9932
                                 Buffers: shared hit=3862
                           ->  Hash  (cost=12.25..12.25 rows=1 width=16) (actual time=0.003..0.003 rows=1.00 loops=1)
                                 Buckets: 1024  Batches: 1  Memory Usage: 9kB
                                 Buffers: shared hit=1
                                 ->  Seq Scan on dataset_versions v  (cost=0.00..12.25 rows=1 width=16) (actual time=0.001..0.002 rows=1.00 loops=1)
                                       Filter: (version_key = 'v1'::text)
                                       Rows Removed by Filter: 1
                                       Buffers: shared hit=1
                     ->  Index Scan using uq_embeddings_record_id_embedding_model on embeddings e  (cost=0.29..0.51 rows=1 width=1552) (actual time=0.000..0.000 rows=0.20 loops=31964)
                           Index Cond: (record_id = r.id)
                           Index Searches: 31964
                           Buffers: shared hit=70322
 Planning:
   Buffers: shared hit=104
 Planning Time: 0.451 ms
 Execution Time: 26.690 ms
```

- План: `Limit` → `top-N heapsort` (26kB) → `Nested Loop`:
  - внешняя часть — `Hash Join`: `Seq Scan records` (Filter `split='train'`: 40068 строк
    по всем версиям, `Rows Removed by Filter: 9932`) + dataset_versions (v1)
    → 31964 записи;
  - внутренняя — `Index Scan uq_embeddings_record_id_embedding_model`
    (`Index Searches: 31964`, Buffers: 70322) — эмбеддинг нашёлся у 6394 из 31964
    записей (эмбеддинги есть только у 10000 из 50000 записей).
- **HNSW не используется**: при selektivном фильтре (v1+train ≈ 64% таблицы) ANN
  с пост-фильтром не гарантирует ровно K ответов после фильтрации, а планировщик
  считает точный поиск предсказуемее. Большинство Buffers (70322 из 74191) — от
  31964 проб в embeddings.
- Planning Time: 0.451 ms; **Execution Time: 26.690 ms** (холодный прогон — 169.4 мс),
  Buffers: shared hit=74191.

### 3b. ANN без фильтров — форма со скалярным подзапросом (HNSW)

```text
 Limit  (cost=552.11..569.81 rows=10 width=24) (actual time=0.402..0.407 rows=10.00 loops=1)
   Buffers: shared hit=991
   InitPlan 1
     ->  Limit  (cost=0.29..0.51 rows=1 width=1552) (actual time=0.007..0.007 rows=1.00 loops=1)
           Buffers: shared hit=3
           ->  Index Scan using pk_embeddings on embeddings  (cost=0.29..2273.28 rows=10000 width=1552) (actual time=0.006..0.006 rows=1.00 loops=1)
                 Index Searches: 1
                 Buffers: shared hit=3
   InitPlan 2
     ->  Limit  (cost=0.29..0.51 rows=1 width=1552) (actual time=0.005..0.005 rows=1.00 loops=1)
           Buffers: shared hit=3
           ->  Index Scan using pk_embeddings on embeddings embeddings_1  (cost=0.29..2273.28 rows=10000 width=1552) (actual time=0.005..0.005 rows=1.00 loops=1)
                 Index Searches: 1
                 Buffers: shared hit=3
   ->  Index Scan using ix_embeddings_embedding_hnsw on embeddings e  (cost=551.08..18254.00 rows=10000 width=24) (actual time=0.401..0.406 rows=10.00 loops=1)
         Order By: (embedding <=> (InitPlan 2).col1)
         Index Searches: 1
         Buffers: shared hit=991
 Planning:
   Buffers: shared hit=1
 Planning Time: 0.057 ms
 Execution Time: 0.428 ms
```

- `InitPlan 1/2` — вектор запроса (первый эмбеддинг по id): pk_embeddings, 1 строка,
  по 3 буфера.
- `Index Scan ix_embeddings_embedding_hnsw`, `Order By: (embedding <=> (InitPlan 2).col1)`,
  `Index Searches: 1`, Buffers: shared hit=991 — обход графа, а не полный скан.
- Planning Time: 0.057 ms; **Execution Time: 0.428 ms** (холодный прогон — ~5.9 мс).

**Деталь pgvector (форма запроса решает).** Тот же top-10 в форме CTE+JOIN
(`JOIN q ON TRUE` вместо скалярного подзапроса) HNSW не активирует — выражение
расстояния зависит от join-колонки и не выталкивается в индекс:

```text
 Limit  (cost=2491.62..2491.64 rows=10 width=24) (actual time=4.782..4.783 rows=10.00 loops=1)
   Buffers: shared hit=2003
   ->  Sort  (cost=2491.62..2516.62 rows=10000 width=24) (actual time=4.782..4.782 rows=10.00 loops=1)
         Sort Key: ((e.embedding <=> embeddings.embedding))
         Sort Method: top-N heapsort  Memory: 26kB
         Buffers: shared hit=2003
         ->  Nested Loop  (cost=0.29..2275.52 rows=10000 width=24) (actual time=0.006..4.210 rows=10000.00 loops=1)
               Buffers: shared hit=2003
               ->  Limit  (cost=0.29..0.51 rows=1 width=1552) (actual time=0.004..0.005 rows=1.00 loops=1)
                     Buffers: shared hit=3
                     ->  Index Scan using pk_embeddings on embeddings  (cost=0.29..2273.28 rows=10000 width=1552) (actual time=0.004..0.004 rows=1.00 loops=1)
                           Index Searches: 1
                           Buffers: shared hit=3
               ->  Seq Scan on embeddings e  (cost=0.00..2100.00 rows=10000 width=1552) (actual time=0.001..1.507 rows=10000.00 loops=1)
                     Buffers: shared hit=2000
 Planning Time: 0.032 ms
 Execution Time: 4.790 ms
```

— `Seq Scan` по embeddings (10000 строк) + top-N heapsort, Execution Time 4.790 ms.
Для активации HNSW расстояние в ORDER BY должно быть вычислимо до скана: скалярный
подзапрос или bind-параметр. API `POST /search/similar` передаёт вектор как `$1::vector`
(handlers.go) — расстояние есть константа, индекс доступен планировщику так же, как
в 3b; фактический выбор плана зависит от селективности фильтров (при сильном фильтре,
как в 3a, планировщик выберет точный поиск).

**Сравнение сортировки (3a vs 3b).** Top-1 совпадает — similarity 1 (сам вектор
запроса, запись 50106 / EV-0000004 / v1 / train). Далее порядок по similarity
совпадает; ANN top-10 без фильтров — это точный top-10 плюс запись 98796
(EV-0008694, **v2**, train, similarity 0.9614934634717305), вставленная на 4-е место:
её отсекает фильтр v1+train, а из top-10 выпадает EV-0024079 (0.9602211690080863).
Т.е. фильтры обрезают ANN-порядок, не изменяя его. Точный поиск даёт 100% recall
по определению; HNSW — приближённый, recall@K и настройка ef_search — фаза 5 (ТЗ §13).

Справка — что за записи в ANN top-10 (record_id → версия/split):

```text
  id   | external_key | version_key | split 
-------+--------------+-------------+-------
 50106 | EV-0000004   | v1          | train
 50826 | EV-0000724   | v1          | train
 53076 | EV-0002974   | v1          | train
 53706 | EV-0003604   | v1          | train
 63076 | EV-0012974   | v1          | train
 69776 | EV-0019674   | v1          | train
 76791 | EV-0026689   | v1          | train
 85796 | EV-0035694   | v1          | train
 87016 | EV-0036914   | v1          | train
 98796 | EV-0008694   | v2          | train
```

---

## Диагностика и принципы

- Диагностический прогон с `SET enable_seqscan=off` на форме CTE+JOIN без фильтров:
  планировщика принудили к HNSW-скану, но **Execution Time 227.845 ms**
  (против 4.790 ms при дефолтном Seq Scan + top-N) — при join-зависимом ORDER BY
  индекс не способен обеспечить порядок, и скан вырождается в полный обход графа.
  Наглядный пример ТП §8: отключение типов сканирования делает план «красивым»,
  но медленнее. Прогон диагностический, в поставку не входит.
- HNSW-индекс существует с фазы 1 (миграция) — в фазе 4 он **не создавался и не
  удалялся**, все планы получены при настройках по умолчанию.
- Числа с dev-БД (50k записей); на продакшн-объёмах картина смещается в сторону
  индексов: курсорная пагинация — всегда индекс (2a), точный векторный поиск с
  сильными фильтрами дорожает — здесь и появляется фаза 5 (ef_search/recall@K,
  возможно частичные индексы).