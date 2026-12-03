TEST_DATABASE_URL ?= postgres://postgres:postgres@localhost:5432/ledger?sslmode=disable

.PHONY: run test vet up down db

run:
	go run ./cmd/server

vet:
	go vet ./...

## test: runs unit + integration tests (needs Postgres; `make db` starts one)
test:
	TEST_DATABASE_URL="$(TEST_DATABASE_URL)" go test -race -count=1 ./...

## db: start only Postgres for local development and tests
db:
	docker compose up -d postgres

## up: run Postgres + the API in Docker
up:
	docker compose up --build

down:
	docker compose down -v
