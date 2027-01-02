# FBVault Makefile. Run `make help` for the list of targets.

GO            ?= go
GOLANGCI_LINT ?= golangci-lint
GOVULNCHECK   ?= $(GO) run golang.org/x/vuln/cmd/govulncheck@v1.11.0
BINARY        ?= fbvault
BIN_DIR       ?= bin
IMG           ?= fbvault:dev
# Extra flags of `docker-build`, such as --network=host (CI: see .github/workflows/).
DOCKER_BUILD_FLAGS ?=
# The image's user (distroless nonroot); keep in step with the Dockerfile.
IMAGE_UID     := 65532
ARGS          ?=

# The version is the tag without its v: 0.1.0 for v0.1.0.
VERSION ?= $(patsubst v%,%,$(shell git describe --tags --always --dirty 2>/dev/null || echo dev))
LDFLAGS := -s -w -X main.version=$(VERSION)

# Container tool: docker if installed, otherwise podman.
CONTAINER_TOOL ?= $(shell command -v docker >/dev/null 2>&1 && echo docker || echo podman)

# The e2e tests, and the starter of the containers they and the integration
# tests use (testcontainers-go), are a Go module of their own: the main module,
# and so the packages, don't depend on testcontainers.
E2E_DIR := test/e2e

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

##@ Development

.PHONY: fmt
fmt: ## Format code (gofmt + goimports via golangci-lint)
	$(GOLANGCI_LINT) fmt ./...
	cd $(E2E_DIR) && $(GOLANGCI_LINT) fmt ./...

.PHONY: vet
vet: ## Run go vet (all build tags)
	$(GO) vet -tags integration ./...
	$(GO) vet -C $(E2E_DIR) -tags e2e ./...

.PHONY: lint
lint: ## Run golangci-lint
	$(GOLANGCI_LINT) run ./...
	cd $(E2E_DIR) && $(GOLANGCI_LINT) run ./...

.PHONY: vulncheck
vulncheck: ## Look for known vulnerabilities in the dependencies and in Go (needs network)
	$(GOVULNCHECK) -tags integration ./...
	$(GOVULNCHECK) -C $(E2E_DIR) -tags e2e ./...

.PHONY: tidy
tidy: ## Tidy go.mod and go.sum
	$(GO) mod tidy
	$(GO) -C $(E2E_DIR) mod tidy

##@ Test

.PHONY: test
test: ## Run unit tests with the race detector
	$(GO) test -race ./...

.PHONY: test-integration
test-integration: ## Run integration tests against Firebird containers (started and removed by the tests; needs docker)
	$(GO) build -C $(E2E_DIR) -o '$(abspath $(BIN_DIR)/withservices)' ./cmd/withservices
	$(BIN_DIR)/withservices $(GO) test -race -tags integration -count=1 ./...

# Extra `go test` flags of the e2e tests, such as E2E_FLAGS='-run TestBackup'. CI
# sets -v, to show each test and its time.
E2E_FLAGS ?=
# The timeout leaves time to pull the images. The tests mostly wait, so more of
# them than the processors can run together.
# Only the package with the tests: with more than one, go test shows the output of
# -v at the end.
E2E_TEST := $(GO) test -C $(E2E_DIR) -race -tags e2e -count=1 -parallel 16 -timeout 30m $(E2E_FLAGS)

.PHONY: test-e2e
test-e2e: build ## Build the binary and run e2e tests against Firebird containers (started and removed by the tests; needs docker)
	TEST_BIN='$(abspath $(BIN_DIR)/$(BINARY))' $(E2E_TEST) .

.PHONY: test-image
test-image: docker-build build ## Build the container image and run its e2e tests against Firebird containers
	TEST_BIN='$(abspath $(BIN_DIR)/$(BINARY))' TEST_IMAGE='$(IMG)' TEST_IMAGE_VERSION='$(VERSION)' \
		TEST_CONTAINER_TOOL='$(CONTAINER_TOOL)' $(E2E_TEST) -run '^TestImage' .

.PHONY: test-e2e-cli
test-e2e-cli: build ## Build the binary and run only the e2e tests that need no Firebird (CI)
	TEST_NO_SERVICES=1 TEST_BIN='$(abspath $(BIN_DIR)/$(BINARY))' $(E2E_TEST) .

.PHONY: cover
cover: ## Run unit tests with coverage report
	$(GO) test -race -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out

##@ Build

.PHONY: build
build: ## Build the binary into bin/
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/$(BINARY) ./cmd/fbvault

.PHONY: run
run: ## Run locally; pass arguments with ARGS="..."
	$(GO) run ./cmd/fbvault $(ARGS)

.PHONY: docker-build
docker-build: ## Build the container image (IMG=<registry>/fbvault:<tag>)
	$(CONTAINER_TOOL) build $(DOCKER_BUILD_FLAGS) --build-arg VERSION=$(VERSION) -t $(IMG) .

##@ Release

DIST_DIR     ?= dist
RELEASE_NAME := fbvault_$(VERSION)_linux_amd64
PKG_FILE_VERSION := $(subst -,~,$(VERSION))

.PHONY: dist
dist: ## Pack bin/fbvault for linux/amd64 into dist/, with the packages of the same version if built, and SHA256SUMS
	@test "$$($(BIN_DIR)/$(BINARY) version)" = "fbvault $(VERSION)" || \
		{ echo "$(BIN_DIR)/$(BINARY) is not version $(VERSION): run \`make build\`" >&2; exit 1; }
	rm -rf '$(DIST_DIR)'/fbvault* '$(DIST_DIR)/SHA256SUMS'
	mkdir -p '$(DIST_DIR)/$(RELEASE_NAME)'
	cp '$(BIN_DIR)/$(BINARY)' LICENSE README.md CHANGELOG.md '$(DIST_DIR)/$(RELEASE_NAME)/'
	tar -C '$(DIST_DIR)' --owner=0 --group=0 -czf '$(DIST_DIR)/$(RELEASE_NAME).tar.gz' '$(RELEASE_NAME)'
	rm -r '$(DIST_DIR)/$(RELEASE_NAME)'
	@# The packages have 0.1.0~rc.1 for 0.1.0-rc.1, which a release link can't.
	cd '$(DIST_DIR)' && for f in packages/rpm/fbvault-$(PKG_FILE_VERSION)-*.x86_64.rpm packages/deb/fbvault_$(PKG_FILE_VERSION)-*_amd64.deb; do \
		[ ! -f "$$f" ] || cp "$$f" "$$(basename "$$f" | tr '~' -)" || exit 1; done
	cd '$(DIST_DIR)' && sha256sum fbvault* > SHA256SUMS

# A pre-release (0.1.0-rc.1) has no section of its own: its notes are those
# of [Unreleased], or of the version it comes before once that is written.
.PHONY: release-notes
release-notes: ## Print the CHANGELOG section of VERSION
	@notes() { awk -v h="## [$$1]" 'index($$0, "## [") == 1 { on = index($$0, h) == 1; next } on' CHANGELOG.md; }; \
	out="$$(notes '$(VERSION)')"; \
	case '$(VERSION)' in *-*) \
		[ -n "$$out" ] || out="$$(notes '$(firstword $(subst -, ,$(VERSION)))')"; \
		[ -n "$$out" ] || out="$$(notes Unreleased)";; \
	esac; \
	[ -n "$$out" ] || { echo "CHANGELOG.md has no section [$(VERSION)]" >&2; exit 1; }; \
	printf '%s\n' "$$out"

# The steps of the release job, see packaging/release.sh. They publish.
RELEASE_ENV := VERSION='$(VERSION)' RELEASE_IMAGE='$(RELEASE_IMAGE)' DIST_DIR='$(DIST_DIR)' CONTAINER_TOOL='$(CONTAINER_TOOL)'

.PHONY: release-check
release-check: ## Check that VERSION, whose tag is on this commit, can be released
	$(RELEASE_ENV) packaging/release.sh check

.PHONY: release-image
release-image: ## Build the image of VERSION and push it to RELEASE_IMAGE
	$(RELEASE_ENV) packaging/release.sh image

.PHONY: release-github
release-github: ## Create the GitHub release of VERSION with the files of `make dist`
	$(RELEASE_ENV) packaging/release.sh github

# Packages: see packaging/build.sh. PKG_REF is the commit to package.
PKG_REF ?= HEAD
PKG_ENV := PKG_REF='$(PKG_REF)' PKG_DIR='$(DIST_DIR)/packages' CONTAINER_TOOL='$(CONTAINER_TOOL)'

.PHONY: package-sources
package-sources: ## Make the source archives of the RPM and deb packages (dist/packages/sources)
	$(PKG_ENV) packaging/build.sh sources

.PHONY: rpm
rpm: ## Build the RPM packages of a commit in RHEL 10 (UBI) and Fedora containers (dist/packages/rpm)
	$(PKG_ENV) packaging/build.sh rpm

.PHONY: deb
deb: ## Build the deb package of a commit in a Debian container (dist/packages/deb)
	$(PKG_ENV) packaging/build.sh deb

# The tests install the packages in containers, and compare the binary's version
# with that of PKG_REF.
PKG_TEST := TEST_PACKAGE_VERSION='$(patsubst v%,%,$(shell git describe --tags --always $(PKG_REF) 2>/dev/null))' \
	TEST_CONTAINER_TOOL='$(CONTAINER_TOOL)' $(E2E_TEST)

.PHONY: test-rpm
test-rpm: rpm ## Build the RPM packages and test their installation
	TEST_RPM_DIR='$(abspath $(DIST_DIR)/packages/rpm)' $(PKG_TEST) -run '^TestPackage' .

.PHONY: test-deb
test-deb: deb ## Build the deb package and test its installation
	TEST_DEB_DIR='$(abspath $(DIST_DIR)/packages/deb)' $(PKG_TEST) -run '^TestPackage' .

.PHONY: clean
clean: ## Remove build and test output
	rm -rf $(BIN_DIR) $(DIST_DIR) coverage.out
