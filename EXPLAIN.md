# Планы аналитических запросов DataHub

10 декабря 2026 года на свежем импорте `mlops_incidents` выполнены шесть запросов из [queries.sql](queries.sql). Для каждого зафиксирован один `EXPLAIN (ANALYZE, BUFFERS)` после прогрева теми же запросами. В таблице приведены время выполнения на сервере и счётчики верхнего узла плана. `shared hit` учитывает повторные обращения к одному блоку. Все шесть планов показали ноль прочитанных shared-блоков.

| Запрос | Строк результата | Время, мс | Shared hit | Временные блоки, чтение / запись |
|---|---:|---:|---:|---:|
| Q1. Доля размеченных записей | 6 | 60,445 | 200 652 | 0 / 0 |
| Q2. Канонические метки | 36 | 59,604 | 135 659 | 0 / 0 |
| Q2b. Конфликтующие метки | 2 | 52,576 | 135 657 | 0 / 0 |
| Q3. Изменения между версиями | 1 | 68,641 | 7 796 | 1260 / 420 |
| Q4. Две страницы по курсору | 200 | 26,665 | 7 491 | 0 / 0 |
| Q5. Точный и приближённый поиск | 20 | 19,609 | 6 937 | 0 / 0 |

## Условия измерения

- Apple M4 Max, 16 ядер, 48 GiB памяти, macOS 27.2.1. Docker Desktop предоставил Linux VM 16 CPU и 7,75 GiB памяти, архитектура aarch64.
- PostgreSQL 18.7 (Debian), pgvector 1.0.0, миграция 5. Генератор с seed 42 дал 50 000 записей, 35 360 аннотаций и 10 000 эмбеддингов размерности 384. Опубликованная `v1` содержит 40 000 записей, черновая `v2` — 10 000.
- Размер блока 8 KiB, `shared_buffers = 128 MB`, `work_mem = 4 MB`, `maintenance_work_mem = 64 MB`, `effective_cache_size = 4 GB`. Стоимость последовательного чтения страницы равна 1, случайного — 4 (`seq_page_cost` и `random_page_cost`). `jit = on`, `max_parallel_workers_per_gather = 2`.
- `hnsw.ef_search = 40`, `hnsw.iterative_scan = strict_order`, `hnsw.max_scan_tuples = 20000`, `hnsw.scan_mem_multiplier = 1`. После импорта выполнен `VACUUM (ANALYZE)`. Планировщик использовал штатные настройки образа.

## Воспроизведение

Команды выполняются из корня проекта в Bash. В каталоге `data` нужен канонический набор из `make data`. Команды создают временную базу на свободном порту localhost. В первом проходе можно убрать перенаправление в `/dev/null`, чтобы увидеть результаты самих запросов. Во втором проходе `awk` добавляет директиву EXPLAIN перед первым оператором каждой секции. Подстановка ключа датасета и текст SQL берутся из того же файла.

```bash
(
  set -euo pipefail
  plan_instance="datahub-plans-$$"
  plan_image="pgvector/pgvector@sha256:63e9cea029fb69c2afb405eadc3e39e40d0619028d7745d203c04fd3352d3f2d"
  docker run --rm -d --name "$plan_instance" -p 127.0.0.1::5432 \
    -e POSTGRES_DB=datahub_plans -e POSTGRES_HOST_AUTH_METHOD=trust "$plan_image" >/dev/null
  trap 'docker stop "$plan_instance" >/dev/null' EXIT
  until docker exec "$plan_instance" pg_isready -qh 127.0.0.1 -U postgres -d datahub_plans; do sleep 1; done
  endpoint=$(docker port "$plan_instance" 5432/tcp)
  export DATABASE_URL="postgresql://postgres@${endpoint}/datahub_plans?sslmode=disable"
  go run ./cmd/datahub migrate
  go run ./cmd/datahub import --data ./data
  psql -X -qw "$DATABASE_URL" -v ON_ERROR_STOP=1 -c 'VACUUM (ANALYZE)'
  psql -X -qwAt "$DATABASE_URL" -f queries.sql >/dev/null
  awk '
    /^-- Query [1-5]b?\./ { number = $3; sub(/\.$/, "", number); pending = 1 }
    pending && /^(SELECT|WITH) / {
      print "\\echo Q" number
      print "EXPLAIN (ANALYZE, BUFFERS)"
      pending = 0
    }
    { print }
  ' queries.sql | psql -X -qwAt "$DATABASE_URL"
)
```

## Q1. Доля размеченных записей

Из 50 000 записей у 35 000 есть хотя бы одна аннотация. Для `v1/train` это 22 399 из 31 964 (70,08 %). Составной индекс записей позволил прочитать обе версии без обращений к таблице (`Heap Fetches: 0`). Затем `GroupAggregate` сформировал шесть групп.

В этом плане PostgreSQL вычислил `EXISTS` отдельно для числителя доли и для столбца количества. Два узла `Index Only Scan` по `ix_annotations_record_id` выполнили по 50 000 поисков. Этим объясняется высокий `shared hit` при небольшом результате. Каждая запись учитывается один раз, включая записи с несколькими аннотациями.

<details>
<summary>Полный план 1</summary>

```text
GroupAggregate  (cost=3388.47..438776.58 rows=6 width=56) (actual time=14.735..52.855 rows=6.00 loops=1)
  Group Key: v.version_key, r.split
  Buffers: shared hit=200652
  ->  Incremental Sort  (cost=3388.47..7401.44 rows=50000 width=16) (actual time=11.327..14.600 rows=50000.00 loops=1)
        Sort Key: v.version_key, r.split
        Presorted Key: v.version_key
        Full-sort Groups: 2  Sort Method: quicksort  Average Memory: 27kB  Peak Memory: 27kB
        Pre-sorted Groups: 2  Sort Method: quicksort  Average Memory: 3036kB  Peak Memory: 3036kB
        Buffers: shared hit=650
        ->  Nested Loop  (cost=0.54..3123.99 rows=50000 width=16) (actual time=3.788..9.482 rows=50000.00 loops=1)
              Buffers: shared hit=647
              ->  Index Scan using uq_dataset_versions_dataset_id_version_key on dataset_versions v  (cost=0.13..12.16 rows=2 width=19) (actual time=0.003..0.005 rows=2.00 loops=1)
                    Index Cond: (dataset_id = 'c93743ee-a6a1-474b-b072-8db6dedd0368'::uuid)
                    Index Searches: 1
                    Buffers: shared hit=2
              ->  Index Only Scan using ix_records_version_split_cursor on records r  (cost=0.41..1305.91 rows=25000 width=29) (actual time=0.018..1.836 rows=25000.00 loops=2)
                    Index Cond: (version_id = v.id)
                    Heap Fetches: 0
                    Index Searches: 2
                    Buffers: shared hit=645
  SubPlan 1
    ->  Index Only Scan using ix_annotations_record_id on annotations a  (cost=0.29..4.31 rows=1 width=0) (actual time=0.000..0.000 rows=0.70 loops=50000)
          Index Cond: (record_id = r.id)
          Heap Fetches: 0
          Index Searches: 50000
          Buffers: shared hit=100001
  SubPlan 3
    ->  Index Only Scan using ix_annotations_record_id on annotations a_1  (cost=0.29..4.31 rows=1 width=0) (actual time=0.000..0.000 rows=0.70 loops=50000)
          Index Cond: (record_id = r.id)
          Heap Fetches: 0
          Index Searches: 50000
          Buffers: shared hit=100001
Planning:
  Buffers: shared hit=370
Planning Time: 0.369 ms
JIT:
  Functions: 17
  Options: Inlining false, Optimization false, Expressions true, Deforming true
  Timing: Generation 0.324 ms (Deform 0.067 ms), Inlining 0.000 ms, Optimization 0.149 ms, Emission 3.624 ms, Total 4.098 ms
Execution Time: 60.445 ms
```

</details>

## Q2. Канонические метки

Для каждой записи вложенный запрос ищет аннотации по `record_id`, оставляет тип `label` и автора `annotator_a`, упорядочивает по `annotation_key` и берёт первую метку. Для 50 000 исходных записей индекс аннотаций использован 50 000 раз. До `HashAggregate` дошли 35 000 размеченных записей, результат содержит 36 комбинаций версии, split и класса. Самый частый класс в `v1/train` — `inference_latency`, 6 938 записей.

<details>
<summary>Полный план 2</summary>

```text
Sort  (cost=421112.99..421113.01 rows=6 width=48) (actual time=59.232..59.234 rows=36.00 loops=1)
  Sort Key: v.version_key, r.split, (count(*)) DESC, canonical.label
  Sort Method: quicksort  Memory: 26kB
  Buffers: shared hit=135659
  ->  HashAggregate  (cost=421112.86..421112.92 rows=6 width=48) (actual time=59.213..59.216 rows=36.00 loops=1)
        Group Key: v.version_key, r.split, canonical.label
        Batches: 1  Memory Usage: 40kB
        Buffers: shared hit=135656
        ->  Nested Loop  (cost=8.74..420612.86 rows=50000 width=40) (actual time=4.457..54.864 rows=35000.00 loops=1)
              Buffers: shared hit=135656
              ->  Nested Loop  (cost=0.41..3112.86 rows=50000 width=16) (actual time=4.438..9.398 rows=50000.00 loops=1)
                    Buffers: shared hit=646
                    ->  Seq Scan on dataset_versions v  (cost=0.00..1.02 rows=2 width=19) (actual time=4.427..4.429 rows=2.00 loops=1)
                          Filter: (dataset_id = 'c93743ee-a6a1-474b-b072-8db6dedd0368'::uuid)
                          Buffers: shared hit=1
                    ->  Index Only Scan using ix_records_version_split_cursor on records r  (cost=0.41..1305.91 rows=25000 width=29) (actual time=0.004..1.396 rows=25000.00 loops=2)
                          Index Cond: (version_id = v.id)
                          Heap Fetches: 0
                          Index Searches: 2
                          Buffers: shared hit=645
              ->  Subquery Scan on canonical  (cost=8.32..8.34 rows=1 width=32) (actual time=0.001..0.001 rows=0.70 loops=50000)
                    Filter: (canonical.label IS NOT NULL)
                    Buffers: shared hit=135010
                    ->  Limit  (cost=8.32..8.33 rows=1 width=64) (actual time=0.001..0.001 rows=0.70 loops=50000)
                          Buffers: shared hit=135010
                          ->  Sort  (cost=8.32..8.33 rows=1 width=64) (actual time=0.001..0.001 rows=0.70 loops=50000)
                                Sort Key: a.annotation_key
                                Sort Method: quicksort  Memory: 25kB
                                Buffers: shared hit=135010
                                ->  Index Scan using ix_annotations_record_id on annotations a  (cost=0.29..8.31 rows=1 width=64) (actual time=0.000..0.000 rows=0.70 loops=50000)
                                      Index Cond: (record_id = r.id)
                                      Filter: ((annotator = 'annotator_a'::text) AND (annotation_type = 'label'::text))
                                      Rows Removed by Filter: 0
                                      Index Searches: 50000
                                      Buffers: shared hit=135010
Planning:
  Buffers: shared hit=25
Planning Time: 0.144 ms
JIT:
  Functions: 25
  Options: Inlining false, Optimization false, Expressions true, Deforming true
  Timing: Generation 0.322 ms (Deform 0.119 ms), Inlining 0.000 ms, Optimization 0.178 ms, Emission 4.263 ms, Total 4.764 ms
Execution Time: 59.604 ms
```

</details>

## Q2b. Конфликтующие метки

У 166 записей в `v1` и у 40 в `v2` нашлось несколько различных значений метки. Подзапрос по `ix_annotations_record_id` группирует значения каждой записи через `count(DISTINCT ...)` и пропускает дальше 206 записей. `GroupAggregate` считает их по версиям.

<details>
<summary>Полный план 2b</summary>

```text
GroupAggregate  (cost=0.54..419999.01 rows=2 width=11) (actual time=42.452..52.254 rows=2.00 loops=1)
  Group Key: v.version_key
  Buffers: shared hit=135657
  ->  Nested Loop  (cost=0.54..419915.65 rows=16667 width=3) (actual time=3.428..52.219 rows=206.00 loops=1)
        Buffers: shared hit=135657
        ->  Index Scan using uq_dataset_versions_dataset_id_version_key on dataset_versions v  (cost=0.13..12.16 rows=2 width=19) (actual time=0.002..0.003 rows=2.00 loops=1)
              Index Cond: (dataset_id = 'c93743ee-a6a1-474b-b072-8db6dedd0368'::uuid)
              Index Searches: 1
              Buffers: shared hit=2
        ->  Index Only Scan using ix_records_version_split_cursor on records r  (cost=0.41..209868.41 rows=8333 width=16) (actual time=0.237..24.592 rows=103.00 loops=2)
              Index Cond: (version_id = v.id)
              Filter: ((SubPlan 1) > 1)
              Rows Removed by Filter: 24897
              Heap Fetches: 0
              Index Searches: 2
              Buffers: shared hit=135655
              SubPlan 1
                ->  Aggregate  (cost=8.33..8.34 rows=1 width=8) (actual time=0.001..0.001 rows=1.00 loops=50000)
                      Buffers: shared hit=135010
                      ->  Sort  (cost=8.32..8.32 rows=1 width=31) (actual time=0.001..0.001 rows=0.71 loops=50000)
                            Sort Key: ((a.value ->> 'label'::text))
                            Sort Method: quicksort  Memory: 25kB
                            Buffers: shared hit=135010
                            ->  Index Scan using ix_annotations_record_id on annotations a  (cost=0.29..8.31 rows=1 width=31) (actual time=0.000..0.000 rows=0.71 loops=50000)
                                  Index Cond: (record_id = r.id)
                                  Filter: (annotation_type = 'label'::text)
                                  Index Searches: 50000
                                  Buffers: shared hit=135010
Planning:
  Buffers: shared hit=12
Planning Time: 0.114 ms
JIT:
  Functions: 20
  Options: Inlining false, Optimization false, Expressions true, Deforming true
  Timing: Generation 0.274 ms (Deform 0.083 ms), Inlining 0.000 ms, Optimization 0.168 ms, Emission 2.867 ms, Total 3.309 ms
Execution Time: 52.576 ms
```

</details>

## Q3. Изменения между версиями

По общему `external_key` обнаружены 10 000 изменённых записей, ещё 30 000 ключей `v1` отсутствуют в `v2`. Число новых и неизменённых записей равно нулю. Последовательные сканирования выделили 40 000 и 10 000 строк версий. Для проверки присутствия ключей план построил хешированные подзапросы, для сравнения содержимого — два `Hash Join`.

Для сравнения содержимого обе версии приводят SHA-256 к нижнему регистру. При `work_mem = 4 MB` материализация `v1` использовала диск. Временные файлы дали 1 260 прочитанных и 420 записанных блоков. Оба хеш-соединения уместились в памяти (`Batches: 1`). Страницы самих таблиц и индексов PostgreSQL нашёл в буферном кэше.

<details>
<summary>Полный план 3</summary>

```text
Result  (cost=15072.86..15072.87 rows=1 width=32) (actual time=67.905..67.910 rows=1.00 loops=1)
  Buffers: shared hit=7796, temp read=1260 written=420
  CTE v1
    ->  Seq Scan on records  (cost=1.03..4648.03 rows=25000 width=43) (actual time=0.010..27.374 rows=40000.00 loops=1)
          Filter: (version_id = (InitPlan 1).col1)
          Rows Removed by Filter: 10000
          Buffers: shared hit=3898
          InitPlan 1
            ->  Seq Scan on dataset_versions  (cost=0.00..1.03 rows=1 width=16) (actual time=0.003..0.004 rows=1.00 loops=1)
                  Filter: ((dataset_id = '11e491f7-7027-458e-8fa4-564715dd6712'::uuid) AND (version_key = 'v1'::text))
                  Rows Removed by Filter: 1
                  Buffers: shared hit=1
  CTE v2
    ->  Seq Scan on records records_1  (cost=1.03..4648.03 rows=25000 width=43) (actual time=0.273..9.430 rows=10000.00 loops=1)
          Filter: (version_id = (InitPlan 3).col1)
          Rows Removed by Filter: 40000
          Buffers: shared hit=3898
          InitPlan 3
            ->  Seq Scan on dataset_versions dataset_versions_1  (cost=0.00..1.03 rows=1 width=16) (actual time=0.006..0.007 rows=1.00 loops=1)
                  Filter: ((dataset_id = '11e491f7-7027-458e-8fa4-564715dd6712'::uuid) AND (version_key = 'v2'::text))
                  Rows Removed by Filter: 1
                  Buffers: shared hit=1
  InitPlan 6
    ->  Aggregate  (cost=1156.25..1156.26 rows=1 width=8) (actual time=50.977..50.978 rows=1.00 loops=1)
          Buffers: shared hit=7796, temp written=419
          ->  CTE Scan on v2  (cost=562.50..1125.00 rows=12500 width=0) (actual time=50.975..50.976 rows=0.00 loops=1)
                Filter: (NOT (ANY (external_key = (hashed SubPlan 5).col1)))
                Rows Removed by Filter: 10000
                Storage: Memory  Maximum Storage: 1144kB
                Buffers: shared hit=7796, temp written=419
                SubPlan 5
                  ->  CTE Scan on v1  (cost=0.00..500.00 rows=25000 width=32) (actual time=0.011..34.083 rows=40000.00 loops=1)
                        Storage: Disk  Maximum Storage: 4096kB
                        Buffers: shared hit=3898, temp written=419
  InitPlan 8
    ->  Aggregate  (cost=1156.25..1156.26 rows=1 width=8) (actual time=5.502..5.503 rows=1.00 loops=1)
          Buffers: temp read=420 written=1
          ->  CTE Scan on v1 v1_1  (cost=562.50..1125.00 rows=12500 width=0) (actual time=2.056..4.789 rows=30000.00 loops=1)
                Filter: (NOT (ANY (external_key = (hashed SubPlan 7).col1)))
                Rows Removed by Filter: 10000
                Storage: Disk  Maximum Storage: 4096kB
                Buffers: temp read=420 written=1
                SubPlan 7
                  ->  CTE Scan on v2 v2_1  (cost=0.00..500.00 rows=25000 width=32) (actual time=0.000..0.342 rows=10000.00 loops=1)
                        Storage: Memory  Maximum Storage: 1144kB
  InitPlan 9
    ->  Aggregate  (cost=1899.70..1899.71 rows=1 width=8) (actual time=5.690..5.691 rows=1.00 loops=1)
          Buffers: temp read=420
          ->  Hash Join  (cost=812.50..1817.80 rows=32760 width=0) (actual time=1.123..5.416 rows=10000.00 loops=1)
                Hash Cond: (v1_2.external_key = v2_2.external_key)
                Join Filter: (v1_2.content_hash <> v2_2.content_hash)
                Buffers: temp read=420
                ->  CTE Scan on v1 v1_2  (cost=0.00..500.00 rows=25000 width=64) (actual time=0.001..1.848 rows=40000.00 loops=1)
                      Storage: Disk  Maximum Storage: 4096kB
                      Buffers: temp read=420
                ->  Hash  (cost=500.00..500.00 rows=25000 width=64) (actual time=1.046..1.047 rows=10000.00 loops=1)
                      Buckets: 32768  Batches: 1  Memory Usage: 1311kB
                      ->  CTE Scan on v2 v2_2  (cost=0.00..500.00 rows=25000 width=64) (actual time=0.001..0.321 rows=10000.00 loops=1)
                            Storage: Memory  Maximum Storage: 1144kB
  InitPlan 10
    ->  Aggregate  (cost=1564.56..1564.57 rows=1 width=8) (actual time=5.727..5.727 rows=1.00 loops=1)
          Buffers: temp read=420
          ->  Hash Join  (cost=875.00..1564.15 rows=165 width=0) (actual time=5.726..5.726 rows=0.00 loops=1)
                Hash Cond: ((v1_3.external_key = v2_3.external_key) AND (v1_3.content_hash = v2_3.content_hash))
                Buffers: temp read=420
                ->  CTE Scan on v1 v1_3  (cost=0.00..500.00 rows=25000 width=64) (actual time=0.001..1.565 rows=40000.00 loops=1)
                      Storage: Disk  Maximum Storage: 4096kB
                      Buffers: temp read=420
                ->  Hash  (cost=500.00..500.00 rows=25000 width=64) (actual time=1.431..1.431 rows=10000.00 loops=1)
                      Buckets: 32768  Batches: 1  Memory Usage: 1311kB
                      ->  CTE Scan on v2 v2_3  (cost=0.00..500.00 rows=25000 width=64) (actual time=0.000..0.325 rows=10000.00 loops=1)
                            Storage: Memory  Maximum Storage: 1144kB
Planning:
  Buffers: shared hit=300
Planning Time: 0.777 ms
Execution Time: 68.641 ms
```

</details>

## Q4. Две страницы по курсору

Обе страницы вычисляются в одном снимке данных. Каждая вернула по 100 строк, среди 200 идентификаторов повторов нет. Последняя запись первой страницы — `EV-0039900` (ID 39901), следующая — `EV-0039899` (ID 39900). У них одинаковый `created_at`. Строгая граница по паре `(created_at, id)` сохраняет порядок внутри пакета с общей меткой времени.

Для первой страницы сервер прочёл 40 000 записей `v1` последовательным сканированием и выбрал 100 через `top-N heapsort`. Курсор второй страницы попал в условие `Bitmap Index Scan` по `ix_records_version_split_cursor`. Индекс вернул 39 900 позиций, последовали `Bitmap Heap Scan` и ещё одна сортировка. В этом запросе split свободен. В индексе `(version_id, split, created_at DESC, id DESC)` разные split образуют отдельные диапазоны, поэтому выбранный план сортирует результат по общему времени. При фиксированном split индекс может отдать записи в требуемом порядке. Глубокий `OFFSET` требует пропустить все предшествующие строки. Курсор задаёт границу по значениям ключа.

<details>
<summary>Полный план 4</summary>

```text
Sort  (cost=10357.57..10358.07 rows=200 width=82) (actual time=26.633..26.639 rows=200.00 loops=1)
  Sort Key: (1), first_page.created_at DESC, first_page.id DESC
  Sort Method: quicksort  Memory: 39kB
  Buffers: shared hit=7491
  CTE version
    ->  Seq Scan on dataset_versions  (cost=0.00..1.03 rows=1 width=16) (actual time=0.002..0.002 rows=1.00 loops=1)
          Filter: ((dataset_id = 'c93743ee-a6a1-474b-b072-8db6dedd0368'::uuid) AND (version_key = 'v1'::text))
          Rows Removed by Filter: 1
          Buffers: shared hit=1
  CTE first_page
    ->  Limit  (cost=5477.50..5477.75 rows=100 width=44) (actual time=13.756..13.762 rows=100.00 loops=1)
          Buffers: shared hit=3898
          InitPlan 2
            ->  CTE Scan on version  (cost=0.00..0.02 rows=1 width=16) (actual time=0.002..0.002 rows=1.00 loops=1)
                  Storage: Memory  Maximum Storage: 17kB
                  Buffers: shared hit=1
          ->  Sort  (cost=5477.48..5539.98 rows=25000 width=44) (actual time=13.755..13.757 rows=100.00 loops=1)
                Sort Key: records_1.created_at DESC, records_1.id DESC
                Sort Method: top-N heapsort  Memory: 39kB
                Buffers: shared hit=3898
                ->  Seq Scan on records records_1  (cost=0.00..4522.00 rows=25000 width=44) (actual time=0.005..6.428 rows=40000.00 loops=1)
                      Filter: (version_id = (InitPlan 2).col1)
                      Rows Removed by Filter: 10000
                      Buffers: shared hit=3898
  ->  Append  (cost=0.00..4871.14 rows=200 width=82) (actual time=13.759..26.609 rows=200.00 loops=1)
        Buffers: shared hit=7485
        ->  CTE Scan on first_page  (cost=0.00..2.00 rows=100 width=116) (actual time=13.758..13.771 rows=100.00 loops=1)
              Storage: Memory  Maximum Storage: 24kB
              Buffers: shared hit=3898
        ->  Subquery Scan on next_page  (cost=4866.89..4868.14 rows=100 width=48) (actual time=12.819..12.831 rows=100.00 loops=1)
              Buffers: shared hit=3587
              ->  Limit  (cost=4866.89..4867.14 rows=100 width=44) (actual time=12.818..12.825 rows=100.00 loops=1)
                    Buffers: shared hit=3587
                    InitPlan 4
                      ->  CTE Scan on version version_1  (cost=0.00..0.02 rows=1 width=16) (actual time=0.001..0.001 rows=1.00 loops=1)
                            Storage: Memory  Maximum Storage: 17kB
                    InitPlan 5
                      ->  Limit  (cost=2.50..2.50 rows=1 width=16) (actual time=0.010..0.010 rows=1.00 loops=1)
                            ->  Sort  (cost=2.50..2.75 rows=100 width=16) (actual time=0.010..0.010 rows=1.00 loops=1)
                                  Sort Key: first_page_1.created_at, first_page_1.id
                                  Sort Method: top-N heapsort  Memory: 25kB
                                  ->  CTE Scan on first_page first_page_1  (cost=0.00..2.00 rows=100 width=16) (actual time=0.000..0.004 rows=100.00 loops=1)
                                        Storage: Memory  Maximum Storage: 24kB
                    ->  Sort  (cost=4864.37..4885.20 rows=8333 width=44) (actual time=12.817..12.820 rows=100.00 loops=1)
                          Sort Key: records.created_at DESC, records.id DESC
                          Sort Method: top-N heapsort  Memory: 39kB
                          Buffers: shared hit=3587
                          ->  Bitmap Heap Scan on records  (cost=503.06..4545.89 rows=8333 width=44) (actual time=1.379..5.589 rows=39900.00 loops=1)
                                Recheck Cond: ((version_id = (InitPlan 4).col1) AND (ROW(created_at, id) < ROW((InitPlan 5).col1, (InitPlan 5).col2)))
                                Heap Blocks: exact=3070
                                Buffers: shared hit=3587
                                ->  Bitmap Index Scan on ix_records_version_split_cursor  (cost=0.00..500.98 rows=8333 width=0) (actual time=1.172..1.172 rows=39900.00 loops=1)
                                      Index Cond: ((version_id = (InitPlan 4).col1) AND (ROW(created_at, id) < ROW((InitPlan 5).col1, (InitPlan 5).col2)))
                                      Index Searches: 1
                                      Buffers: shared hit=517
Planning:
  Buffers: shared hit=22
Planning Time: 0.113 ms
Execution Time: 26.665 ms
```

</details>

## Q5. Точный и приближённый поиск

Обе ветки используют один вектор запроса из `mlops_incidents/v1/train` и одну модель. В точной ветке `Seq Scan` нашёл 31 964 записи версии и split, а `Hash Join` со строками модели дал 6 394 эмбеддинга. Запрос исключает векторы с неопределённым расстоянием до себя или до запроса. Для выбора десяти ближайших сервер применил `top-N heapsort`. Узел `exact_top` завершился за 18,582 мс, `shared hit = 5904`.

Во второй ветке PostgreSQL выбрал `Index Scan using ix_embeddings_embedding_hnsw`. Сканирование графа передало 12 кандидатов, соединение по первичному ключу записей проверило версию и split и вернуло десять подходящих. Узел `ann_top` завершился за 0,841 мс, `shared hit = 1027`. Это времена двух частей одного запроса. Для редких сочетаний версии и split HNSW может исчерпать бюджет обхода раньше, чем найдёт K совпадений. Здесь установлен `hnsw.max_scan_tuples = 20000`.

Для этого вектора совпали идентификаторы, значения similarity и порядок всех десяти записей. Recall@10 равен 1,0 для одного запроса. Значения для серии запросов на корпусе 100 000 векторов приведены отдельно. [BENCH.md](BENCH.md)

| Место | external_key в обеих ветках | Cosine similarity |
|---:|---|---:|
| 1 | `EV-0000004` | 1 |
| 2 | `EV-0036914` | 0.9629016805559902 |
| 3 | `EV-0026689` | 0.9617324758092312 |
| 4 | `EV-0000724` | 0.9611029957738927 |
| 5 | `EV-0012974` | 0.9610383200954895 |
| 6 | `EV-0003604` | 0.9608547377841101 |
| 7 | `EV-0019674` | 0.9606080961046228 |
| 8 | `EV-0035694` | 0.9605450320406272 |
| 9 | `EV-0002974` | 0.9604005503773858 |
| 10 | `EV-0024079` | 0.9602211690080863 |

<details>
<summary>Полный план 5</summary>

```text
Sort  (cost=7975.71..7975.76 rows=20 width=88) (actual time=19.443..19.451 rows=20.00 loops=1)
  Sort Key: ('exact'::text) DESC, (('1'::double precision - exact_top.distance)) DESC, exact_top.id
  Sort Method: quicksort  Memory: 26kB
  Buffers: shared hit=6937
  CTE version
    ->  Seq Scan on dataset_versions  (cost=0.00..1.03 rows=1 width=16) (actual time=0.005..0.005 rows=1.00 loops=1)
          Filter: ((dataset_id = '11e491f7-7027-458e-8fa4-564715dd6712'::uuid) AND (version_key = 'v1'::text))
          Rows Removed by Filter: 1
          Buffers: shared hit=1
  CTE reference
    ->  Limit  (cost=0.59..6.01 rows=1 width=1571) (actual time=0.022..0.023 rows=1.00 loops=1)
          Buffers: shared hit=7
          InitPlan 2
            ->  CTE Scan on version  (cost=0.00..0.02 rows=1 width=16) (actual time=0.005..0.006 rows=1.00 loops=1)
                  Storage: Memory  Maximum Storage: 17kB
                  Buffers: shared hit=1
          ->  Nested Loop  (cost=0.57..21576.66 rows=3983 width=1571) (actual time=0.022..0.023 rows=1.00 loops=1)
                Buffers: shared hit=7
                ->  Index Scan using pk_embeddings on embeddings e_1  (cost=0.29..2323.28 rows=9950 width=1579) (actual time=0.012..0.012 rows=1.00 loops=1)
                      Filter: ((embedding <=> embedding) <> 'NaN'::double precision)
                      Index Searches: 1
                      Buffers: shared hit=3
                ->  Index Scan using pk_records on records r_1  (cost=0.29..1.94 rows=1 width=8) (actual time=0.009..0.009 rows=1.00 loops=1)
                      Index Cond: (id = e_1.record_id)
                      Filter: ((version_id = (InitPlan 2).col1) AND (split = 'train'::text))
                      Index Searches: 1
                      Buffers: shared hit=4
  CTE exact_distances
    ->  Hash Join  (cost=4897.26..7158.15 rows=3963 width=32) (actual time=11.023..17.549 rows=6394.00 loops=1)
          Hash Cond: (e_2.record_id = r_2.id)
          Buffers: shared hit=5904
          InitPlan 4
            ->  CTE Scan on reference  (cost=0.00..0.02 rows=1 width=32) (actual time=0.001..0.001 rows=1.00 loops=1)
                  Storage: Memory  Maximum Storage: 18kB
          InitPlan 5
            ->  CTE Scan on version version_1  (cost=0.00..0.02 rows=1 width=16) (actual time=0.000..0.000 rows=1.00 loops=1)
                  Storage: Memory  Maximum Storage: 17kB
          InitPlan 6
            ->  CTE Scan on reference reference_1  (cost=0.00..0.02 rows=1 width=32) (actual time=0.026..0.026 rows=1.00 loops=1)
                  Storage: Memory  Maximum Storage: 18kB
                  Buffers: shared hit=7
          InitPlan 7
            ->  CTE Scan on reference reference_2  (cost=0.00..0.02 rows=1 width=32) (actual time=0.000..0.000 rows=1.00 loops=1)
                  Storage: Memory  Maximum Storage: 18kB
          ->  Seq Scan on embeddings e_2  (cost=0.00..2225.00 rows=9900 width=1552) (actual time=0.033..4.478 rows=10000.00 loops=1)
                Filter: ((embedding_model = (InitPlan 6).col1) AND ((embedding <=> embedding) <> 'NaN'::double precision) AND ((embedding <=> (InitPlan 7).col1) <> 'NaN'::double precision))
                Buffers: shared hit=2007
          ->  Hash  (cost=4647.00..4647.00 rows=20014 width=24) (actual time=10.918..10.918 rows=31964.00 loops=1)
                Buckets: 32768  Batches: 1  Memory Usage: 2036kB
                Buffers: shared hit=3897
                ->  Seq Scan on records r_2  (cost=0.00..4647.00 rows=20014 width=24) (actual time=0.003..8.108 rows=31964.00 loops=1)
                      Filter: ((version_id = (InitPlan 5).col1) AND (split = 'train'::text))
                      Rows Removed by Filter: 18036
                      Buffers: shared hit=3897
  ->  Append  (cost=164.90..810.09 rows=20 width=88) (actual time=18.580..19.426 rows=20.00 loops=1)
        Buffers: shared hit=6931
        ->  Subquery Scan on exact_top  (cost=164.90..165.05 rows=10 width=112) (actual time=18.579..18.582 rows=10.00 loops=1)
              Buffers: shared hit=5904
              ->  Limit  (cost=164.90..164.92 rows=10 width=80) (actual time=18.578..18.579 rows=10.00 loops=1)
                    Buffers: shared hit=5904
                    ->  Sort  (cost=164.90..174.81 rows=3963 width=80) (actual time=18.577..18.577 rows=10.00 loops=1)
                          Sort Key: exact_distances.distance, exact_distances.id
                          Sort Method: top-N heapsort  Memory: 26kB
                          Buffers: shared hit=5904
                          ->  CTE Scan on exact_distances  (cost=0.00..79.26 rows=3963 width=80) (actual time=11.025..18.318 rows=6394.00 loops=1)
                                Storage: Memory  Maximum Storage: 464kB
                                Buffers: shared hit=5904
        ->  Subquery Scan on ann_top  (cost=551.45..644.94 rows=10 width=64) (actual time=0.799..0.841 rows=10.00 loops=1)
              Buffers: shared hit=1027
              ->  Limit  (cost=551.45..644.82 rows=10 width=32) (actual time=0.798..0.840 rows=10.00 loops=1)
                    Buffers: shared hit=1027
                    InitPlan 9
                      ->  CTE Scan on reference reference_3  (cost=0.00..0.02 rows=1 width=32) (actual time=0.001..0.001 rows=1.00 loops=1)
                            Storage: Memory  Maximum Storage: 18kB
                    InitPlan 10
                      ->  CTE Scan on version version_2  (cost=0.00..0.02 rows=1 width=16) (actual time=0.001..0.001 rows=1.00 loops=1)
                            Storage: Memory  Maximum Storage: 17kB
                    InitPlan 11
                      ->  CTE Scan on reference reference_4  (cost=0.00..0.02 rows=1 width=32) (actual time=0.001..0.001 rows=1.00 loops=1)
                            Storage: Memory  Maximum Storage: 18kB
                    InitPlan 12
                      ->  CTE Scan on reference reference_5  (cost=0.00..0.02 rows=1 width=32) (actual time=0.000..0.001 rows=1.00 loops=1)
                            Storage: Memory  Maximum Storage: 18kB
                    ->  Nested Loop  (cost=551.37..37551.66 rows=3963 width=32) (actual time=0.797..0.837 rows=10.00 loops=1)
                          Buffers: shared hit=1027
                          ->  Index Scan using ix_embeddings_embedding_hnsw on embeddings e  (cost=551.08..18304.00 rows=9900 width=1552) (actual time=0.787..0.796 rows=12.00 loops=1)
                                Order By: (embedding <=> (InitPlan 9).col1)
                                Filter: ((embedding_model = (InitPlan 11).col1) AND ((embedding <=> embedding) <> 'NaN'::double precision) AND ((embedding <=> (InitPlan 12).col1) <> 'NaN'::double precision))
                                Index Searches: 1
                                Buffers: shared hit=991
                          ->  Index Scan using pk_records on records r  (cost=0.29..1.94 rows=1 width=24) (actual time=0.003..0.003 rows=0.83 loops=12)
                                Index Cond: (id = e.record_id)
                                Filter: ((version_id = (InitPlan 10).col1) AND (split = 'train'::text))
                                Rows Removed by Filter: 0
                                Index Searches: 12
                                Buffers: shared hit=36
Planning:
  Buffers: shared hit=353
Planning Time: 0.927 ms
Execution Time: 19.609 ms
```

</details>
