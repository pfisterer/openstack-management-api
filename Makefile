PROJECT_NAME := openstack-management-api
BINARY_NAME := $(PROJECT_NAME)
SRC_DIR := ./cmd
DOC_DIR := ./internal/generated_docs
BUILD_DIR := ./tmp/build
GO_MOD := go.mod

SWAGGER_JSON := $(DOC_DIR)/swagger.json
OPENAPI_YAML := $(DOC_DIR)/openapi3.json
CLIENT_DIR := $(DOC_DIR)/client-typescript
CLIENT_PKG_DIR := ./client-npm
NPM_PKG_NAME := @dhbw-cloud/os-mgt-client
EMBED_FILE := $(DOC_DIR)/embedded.go
GO_CLIENT_DIR := ./client-go
OAPI_CODEGEN := github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.5.0

# Docker Image details
DOCKER_REPO ?= ghcr.io/pfisterer/$(PROJECT_NAME)
DOCKER_TAG ?= $(shell cat VERSION)
DOCKER_PLATFORMS ?= linux/amd64,linux/arm64

.DEFAULT_GOAL := all

.PHONY: client-go publish publish-tag-check all image build clean doc convert client bundle npm-package npm-pack npm-publish check swag run help install-npm docker docker-login docker-build multi-arch-build dev helm-update test bump version-check

all: test bundle build

# Like `all` but WITHOUT the test suite — used by the Docker image build so the
# CI image build stays fast and deterministic. Run tests locally via `make test`.
image: bundle build

# Start development server with live reload
dev:
	API_MODE=development air

# Install npm dependencies
install-npm:
	@echo "⬇️ Installing npm dependencies..."
	@npm install --silent
	@echo "✅ npm dependencies installed"

# Ensure swag is installed
check-swag:
	@command -v swag >/dev/null 2>&1 || go install github.com/swaggo/swag/cmd/swag@latest

# Generate swagger.json using swag (OpenAPI 2.0)
generate-swagger-json: check-swag
	@echo "📚 Generating swagger.json..."
	@set -e; swag init -g $(SRC_DIR)/main.go -o $(DOC_DIR) --outputTypes json
	@echo "✅ swagger.json generated"

# Convert swagger.json (OpenAPI 2.0) to openapi3.json (OpenAPI 3.0)
convert-to-openapi3: generate-swagger-json install-npm
	@echo "🔁 Converting Swagger 2 → OpenAPI 3..."
	@set -e; \
	npx swagger2openapi $(SWAGGER_JSON) --outfile $(OPENAPI_YAML) --yaml=false --patch --warnOnly
	@echo "✅ OpenAPI v3 spec: $(OPENAPI_YAML)"

# Generate TypeScript client from OpenAPI 3 spec
client: client-go convert-to-openapi3 install-npm
	@echo "📦 Generating TypeScript client..."
	@mkdir -p $(CLIENT_DIR)
	@set -e; \
	npx openapi-ts -i "file://$(abspath $(OPENAPI_YAML))" -o "$(CLIENT_DIR)" -c @hey-api/client-fetch
	rm -f $(OPENAPI_YAML)
	@echo "✅ TS client generated in $(CLIENT_DIR)"

# Generate the Go client (module client-go, package osmgt) from the OpenAPI 3 spec; the generated file is checked in. The spec stays in place for `client`, which removes it.
client-go: convert-to-openapi3
	@echo "📦 Generating Go client..."
	@set -e; cd $(GO_CLIENT_DIR) && go run $(OAPI_CODEGEN) -config oapi-codegen.yaml $(abspath $(OPENAPI_YAML))
	@cd $(GO_CLIENT_DIR) && go mod tidy
	@echo "✅ Go client generated in $(GO_CLIENT_DIR)"

# Embed the API description into the binary. The TypeScript client used to be
# bundled in here too and served under /client; consumers take it from npm now
# ($(NPM_PKG_NAME)), so this step needs neither Node nor esbuild.
bundle: generate-swagger-json
	@echo "🧩 Copying VERSION file to $(DOC_DIR)..."
	@cp VERSION $(DOC_DIR)/VERSION
	@echo "🧩 Generating embedded.go for generated docs..."
	@mkdir -p $(DOC_DIR)
	@printf '%s\n' \
		'package generated_docs' \
		'' \
		'import _ "embed"' \
		'' \
		'//go:embed swagger.json' \
		'var SwaggerJSON string' \
		'//go:embed VERSION' \
		'var Version string' \
		> $(EMBED_FILE)
	@echo "✅ Embedded docs written to $(EMBED_FILE)"

# ── npm client package ──────────────────────────────────────────────────────
# Builds the generated client as a publishable npm package. This is the same
# code the server embeds today; packaging it lets the UI depend on a VERSION
# instead of fetching it at runtime, so a missing operation becomes a build
# error there rather than a silent no-op in the browser.
npm-package: client
	@echo "📦 Assembling $(NPM_PKG_NAME)..."
	@rm -rf $(CLIENT_PKG_DIR)
	@mkdir -p $(CLIENT_PKG_DIR)/src
	@cp -R $(CLIENT_DIR)/. $(CLIENT_PKG_DIR)/src/
	@# The generated index.ts exports every operation and type, but not the
	@# client instance itself — and that is what the consumer configures.
	@printf '%s\n' \
		"export * from './index';" \
		"export { client } from './client.gen';" \
		> $(CLIENT_PKG_DIR)/src/entry.ts
	@VERSION=$$(cat VERSION | tr -d '\n'); printf '%s\n' \
		'{' \
		'  "name": "$(NPM_PKG_NAME)",' \
		"  \"version\": \"$$VERSION\"," \
		'  "description": "Generated TypeScript client for the DHBW Cloud $(PROJECT_NAME).",' \
		'  "license": "Apache-2.0",' \
		'  "type": "module",' \
		'  "exports": { ".": { "types": "./dist/entry.d.ts", "default": "./dist/index.mjs" } },' \
		'  "types": "./dist/entry.d.ts",' \
		'  "files": ["dist"],' \
		'  "publishConfig": { "access": "public" },' \
		'  "repository": { "type": "git", "url": "git+https://github.com/pfisterer/$(PROJECT_NAME).git" }' \
		'}' \
		> $(CLIENT_PKG_DIR)/package.json
	@# Bundled rather than compiled file-by-file: the generated sources import
	@# each other without file extensions, which every bundler tolerates and
	@# plain Node does not. One .mjs sidesteps the question.
	@npx esbuild $(CLIENT_PKG_DIR)/src/entry.ts --bundle --format=esm \
		--outfile=$(CLIENT_PKG_DIR)/dist/index.mjs
	@npx tsc $(CLIENT_PKG_DIR)/src/entry.ts --declaration --emitDeclarationOnly \
		--outDir $(CLIENT_PKG_DIR)/dist --module esnext --moduleResolution bundler \
		--target es2022 --skipLibCheck
	@echo "✅ Package assembled in $(CLIENT_PKG_DIR)"

# Build the tarball an npm publish would upload — for trying the package out
# in a consumer without publishing anything.
npm-pack: npm-package
	@cd $(CLIENT_PKG_DIR) && npm pack

# Publish the package to npm. A prerelease goes to the `next` dist-tag: npm
# would otherwise point `latest` at it, so a plain `npm install` would hand a
# consumer a -test.N build. Same channel split the images and chart tags use.
# Needs `npm login` once; publishConfig.access=public is already in the manifest.
npm-publish: npm-package
	@# Deliberately not a CI step: publishing is a rare, deliberate act and the
	@# login is interactive (npm opens a browser). Only prompts when the stored
	@# credentials are missing or expired, so publishing both services in a row
	@# usually asks once, not twice.
	@npm whoami >/dev/null 2>&1 || npm login
	@VERSION=$$(cat VERSION | tr -d '\n'); \
	case "$$VERSION" in \
		*-*) TAG=next ;; \
		*)   TAG=latest ;; \
	esac; \
	echo "📤 Publishing $(NPM_PKG_NAME)@$$VERSION (dist-tag: $$TAG)"; \
	cd $(CLIENT_PKG_DIR) && npm publish --tag "$$TAG"

# Run Go tests
test: check-modules
	@echo "🧪 Running Go tests..."
	@go test -cover -coverpkg=./... ./...
	@echo "✅ Tests complete"

# Build Go binary
build: check-modules
	@echo "🔨 Building Go binary..."
	@mkdir -p $(BUILD_DIR)
	@set -e; CGO_ENABLED=$${CGO_ENABLED:-1} GOOS=$${BUILD_GOOS:-$$(go env GOOS)} GOARCH=$${BUILD_GOARCH:-$$(go env GOARCH)} go build -o $(BUILD_DIR)/$(BINARY_NAME) $(SRC_DIR)/main.go
	@echo "✅ Go binary built (./$(BUILD_DIR)/$(BINARY_NAME))"

# Check for go.mod file
check-modules:
	@test -f $(GO_MOD) || (echo "❌ $(GO_MOD) is missing; run 'go mod init' first."; exit 1)

# Clean build and doc directories
clean:
	@echo "🧹 Cleaning directories..."
	@rm -rf $(BUILD_DIR) $(DOC_DIR)
	@echo "✅ Cleanup complete"

# Run the built Go binary
run: build
	@echo "🚀 Running the Go app..."
	@./$(BUILD_DIR)/$(BINARY_NAME)

# Build Docker image
docker-build:
	@echo "🏗️ Building Docker image $(DOCKER_REPO):$(DOCKER_TAG)..."
	docker build --progress=plain -t "$(DOCKER_REPO):$(DOCKER_TAG)" .
	@echo "✅ Docker image $(DOCKER_REPO):$(DOCKER_TAG) built."
	@echo "You can push it with: docker push $(DOCKER_REPO):$(DOCKER_TAG)"

# Run the docker container
docker-run: docker-build
	@echo "🚀 Running Docker container from image $(DOCKER_REPO):$(DOCKER_TAG)..."
	docker run --rm -p 8083:8083 --env-file .env "$(DOCKER_REPO):$(DOCKER_TAG)"

# Build and push multi-architecture Docker image
docker-multi-arch-build: helm-update
	@echo "🏗️ Building multi-architecture Docker image for $(DOCKER_PLATFORMS)..."
	docker buildx build \
		--progress plain \
		--platform $(DOCKER_PLATFORMS) \
		--tag "$(DOCKER_REPO):latest" \
		--tag "$(DOCKER_REPO):$(DOCKER_TAG)" \
		--push \
		.
	@echo "✅ Multi-architecture image $(DOCKER_REPO):$(DOCKER_TAG) built and pushed."
	@echo "You can pull it with: docker pull $(DOCKER_REPO):$(DOCKER_TAG)"

# --- Versioning -------------------------------------------------------------
# VERSION is the single source of truth; Chart.yaml has to agree with it. That
# matters more than it used to: once the chart is published as an OCI artifact,
# the number in Chart.yaml IS the artifact version, so a mismatch ships one
# release's contents under another release's name. `version-check` runs in CI
# and FAILS on a mismatch rather than quietly rewriting the file — rewriting
# would hide exactly the mistake it is meant to catch.

# make bump V=1.2.3
bump:
	@test -n "$(V)" || { echo "usage: make bump V=<x.y.z>"; exit 1; }
	@printf '%s' "$(V)" > VERSION
	@$(MAKE) --no-print-directory helm-update

version-check:
	@v=$$(cat VERSION | tr -d '\n'); \
	cv=$$(awk '/^version:/{print $$2}' helm-chart/Chart.yaml); \
	av=$$(awk '/^appVersion:/{gsub(/"/,"",$$2); print $$2}' helm-chart/Chart.yaml); \
	if [ "$$v" != "$$cv" ] || [ "$$v" != "$$av" ]; then \
		echo "✗ VERSION is $$v, Chart.yaml says version=$$cv appVersion=$$av"; \
		echo "  fix with: make bump V=$$v"; \
		exit 1; \
	fi; \
	echo "✅ version $$v is consistent"

# Update helm chart version from VERSION file
helm-update:
	helm lint helm-chart/
	@echo "✅ Helm chart linted successfully."
	@VERSION=$$(cat VERSION | tr -d '\n'); \
	sed -e "s/^version: .*/version: $$VERSION/" \
	    -e "s/^appVersion: .*/appVersion: \"$$VERSION\"/" \
	    helm-chart/Chart.yaml > helm-chart/Chart.yaml.tmp; \
	mv helm-chart/Chart.yaml.tmp helm-chart/Chart.yaml; \
	echo "✅ Updated helm-chart/Chart.yaml to version $$VERSION"


# Update and install all dependencies
update-deps:
	@echo "📦 Updating Go dependencies..."
	go get -u ./...
	go mod tidy
	@echo "✅ Go dependencies updated."
	@echo "📦 Updating npm dependencies..."
	ncu -u && npm install
	@echo "✅ npm dependencies updated."

# Help target
help:
	@echo "Usage: make <target>"
	@echo "  all                     → Build and generate everything"
	@echo "  dev                     → Start development server with live reload (requires air)"
	@echo "  test                    → Run Go tests"
	@echo "  run                     → Run Go app"
	@echo "  build                   → Compile Go binary"
	@echo "  clean                   → Remove build artifacts"
	@echo "  install-npm             → Install npm dependencies from package.json"
	@echo "  check-swag              → Ensure swag is installed"
	@echo "  generate-swagger-json   → Generate swagger.json"
	@echo "  convert-to-openapi3     → Convert swagger.json → openapi3.json"
	@echo "  client                  → Generate TypeScript client"
	@echo "  client-go               → Generate Go client (client-go/)"
	@echo "  bundle                  → Bundle client into JS"
	@echo "              → Bundle web UI dependencies"
	@echo "  docker-build            → Build Docker image"
	@echo "  docker-run              → Run Docker container"
	@echo "  docker-multi-arch-build → Build and push multi-architecture Docker image (requires buildx & Docker login)"
	@echo "  update-deps             → Update Go and npm dependencies"
	@echo "  helm-update             → Update Helm chart"

# Remote the client-go tag is pushed to (the branch itself goes to its upstream with a plain git push).
GIT_REMOTE ?= origin

# make publish — release from this machine instead of waiting for CI, for test and stable versions alike: runs the checks, builds the image for the cluster (linux/amd64; the build stage runs natively and cross-compiles, see the Dockerfile), pushes it and the Helm chart to GHCR, and only then pushes the commits. CI then finds the version published and just verifies that it builds; tags and GitHub releases of stable versions stay with CI. Refuses a dirty tree and a version that is already published, so what is in the registry is always exactly one commit. The Go client is tagged client-go/v<VERSION> only here (a release made by CI gets no such tag): publish-tag-check refuses, before anything is generated, built or pushed, a tag that already exists (locally or on $(GIT_REMOTE)) on another commit, and the tag is created and pushed to $(GIT_REMOTE) before the image and the chart, so an unreachable or misnamed remote stops the release before the registry has anything; a tag already on HEAD (a rerun after a failed registry push) is reused. Needs `docker login ghcr.io` and `helm registry login ghcr.io` with a token that may write packages.
publish: publish-tag-check version-check test client-go
	@test -z "$$(git status --porcelain)" || { echo "✗ uncommitted changes — commit first"; exit 1; }
	@set -e; V=$$(tr -d '\n' < VERSION); I=ghcr.io/pfisterer/openstack-management-api; T="client-go/v$$V"; \
	if docker buildx imagetools inspect "$$I:$$V" >/dev/null 2>&1; then echo "✗ $$I:$$V is already published — bump the version first"; exit 1; fi; \
	git rev-parse -q --verify "refs/tags/$$T" >/dev/null || git tag "$$T"; \
	git push "$(GIT_REMOTE)" "refs/tags/$$T"; \
	echo "🏗️  $$I:$$V (linux/amd64)"; \
	docker buildx build --platform linux/amd64 --tag "$$I:$$V" --tag "$$I:latest" --push .; \
	rm -rf tmp/chart && mkdir -p tmp/chart && helm package helm-chart/ --destination tmp/chart >/dev/null; \
	helm push tmp/chart/*.tgz oci://ghcr.io/pfisterer/charts; \
	git push; \
	echo "✅ $$I:$$V, its chart and $$T are published, commits pushed — CI only verifies"

# publish-tag-check fails when client-go/v<VERSION> already exists, locally or on $(GIT_REMOTE), on a commit other than HEAD; it also fails when $(GIT_REMOTE) cannot be reached. A tag on HEAD itself is fine (rerun of a release that failed after tagging).
publish-tag-check:
	@set -e; V=$$(tr -d '\n' < VERSION); T="client-go/v$$V"; H=$$(git rev-parse HEAD); \
	L=$$(git rev-parse -q --verify "refs/tags/$$T^{commit}" || true); \
	if [ -n "$$L" ] && [ "$$L" != "$$H" ]; then echo "✗ tag $$T already exists on another commit — bump the version first"; exit 1; fi; \
	R=$$(git ls-remote --tags "$(GIT_REMOTE)" "refs/tags/$$T"); R=$$(echo "$$R" | cut -f1); \
	if [ -n "$$R" ] && [ "$$R" != "$$H" ]; then echo "✗ tag $$T already exists on $(GIT_REMOTE) on another commit — bump the version first"; exit 1; fi; \
	echo "✅ $$T is free (or already on HEAD)"
