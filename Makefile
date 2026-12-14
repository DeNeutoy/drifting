.PHONY: build test clean

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build: ## Build single drifting binary into ./bin/
	CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=$(VERSION)" -o bin/drifting ./cmd/drifting

test: ## Run Go unit tests
	go test -v ./...

clean: ## Remove built binaries
	rm -rf bin/ dist/
