# Multi-stage build for the inventory-mgmt server.
# Stage 1: build a static Linux binary.
# Stage 2: copy it into a distroless image so the runtime has no shell,
#          no package manager, no extra attack surface.

# syntax=docker/dockerfile:1.7
FROM golang:1.22-alpine AS builder
WORKDIR /src
ENV CGO_ENABLED=0 GOOS=linux GOFLAGS="-trimpath"

# Cache the dep download layer separately from the source code.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go build -ldflags="-s -w" -o /out/server ./cmd/server

# Distroless: no shell, no apt, no curl. Smallest viable runtime.
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=builder /out/server /app/server
USER nonroot:nonroot
# gRPC, HTTP, metrics
EXPOSE 9090 8080 9091
ENTRYPOINT ["/app/server"]
