"""Runtime configuration (env-driven, see .env.example)."""
from __future__ import annotations

import os

DATABASE_URL: str = os.getenv(
    "DATAHUB_DATABASE_URL",
    "postgresql+psycopg://datahub:***@127.0.0.1:5432/datahub",
)
REDIS_URL: str | None = os.getenv("DATAHUB_REDIS_URL")  # None = без кэша
