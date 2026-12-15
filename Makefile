.PHONY: build test clean docs-serve docs-build

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build: ## Build single drifting binary into ./bin/
	CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=$(VERSION)" -o bin/drifting ./cmd/drifting

test: ## Run Go unit tests
	go test -v ./...

docs-serve: ## Live-preview Zensical docs locally
	uvx zensical serve

docs-build: ## Build static Zensical docs into ./site/
	uvx zensical build --clean

clean: ## Remove built binaries and docs output
	rm -rf bin/ dist/ site/ .cache/
