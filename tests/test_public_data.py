from __future__ import annotations

import hashlib
import json
import math
import os
from collections import Counter
from pathlib import Path

import pytest

from helpers import content_hash


ROOT = Path(__file__).resolve().parents[1]
DATA_DIR = Path(os.getenv("DATAHUB_DATA_DIR", ROOT / "data"))


def read_json(path: Path):
    with path.open("r", encoding="utf-8") as stream:
        return json.load(stream)


def iter_jsonl(path: Path):
    with path.open("r", encoding="utf-8") as stream:
        for line_number, line in enumerate(stream, start=1):
            if line.strip():
                try:
                    yield json.loads(line)
                except json.JSONDecodeError as exc:
                    raise AssertionError(f"Некорректный JSON в {path.name}, строка {line_number}: {exc}")


def file_sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


@pytest.mark.data

@pytest.mark.data
def test_manifest_contains_expected_dataset_size():
    manifest = read_json(DATA_DIR / "manifest.json")
    assert manifest["records_total"] == 50_000
    assert manifest["records_by_version"] == {"v1": 40_000, "v2": 10_000}
    assert manifest["embeddings_total"] == 10_000
    assert manifest["vector_dimensions"] == 384
    assert manifest["invalid_examples"] == 9

