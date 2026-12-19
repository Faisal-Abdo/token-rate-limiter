.PHONY: build test test-integration vet fmt redis-up redis-down run loadtest cluster-up cluster-down cluster-loadtest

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

# Distributed mode: Redis + 3 limiter instances behind an nginx load balancer.
# Public API http://127.0.0.1:8080, admin API and dashboard http://127.0.0.1:8081/dashboard.
cluster-up:
	docker compose --profile app up -d --build --scale limiter=3

cluster-down:
	docker compose --profile app down

# Load test straight at the 3 instances (round-robin), through the cluster's admin port.
# Runs in a container on the compose network, so it needs no local Go.
# PROJECT is the compose project name: the folder name, lowercased, without spaces.
PROJECT ?= tokenbucketlimter
cluster-loadtest:
	docker run --rm --network $(PROJECT)_default -v "$(CURDIR):/src:ro" -w /src \
		-e GOFLAGS=-buildvcs=false -e GOCACHE=/tmp/gocache golang:1.26 \
		go run ./cmd/loadtest -scenario all -rps 600 -duration 60s \
		-target http://$(PROJECT)-limiter-1:8080,http://$(PROJECT)-limiter-2:8080,http://$(PROJECT)-limiter-3:8080 \
		-admin http://lb:8081
