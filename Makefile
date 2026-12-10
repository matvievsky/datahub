# DataHub: all launch and test commands.
# Default DSN points at the local docker-compose dev DB (trust auth, 127.0.0.1).

COMPOSE      ?= docker compose
DATABASE_URL ?= postgresql://datahub:datahub@127.0.0.1:5432/datahub
DATA         ?= ./data
DATAHUB_BASE_URL ?= http://127.0.0.1:8001
COMPOSE_WAIT := --wait --wait-timeout 180

export DATABASE_URL DATAHUB_BASE_URL

.PHONY: up up-test down restart logs build build-local migrate migrate-down migrate-version \
        serve run import test test-api test-all test-int test-int-drop bench bench-setup bench-drop tidy fmt vet spec spec-check hooks clean data verify-replay

## Infrastructure -----------------------------------------------------------

up:               ## Build and start the full stack (db, api); migrations run at container start
	$(COMPOSE) up --build -d $(COMPOSE_WAIT)

up-test:          ## Build and start the stack plus the "test" profile (creates datahub_test, test API on :8001)
	$(COMPOSE) up -d $(COMPOSE_WAIT) db
	@$(COMPOSE) exec -T db psql -U datahub -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname='datahub_test'" | grep -q 1 || $(COMPOSE) exec -T db psql -U datahub -d postgres -c 'CREATE DATABASE datahub_test'
	$(COMPOSE) --profile test up --build -d $(COMPOSE_WAIT)

down:             ## Stop the stack (keeps the DB volume)
	$(COMPOSE) --profile test down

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
	.venv/bin/pytest -m api -q

test-all:         ## Full public suite (data + api) against the test profile on :8001
	.venv/bin/pytest -q

verify-replay:    ## Live bulk_replay.jsonl acceptance run via REST (mixed→409+rollback, identical→skip, conflict→409, new→insert)
	$(MAKE) up-test
	@test -x .venv/bin/python || { echo "missing .venv: python3 -m venv .venv && .venv/bin/python -m pip install -r requirements-test.txt"; exit 1; }
	@test -f $(DATA)/bulk_replay.jsonl || { echo "missing $(DATA)/bulk_replay.jsonl: run make data first"; exit 1; }
	DATA_DIR="$(DATA)" .venv/bin/python scripts/verify_replay.py

IT_DB ?= datahub_it
# Preserve literal database names and DSNs, including dollar signs.
ifeq ($(origin IT_ADMIN_URL),undefined)
IT_ADMIN_URL := $(value DATAHUB_IT_ADMIN_URL)
endif
ifeq ($(origin IT_DATABASE_URL),undefined)
IT_DATABASE_URL := $(value DATAHUB_IT_DATABASE_URL)
endif
test-int test-int-drop: override DATABASE_URL := $(value DATABASE_URL)
test-int test-int-drop: export DATAHUB_IT_DB := $(value IT_DB)
test-int test-int-drop: export DATAHUB_IT_ADMIN_URL := $(value IT_ADMIN_URL)
test-int test-int-drop: export DATAHUB_IT_DATABASE_URL := $(value IT_DATABASE_URL)

test-int:          ## Integration + concurrency tests against $(IT_DB) (needs: make up)
	go test ./... -count=1

test-int-drop:     ## Drop the integration test DB $(IT_DB)
	go test -count=1 ./internal/integration -args -drop-it-db

BENCH_DB   ?= datahub_bench
BENCH_DATA ?= ./data/bench
# Treat connection strings, database names and paths as literal input, even
# when supplied on the make command line with dollar signs or spaces.
export BENCH_DB BENCH_DATABASE_URL BENCH_DATA
bench-setup bench bench-drop: override DATABASE_URL := $(value DATABASE_URL)
bench-setup bench bench-drop: override BENCH_DB := $(value BENCH_DB)
bench-setup bench bench-drop: override BENCH_DATABASE_URL := $(value BENCH_DATABASE_URL)
bench-setup: override BENCH_DATA := $(value BENCH_DATA)

bench-setup: build-local  ## Create, migrate and populate the disposable benchmark database
	./bin/datahub bench setup --data "$$BENCH_DATA"

bench: build-local        ## Run the benchmark suite on the marked database
	./bin/datahub bench

bench-drop: build-local   ## Drop the marked benchmark database
	./bin/datahub bench drop

## OpenAPI --------------------------------------------------------------------

# Run the pinned generator with the project's Go toolchain.
SPEC_OUT ?= openapi/openapi.yaml
spec:               ## Regenerate openapi/openapi.yaml from Go code (apispec)
	@set -e; dir=$$(mktemp -d "$$(dirname "$(SPEC_OUT)")/.apispec.XXXXXX"); \
	trap 'rm -rf "$$dir"' EXIT; \
	GOFLAGS="$${GOFLAGS:+$$GOFLAGS }-tags=datahub_specgen" go run github.com/ehabterra/apispec/cmd/apispec@v0.5.12 -d . --config openapi/apispec.yaml -o "$$dir/raw.yaml" --strict; \
	go run scripts/openapi_paths.go "$$dir/raw.yaml" > "$$dir/openapi.yaml"; \
	mv "$$dir/openapi.yaml" "$(SPEC_OUT)"

spec-check:         ## Regenerate to a temp file and diff; non-zero exit on drift
	@set -e; dir=$$(mktemp -d); \
	trap 'rm -rf "$$dir"' EXIT; \
	$(MAKE) spec SPEC_OUT="$$dir/openapi.yaml"; \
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
	$(COMPOSE) --profile test down -v
	rm -rf bin
