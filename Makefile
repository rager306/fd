GO ?= go
PYTHON ?= python3
GO_TAGS ?= go_json
GOLANGCI_LINT_VERSION ?= v2.16.0
GOLANGCI_LINT ?= $(if $(shell golangci-lint version 2>/dev/null | grep -F "$(patsubst v%,%,$(GOLANGCI_LINT_VERSION))"),golangci-lint,$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION))
GOVULNCHECK_VERSION ?= v1.10.0
GOVULNCHECK ?= $(if $(shell command -v govulncheck 2>/dev/null),govulncheck,$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION))
FD_BURST_BIN ?= api/dist/fd-burst

.PHONY: help fmt fmt-fix toolchain-check vet vet-integration lint guard-cli test test-full test-python vuln check fd-burst bench docker-build

help:
	@echo "Targets:"
	@echo "  make check            Run all local CI gates (fmt, toolchain-check, vet, vet-integration, lint, guard-cli, test, test-python, vuln)"
	@echo "  make fmt              Verify Go formatting without modifying files"
	@echo "  make fmt-fix          Format Go files under api/ in place"
	@echo "  make toolchain-check  Verify aligned Go toolchain policy (Dockerfiles == go.mod) and CI tool pins"
	@echo "  make vet              Run go vet -tags=$(GO_TAGS)"
	@echo "  make vet-integration  Vet and compile tests/integration without running it"
	@echo "  make lint             Run golangci-lint v2 with --build-tags=$(GO_TAGS)"
	@echo "  make test             Run unit tests (-short -race -count=1 -tags=$(GO_TAGS))"
	@echo "  make test-full        Run full Go test suite (-race -count=1 -tags=$(GO_TAGS))"
	@echo "  make test-python      Run offline Python unit tests (tools/burst, tools/model_ab)"
	@echo "  make fd-burst         Build the native Go burst CLI to $(FD_BURST_BIN)"
	@echo "  make guard-cli        Build cmd/fd-burst and verify it imports only Go stdlib and fd-api packages"
	@echo "  make vuln             Run govulncheck -tags=$(GO_TAGS)"
	@echo "  make bench            Run Go benchmarks under api/ (-count=3)"
	@echo "  make docker-build     Build the production fd-api Docker image"

fmt:
	@unformatted=$$(gofmt -l api tests/integration); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files (run 'make fmt-fix'):"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

fmt-fix:
	gofmt -w api tests/integration

toolchain-check:
	@set -eu; \
	api_go=$$(awk '/^go [0-9]+\.[0-9]+\.[0-9]+$$/ { print $$2; exit }' api/go.mod); \
	int_go=$$(awk '/^go [0-9]+\.[0-9]+\.[0-9]+$$/ { print $$2; exit }' tests/integration/go.mod); \
	df_go=$$(awk '/^FROM golang:[0-9]+\.[0-9]+\.[0-9]+-alpine/ { sub(/^golang:/, "", $$2); sub(/-alpine.*/, "", $$2); print $$2; exit }' api/Dockerfile); \
	dft_go=$$(awk '/^FROM golang:[0-9]+\.[0-9]+\.[0-9]+-alpine/ { sub(/^golang:/, "", $$2); sub(/-alpine.*/, "", $$2); print $$2; exit }' api/Dockerfile.tests); \
	ci_lint=$$(sed -n 's/.*golangci-lint@\([^ ]*\).*/\1/p' .github/workflows/go-quality.yml | head -n 1); \
	ci_vuln=$$(sed -n 's/.*govulncheck@\([^ ]*\).*/\1/p' .github/workflows/go-quality.yml | head -n 1); \
	[ -n "$$api_go" ] && [ -n "$$int_go" ] && [ -n "$$df_go" ] && [ -n "$$dft_go" ] && [ -n "$$ci_lint" ] && [ -n "$$ci_vuln" ] || { echo "toolchain-check: failed to parse one or more version pins"; exit 1; }; \
	[ "$$api_go" = "$$int_go" ] || { echo "toolchain-check: tests/integration/go.mod ($$int_go) != api/go.mod ($$api_go)"; exit 1; }; \
	for pair in "api/Dockerfile:$$df_go" "api/Dockerfile.tests:$$dft_go"; do \
		file=$${pair%%:*}; ver=$${pair#*:}; \
		[ "$$ver" = "$$api_go" ] || { echo "toolchain-check: $$file Go $$ver != api/go.mod ($$api_go)"; exit 1; }; \
	done; \
	[ "$$ci_lint" = "$(GOLANGCI_LINT_VERSION)" ] || { echo "toolchain-check: CI golangci-lint ($$ci_lint) != Makefile ($(GOLANGCI_LINT_VERSION))"; exit 1; }; \
	[ "$$ci_vuln" = "$(GOVULNCHECK_VERSION)" ] || { echo "toolchain-check: CI govulncheck ($$ci_vuln) != Makefile ($(GOVULNCHECK_VERSION))"; exit 1; }; \
	echo "toolchain-check ok: go.mod=$$api_go, docker=$$df_go/$$dft_go, golangci-lint=$$ci_lint, govulncheck=$$ci_vuln"

vet:
	cd api && $(GO) vet -tags=$(GO_TAGS) ./...

vet-integration:
	cd tests/integration && $(GO) vet ./... && $(GO) test -c . -o /dev/null

lint:
	cd api && $(GOLANGCI_LINT) run --build-tags=$(GO_TAGS) --config ../.golangci.yml ./...

test:
	cd api && $(GO) test -tags=$(GO_TAGS) ./... -short -race -count=1

test-full:
	cd api && $(GO) test -tags=$(GO_TAGS) ./... -race -count=1

test-python:
	$(PYTHON) -m unittest discover -s tools/burst -p 'test_*.py' -v
	$(PYTHON) -m unittest discover -s tools/model_ab -p 'test_*.py' -v

vuln:
	cd api && $(GOVULNCHECK) -tags=$(GO_TAGS) ./...

check: fmt toolchain-check vet vet-integration lint guard-cli test test-python vuln

fd-burst:
	@mkdir -p $(dir $(FD_BURST_BIN))
	cd api && $(GO) build -tags=$(GO_TAGS) -o $(abspath $(FD_BURST_BIN)) ./cmd/fd-burst

guard-cli: fd-burst
	@set -eu; \
	cd api; \
	nonstd=$$($(GO) list -tags=$(GO_TAGS) -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./cmd/fd-burst | grep -Ev '^$$|^fd-api(/|$$)' || true); \
	if [ -n "$$nonstd" ]; then \
		echo "guard-cli: cmd/fd-burst imports non-stdlib packages outside fd-api/:"; \
		echo "$$nonstd"; \
		exit 1; \
	fi; \
	echo "guard-cli ok: cmd/fd-burst imports only the Go standard library and fd-api packages"

bench:
	cd api && $(GO) test -tags=$(GO_TAGS) -run='^$$' -bench='.' -benchmem -count=3 ./...

docker-build:
	docker compose build api
