# Convenience targets (requires GNU make; Windows users can run the underlying
# `go` / `docker compose` commands directly - see README.md).

.PHONY: run build seed seed-reset test test-integration vet fmt tidy docker-up docker-down docker-seed docker-logs

run:
	go run ./cmd/server

build:
	go build -o bin/server ./cmd/server
	go build -o bin/seed ./cmd/seed

seed:
	go run ./cmd/seed

# DESTRUCTIVE for local demo data only: drops/recreates schema, then seeds.
seed-reset:
	go run ./cmd/seed -reset

test:
	go test ./...

# Destructive for the target database (truncates application tables).
# Create a disposable database first, e.g.:
#   docker compose exec db createdb -U postgres assignment_test
#   make test-integration
test-integration:
	TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5432/assignment_test?sslmode=disable go test -count=1 ./...

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal

tidy:
	go mod tidy

docker-up:
	docker compose up -d --build

docker-down:
	docker compose down

docker-seed:
	docker compose run --rm --entrypoint /app/seed api -reset

docker-logs:
	docker compose logs -f api
