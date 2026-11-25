.PHONY: build build-backend web test test-short test-integration lint vet fmt clean run

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build: build-backend

build-backend:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/weirgate ./cmd/weirgate

web:
	cd web && npm ci && npm run build
	rm -rf internal/webdist/assets/*
	touch internal/webdist/assets/.gitkeep
	cp -r web/dist/* internal/webdist/assets/

test:
	go test ./...
	cd protocol && go test ./...

test-short:
	go test -short ./...
	cd protocol && go test -short ./...

# Integration tests need a real PostgreSQL and Redis; see README.
test-integration:
	go test ./...
	cd protocol && go test ./...

vet:
	go vet ./...
	cd protocol && go vet ./...

lint:
	golangci-lint run --config=.golangci.yml ./...
	cd protocol && golangci-lint run --config=../.golangci.yml ./...

fmt:
	gofmt -w .
	go mod tidy
	cd protocol && go mod tidy

run:
	go run ./cmd/weirgate

clean:
	rm -rf bin/
