#!/usr/bin/env python3
"""Deterministic synthetic data for a database-focused AI/ML engineering exercise.

Only Python standard library is required. The 384-dimensional vectors are
synthetic topic clusters for ANN/index/latency tests, NOT model-generated
semantic embeddings. Do not use them to evaluate real language understanding.
"""
import argparse
import collections
import hashlib
import json
import math
import random
from datetime import datetime, timedelta, timezone
from pathlib import Path

LABELS = [
    ("inference_latency", 30),
    ("data_quality", 25),
    ("gpu_memory", 18),
    ("service_error", 12),
    ("training_instability", 10),
    ("data_drift", 5),
]
EXAMPLES_RU = {
    "inference_latency": [
        "После обновления сервиса увеличилась задержка инференса; p95 превышает ожидаемый уровень.",
        "Запросы к модели обрабатываются медленнее, заметен рост времени ответа при пиковом трафике.",
        "При пакетной обработке выросло время выполнения предсказаний и увеличилась очередь.",
    ],
    "data_quality": [
        "В новой выгрузке обнаружены пропуски целевых полей и некорректные значения признаков.",
        "Пайплайн подготовки данных получает повторяющиеся строки и несовместимые типы столбцов.",
        "Часть записей датасета не проходит проверку схемы из-за пустых обязательных атрибутов.",
    ],
    "gpu_memory": [
        "Во время загрузки модели превышен доступный объём видеопамяти на GPU.",
        "При параллельном инференсе наблюдается ошибка выделения GPU-памяти.",
        "После нескольких итераций растёт потребление VRAM, процесс периодически завершается.",
    ],
    "service_error": [
        "API модели периодически отвечает кодом 503 и не возвращает предсказание.",
        "Воркеры падают при чтении запросов из очереди, в логах ошибка сериализации.",
        "После перезапуска пода часть запросов заканчивается тайм-аутом соединения.",
    ],
    "training_instability": [
        "Во время обучения loss становится NaN после нескольких эпох.",
        "Валидационная метрика скачет между запусками при одинаковых гиперпараметрах.",
        "После обновления оптимизатора обучение стало нестабильным, градиенты резко растут.",
    ],
    "data_drift": [
        "Распределение входных признаков существенно изменилось относительно обучающей выборки.",
        "После смены источника данных вырос PSI и ухудшилось качество предсказаний.",
        "В продакшене обнаружен сдвиг долей классов по сравнению с эталонным датасетом.",
    ],
}
EXAMPLES_EN = {
    "inference_latency": "Model inference p95 latency increased during peak traffic.",
    "data_quality": "Incoming dataset contains missing values and duplicated samples.",
    "gpu_memory": "Inference worker runs out of GPU memory while loading the model.",
    "service_error": "Model service reports repeated HTTP 503 responses.",
    "training_instability": "Training loss becomes NaN and gradients diverge.",
    "data_drift": "Production feature distribution has shifted from training data.",
}
SERVICES = ["nlp-api", "cv-gateway", "ranking-engine", "train-worker", "etl-service"]
MODELS = ["classifier-v2", "retriever-v1", "detector-v3", "embedder-v4"]
SEVERITIES = ["low", "medium", "high", "critical"]


def json_line(file, value):
    file.write(json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False) + "\n")


def digest(value):
    encoded = json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False)
    return hashlib.sha256(encoded.encode("utf-8")).hexdigest()


def stable_bucket(value, seed):
    return int(hashlib.sha256(f"{seed}:{value}".encode()).hexdigest()[:12], 16) % 10000


def split_for(group_key, seed):
    p = stable_bucket(group_key, seed)
    return "train" if p < 8000 else ("val" if p < 9000 else "test")


def label_for(group_i, seed):
    bucket = stable_bucket(f"label:{group_i}", seed) % 100
    total = 0
    for label, share in LABELS:
        total += share
        if bucket < total:
            return label
    raise AssertionError("No label")


def normalize(xs):
    length = math.sqrt(sum(v * v for v in xs))
    return [v / length for v in xs]


def build_centers(seed):
    rng = random.Random(seed + 55555)
    return {label: normalize([rng.gauss(0, 1) for _ in range(384)]) for label, _ in LABELS}


def make_embedding(label, index, seed, centers):
    rng = random.Random(seed * 1000003 + index)
    noise = normalize([rng.gauss(0, 1) for _ in range(384)])
    result = normalize([0.82 * u + 0.18 * v for u, v in zip(centers[label], noise)])
    return [round(v, 7) for v in result]


def make_record(global_index, v1_count, seed):
    version = "v1" if global_index < v1_count else "v2"
    local = global_index if version == "v1" else global_index - v1_count
    group_i = local // 4
    group_key = f"INC-{group_i:07d}"
    label = label_for(group_i, seed)
    language = "en" if (local + seed) % 13 == 0 else "ru"
    variant = (local + seed) % 3
    text = EXAMPLES_EN[label] if language == "en" else EXAMPLES_RU[label][variant]
    # A stable 'incident' is repeated with textual/metadata variation.
    text += f" Событие {group_key}." if language == "ru" else f" Incident {group_key}."
    if version == "v2":
        text += " Повторная выгрузка." if language == "ru" else " Re-exported data."
    start_time = datetime(2026, 1, 1, tzinfo=timezone.utc)
    event_time = start_time + timedelta(minutes=(local * 17) % 220000)
    payload = {
        "text": text,
        "language": language,
        "service": SERVICES[group_i % len(SERVICES)],
        "model": MODELS[(group_i // 2) % len(MODELS)],
        "severity": SEVERITIES[local % len(SEVERITIES)],
        "event_time": event_time.isoformat().replace("+00:00", "Z"),
        "source": "synthetic_mlops_incidents",
        "attributes": {"batch_size": (local % 32) + 1, "retry_count": local % 4},
    }
    record = {
        "version_key": version,
        "external_key": f"EV-{local:07d}",
        "group_key": group_key,
        "split": split_for(group_key, seed),
        "payload": payload,
    }
    record["content_hash"] = digest({k: record[k] for k in ("group_key", "split", "payload")})
    return record, label


def sha256_file(path: Path) -> str:
    hasher = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            hasher.update(chunk)
    return hasher.hexdigest()


def generate(args):
    if args.records < 10 or args.embeddings < 0 or args.embeddings > args.records:
        raise ValueError("Use --records >= 10 and 0 <= --embeddings <= --records")
    out = Path(args.out)
    out.mkdir(parents=True, exist_ok=True)
    v1_count = args.records * 4 // 5
    centers = build_centers(args.seed)
    counts = collections.Counter()
    split_counts = collections.Counter()
    label_counts = collections.Counter()
    annotated_distinct = 0
    annotations_count = 0
    embeddings_count = 0
    replay_base = []
    with (out / "records.jsonl").open("w", encoding="utf-8") as records_file, \
         (out / "annotations.jsonl").open("w", encoding="utf-8") as annotations_file, \
         (out / "embeddings.jsonl").open("w", encoding="utf-8") as embeddings_file:
        for i in range(args.records):
            record, label = make_record(i, v1_count, args.seed)
            json_line(records_file, record)
            counts[record["version_key"]] += 1
            split_counts[record["split"]] += 1
            label_counts[label] += 1
            if (i * 17 + args.seed) % 10 < 7:
                json_line(annotations_file, {
                    "version_key": record["version_key"],
                    "external_key": record["external_key"],
                    "annotation_type": "label",
                    "annotation_key": f"{record['version_key']}:{record['external_key']}:annotator_a:label",
                    "value": {"label": label},
                    "annotator": "annotator_a",
                    "confidence": round(0.72 + (i % 24) * 0.01, 2),
                })
                annotations_count += 1
                annotated_distinct += 1
                if i % 97 == 0:
                    # Occasional second opinion; sometimes conflicting.
                    other = label if i % 194 else LABELS[(next(j for j, x in enumerate(LABELS) if x[0] == label) + 1) % len(LABELS)][0]
                    json_line(annotations_file, {
                        "version_key": record["version_key"],
                        "external_key": record["external_key"],
                        "annotation_type": "label",
                        "annotation_key": f"{record['version_key']}:{record['external_key']}:annotator_b:label",
                        "value": {"label": other},
                        "annotator": "annotator_b",
                        "confidence": 0.68,
                    })
                    annotations_count += 1
            if (i + 1) * args.embeddings // args.records > i * args.embeddings // args.records:
                json_line(embeddings_file, {
                    "version_key": record["version_key"],
                    "external_key": record["external_key"],
                    "embedding_model": "synthetic-topic-v1",
                    "vector": make_embedding(label, i, args.seed, centers),
                })
                embeddings_count += 1
            if record["version_key"] == "v2" and len(replay_base) < 200:
                replay_base.append(record)
            if (i + 1) % 10000 == 0:
                print(f"generated records: {i+1}/{args.records}", flush=True)

    with (out / "bulk_replay.jsonl").open("w", encoding="utf-8") as f:
        n = min(100, len(replay_base) // 2)
        for base in replay_base[:n]:
            json_line(f, base)  # existing same key and same content -> no-op
        for base in replay_base[n:2*n]:
            modified = json.loads(json.dumps(base))
            modified["payload"]["text"] += " ИСПРАВЛЕННОЕ ЗНАЧЕНИЕ"
            modified["content_hash"] = digest({k: modified[k] for k in ("group_key", "split", "payload")})
            json_line(f, modified)  # existing key different content -> conflict
        for j in range(n):
            fresh = json.loads(json.dumps(replay_base[j]))
            fresh["external_key"] = f"NEW-{j:07d}"
            json_line(f, fresh)  # new key -> insert

    record, _ = make_record(0, v1_count, args.seed)
    invalid_split = {**record, "split": "evaluation"}
    invalid_split["content_hash"] = digest({k: invalid_split[k] for k in ("group_key", "split", "payload")})
    invalid_payload = {**record, "payload": ["not", "object"]}
    invalid_payload["content_hash"] = digest({k: invalid_payload[k] for k in ("group_key", "split", "payload")})
    missing_text_payload = {**record["payload"]}
    del missing_text_payload["text"]
    invalid_text = {**record, "payload": missing_text_payload}
    invalid_text["content_hash"] = digest({k: invalid_text[k] for k in ("group_key", "split", "payload")})
    split_conflict = {**record, "version_key": "v2", "external_key": "SPLIT-CONFLICT-0001",
                      "split": "test" if record["split"] != "test" else "train"}
    split_conflict["content_hash"] = digest({k: split_conflict[k] for k in ("group_key", "split", "payload")})
    invalid_examples = [
        {"kind": "invalid_split", "target": "record", "data": invalid_split},
        {"kind": "missing_external_key", "target": "record", "data": {k: v for k, v in record.items() if k != "external_key"}},
        {"kind": "payload_not_object", "target": "record", "data": invalid_payload},
        {"kind": "payload_missing_text", "target": "record", "data": invalid_text},
        {"kind": "incorrect_content_hash", "target": "record", "data": {**record, "content_hash": "0" * 64}},
        {"kind": "cross_version_split_leak", "target": "record", "data": split_conflict},
        {"kind": "annotation_confidence_gt_one", "target": "annotation", "data": {"version_key": "v2", "external_key": "EV-0000000", "annotation_type": "label", "annotation_key": "bad-confidence", "value": {"label": "gpu_memory"}, "annotator": "bad", "confidence": 1.2}},
        {"kind": "embedding_wrong_dimension", "target": "embedding", "data": {"version_key": "v2", "external_key": "EV-0000000", "embedding_model": "synthetic-topic-v1", "vector": [0.1] * 383}},
        {"kind": "embedding_zero_cosine_vector", "target": "embedding", "data": {"version_key": "v2", "external_key": "EV-0000000", "embedding_model": "synthetic-topic-v1", "vector": [0.0] * 384}},
    ]
    with (out / "invalid_examples.jsonl").open("w", encoding="utf-8") as f:
        for example in invalid_examples:
            json_line(f, example)
    with (out / "search_queries.jsonl").open("w", encoding="utf-8") as f:
        for label, _ in LABELS:
            json_line(f, {"name": f"query_{label}", "embedding_model": "synthetic-topic-v1", "query_vector": [round(v, 7) for v in centers[label]], "expected_topic": label})
    metadata = {
        "datasets": [{"dataset_key": "mlops_incidents", "name": "Synthetic MLOps Incidents", "description": "Artificial ML incident reports; no real customer data", "task_type": "classification"}],
        "versions": [
            {"version_key": "v1", "dataset_key": "mlops_incidents", "version_number": 1, "desired_final_status": "published", "author": "dataset_seed"},
            {"version_key": "v2", "dataset_key": "mlops_incidents", "version_number": 2, "desired_final_status": "draft", "author": "dataset_seed"},
        ],
        "import_note": "Import both versions as draft; load records, annotations and embeddings; then publish v1. v2 remains draft.",
    }
    (out / "datasets.json").write_text(json.dumps(metadata, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    generated_files = [
        "datasets.json", "records.jsonl", "annotations.jsonl",
        "embeddings.jsonl", "bulk_replay.jsonl", "invalid_examples.jsonl",
        "search_queries.jsonl",
    ]
    file_checksums = {name: sha256_file(out / name) for name in generated_files}
    manifest = {
        "generator": "generate_datahub_dataset.py", "seed": args.seed,
        "records_total": args.records, "records_by_version": dict(counts), "records_by_split": dict(split_counts),
        "underlying_topic_count": dict(label_counts), "annotated_records": annotated_distinct,
        "annotations_total": annotations_count, "embeddings_total": embeddings_count,
        "vector_dimensions": 384, "embedding_type": "synthetic clustered vectors, not real semantic embeddings",
        "content_hash": "SHA-256 of canonical JSON {group_key,payload,split}, keys sorted, compact UTF-8",
        "replay_expected": {"idempotent_noop": min(100, len(replay_base)//2), "conflict": min(100, len(replay_base)//2), "new_inserts": min(100, len(replay_base)//2)},
        "invalid_examples": len(invalid_examples),
        "files_sha256": file_checksums,
        "important": "Topic counts are generator ground truth, NOT necessarily label aggregation counts: some records lack annotations and some have conflicting labels.",
    }
    (out / "manifest.json").write_text(json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    print("Done:", out, "records=", args.records, "embeddings=", embeddings_count, flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--out", default="datahub_seed", help="Output directory")
    parser.add_argument("--records", type=int, default=50000)
    parser.add_argument("--embeddings", type=int, default=10000)
    parser.add_argument("--seed", type=int, default=42)
    generate(parser.parse_args())
