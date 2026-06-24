# Inventory Management — Makefile
# All targets are designed to work on a vanilla machine with: Go 1.22+, Docker.
# Anything else (buf, sqlc, golang-migrate, protoc plugins) is installed by `make tools`.

SHELL        := /bin/bash
GO           ?= go
GOBIN        ?= $(shell $(GO) env GOPATH)/bin
DC           ?= docker compose
COMPOSE_FILE := deploy/compose/docker-compose.yml
PKG          := github.com/vaibhavg/inventory-mgmt
IMAGE        ?= inventory-mgmt:dev

# Toolchain pinning for reproducibility
BUF_VERSION       := v1.34.0
SQLC_VERSION      := v1.26.0
MIGRATE_VERSION   := v4.17.1
GO_GRPC_VERSION   := v1.4.0
GO_PROTO_VERSION  := v1.34.1
GATEWAY_VERSION   := v2.20.0
LINT_VERSION      := v1.59.1

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z_\/-]+:.*?## / {printf "  %-22s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: tools
tools: ## Install dev tools (buf, sqlc, migrate, protoc plugins, lint)
	$(GO) install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	$(GO) install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	$(GO) install -tags 'postgres' github.com/golang-migrate/migrate/v4/cmd/migrate@$(MIGRATE_VERSION)
	$(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@$(GO_PROTO_VERSION)
	$(GO) install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(GO_GRPC_VERSION)
	$(GO) install github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-grpc-gateway@$(GATEWAY_VERSION)
	$(GO) install github.com/golangci/golangci-lint/cmd/golangci-lint@$(LINT_VERSION)

.PHONY: proto
proto: ## Regenerate gRPC + gateway Go code from .proto
	PATH="$(GOBIN):$$PATH" buf generate

.PHONY: sqlc
sqlc: ## Regenerate sqlc Go code from queries/
	PATH="$(GOBIN):$$PATH" sqlc generate

.PHONY: generate
generate: proto sqlc ## Run all codegen

.PHONY: tidy
tidy: ## go mod tidy
	$(GO) mod tidy

.PHONY: build
build: ## Build the server binary
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/server ./cmd/server

.PHONY: run
run: ## Run the full stack via docker-compose
	$(DC) -f $(COMPOSE_FILE) up --build

.PHONY: run-detached
run-detached: ## Run the full stack in the background
	$(DC) -f $(COMPOSE_FILE) up --build -d

.PHONY: stop
stop: ## Stop the docker-compose stack
	$(DC) -f $(COMPOSE_FILE) down -v

.PHONY: logs
logs: ## Tail app logs
	$(DC) -f $(COMPOSE_FILE) logs -f app

.PHONY: test
test: ## Run unit + integration tests with the race detector (requires Docker for testcontainers)
	$(GO) test -race -count=1 -timeout=180s ./...

.PHONY: test-short
test-short: ## Run only fast unit tests (no testcontainers)
	$(GO) test -race -short -count=1 ./...

.PHONY: lint
lint: ## Run golangci-lint
	PATH="$(GOBIN):$$PATH" golangci-lint run ./...

.PHONY: migrate-up
migrate-up: ## Apply migrations against the compose Postgres
	PATH="$(GOBIN):$$PATH" migrate -path internal/db/migrations -database "postgres://app:app@localhost:5432/inventory?sslmode=disable" up

.PHONY: migrate-down
migrate-down: ## Roll back one migration
	PATH="$(GOBIN):$$PATH" migrate -path internal/db/migrations -database "postgres://app:app@localhost:5432/inventory?sslmode=disable" down 1

.PHONY: docker-build
docker-build: ## Build the app docker image locally
	docker build -f deploy/docker/Dockerfile -t $(IMAGE) .

.PHONY: load
load: ## Run the k6 overselling load test against localhost
	docker run --rm --network host -v "$(PWD)/loadtest:/scripts" grafana/k6:0.51.0 run /scripts/overselling.js

.PHONY: k8s-deploy
k8s-deploy: ## Apply k8s manifests to the current kubectl context
	kubectl apply -f deploy/k8s/

.PHONY: k8s-delete
k8s-delete: ## Delete k8s resources
	kubectl delete -f deploy/k8s/

.PHONY: clean
clean: ## Remove build artifacts
	rm -rf bin/ dist/ coverage.txt
