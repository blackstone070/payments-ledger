TEST_DATABASE_URL ?= postgres://ledger:ledger@localhost:5433/ledger?sslmode=disable
EVENTS ?= 5000

.PHONY: up down run listen ledger reconcile stress build fmt vet test test-unit

up:            ## Start Postgres and wait until it is healthy
	docker compose up -d --wait

down:          ## Stop Postgres (data is kept in the volume)
	docker compose down

run:           ## Run the API (reads .env)
	go run ./cmd/server

listen:        ## Forward Stripe test webhooks to the local API
	stripe listen --forward-to localhost:8080/webhooks/stripe

ledger:        ## Show balances and prove the ledger sums to zero
	docker compose exec postgres psql -U ledger -c "TABLE trial_balance" -c "TABLE ledger_check"

reconcile:     ## Compare the last 24 hours with Stripe (reads .env)
	go run ./cmd/reconcile

stress:        ## Fault injection, e.g. `make stress EVENTS=20000` (needs `make up`)
	TEST_DATABASE_URL="$(TEST_DATABASE_URL)" go test ./internal/faultinject -v -count=1 -args -events=$(EVENTS)

build:
	go build -o bin/ ./cmd/...

fmt:
	gofmt -w .

vet:
	go vet ./...

test:          ## All tests, including integration tests (needs `make up`)
	TEST_DATABASE_URL="$(TEST_DATABASE_URL)" go test -race -count=1 ./...

test-unit:     ## Integration tests skip themselves without TEST_DATABASE_URL
	TEST_DATABASE_URL= go test ./...
