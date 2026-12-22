.PHONY: up down run test test-race vet lint tidy

-include .env
export

up:
	docker compose up -d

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
