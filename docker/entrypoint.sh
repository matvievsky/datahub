#!/bin/sh
# DataHub container entrypoint: apply embedded migrations with the operator
# CLI (datahub migrate), then exec the HTTP API server (datahub-api) as PID 1.
#
# - `datahub migrate` is a no-op on an already-migrated database
#   (golang-migrate schema_migrations), so restarts are safe.
# - With `set -e`, a migration failure aborts the container before the
#   server starts.
# - `exec` keeps datahub-api as PID 1 so SIGTERM reaches it directly
#   (graceful shutdown in server.go).
set -e

datahub migrate

exec datahub-api
