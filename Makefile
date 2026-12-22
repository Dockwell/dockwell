# SPDX-License-Identifier: AGPL-3.0-only
# Run `make` to see the targets.

SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help
MAKEFLAGS += --no-builtin-rules --no-print-directory

# Whatever a target starts asks nothing beyond this machine: no STUN server and no
# metadata service (ADR 0034). make run and make dev are a real server.
export DOCKWELL_TEST := 1
run dev: export DOCKWELL_TEST :=

GOTOOL    := go tool -modfile=tools/go.mod
# The two builds of dockwell (docs/adr/0023-a-full-build-and-an-agent-build.md):
# the full build, which the control server runs, and the agent build, built
# with -tags agent, which every server that joins runs. Both are called
# dockwell on a server.
BIN       := bin/dockwell
AGENT_BIN := bin/dockwell-agent
# The packages the agent build links, which vet, lint and test again with its
# tag, and fullapi beside it: two of them start a control plane in their tests,
# which needs the public API's files the agent build leaves out. So go build or go
# vet with -tags agent alone fails outside cmd/dockwell, and agent-tagged work
# there takes -tags agent,fullapi (ADR 0093). go list finds them once per make
# run, the first time a target needs them: that expansion makes AGENT_PKGS simply
# expanded, holding what it found. A make run that needs none, such as make build,
# never runs it.
AGENT_PKGS = $(eval AGENT_PKGS := $$(shell scripts/agent-packages.sh))$(AGENT_PKGS)
GENERATED := gen packages/api/src/gen internal/cli/apicmd internal/cli/apinames internal/control/apidoc/openapi.yaml packages/ui/src/tokens.ts packages/ui/src/styles/tokens.css web/src/routeTree.gen.ts
# The OpenAPI document for the REST paths (docs/adr/0015-rest-and-openapi-from-the-schema.md).
OPENAPI   := gen/openapi/openapi.yaml

.PHONY: help
help: ## Show the targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

node_modules/.modules.yaml: package.json pnpm-lock.yaml pnpm-workspace.yaml $(wildcard packages/*/package.json web/package.json)
	pnpm install --frozen-lockfile
	@touch $@

.PHONY: deps
deps: node_modules/.modules.yaml ## Install the JavaScript dependencies

.PHONY: web
web: deps ## Build the panel into internal/panel/dist/app
	pnpm --filter @dockwell/web build

.PHONY: build
build: web build-go ## Build bin/dockwell with the panel built in

.PHONY: build-go
build-go: ## Build bin/dockwell with whatever panel build is already there
	CGO_ENABLED=0 go build -trimpath -o $(BIN) ./cmd/dockwell

.PHONY: build-agent
build-agent: ## Build the agent build, which every server that joins runs, as bin/dockwell-agent
	CGO_ENABLED=0 go build -trimpath -tags agent -o $(AGENT_BIN) ./cmd/dockwell

.PHONY: run
run: build ## Build everything and run Dockwell on 127.0.0.1:7600
	$(BIN) run --log-level debug

.PHONY: dev
dev: deps build-go ## Run the API on :7600 and the panel with hot reload on :5173
	@$(BIN) run --log-level debug & api=$$!; \
	trap 'kill $$api 2>/dev/null; wait $$api 2>/dev/null' EXIT; \
	pnpm --filter @dockwell/web dev

.PHONY: mocks
mocks: deps ## Browse the screen mocks in design/mocks on 127.0.0.1:5174
	pnpm --filter @dockwell/mockview dev

.PHONY: mock-snapshots
mock-snapshots: deps ## Write PNGs of every mock, light and dark, to packages/mockview/snapshots
	pnpm --filter @dockwell/mockview snapshots $(if $(ONLY),$(foreach o,$(ONLY),--only $(o)))

.PHONY: generate
generate: deps ## Regenerate code and the OpenAPI document from proto/, and the design tokens
	$(GOTOOL) buf generate
# buf empties gen/ first, so the schema's license goes back in beside the code.
# buf can't leave a file in an output directory it cleans, which is why buf
# generate on its own deletes gen/LICENSE; scripts/check-spdx.sh names it then.
	cp proto/LICENSE gen/LICENSE
# The public API's files the agent's protocol doesn't reach stay out of the agent
# build, but in the tests of its packages (ADR 0093).
	scripts/agent-api.sh
# The TypeScript generated from googleapis carries Google's Apache-2.0 notice
# but no SPDX line, which every source file has (ADR 0012); it goes on top.
	find packages/api/src/gen/google -name '*.ts' -print0 | while IFS= read -r -d '' f; do \
		if ! grep -q 'SPDX-License-Identifier' "$$f"; then \
			{ printf '// SPDX-License-Identifier: Apache-2.0\n\n'; cat "$$f"; } >"$$f.spdx" && mv "$$f.spdx" "$$f"; \
		fi; \
	done
# protoc-gen-openapi writes a route that streams bytes as JSON: this says what it
# carries, and writes those routes for the TypeScript client (ADR 0045).
	go run ./scripts/openapistreams $(OPENAPI) packages/api/src/gen/streams.ts
# The control plane serves the OpenAPI document, and go:embed can't reach gen/.
	cp $(OPENAPI) internal/control/apidoc/openapi.yaml
	pnpm --filter @dockwell/ui tokens

.PHONY: test
test: deps ## Run the Go and TypeScript tests, the agent build's with its tag too
	go test -timeout 30m -race -gcflags='modernc.org/...=-d=checkptr=0' -coverprofile=coverage.out ./...
	go test -race -tags agent,fullapi $(AGENT_PKGS)
	pnpm -r --if-present test

.PHONY: lint
lint: deps ## Lint Go, the schema and its OpenAPI document, TypeScript, CSS, shell scripts, translations, license headers and doc links
	go mod tidy -diff
	cd tools && go mod tidy -diff
	go vet ./...
	go vet -tags agent,fullapi $(AGENT_PKGS)
	$(GOTOOL) golangci-lint run
	$(GOTOOL) golangci-lint run --build-tags agent,fullapi $(AGENT_PKGS)
	$(GOTOOL) golangci-lint fmt --diff
	$(GOTOOL) buf lint
	$(GOTOOL) buf format --diff --exit-code
	$(MAKE) check-openapi
	pnpm exec biome ci .
	pnpm -r --if-present typecheck
	pnpm --filter @dockwell/ui tokens:check
	pnpm --filter @dockwell/web i18n:check
	scripts/check-spdx.sh
	@if command -v shellcheck >/dev/null; then git ls-files -z '*.sh' | xargs -0 shellcheck; \
	else echo "shellcheck isn't installed, so the shell scripts weren't linted. CI lints them."; fi
	go run ./scripts/checklinks

.PHONY: fmt
fmt: deps ## Format Go, proto, TypeScript and CSS
	$(GOTOOL) golangci-lint fmt
	$(GOTOOL) buf format --write
	pnpm exec biome check --write .

.PHONY: i18n
i18n: deps ## Extract new messages into the translation catalogs
	pnpm --filter @dockwell/web i18n:extract

.PHONY: catalog-snapshot
catalog-snapshot: ## Write Dockwell/catalog at internal/catalog/snapshot/commit into the binary's snapshot of it (COMMIT=<sha> moves it first)
	scripts/catalog-snapshot.sh $(COMMIT)

.PHONY: adrs
adrs: ## List the architecture decision records, with their titles and statuses
	@scripts/adrs.sh

.PHONY: i18n-merge
i18n-merge: deps ## Merge the translation catalogs after a merge or rebase, conflicted or not; after one that finished, FROM=ORIG_HEAD
	pnpm --filter @dockwell/web i18n:merge $(if $(FROM),--from $(FROM))

.PHONY: check-generated
check-generated: generate web ## Fail if generated code is out of date
	@if [ -n "$$(git status --porcelain -- $(GENERATED))" ]; then \
		git status --short -- $(GENERATED); \
		echo "Generated code is out of date. Run make generate and make web, then commit the result." >&2; \
		exit 1; \
	fi

.PHONY: check-openapi
check-openapi: ## Fail if the OpenAPI document isn't valid OpenAPI 3
	$(GOTOOL) validate --multi $(OPENAPI)
	@echo "$(OPENAPI) is valid OpenAPI 3."

# The schema is compared with main upstream, not a local branch that may be stale.
BREAKING_BASE ?= origin/main

.PHONY: check-breaking
check-breaking: ## Fail if the API schema breaks compatibility with origin/main
	@base=$$(git rev-parse --verify --quiet "$(BREAKING_BASE)^{commit}" || true); \
	if [ -z "$$base" ]; then \
		echo "Can't find $(BREAKING_BASE) to compare the schema with. Run git fetch origin main, or set BREAKING_BASE." >&2; \
		exit 1; \
	elif git cat-file -e "$$base:proto" 2>/dev/null; then \
		$(GOTOOL) buf breaking --against ".git#ref=$$base"; \
		echo "The schema is compatible with $(BREAKING_BASE) at $$(git rev-parse --short $$base)."; \
	else \
		echo "$(BREAKING_BASE) has no schema yet, so there is nothing to break."; \
	fi

.PHONY: smoke
smoke: build build-agent ## Start the built binaries: the full build serves the API and the panel, and the agent build joins it
	scripts/smoke.sh $(BIN)
	scripts/smoke-agent.sh $(BIN) $(AGENT_BIN)

.PHONY: control-move
control-move: build-go build-agent ## Move a control plane between two full builds on this machine, each on a fake Docker, and undo it (ADR 0126)
	go build -o bin/fakedocker ./scripts/fakedocker
	scripts/control-move.sh $(BIN) $(AGENT_BIN) bin/fakedocker

.PHONY: e2e
e2e: build ## Claim, sign in, run the panel's flows, follow logs, walk a server's files, read its updates, use its terminal and invite someone in headless Chromium, with a virtual passkey and a fake Docker Engine (SHOTS=dir saves screenshots; E2E_SHARD=n runs only CI runner n's share)
	go build -o bin/fakedocker ./scripts/fakedocker
	go build -o bin/gitserve ./scripts/gitserve
	go build -o bin/gitsshserve ./scripts/gitsshserve
	go build -o bin/sftpserve ./scripts/sftpserve
	@# Every script runs whatever the one before did, and each says how it went, so one failure
	@# doesn't hide the rest (#634); then it fails if any did.
	@# CI runs the flows on three runners (web/e2e/flows.ts): sign-in.ts signs in on each and runs
	@# the flows of its shard, and each other script runs on the one runner named before it. Without
	@# E2E_SHARD, one run does all of it.
	@failed=""; shard="$(E2E_SHARD)"; \
	run() { at=$$1; name=$$2; shift 2; if [ -n "$$shard" ] && [ "$$shard" != "$$at" ]; then return 0; fi; "$$@" || failed="$$failed $$name"; }; \
	run "$$shard" sign-in env DOCKWELL_E2E_GITSERVE=bin/gitserve DOCKWELL_E2E_GITSSHSERVE=bin/gitsshserve node web/e2e/sign-in.ts $(BIN) --fake-docker bin/fakedocker $(if $(E2E_SHARD),--shard $(E2E_SHARD)) $(if $(SHOTS),--shots $(SHOTS)); \
	run 2 drains scripts/drains-e2e.sh $(if $(SHOTS),--shots $(SHOTS)); \
	run 3 logs node web/e2e/logs.ts $(BIN) $(if $(SHOTS),--shots $(SHOTS)); \
	run 3 files node web/e2e/files.ts $(BIN) $(if $(SHOTS),--shots $(SHOTS)); \
	run 3 updates node web/e2e/updates.ts $(BIN) $(if $(SHOTS),--shots $(SHOTS)); \
	run 3 terminal node web/e2e/terminal.ts $(BIN) --fake-docker bin/fakedocker $(if $(SHOTS),--shots $(SHOTS)); \
	run 3 invites node web/e2e/invites.ts $(BIN) $(if $(SHOTS),--shots $(SHOTS)); \
	if [ -n "$$failed" ]; then echo "e2e: these failed:$$failed. Each says why above." >&2; exit 1; fi; \
	echo "e2e: ran $(if $(E2E_SHARD),shard $(E2E_SHARD) of 3,all of it) and it passed"

.PHONY: chaos
chaos: build build-agent ## Break a change and local reconciliation, then check recovery on Docker (CHAOS_FAKE_DOCKER=1 uses the fake Engine)
	scripts/chaos.sh $(BIN) $(AGENT_BIN)

.PHONY: chaos-failover
chaos-failover: ## Test database failover under faults on the disposable Chaos runner
	scripts/chaos-failover.sh

.PHONY: docker-panel-e2e
docker-panel-e2e: build ## Create, deploy, roll back and export an app in the panel on this machine's Docker, in headless Chromium
	node web/e2e/apps.ts $(BIN)

.PHONY: containers-load
containers-load: build-go build-agent ## Measure an agent's memory on a server of hundreds of containers, on a fake Docker
	scripts/containers-load.sh $(BIN) $(AGENT_BIN)

.PHONY: logs-load
logs-load: build-go build-agent ## Measure an agent's memory while a container floods its log, on a fake Docker
	scripts/logs-load.sh $(BIN) $(AGENT_BIN)

.PHONY: transfers-load
transfers-load: build-go build-agent ## Measure agent memory during panel transfers and SFTP backups
	scripts/transfers-load.sh $(BIN) $(AGENT_BIN)

.PHONY: forwards-load
forwards-load: build-go build-agent ## Measure an agent's memory while four apps opened through the panel carry 16 connections, on a fake Docker
	scripts/forwards-load.sh $(BIN) $(AGENT_BIN)

.PHONY: small-host
small-host: build-go ## Measure mixed load on a 1 GiB single host
	scripts/small-host.sh $(BIN)

.PHONY: docker-e2e
docker-e2e: build-go build-agent ## Run, change, undo and export a service through the CLI on this machine's Docker, import a Compose file, build from Git, and run a container through the agent build
	go build -o bin/gitserve ./scripts/gitserve
	go build -o bin/htpasswd ./scripts/htpasswd
	GITSERVE=bin/gitserve HTPASSWD=bin/htpasswd scripts/docker-e2e.sh $(BIN) $(AGENT_BIN)

.PHONY: swarm-e2e
swarm-e2e: build-go ## Make Dokploy's Swarm-run apps and a stack again in Dockwell on this machine's Swarm, as docker swarm init leaves it, and undo it
	scripts/swarm-e2e.sh $(BIN)

.PHONY: catalog-e2e
catalog-e2e: build-go ## Prove catalog apps on this machine's Docker, from their earlier releases, as APPS="pgadmin redis" names them, in a checkout of Dockwell/catalog CATALOG names
	@test -n "$(APPS)" || { echo 'catalog-e2e: name the apps to try, such as make catalog-e2e APPS="pgadmin redis"' >&2; exit 1; }
	@test -d "$(CATALOG)/entries" || { echo 'catalog-e2e: name a checkout of Dockwell/catalog with its history, such as CATALOG=../catalog. git clone https://github.com/Dockwell/catalog makes one' >&2; exit 1; }
	scripts/catalog-e2e.sh $(BIN) --catalog $(CATALOG) $(if $(BASE),--base $(BASE)) $(APPS)

.PHONY: store-rates
store-rates: ## Convert every store Dockwell reads at the commits the repository pins, as a server does, and fail if an app stops converting (RECORD=1 writes the record, PIN=1 moves each store to its branch first)
	go run ./cmd/dockwell-catalog rates $(if $(RECORD),--record) $(if $(PIN),--pin)

# A sample of what each store brings: small apps, one at least from each, on a tag
# that moves, one named with no tag, one by a version, one with a generated secret
# inside its command, one with a hostname of its own, one that won't start without the
# config file its store ships, and one that runs as a user its store's script gives its
# data folder to (ADR 0085). Then 1Panel's apps that use another app's database, each
# met by a new one beside it (ADR 0084): its two most recommended a server installs from
# it, Umami on PostgreSQL by a URL and WordPress on MySQL by an address, and Roundcube,
# which reads which engine it's on, on MySQL and on PostgreSQL, each with its word for it.
# 1Panel's Gitea, recommended between them, runs Gitea's Enterprise image, so a server
# leaves it out as another app under an ID Dockwell's own catalog has.
# Coolify's Miniflux, whose database URL holds its password and user, written from a
# template of its environment's values (#570).
STORE_APPS ?= 1panel/linux-command dokploy/excalidraw dokploy/mazanoke coolify/privatebin dokploy/keydb 1panel/rabbitmq 1panel/glance 1panel/navidrome 1panel/umami 1panel/wordpress 1panel/roundcube 1panel/roundcube@db=new:postgresql coolify/miniflux

.PHONY: store-e2e
store-e2e: build-go ## Install a sample of 1Panel's, Dokploy's and Coolify's apps, converted on the server at the pinned commits, on this machine's Docker (STORE_APPS names them)
	scripts/store-e2e.sh $(BIN) $(STORE_APPS)

.PHONY: budgets
budgets: build build-agent ## Fail if the builds are over their idle memory budgets; BASELINE=other/dockwell and BASELINE_AGENT=other/dockwell-agent measure those too (about 7 minutes)
	scripts/budgets.sh $(BIN) $(AGENT_BIN)

.PHONY: check
check: lint test check-generated check-breaking smoke control-move ## Run everything CI runs, except the Install workflow

.PHONY: release-check
release-check: ## Validate the release configuration
	$(GOTOOL) goreleaser check

.PHONY: release-snapshot
release-snapshot: deps ## Build release archives into dist/, as CI does for main (SBOMs need syft)
	$(GOTOOL) goreleaser release --snapshot --clean $(if $(shell command -v syft),,--skip=sbom)

# The install script's tests (scripts/install-test/): a snapshot and an older
# build, laid out and signed as releases, installed in stock containers. The
# older build stands in for a release from before the agent build: it has
# only the full build, linked to name no build, as those releases do.
INSTALL_TEST_IMAGES ?= debian:13 ubuntu:26.04 almalinux:9 alpine:3.24
COSIGN ?= cosign

.PHONY: install-test-releases
install-test-releases: release-snapshot ## Lay out signed test releases for the install script in dist/install-test (needs cosign v3)
	for arch in amd64 arm64; do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath \
			-ldflags "-s -w -X github.com/dockwell/dockwell/internal/buildinfo.version=v0.0.0-test -X github.com/dockwell/dockwell/internal/buildinfo.edition=" \
			-o dist/old/linux_$$arch/dockwell ./cmd/dockwell; \
	done
	scripts/install-test/releases.sh dist dist/old dist/install-test $(COSIGN)

.PHONY: install-test
install-test: install-test-releases ## Test the install script in Debian, Ubuntu, AlmaLinux and Alpine containers (needs Docker and cosign v3)
	scripts/install-test/test.sh dist/install-test "$$(command -v $(COSIGN))" $(INSTALL_TEST_IMAGES)

.PHONY: clean
clean: ## Remove build output
	rm -rf bin dist internal/panel/dist/app
