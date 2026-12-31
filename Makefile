# The commands used in this Makefile expect to be interpreted by bash.
# Adapted from Funnel's Makefile:
# https://github.com/ohsu-comp-bio/funnel/blob/master/Makefile

SHELL := /bin/bash

TESTS=$(shell go list ./... | grep -v /vendor/)
FORMAT_PATHS := cmd/ internal/ pkg/ tests/ $(wildcard *.go)

git_commit := $(shell git rev-parse --short HEAD)
git_branch := $(shell git symbolic-ref -q --short HEAD)
git_upstream := $(shell git config --get remote.origin.url)
export GIT_BRANCH = $(git_branch)
export GIT_UPSTREAM = $(git_upstream)

# Determine if the current commit has a tag
git_tag := $(shell git describe --tags --exact-match --abbrev=0 2>/dev/null)

ifeq ($(git_tag),)
    version := unknown
else
    version := $(git_tag)
endif

VERSION_LDFLAGS=\
 -X "github.com/calypr/git-drs/version.BuildDate=$(shell date)" \
 -X "github.com/calypr/git-drs/version.GitCommit=$(git_commit)" \
 -X "github.com/calypr/git-drs/version.GitBranch=$(git_branch)" \
 -X "github.com/calypr/git-drs/version.GitUpstream=$(git_upstream)" \
 -X "github.com/calypr/git-drs/version.Version=$(version)"

export CGO_ENABLED=0

# Build the code
install:
	@go install -ldflags '$(VERSION_LDFLAGS)' .

# Build the code
build:
	@go build -ldflags '$(VERSION_LDFLAGS)' -buildvcs=false .

lint-depends:
	go install golang.org/x/tools/cmd/goimports@latest
	go install github.com/client9/misspell/cmd/misspell@latest

# Run code style and other checks
lint: lint-errors
	@echo "Running go vet..."
	@go vet ./...
	@echo "Running gofmt..."
	@files="$$(gofmt -s -l $(FORMAT_PATHS))" || exit $$?; \
	if [ -n "$$files" ]; then \
		printf "%s\n" "$$files"; \
		echo "Please run: gofmt -s -w $(FORMAT_PATHS)"; \
		exit 1; \
	fi
	@echo "Running goimports..."
	@files="$$(goimports -l $(FORMAT_PATHS))" || exit $$?; \
	if [ -n "$$files" ]; then \
		printf "%s\n" "$$files"; \
		echo "Please run: goimports -w $(FORMAT_PATHS)"; \
		exit 1; \
	fi
	@echo "Running misspell..."
	@misspell -error cmd/ internal/ pkg/ tests/ docs/ *.go *.md Makefile
	@echo "✅ All lint checks passed!"

.PHONY: lint-errors
lint-errors:
	@echo "Checking for discarded Go errors..."
	@set -e; dir="$$(mktemp -d)"; trap 'rm -rf "$$dir"' EXIT; \
		go build -o "$$dir/noignorederror" ./internal/lint/noignorederror; \
		go vet -vettool="$$dir/noignorederror" ./...; \
		go vet -tags=integration -vettool="$$dir/noignorederror" ./...

# Auto-fix formatting issues
fmt:
	@echo "Formatting with gofmt..."
	@gofmt -s -w $(FORMAT_PATHS)
	@echo "Formatting with goimports..."
	@goimports -w $(FORMAT_PATHS)
	@echo "✅ Formatting complete!"

# Run all tests
test:
	@go test $(TESTS)

test-verbose:
	@go test -v $(TESTS)

# Run tests with coverage
test-coverage:
	@pkgs="$$(GOTOOLCHAIN=auto go list -f '{{if or (gt (len .TestGoFiles) 0) (gt (len .XTestGoFiles) 0)}}{{.ImportPath}}{{end}}' ./... | sed '/^$$/d')"; \
	if [ -z "$$pkgs" ]; then echo "error: no test packages discovered for coverage" >&2; exit 1; fi; \
	GOCOVERDIR= go test -v -race -coverprofile=coverage.out -covermode=atomic $$pkgs
	@GOCOVERDIR= go tool cover -func=coverage.out | tail -1

# Run full repo coverage and store artifacts in coverage/
coverage:
	@mkdir -p coverage
	@pkgs="$$(GOTOOLCHAIN=auto go list -f '{{if or (gt (len .TestGoFiles) 0) (gt (len .XTestGoFiles) 0)}}{{.ImportPath}}{{end}}' ./... | sed '/^$$/d')"; \
	if [ -z "$$pkgs" ]; then echo "error: no test packages discovered for coverage" >&2; exit 1; fi; \
	GOCOVERDIR= GOTOOLCHAIN=auto go test $$pkgs -coverpkg=./... -coverprofile=coverage/combined.out -covermode=atomic
	@GOCOVERDIR= GOTOOLCHAIN=auto go tool cover -func=coverage/combined.out | tee coverage/summary.txt | tail -1
	@echo "Coverage profile: coverage/combined.out"
	@echo "Coverage summary: coverage/summary.txt"

# Focused coverage for transfer paths
coverage-transfers:
	@mkdir -p coverage
	@GOCOVERDIR= GOTOOLCHAIN=auto go test ./pkg/transfer/... -coverprofile=coverage/transfers.out -covermode=atomic
	@GOCOVERDIR= GOTOOLCHAIN=auto go tool cover -func=coverage/transfers.out | tee coverage/transfers_summary.txt | tail -1
	@echo "Coverage profile: coverage/transfers.out"
	@echo "Coverage summary: coverage/transfers_summary.txt"

# Generate HTML coverage report
coverage-html: test-coverage
	@GOCOVERDIR= go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report generated: coverage.html"
	@echo "Open it with: open coverage.html (macOS) or xdg-open coverage.html (Linux)"

coverage-html-full: coverage
	@GOCOVERDIR= GOTOOLCHAIN=auto go tool cover -html=coverage/combined.out -o coverage/combined.html
	@echo "Coverage report generated: coverage/combined.html"
	@echo "Open it with: open coverage/combined.html (macOS) or xdg-open coverage/combined.html (Linux)"

# View coverage in browser
coverage-view: coverage-html
	@open coverage.html || xdg-open coverage.html || echo "Please open coverage.html manually"

# Make everything usually needed to prepare for a pull request
full: proto install tidy lint test website webdash

# Remove build/development files.
clean:
	@rm -rf ./bin ./test_tmp ./build ./buildtools

.PHONY: proto proto-lint website docker webdash build debug clean fmt lint coverage coverage-transfers coverage-html-full test install
