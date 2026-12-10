#!/usr/bin/env python3
"""Live acceptance run of data/bulk_replay.jsonl through the REST API.

Implements the spec section 6 scenarios against a hermetic scratch dataset
(own dataset + draft version created via REST; canonical data is untouched):

  0. base load: identical rows verbatim + conflicting rows with an amended
     payload -> 200 inserted (prerequisite state: the keys already exist);
  1. mixed package (100 identical + 100 conflicting + 100 new) -> 409 and
     the whole package rolls back (version record count unchanged);
  2. identical-only subset -> 200, skipped=N, inserted=0;
  3. conflicting-only subset -> 409 with N conflict details;
  4. new-only subset -> 200, inserted=N, skipped=0.

Row classification follows the documented dataset composition
(data/README_DATASET.md, generator seed 42): rows with a NEW-* external_key
are new; rows whose payload.text carries the conflict marker are
conflicting; the rest are identical. Counts are cross-checked against
manifest.json (replay_expected). The conflicting keys reported by the
server in the 409 response are cross-checked against the file classification.

Run: make verify-replay   (test stack on :8001)
Env: DATAHUB_BASE_URL (default http://127.0.0.1:8001), DATA_DIR (default ./data).
"""
import hashlib
import json
import os
import sys
import uuid

import requests

BASE = os.environ.get("DATAHUB_BASE_URL", "http://127.0.0.1:8001").rstrip("/")
DATA_DIR = os.environ.get("DATA_DIR", "./data")
CONFLICT_MARKER = " ИСПРАВЛЕННОЕ ЗНАЧЕНИЕ"

failures = []
total_checks = 0


def check(name, ok, detail=""):
    global total_checks
    total_checks += 1
    status = "PASS" if ok else "FAIL"
    line = f"{status}  {name}"
    if detail:
        line += f"  [{detail}]"
    print(line)
    if not ok:
        failures.append(name)


def digest(value):
    # Canonical JSON hash — same encoding as the generator and the server.
    encoded = json.dumps(value, ensure_ascii=False, sort_keys=True,
                         separators=(",", ":"), allow_nan=False)
    return hashlib.sha256(encoded.encode("utf-8")).hexdigest()


def api(method, path, **kwargs):
    return requests.request(method, f"{BASE}{path}", timeout=120, **kwargs)


def conflict_key(c):
    if isinstance(c, dict):
        return c.get("external_key", "")
    return c.split(": stored ")[0]


def finish():
    print()
    if failures:
        print(f"VERIFY-REPLAY FAILED: {len(failures)}/{total_checks} check(s): "
              + ", ".join(failures))
        return 1
    print(f"VERIFY-REPLAY OK: all {total_checks} checks passed")
    return 0


def main():
    # --- input files --------------------------------------------------------
    with open(os.path.join(DATA_DIR, "bulk_replay.jsonl"), encoding="utf-8") as f:
        rows = [json.loads(line) for line in f if line.strip()]
    with open(os.path.join(DATA_DIR, "manifest.json"), encoding="utf-8") as f:
        expected = json.load(f)["replay_expected"]
    n_noop = expected["idempotent_noop"]
    n_conf = expected["conflict"]
    n_new = expected["new_inserts"]

    check("file loaded", len(rows) == n_noop + n_conf + n_new,
          f"{len(rows)} rows; expected {n_noop}+{n_conf}+{n_new}")

    # --- classification (documented composition, seed 42) --------------------
    new_rows = [r for r in rows if r["external_key"].startswith("NEW-")]
    new_ids = {id(r) for r in new_rows}
    conflict_rows = [r for r in rows
                     if id(r) not in new_ids
                     and r["payload"].get("text", "").endswith(CONFLICT_MARKER)]
    conf_ids = {id(r) for r in conflict_rows}
    identical_rows = [r for r in rows if id(r) not in new_ids and id(r) not in conf_ids]
    check("classification",
          (len(identical_rows), len(conflict_rows), len(new_rows)) == (n_noop, n_conf, n_new),
          f"identical={len(identical_rows)} conflicting={len(conflict_rows)} new={len(new_rows)}")

    # --- health ---------------------------------------------------------------
    try:
        r = api("get", "/health")
        check("health", r.status_code == 200, f"HTTP {r.status_code}")
    except requests.RequestException as e:
        check("health", False, str(e))
        return finish()
    if failures:
        return finish()

    # --- scratch dataset + draft version --------------------------------------
    key = f"replay-verify-{uuid.uuid4().hex[:8]}"
    r = api("post", "/datasets", json={
        "dataset_key": key,
        "name": "bulk_replay verification",
        "description": "scratch dataset created by scripts/verify_replay.py (make verify-replay)",
    })
    check("create dataset", r.status_code == 201, f"HTTP {r.status_code}")
    if r.status_code != 201:
        return finish()
    dataset_id = r.json()["id"]

    r = api("post", f"/datasets/{dataset_id}/versions", json={
        "version_key": "v2",
        "version_number": 1,
        "author": "verify-replay",
    })
    check("create draft version", r.status_code == 201, f"HTTP {r.status_code}")
    if r.status_code != 201:
        return finish()
    version_id = r.json()["id"]

    def version_total():
        r = api("get", f"/datasets/{dataset_id}/stats")
        for v in r.json().get("versions", []):
            if v.get("version_key") == "v2":
                s = v.get("records_by_split", {})
                return s.get("train", 0) + s.get("val", 0) + s.get("test", 0)
        return None

    # --- scenario 0: base load (prerequisite state) ----------------------------
    base_rows = list(identical_rows)
    for row in conflict_rows:
        amended = json.loads(json.dumps(row))
        amended["payload"]["text"] += " baseline"
        amended["content_hash"] = digest(
            {k: amended[k] for k in ("group_key", "split", "payload")})
        base_rows.append(amended)
    r = api("post", f"/versions/{version_id}/records:bulk", json={"records": base_rows})
    body = r.json()
    check("base load", r.status_code == 200
          and body.get("inserted") == n_noop + n_conf and body.get("skipped") == 0,
          f"HTTP {r.status_code} inserted={body.get('inserted')} skipped={body.get('skipped')}")
    total_before = version_total()
    check("base state", total_before == n_noop + n_conf, f"records={total_before}")

    # --- scenario 1: mixed package -> 409 + full rollback ----------------------
    r = api("post", f"/versions/{version_id}/records:bulk", json={"records": rows})
    body = r.json()
    conflicts = body.get("conflicts", []) if isinstance(body, dict) else []
    conflict_keys = {conflict_key(c) for c in conflicts}
    expected_keys = {row["external_key"] for row in conflict_rows}
    total_after = version_total()
    check("S1 mixed -> 409", r.status_code == 409, f"HTTP {r.status_code}")
    check("S1 conflict keys match server classification",
          conflict_keys == expected_keys, f"{len(conflict_keys)} keys")
    check("S1 rollback (record count unchanged)",
          total_after == total_before, f"{total_before} -> {total_after}")

    # --- scenario 2: identical only -> skipped ---------------------------------
    r = api("post", f"/versions/{version_id}/records:bulk",
            json={"records": identical_rows})
    body = r.json()
    check("S2 identical -> 200 skipped", r.status_code == 200
          and body.get("skipped") == n_noop and body.get("inserted") == 0,
          f"HTTP {r.status_code} inserted={body.get('inserted')} skipped={body.get('skipped')}")

    # --- scenario 3: conflicting only -> 409 -----------------------------------
    r = api("post", f"/versions/{version_id}/records:bulk",
            json={"records": conflict_rows})
    body = r.json()
    conflicts = body.get("conflicts", []) if isinstance(body, dict) else []
    check("S3 conflicting -> 409", r.status_code == 409 and len(conflicts) == n_conf,
          f"HTTP {r.status_code} conflicts={len(conflicts)}")

    # --- scenario 4: new only -> inserted ---------------------------------------
    r = api("post", f"/versions/{version_id}/records:bulk",
            json={"records": new_rows})
    body = r.json()
    check("S4 new -> 200 inserted", r.status_code == 200
          and body.get("inserted") == n_new and body.get("skipped") == 0,
          f"HTTP {r.status_code} inserted={body.get('inserted')} skipped={body.get('skipped')}")
    total_final = version_total()
    check("S4 record count grew by N",
          total_final == total_before + n_new, f"{total_before} -> {total_final}")

    print(f"\nscratch dataset {key} left in the test DB (disposable; "
          f"canonical data untouched)")
    return finish()


if __name__ == "__main__":
    sys.exit(main())
