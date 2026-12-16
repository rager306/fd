GO ?= go
PYTHON ?= python3
GO_TAGS ?= go_json
GOLANGCI_LINT_VERSION ?= v2.12.2
GOLANGCI_LINT ?= $(if $(shell golangci-lint version 2>/dev/null | grep -F "$(patsubst v%,%,$(GOLANGCI_LINT_VERSION))"),golangci-lint,$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION))
GOVULNCHECK_VERSION ?= v1.10.0
GOVULNCHECK ?= $(if $(shell command -v govulncheck 2>/dev/null),govulncheck,$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION))

.PHONY: help fmt fmt-fix vet vet-integration lint test test-full test-python vuln check bench docker-build

help:
	@echo "Targets:"
	@echo "  make check        Run all local CI gates (fmt, vet, vet-integration, lint, test, test-python, vuln)"
	@echo "  make fmt          Verify Go formatting without modifying files"
	@echo "  make fmt-fix      Format Go files under api/ in place"
	@echo "  make vet              Run go vet -tags=$(GO_TAGS)"
	@echo "  make vet-integration  Vet and compile tests/integration without running it"
	@echo "  make lint         Run golangci-lint v2 with --build-tags=$(GO_TAGS)"
	@echo "  make test         Run unit tests (-short -race -count=1 -tags=$(GO_TAGS))"
	@echo "  make test-full    Run full Go test suite (-race -count=1 -tags=$(GO_TAGS))"
	@echo "  make test-python  Run offline Python unit tests (tools/burst, tools/model_ab)"
	@echo "  make vuln         Run govulncheck -tags=$(GO_TAGS)"
	@echo "  make bench        Run Go benchmarks under api/ (-count=3)"
	@echo "  make docker-build Build the production fd-api Docker image"

fmt:
	@unformatted=$$(gofmt -l api tests/integration); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files (run 'make fmt-fix'):"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

fmt-fix:
	gofmt -w api tests/integration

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

check: fmt vet vet-integration lint test test-python vuln

bench:
	cd api && $(GO) test -tags=$(GO_TAGS) -run='^$$' -bench='.' -benchmem -count=3 ./...

docker-build:
	docker compose build api
