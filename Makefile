# Build configuration
# Usage: make build

VERSION ?= $(shell git describe --tags --always --abbrev=0 2>/dev/null || echo "dev")
BUILD_TIME ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
BUILD_PLATFORM ?= $(shell go env GOOS)/$(shell go env GOARCH)

setup:
	@echo "Installing mise and toolchain..."
	@if command -v mise > /dev/null 2>&1; then \
		MISE=$$(command -v mise); \
	else \
		curl -sS https://mise.run/ | sh; \
		MISE="$$HOME/.local/bin/mise"; \
	fi; \
	$$MISE install
	@echo "Toolchain ready."

# build: host CLI binary
GITHUB_CLIENT_ID ?=
GITLAB_CLIENT_ID ?=

build:
	@echo "Building akama (host CLI)..."
	go build -ldflags "\
	-X github.com/jullury/akama/internal/config.Version=$(VERSION) \
	-X github.com/jullury/akama/internal/config.BuildTime=$(BUILD_TIME) \
	-X github.com/jullury/akama/internal/config.BuildPlatform=$(BUILD_PLATFORM) \
	-X github.com/jullury/akama/internal/config.GitHubClientID=$(GITHUB_CLIENT_ID) \
	-X github.com/jullury/akama/internal/config.GitLabClientID=$(GITLAB_CLIENT_ID)" \
	-o akama .
	@echo "Build complete: ./akama (version: $(VERSION))"

# start: build and start the daemon
start: build
	@echo "Stopping any running akama instance..."
	@./akama stop 2>/dev/null || true
	@sleep 1
	@echo "Starting akama..."
	@./akama start
	@echo "Akama started."

# dist: cross-compile host CLI for all platforms
dist:
	@echo "Building release binaries for all platforms..."
	@mkdir -p dist
	@for pair in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do \
		os=$$(echo $$pair | cut -d/ -f1); \
		arch=$$(echo $$pair | cut -d/ -f2); \
		ext=""; \
		if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		echo "  Building $$os/$$arch..."; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -ldflags "-s -w \
		-X github.com/jullury/akama/internal/config.Version=$(VERSION) \
		-X github.com/jullury/akama/internal/config.BuildTime=$(BUILD_TIME) \
		-X github.com/jullury/akama/internal/config.BuildPlatform=$$os/$$arch \
		-X github.com/jullury/akama/internal/config.GitHubClientID=$(GITHUB_CLIENT_ID) \
		-X github.com/jullury/akama/internal/config.GitLabClientID=$(GITLAB_CLIENT_ID)" \
		-o "dist/akama-$$os-$$arch$$ext" . ; \
	done
	@echo "Host CLI binaries written to dist/"

release:
	@echo "Release is now handled by semantic-release on push to main."
	@echo "Ensure your commits follow conventional commits: https://www.conventionalcommits.org/"

# clean: remove all built artifacts
clean:
	rm -f akama akama-daemon
	rm -rf dist
