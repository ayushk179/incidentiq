.PHONY: dev-key up deps down run test test-race vet lint tidy logs scenario-a scenario-b scenario-c scenario-d scenario-e

-include .env
export

# A local API key in .env, once: the API refuses to start without one.
# The key is written, never printed; use it as $$IQ_API_KEY.
dev-key:
	@if grep -q '^API_KEYS=.' .env 2>/dev/null; then echo "API_KEYS already set in .env"; \
	else sed -i '/^API_KEYS=$$/d' .env 2>/dev/null; go run ./cmd/apikey -client local -env >> .env && echo "API key added to .env (IQ_API_KEY, API_KEYS)"; fi

# Everything, including the API in a container (the full demo).
up:
	docker compose up -d --build

# Everything except the API, for local development with `make run`.
deps:
	docker compose up -d --build postgres loki alloy prometheus grafana order-service payment-service inventory-service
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
