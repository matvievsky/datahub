"""DataHub — storage and preparation layer for AI/ML datasets.

Phase 0: skeleton with health endpoint.
"""
from __future__ import annotations

from fastapi import FastAPI

app = FastAPI(title="DataHub", version="0.1.0")


@app.get("/health")
def health() -> dict[str, str]:
    return {"status": "ok", "service": "datahub"}
