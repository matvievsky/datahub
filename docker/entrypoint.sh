#!/bin/sh
# DataHub container entrypoint: apply embedded migrations, then exec the
# requested subcommand (CMD ["serve"] by default).
#
# - `datahub migrate` is a no-op on an already-migrated database
#   (golang-migrate schema_migrations), so restarts are safe.
# - With `set -e`, a migration failure aborts the container before serve.
# - `exec` keeps the Go binary as PID 1 so SIGTERM reaches it directly
#   (graceful shutdown in server.go).
set -e

datahub migrate

exec datahub "$@"
