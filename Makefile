.PHONY: build run test lint clean docker-build

# Binary name
BINARY := qwen2api-server

# Build the server binary
build:
	CGO_ENABLED=0 go build -ldflags="-s -w" -o $(BINARY) ./cmd/server

# Run the server
run: build
	./$(BINARY) --config .env

# Run tests
test:
	go test ./... -v -count=1

# Run with race detector
test-race:
	go test ./... -v -race -count=1

# Lint (requires golangci-lint)
lint:
	golangci-lint run ./...

# Format code
fmt:
	go fmt ./...

# Vet code
vet:
	go vet ./...

# Build Docker image
docker-build:
	docker build -t qwen2api-go:latest .

# Build Docker image with version tag
docker-build-version:
	docker build -t qwen2api-go:$(shell git describe --tags --always --dirty) .

# Clean build artifacts
clean:
	rm -f $(BINARY)
	go clean -cache

# All checks before commit
check: fmt vet lint test
	@echo "All checks passed"

# Generate go.sum if missing
deps:
	go mod tidy
	go mod download
