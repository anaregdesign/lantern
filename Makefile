.DEFAULT_GOAL := all
SHELL := /bin/bash

# Pinned buf version used by the `go run` fallback. Keep in sync with the
# directive in generate.go so local and CI behaviour match.
BUF_VERSION := v1.70.0
BUF        ?= $(shell command -v buf 2>/dev/null)
ifeq ($(BUF),)
BUF := go run github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
endif

.PHONY: all generate envdoc proto proto-lint proto-format proto-breaking proto-deps \
        build test test-race fmt vet lint tidy vuln clean

# Regenerate the protobuf stubs with the pinned Buf toolchain.
all: generate

generate:
	go generate ./...

# Regenerate the operator-facing env-var reference (docs/env.md) from the
# envconfig registry (#847).
envdoc:
	cd server && go run ./internal/envdoc/cmd -out ../docs/env.md

proto:
	$(BUF) generate

proto-lint:
	$(BUF) lint

proto-format:
	$(BUF) format -d --exit-code

proto-breaking:
	$(BUF) breaking --against '.git#branch=main'

proto-deps:
	$(BUF) dep update

build:
	go build -v ./...

test:
	go test -v ./...

test-race:
	go test -race -shuffle=on -covermode=atomic -coverprofile=coverage.out ./...

fmt:
	gofmt -s -w .

vet:
	go vet ./...

lint:
	golangci-lint run ./...

tidy:
	go mod tidy

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

clean:
	rm -rf bin dist coverage.out
