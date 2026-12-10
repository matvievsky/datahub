from __future__ import annotations

import hashlib
import json
from typing import Any


def content_hash(group_key: str, split: str, payload: dict[str, Any]) -> str:
    canonical = json.dumps(
        {"group_key": group_key, "split": split, "payload": payload},
        ensure_ascii=False,
        sort_keys=True,
        separators=(",", ":"),
        allow_nan=False,
    )
    return hashlib.sha256(canonical.encode("utf-8")).hexdigest()


def make_record(
    external_key: str,
    group_key: str,
    split: str = "train",
    text: str | None = None,
) -> dict[str, Any]:
    payload = {
        "text": text or f"Synthetic test event for {external_key}",
        "language": "en",
        "service": "test-service",
        "model": "test-model",
        "severity": "low",
        "attributes": {"batch_size": 1, "retry_count": 0},
    }
    return {
        "external_key": external_key,
        "group_key": group_key,
        "split": split,
        "payload": payload,
        "content_hash": content_hash(group_key, split, payload),
    }


def records_from_response(response: Any) -> list[dict[str, Any]]:
    body = response.json()
    assert isinstance(body, dict) and isinstance(body.get("items"), list), (
        "Expected a JSON response with an items array"
    )
    return body["items"]


def find_record_id(api: Any, version_id: str | int, external_key: str) -> str | int:
    response = api.get(f"/versions/{version_id}/records", params={"limit": 100})
    assert response.status_code == 200, response.text[:1000]
    for item in records_from_response(response):
        if item.get("external_key") == external_key:
            return item["id"]
    raise AssertionError(f"Record {external_key} not found in version {version_id}")


def post_annotations(api: Any, record_id: str | int, external_key: str, label: str, annotator: str) -> None:
    response = api.post(
        f"/records/{record_id}/annotations",
        json={
            "annotation_type": "label",
            "annotation_key": f"acceptance:{external_key}:{annotator}",
            "value": {"label": label},
            "annotator": annotator,
            "confidence": 0.9,
        },
    )
    assert response.status_code == 201, (
        f"Failed to create annotation: {response.status_code}: {response.text[:1000]}"
    )
