# Makefile for mebo project
# Usage: make [target]

# Configuration
TEST_TIMEOUT    := 5m
LINT_TIMEOUT    := 5m
COVERAGE_DIR    := ./.coverage
COVERAGE_OUT    := $(COVERAGE_DIR)/coverage.out
COVERAGE_HTML   := $(COVERAGE_DIR)/coverage.html
ENCODING_PKG    := ./internal/encoding/...
# Fuzz targets (package:target) that take untrusted bytes; `make fuzz` runs each for FUZZ_TIME.
FUZZ_TARGETS    := ./blob:FuzzNumericDecoder ./blob:FuzzTextDecoder ./blob:FuzzStripMetricNames \
                   ./blob:FuzzNumericBlobSetMaterializeMetric ./blob:FuzzExtractNumeric ./blob:FuzzExtractText \
                   ./internal/encoding/fused:FuzzFusedDecoders ./internal/encoding/value/alp:FuzzALPDecode \
                   ./internal/encoding/value/chimp:FuzzChimpGroupDecode ./internal/encoding/value/chimp:FuzzChimpEncodeKernel
FUZZ_TIME       ?= 30s

# Source files
ALL_GO_FILES    := $(shell find . -name "*.go" -not -path "./tests/fbs_compare/*" -not -path "./vendor/*")
# Root-module test dirs only. Everything under tests/ is a separate Go module
# (own go.mod) and cannot be tested from the root module; those run via
# TEST_SUBMODULES below.
TEST_DIRS       := $(sort $(dir $(shell find . -name "*_test.go" -not -path "./tests/*" -not -path "./vendor/*")))
# Nested modules (own go.mod) whose tests run as part of `make test`.
TEST_SUBMODULES := tests/measurev2
LATEST_GIT_TAG  := $(shell git describe --tags --abbrev=0 2>/dev/null || echo "v0.0.0")

# Linter configuration
LINTER_GOMOD          := -modfile=linter.go.mod
GOLANGCI_LINT_VERSION := 2.12.2

# Go version detection for feature gating
GO_MINOR        := $(shell go version | sed 's/.*go[0-9][0-9]*\.\([0-9][0-9]*\).*/\1/')

# Default target
.DEFAULT_GOAL := help

.PHONY: fix test test-encoding-simd test-fusion fuzz test-race test-short coverage coverage-html lint fmt vet bench clean gomod-tidy update-pkg-cache ci

fix:
	@echo "Running go fmt and goimports..."
	@gofmt -s -w .
	@goimports -w $(ALL_GO_FILES)
	@echo "Code formatted."
	@go fix ./...
	@echo "go fix applied to all files."

## test: Run all tests with race detector, CGO disabled, and focused SIMD encoder coverage
test: clean-test-results
	@echo "Running tests with race detector..."
	@CGO_ENABLED=1 go test $(TEST_DIRS) -short -timeout=$(TEST_TIMEOUT) -race || (echo "Tests failed with race detector" && exit 1)
	@echo "Running tests with CGO_ENABLED=0..."
	@CGO_ENABLED=0 go test $(TEST_DIRS) -short -timeout=$(TEST_TIMEOUT) || (echo "Tests failed with CGO disabled" && exit 1)
	@if [ $(GO_MINOR) -ge 26 ]; then \
		echo "Running internal/encoding tests with GOEXPERIMENT=simd..."; \
		GOEXPERIMENT=simd go test $(ENCODING_PKG) -short -timeout=$(TEST_TIMEOUT) || (echo "SIMD tests failed for $(ENCODING_PKG)" && exit 1); \
	else \
		echo "Skipping GOEXPERIMENT=simd tests (requires Go >= 1.26, found Go 1.$(GO_MINOR))"; \
	fi
	@for mod in $(TEST_SUBMODULES); do \
		echo "Running $$mod submodule tests..."; \
		(cd $$mod && CGO_ENABLED=1 go test ./... -short -timeout=$(TEST_TIMEOUT) -race) || (echo "Tests failed for $$mod" && exit 1); \
	done
	@echo "All tests passed!"

## test-fusion: Run the ALP byte-identity tests on a build where Go fuses multiply-add (GOAMD64=v3; needs an FMA CPU)
test-fusion: clean-test-results
	@echo "Running ALP byte-identity tests with GOAMD64=v3..."
	@GOAMD64=v3 go test ./internal/encoding/value/alp/ -count=1 -timeout=$(TEST_TIMEOUT) \
		-run 'TestALPIdentityDigest|GoldenBytes|TestAlpBestEF_Differential|TestALPBestEFSIMD_Selection' \
		|| (echo "ALP byte-identity tests failed with GOAMD64=v3" && exit 1)

## test-encoding-simd: Run internal/encoding tests with GOEXPERIMENT=simd (requires Go >= 1.26)
test-encoding-simd: clean-test-results
	@if [ $(GO_MINOR) -ge 26 ]; then \
		echo "Running internal/encoding tests with GOEXPERIMENT=simd..."; \
		GOEXPERIMENT=simd go test $(ENCODING_PKG) -short -timeout=$(TEST_TIMEOUT) || (echo "SIMD tests failed for $(ENCODING_PKG)" && exit 1); \
		echo "SIMD tests passed for $(ENCODING_PKG)!"; \
	else \
		echo "Skipping GOEXPERIMENT=simd tests (requires Go >= 1.26, found Go 1.$(GO_MINOR))"; \
	fi

## fuzz: Fuzz each decoding entry point for FUZZ_TIME (default 30s); a failing input lands in <package>/testdata/fuzz/
fuzz:
	@for entry in $(FUZZ_TARGETS); do \
		pkg=$${entry%%:*}; target=$${entry##*:}; \
		echo "Fuzzing $$pkg $$target for $(FUZZ_TIME)..."; \
		go test $$pkg -run '^$$' -fuzz "^$$target$$" -fuzztime=$(FUZZ_TIME) || exit 1; \
	done

## test-race: Run tests with race detector only
test-race: clean-test-results
	@echo "Running tests with race detector..."
	@CGO_ENABLED=1 go test ./... -race -timeout=$(TEST_TIMEOUT)

## test-short: Run short tests only
test-short: clean-test-results
	@echo "Running short tests..."
	@go test ./... -short -timeout=$(TEST_TIMEOUT)

## coverage: Generate test coverage report
coverage: clean-test-results
	@mkdir -p $(COVERAGE_DIR)
	@echo "Generating coverage report..."
	@go test ./... -coverprofile=$(COVERAGE_OUT) -covermode=atomic -timeout=$(TEST_TIMEOUT)
	@go tool cover -func=$(COVERAGE_OUT) | tail -1

## coverage-html: Generate HTML coverage report and open in browser
coverage-html: coverage
	@echo "Generating HTML coverage report..."
	@go tool cover -html=$(COVERAGE_OUT) -o $(COVERAGE_HTML)
	@echo "Coverage report generated: $(COVERAGE_HTML)"

## bench: Run benchmarks
bench:
	@echo "Running benchmarks..."
	@go test ./... -bench=. -benchmem -run=^$$ -timeout=$(TEST_TIMEOUT)

## bench-measure: Run encoding benchmark matrix and save JSON results
bench-measure:
	@echo "Running encoding benchmark matrix..."
	@mkdir -p .benchmarks
	@cd tests/measurev2 && go run . -pretty -verbose -output ../../.benchmarks/measure_results.json
	@echo "Results saved to .benchmarks/measure_results.json"


## bench-report: Check the report tools, then run the layout-averaged report benchmarks (about 10 min; REPORT_OUT=dir)
bench-report:
	@python3 .agents/skills/update-performance-report/scripts/check_report_tools.py
	@tests/measurev2/layouts.sh -o "$(or $(REPORT_OUT),.benchmarks/report-$(shell date +%Y%m%d-%H%M%S))"

## bench-gorilla-decoder: Compare Numeric Gorilla decoder benchmarks against a baseline commit
bench-gorilla-decoder:
	@if [ -z "$(BASELINE)" ]; then \
		echo "Error: BASELINE variable is required. Example: make bench-gorilla-decoder BASELINE=HEAD~1"; \
		exit 1; \
	fi
	@OUTPUT_DIR=$(OUTPUT_DIR) COUNT=$(COUNT) ./scripts/bench_numeric_gorilla_decoder.sh --baseline "$(BASELINE)" ${COUNT:+--count $(COUNT)} ${OUTPUT_DIR:+--output $(OUTPUT_DIR)} $(EXTRA_FLAGS)

## clean-test-results: Clean test artifacts
clean-test-results:
	@rm -f test.log *.pprof
	@rm -rf $(COVERAGE_DIR)
	@go clean -testcache

##@ Code Quality

.PHONY: linter-update linter-version
linter-update:
	@echo "Install/update linter tool..."
	@go get -tool $(LINTER_GOMOD) github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$(GOLANGCI_LINT_VERSION)
	@go mod verify $(LINTER_GOMOD)

linter-version:
	@go tool $(LINTER_GOMOD) golangci-lint --version

## lint: Run linters
lint:
	@echo "Checking golangci-lint version..."
	@INSTALLED_VERSION=$$(go tool $(LINTER_GOMOD) golangci-lint --version 2>/dev/null | grep -oE 'version [^ ]+' | cut -d' ' -f2 || echo "not-installed"); \
	if [ "$$INSTALLED_VERSION" = "not-installed" ]; then \
		echo "Error: golangci-lint not found. Run 'make linter-update' to install."; \
		exit 1; \
	elif [ "$$INSTALLED_VERSION" != "$(GOLANGCI_LINT_VERSION)" ]; then \
		echo "Warning: golangci-lint version mismatch!"; \
		echo "  Expected: $(GOLANGCI_LINT_VERSION)"; \
		echo "  Installed: $$INSTALLED_VERSION"; \
		echo "  Run 'make linter-update' to install the correct version."; \
		exit 1; \
	else \
		echo "✓ golangci-lint $(GOLANGCI_LINT_VERSION) is installed"; \
	fi
	@echo "Running linters..."
	@go tool $(LINTER_GOMOD) golangci-lint run --timeout=$(LINT_TIMEOUT)

## fmt: Format code
fmt:
	@echo "Formatting code..."
	@gofmt -s -w .
	@goimports -w $(ALL_GO_FILES)

## vet: Run go vet
vet:
	@echo "Running go vet..."
	@go vet ./...

##@ Build & Dependencies

## gomod-tidy: Tidy go.mod and go.sum
gomod-tidy:
	@echo "Tidying go modules..."
	@go mod tidy
	@go mod verify

## update-pkg-cache: Update Go package cache with latest git tag
update-pkg-cache:
	@echo "Updating package cache with latest git tag: $(LATEST_GIT_TAG)"
	@curl -sf https://proxy.golang.org/github.com/arloliu/mebo/@v/$(LATEST_GIT_TAG).info > /dev/null || \
		echo "Warning: Failed to update package cache"

##@ Cleanup

## clean: Clean all build artifacts and caches
clean: clean-test-results
	@echo "Cleaning build artifacts..."
	@go clean -cache -modcache -i -r
	@rm -rf dist/ bin/

##@ CI/CD

## ci: Run all CI checks (lint, test, coverage)
ci: lint vet test coverage
	@echo "All CI checks passed!"
