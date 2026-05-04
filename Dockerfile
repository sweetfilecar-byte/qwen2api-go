# Multi-stage build for minimal Go binary
# Stage 1: Build
FROM golang:1.23-alpine AS builder

RUN apk add --no-cache git ca-certificates

WORKDIR /build

# Cache dependencies
COPY go.mod go.sum ./
RUN go mod download

# Build
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -ldflags="-s -w" -o /build/server ./cmd/server

# Stage 2: Runtime (distroless-like, minimal)
FROM alpine:3.21

RUN apk add --no-cache ca-certificates curl tzdata

# Create non-root user
RUN addgroup -S app && adduser -S app -G app

WORKDIR /workspace

# Copy binary
COPY --from=builder /build/server /usr/local/bin/qwen2api-server

# Create data directories
RUN mkdir -p /workspace/data /workspace/logs && \
    chown -R app:app /workspace

# Copy frontend static files (if built)
# COPY frontend/dist /workspace/frontend/dist

USER app

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=10s --start-period=15s --retries=3 \
    CMD curl -f http://localhost:8080/healthz || exit 1

ENTRYPOINT ["qwen2api-server"]
CMD ["--config", ".env"]
