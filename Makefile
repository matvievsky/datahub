# DataHub: all launch and test commands.
# Default DSN points at the local docker-compose dev DB (trust auth, 127.0.0.1).

COMPOSE      ?= docker compose
DATABASE_URL ?= postgresql://datahub:datahub@127.0.0.1:5432/datahub
DATA         ?= ./data
BASE_URL     ?= http://127.0.0.1:8000

export DATABASE_URL

.PHONY: up up-test down restart logs build build-local migrate migrate-down migrate-version \
        serve run import test test-api test-all test-int test-int-drop bench bench-setup bench-drop tidy fmt vet spec spec-check hooks clean data verify-replay

## Infrastructure -----------------------------------------------------------

up:               ## Build and start the full stack (db, api); migrations run at container start
	$(COMPOSE) up --build -d

up-test:          ## Build and start the stack plus the "test" profile (creates datahub_test, test API on :8001)
	$(COMPOSE) up -d --wait db
	@$(COMPOSE) exec -T db psql -U datahub -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname='datahub_test'" | grep -q 1 || $(COMPOSE) exec -T db psql -U datahub -d postgres -c 'CREATE DATABASE datahub_test'
	$(COMPOSE) --profile test up --build -d

down:             ## Stop the stack (keeps the DB volume)
	$(COMPOSE) down

restart: down up

logs:             ## Tail datahub logs
	$(COMPOSE) logs -f api

build:            ## Build the datahub image
	$(COMPOSE) build

build-local:      ## Build both local binaries (datahub CLI + datahub-api server)
	go build -o bin/datahub ./cmd/datahub
	go build -o bin/datahub-api ./cmd/datahub-api

## Database -----------------------------------------------------------------

migrate:          ## Apply migrations to head (from empty DB)
	$(MAKE) build-local
	./bin/datahub migrate

migrate-down:     ## Revert the last migration step
	$(MAKE) build-local
	./bin/datahub migrate --down

migrate-version:  ## Print applied migration version
	$(MAKE) build-local
	./bin/datahub migrate-version

## Application ----------------------------------------------------------------

serve:            ## Run the API in the foreground (dev, host DSN)
	$(MAKE) build-local
	./bin/datahub-api

run: migrate      ## Migrate + serve
	$(MAKE) serve

import:           ## Import the dataset from $(DATA)
	$(MAKE) build-local
	./bin/datahub import --data $(DATA)

data:             ## Generate the dev dataset into $(DATA)
	python3 generate_datahub_dataset.py --out $(DATA) --records 50000 --embeddings 10000 --seed 42

## Quality --------------------------------------------------------------------

test:             ## Go unit + integration tests
	go test ./...

test-api:         ## Public black-box API tests (needs: make up-test)
	DATAHUB_BASE_URL=http://127.0.0.1:8001 .venv/bin/pytest -m api -q

test-all:         ## Full public suite (data + api) against the test profile on :8001
	DATAHUB_BASE_URL=http://127.0.0.1:8001 .venv/bin/pytest -q

verify-replay:    ## Live bulk_replay.jsonl acceptance run via REST (mixed→409+rollback, identical→skip, conflict→409, new→insert)
	$(MAKE) up-test
	@test -x .venv/bin/python || { echo "missing .venv: python3 -m venv .venv && .venv/bin/pip install requests"; exit 1; }
	@test -f $(DATA)/bulk_replay.jsonl || { echo "missing $(DATA)/bulk_replay.jsonl: run make data first"; exit 1; }
	DATAHUB_BASE_URL=http://127.0.0.1:8001 DATA_DIR=$(DATA) .venv/bin/python scripts/verify_replay.py

IT_DB              ?= datahub_it
# Integration-test DSNs are derived from DATABASE_URL (database name swapped);
# credentials are never hardcoded here.
IT_ADMIN_URL       ?= $(DATABASE_URL:5432/datahub=5432/postgres)
IT_DATABASE_URL    ?= $(DATABASE_URL:5432/datahub=5432/$(IT_DB))

test-int:          ## Integration + concurrency tests against $(IT_DB) (needs: make up)
	@$(COMPOSE) exec -T db psql -U datahub -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$(IT_DB)'" | grep -q 1 || $(COMPOSE) exec -T db psql -U datahub -d postgres -c 'CREATE DATABASE $(IT_DB)'
	@DATAHUB_IT_ADMIN_URL='$(IT_ADMIN_URL)' DATAHUB_IT_DATABASE_URL='$(IT_DATABASE_URL)' go test ./... -count=1

test-int-drop:     ## Drop the integration test DB $(IT_DB)
	$(COMPOSE) exec -T db psql -U datahub -d postgres -c 'DROP DATABASE IF EXISTS $(IT_DB)'

BENCH_DB           ?= datahub_bench
BENCH_DATA         ?= ./data/bench
# Bench DSN is derived from DATABASE_URL (database name swapped); credentials
# are never hardcoded here.
BENCH_DATABASE_URL ?= $(DATABASE_URL:5432/datahub=5432/$(BENCH_DB))

bench-setup:      ## Create + migrate + import the throwaway bench DB $(BENCH_DB)
	$(MAKE) build-local
	@$(COMPOSE) exec -T db psql -U datahub -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$(BENCH_DB)'" | grep -q 1 || $(COMPOSE) exec -T db psql -U datahub -d postgres -c 'CREATE DATABASE $(BENCH_DB)'
	DATABASE_URL=$(BENCH_DATABASE_URL) ./bin/datahub migrate
	@test -f $(BENCH_DATA)/records.jsonl || { echo "missing $(BENCH_DATA)/records.jsonl — generate it first:"; echo "  python3 generate_datahub_dataset.py --out $(BENCH_DATA) --records 100000 --embeddings 100000 --seed 42"; exit 1; }
	DATABASE_URL=$(BENCH_DATABASE_URL) ./bin/datahub import --data $(BENCH_DATA)

bench:            ## Performance benchmarks against $(BENCH_DB) — see BENCH.md
	$(MAKE) build-local
	DATABASE_URL=$(BENCH_DATABASE_URL) ./bin/datahub bench

bench-drop:       ## Drop the throwaway bench DB $(BENCH_DB)
	$(COMPOSE) exec -T db psql -U datahub -d postgres -c 'DROP DATABASE IF EXISTS $(BENCH_DB)'

## OpenAPI --------------------------------------------------------------------

# The generator runs from source via `go run ...@v0.5.12` (pinned so the
# drift-gate does not depend on upstream releases): the brew binary is
# built with an older Go and skips this module's packages. Requires Go >=1.27
# (the go directive in go.mod). If the module is unreachable over the network,
# build it locally and replace `go run ...@v0.5.12` in both targets below:
#   git clone --depth 1 --branch v0.5.12 https://github.com/ehabterra/apispec.git /tmp/apispec-src
#   cd /tmp/apispec-src && go build -o /tmp/apispec ./cmd/apispec
spec:               ## Regenerate openapi/openapi.yaml from Go code (apispec)
	go run github.com/ehabterra/apispec/cmd/apispec@v0.5.12 -d . --config openapi/apispec.yaml -o openapi/openapi.yaml --strict

spec-check:         ## Regenerate to a temp file and diff; non-zero exit on drift
	@set -e; dir=$$(mktemp -d); \
	trap 'rm -rf "$$dir"' EXIT; \
	go run github.com/ehabterra/apispec/cmd/apispec@v0.5.12 -d . --config openapi/apispec.yaml -o "$$dir/openapi.yaml" --strict; \
	if ! diff -u openapi/openapi.yaml "$$dir/openapi.yaml"; then echo "openapi/openapi.yaml drifted from code — run: make spec"; exit 1; fi

hooks:              ## One-time: core.hooksPath -> .githooks (pre-commit regenerates the spec)
	git config core.hooksPath .githooks

## Housekeeping -----------------------------------------------------------------

tidy:
	go mod tidy

fmt:
	gofmt -s -w cmd internal

vet:
	go vet ./...

clean:            ## Stop the stack and drop the DB volume
	$(COMPOSE) down -v
	rm -rf bin
