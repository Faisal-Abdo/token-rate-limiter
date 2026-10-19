.PHONY: build test test-integration vet fmt redis-up redis-down run loadtest

build:
	go build ./...

# Unit tests, plus HTTP/store tests on in-process miniredis. Real-Redis script tests are skipped.
test:
	go test ./...

# Everything, including the Lua script tests, against the Redis from docker-compose.
test-integration:
	RL_TEST_REDIS_ADDR=localhost:6379 go test -count=1 ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

redis-up:
	docker compose up -d redis

redis-down:
	docker compose down

run:
	go run ./cmd/ratelimiter

# Needs the service running (make run, ideally with RL_LOG_LEVEL=warn).
loadtest:
	go run ./cmd/loadtest -scenario all -rps 600 -duration 60s
