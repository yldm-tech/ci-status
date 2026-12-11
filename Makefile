GO ?= go
DEMO_ORG ?= yldm-tech

-include .env
export

.PHONY: build test web-build web-test check migrate dev sync-demo sync-project

build:
	$(GO) build ./...

test:
	$(GO) test ./...

web-build:
	cd web && $(GO) tool nsgo build -target web
	cd web && site=$$(ls -d dist/ci-status-*-web 2>/dev/null | head -1) && test -n "$$site" && rm -rf dist/site && ln -s "$$(basename $$site)" dist/site

web-test:
	cd web && $(GO) test ./...

check: build test web-build web-test

migrate:
	$(GO) run ./cmd/sync -migrate-only

dev: web-build
	$(GO) run ./cmd/server

sync-demo:
	$(GO) run ./cmd/sync -org $(DEMO_ORG) -all -max-pages 10 -jobs 40 -timeout 5m

sync-project:
	$(GO) run ./cmd/sync -project $(PROJECT) -max-pages 10 -timeout 5m
