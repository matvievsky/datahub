# DataHub: all launch and test commands.
# Default DSN points at the local docker-compose dev DB (trust auth, 127.0.0.1).

COMPOSE      ?= docker compose
DATABASE_URL ?= postgresql://datahub:datahub@127.0.0.1:5432/datahub
DATA         ?= ./data
BASE_URL     ?= http://127.0.0.1:8000

export DATABASE_URL

.PHONY: up up-test down restart logs build build-local migrate migrate-down migrate-version \
        serve run import test test-api bench tidy fmt vet clean data

## Infrastructure -----------------------------------------------------------

up:               ## Build and start the full stack (db, migrate, datahub)
	$(COMPOSE) up --build -d

up-test:          ## Build and start the stack plus the "test" profile (test DB on :8001)
	$(COMPOSE) --profile test up --build -d

down:             ## Stop the stack (keeps the DB volume)
	$(COMPOSE) down

restart: down up

logs:             ## Tail datahub logs
	$(COMPOSE) logs -f datahub

build:            ## Build the datahub image
	$(COMPOSE) build

build-local:      ## Cross-check local binary build
	go build -o bin/datahub ./cmd/datahub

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
	./bin/datahub serve

run: migrate      ## Migrate + serve
	$(MAKE) serve

import:           ## Import the dataset from $(DATA) (Phase 2)
	$(MAKE) build-local
	./bin/datahub import --data $(DATA)

data:             ## Generate the dev dataset into $(DATA)
	python3 generate_datahub_dataset.py --out $(DATA) --records 50000 --embeddings 10000 --seed 42

## Quality --------------------------------------------------------------------

test:             ## Go unit + integration tests
	go test ./...

test-api:         ## Public black-box API tests (needs: make up-test)
	DATAHUB_BASE_URL=http://127.0.0.1:8001 .venv/bin/pytest -m api -q

bench:            ## Performance benchmarks (Phase 5)
	$(MAKE) build-local
	./bin/datahub bench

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
