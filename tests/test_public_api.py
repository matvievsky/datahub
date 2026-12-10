from __future__ import annotations

import json
from concurrent.futures import ThreadPoolExecutor

import pytest

from helpers import find_record_id, make_record, post_annotations, records_from_response


pytestmark = pytest.mark.api


def bulk(api, version_id, records):
    return api.post(f"/versions/{version_id}/records:bulk", json={"records": records})


def get_all_records(api, version_id, split=None, limit=100):
    items = []
    cursor = None
    while True:
        params = {"limit": limit}
        if split:
            params["split"] = split
        if cursor:
            params["cursor"] = cursor
        response = api.get(f"/versions/{version_id}/records", params=params)
        assert response.status_code == 200, response.text[:1000]
        body = response.json()
        items.extend(body["items"])
        cursor = body.get("next_cursor")
        if not cursor:
            return items



def test_bulk_upload_is_idempotent_and_external_key_is_version_scoped(api, workspace):
    v1 = workspace["versions"]["v1"]["id"]
    v2 = workspace["versions"]["v2"]["id"]
    record = make_record("same-external-key", "group-v1")

    first = bulk(api, v1, [record])
    assert first.status_code == 200, first.text[:1000]
    assert first.json().get("inserted") == 1

    repeated = bulk(api, v1, [record])
    assert repeated.status_code == 200, repeated.text[:1000]
    assert repeated.json().get("inserted") == 0
    assert repeated.json().get("skipped") == 1

    # The same external_key is allowed in another version; group_key differs here,
    # so this check does not mix with the single-split-per-group rule.
    other_version_record = make_record("same-external-key", "group-v2")
    second_version = bulk(api, v2, [other_version_record])
    assert second_version.status_code == 200, second_version.text[:1000]
    assert second_version.json().get("inserted") == 1


def test_bulk_conflict_rolls_back_entire_batch(api, workspace):
    version_id = workspace["versions"]["v1"]["id"]
    original = make_record("already-there", "group-original", text="Original text")
    assert bulk(api, version_id, [original]).status_code == 200

    changed = make_record("already-there", "group-original", text="Changed text")
    new_record = make_record("must-not-be-inserted", "group-new")
    response = bulk(api, version_id, [changed, new_record])
    assert response.status_code == 409, (
        "A conflicting package must end with HTTP 409, "
        f"got {response.status_code}: {response.text[:1000]}"
    )

    stored = get_all_records(api, version_id)
    keys = {item["external_key"] for item in stored}
    assert keys == {"already-there"}, "Part of the package was written on conflict — the transaction is not atomic"


def test_published_version_rejects_new_records_and_annotations(api, workspace):
    version_id = workspace["versions"]["v1"]["id"]
    assert bulk(api, version_id, [make_record("publish-me", "publish-group")]).status_code == 200
    record_id = find_record_id(api, version_id, "publish-me")

    publish = api.post(f"/versions/{version_id}:publish")
    assert publish.status_code == 200, publish.text[:1000]
    assert publish.json().get("status") == "published"

    add_record = bulk(api, version_id, [make_record("after-publish", "after-publish-group")])
    assert add_record.status_code in (409, 423), "A published version must be protected from writes"

    add_annotation = api.post(
        f"/records/{record_id}/annotations",
        json={
            "annotation_type": "label",
            "annotation_key": "after-publish-annotation",
            "value": {"label": "service_error"},
            "annotator": "annotator_a",
            "confidence": 0.9,
        },
    )
    assert add_annotation.status_code in (409, 423), "Annotations must not be added to a published version"


def test_cursor_pagination_returns_all_records_without_duplicates(api, workspace):
    version_id = workspace["versions"]["v1"]["id"]
    records = [make_record(f"page-{i}", f"page-group-{i}") for i in range(7)]
    assert bulk(api, version_id, records).status_code == 200

    received = get_all_records(api, version_id, split="train", limit=3)
    keys = [item["external_key"] for item in received]
    assert len(keys) == 7
    assert len(set(keys)) == 7, "Cursor pagination returned duplicates or skipped a page boundary"

