.PHONY: build test run clean install release quality install-hooks

# Version detection
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
VERSION_PKG := github.com/jyablonski/goarctis/pkg/version
LDFLAGS := -X $(VERSION_PKG).Version=$(VERSION)

# Build the binary
build:
	go build -ldflags "$(LDFLAGS)" -o bin/goarctis cmd/goarctis/main.go

# Run tests (exclude cmd directories to avoid covdata tool error in Go 1.26)
test:
	gotestsum -- $$(go list ./... | grep -v '/cmd/') -cover

# Run tests in CI with coverage output for Coveralls (exclude cmd directories)
test-ci:
	gotestsum -- $$(go list ./... | grep -v '/cmd/') -coverprofile=coverage.out

# Run tests with coverage report (exclude cmd directories)
test-coverage:
	gotestsum -- $$(go list ./... | grep -v '/cmd/') -coverprofile=coverage.out
	go tool cover -html=coverage.out

# Tool versions for `make quality`; keep in sync with .github/workflows/quality-go.yaml.
# GOTOOLCHAIN pins Go to the CI minor version because golangci-lint and
# deadcode built for go1.26 can't type-check a newer local stdlib (e.g. Arch's).
QUALITY_GO_TOOLCHAIN ?= go1.26.11
GOLANGCI_LINT_VERSION ?= v2.12.1
DEADCODE_VERSION ?= v0.44.0

# Run the same checks as the Go Quality CI workflow (also runs as a pre-commit hook).
# Unlike CI, lint reports every issue instead of capping repeats at 3.
quality:
	bash scripts/check_gofmt_s.sh
	GOTOOLCHAIN=$(QUALITY_GO_TOOLCHAIN) go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run --max-issues-per-linter=0 --max-same-issues=0
	GOTOOLCHAIN=$(QUALITY_GO_TOOLCHAIN) go run golang.org/x/tools/cmd/deadcode@$(DEADCODE_VERSION) -test ./...

# Install the git pre-commit hook defined in .pre-commit-config.yaml
install-hooks:
	pre-commit install

# Run the application
run:
	go run cmd/goarctis/main.go

# Clean build artifacts
clean:
	rm -rf bin/
	rm -f coverage.out

# Install dependencies
deps:
	go mod download
	go mod tidy

# Build for Linux
build-linux:
	GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o bin/goarctis-linux-amd64 cmd/goarctis/main.go

# Build test version (different binary name to avoid conflicts)
# run this when testing locally on your machine w/ code changes
build-test:
	go build -ldflags "$(LDFLAGS)" -o bin/goarctis-test cmd/goarctis/main.go

# Release: create and push a git tag
# example: make release VERSION=v0.2.0
release:
	@if [ -z "$(VERSION)" ] || [ "$(VERSION)" = "dev" ]; then \
		echo "Error: VERSION must be set (e.g., VERSION=v0.2.0)"; \
		exit 1; \
	fi
	@if ! echo "$(VERSION)" | grep -qE '^v[0-9]+\.[0-9]+\.[0-9]+$$'; then \
		echo "Error: VERSION must be in semantic version format (e.g., v0.2.0)"; \
		exit 1; \
	fi
	@echo "Checking git status..."
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "Error: Working directory is not clean. Commit or stash changes first."; \
		exit 1; \
	fi
	@echo "Checking if tag $(VERSION) already exists..."
	@if git rev-parse "$(VERSION)" >/dev/null 2>&1; then \
		echo "Error: Tag $(VERSION) already exists"; \
		exit 1; \
	fi
	@echo "Checking if we're on main branch..."
	@if [ "$$(git rev-parse --abbrev-ref HEAD)" != "main" ]; then \
		echo "Warning: Not on main branch. Continuing anyway..."; \
	fi
	@echo "Creating release tag $(VERSION)..."
	@git tag -a $(VERSION) -m "Release $(VERSION)"
	@echo "Pushing tag $(VERSION) to remote..."
	@git push origin $(VERSION)
	@echo "Release $(VERSION) created and pushed successfully!"
	@echo "GitHub Actions will automatically create a release with the binary."

# Test Razer discovery only
test-razer:
	go run cmd/test-razer/main.go

# Probe the Razer Hammerhead V3 HyperSpeed dongle and dump raw frames
# example: make test-hammerhead ARGS="-duration 60s"
test-hammerhead:
	go run cmd/test-hammerhead/main.go $(ARGS)

# Install to /usr/local/bin
.PHONY: update-systemd
update-systemd:
	@./scripts/update_systemd.sh

.DEFAULT_GOAL := build
