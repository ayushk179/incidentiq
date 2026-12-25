.PHONY: up deps down run test test-race vet lint tidy logs scenario-a scenario-b scenario-c scenario-d scenario-e

-include .env
export

# Everything, including the API in a container (the full demo).
up:
	docker compose up -d --build

# Everything except the API, for local development with `make run`.
deps:
	docker compose up -d --build postgres loki alloy grafana order-service payment-service inventory-service
	docker compose stop api 2>/dev/null || true

down:
	docker compose down

run:
	go run ./cmd/api

test:
	go test ./...

test-race:
	go test -race ./...

vet:
	go vet ./...

lint:
	golangci-lint run ./...

tidy:
	go mod tidy

logs:
	docker compose logs -f --tail=50

scenario-a:
	bash scripts/scenarios.sh a

scenario-b:
	bash scripts/scenarios.sh b

scenario-c:
	bash scripts/scenarios.sh c

scenario-d:
	bash scripts/scenarios.sh d

scenario-e:
	bash scripts/scenarios.sh e
