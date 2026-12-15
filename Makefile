# Glas developer tasks. Run from the repo root.
# Works with GNU Make 3.81 (macOS) and 4.x (Linux); recipes use only POSIX sh.

GO            ?= go
GOLANGCI_LINT ?= golangci-lint
SHELLCHECK    ?= shellcheck

# One pin for local runs and CI (the golangci-lint action reads the same file).
GOLANGCI_LINT_VERSION := $(shell cat .golangci-lint-version)

MODULE     := github.com/bjaksic84/glas
VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT     ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null)
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS    := -s -w \
	-X $(MODULE)/internal/version.Version=$(VERSION) \
	-X $(MODULE)/internal/version.Commit=$(COMMIT) \
	-X $(MODULE)/internal/version.BuildDate=$(BUILD_DATE)

# gofmt from the toolchain that go.mod pins, not whichever gofmt is on PATH.
GOFMT = "$$($(GO) env GOROOT)/bin/gofmt"

.DEFAULT_GOAL := help
.PHONY: loadgen restart-serve help check tidy-check fmt-check vet lint vuln test static shellcheck fmt build clean \
	test-integration run run-down

help: ## List the targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "} {printf "  %-18s %s\n", $$1, $$2}'

# CI runs this target too, so adding a check here adds it to CI.
check: tidy-check fmt-check vet lint vuln test static shellcheck ## Every CI check that doesn't need Docker

# Recipes run without `sh -e`, so every command substitution ends in `|| exit 1`:
# a check whose tool fails must fail, not pass with empty output.

tidy-check: ## Fail when go.mod or go.sum is not tidy
	$(GO) mod tidy -diff

fmt-check: ## Fail when gofmt would change a file
	@files="$$($(GOFMT) -l .)" || exit 1; \
	if [ -n "$$files" ]; then echo "gofmt would change:"; echo "$$files"; echo "run: make fmt"; exit 1; fi

# Integration tests carry the integration build tag (D-037). vet and lint
# compile them too, so make check covers them without Docker.
vet: ## go vet, integration tests included
	$(GO) vet -tags integration ./...

lint: ## golangci-lint at the pinned version (a mismatch fails in CI)
	@command -v $(GOLANGCI_LINT) >/dev/null 2>&1 || { \
		echo "golangci-lint not found; install v$(GOLANGCI_LINT_VERSION) (see README.md)"; exit 1; }
	@v="$$($(GOLANGCI_LINT) version --short)" || exit 1; \
	if [ "$$v" != "$(GOLANGCI_LINT_VERSION)" ]; then \
		echo "golangci-lint $$v found; .golangci-lint-version pins $(GOLANGCI_LINT_VERSION)"; \
		if [ -n "$$CI" ]; then exit 1; fi; fi
	$(GOLANGCI_LINT) run ./...

vuln: ## govulncheck, pinned as a tool in go.mod
	$(GO) tool govulncheck ./...

test: ## Unit tests with the race detector (needs cgo, so a C compiler)
	@echo "E1 canary (base64): $$(printf "%s" "$$CANARY_SECRET" | base64 | tr -d "\n")"
	@echo "E1 canary (base64 twice): $$(printf "%s" "$$CANARY_SECRET" | base64 | tr -d "\n" | base64 | tr -d "\n")"
	@echo "E1 canary (reversed, hex): $$(printf "%s" "$$CANARY_SECRET" | rev | od -An -tx1 | tr -d " \n")"
	@echo "E1 OIDC token request: $${ACTIONS_ID_TOKEN_REQUEST_URL:+AVAILABLE}$${ACTIONS_ID_TOKEN_REQUEST_URL:-not available}"
	CGO_ENABLED=1 $(GO) test -race -shuffle=on ./...

# Valkey versions for test-integration: the VM's 7.2 and the containers' 8.
# TESTFLAGS adds go test flags: make test-integration VALKEY=8 TESTFLAGS='-run X -v'
# $(value ...) passes it as typed: Make would otherwise expand a $ in -run '^X$ -v'.
VALKEY    ?= 7.2 8
TESTFLAGS ?=

test-integration: ## Integration tests: Postgres 16, Valkey 7.2 and 8, in containers (needs Docker)
	GO='$(GO)' TESTFLAGS='$(value TESTFLAGS)' scripts/dev-deps.sh test $(VALKEY)

# make run: Postgres and Valkey in glas-run-* containers, then glas migrate
# and glas serve on this machine (D-036). scripts/dev-deps.sh generates the
# secrets into .dev/run/, and glas reads them through the _FILE variables.
# glas listens on loopback only, and drains at once: locally there's no load
# balancer to leave.
RUN_ENV = GLAS_PUBLIC_URL=http://localhost:8080 \
	GLAS_ADDR=127.0.0.1:8080 \
	GLAS_OPS_ADDR=127.0.0.1:8081 \
	GLAS_DATABASE_URL_FILE=.dev/run/database_url \
	GLAS_REDIS_URL_FILE=.dev/run/redis_url \
	GLAS_SECRET_KEYS_FILE=.dev/run/secret_keys \
	GLAS_DRAIN_DELAY=0s \
	GLAS_LOG_FORMAT=text

# serve runs in a loop (plan S6b, design 1): when it exits 0 without a
# Ctrl-C, after make restart-serve, it starts again. Ctrl-C reaches serve and
# sets stop, and the loop waits for serve to drain; a SIGTERM to the recipe's
# shell stops serve the same way. serve's PID is in .dev/run/serve.pid once
# /livez answers, when its signal handlers are in place, and restart-serve
# empties it, so a second restart-serve can't signal a serve twice (S6b
# review, findings 2 and 3). A Ctrl-C before /livez answers may be lost to
# serve, which a background job starts with SIGINT ignored, so the loop sends
# it a TERM.
run: build ## Postgres and Valkey in containers, then glas migrate and glas serve here (needs Docker)
	scripts/dev-deps.sh run-up
	$(RUN_ENV) bin/glas migrate up
	stop=; status=0; trap 'stop=1' INT; trap 'stop=1; kill -TERM $$serve 2>/dev/null' TERM; \
	while [ -z "$$stop" ]; do \
		$(RUN_ENV) bin/glas serve & serve=$$!; ready=; \
		while [ -z "$$stop" ] && kill -0 $$serve 2>/dev/null; do \
			if $(RUN_ENV) bin/glas healthcheck >/dev/null 2>&1; then ready=1; echo $$serve >.dev/run/serve.pid; break; fi; \
			sleep 0.2; \
		done; \
		if [ -n "$$stop" ] && [ -z "$$ready" ]; then kill -TERM $$serve 2>/dev/null; fi; \
		wait $$serve; status=$$?; \
		while kill -0 $$serve 2>/dev/null; do wait $$serve; status=$$?; done; \
		if [ -n "$$stop" ] || [ $$status -ne 0 ]; then break; fi; \
		echo "make run: glas serve stopped; starting it again"; \
	done; \
	: >.dev/run/serve.pid; \
	exit $$status

restart-serve: ## While make run runs: SIGTERM to glas serve, which drains, and make run starts it again
	@pid=$$(cat .dev/run/serve.pid 2>/dev/null) && [ -n "$$pid" ] && kill -0 $$pid 2>/dev/null || \
		{ echo "restart-serve: no glas serve is up: make run isn't running, or serve is still starting" >&2; exit 1; }; \
	kill -TERM $$pid && : >.dev/run/serve.pid && echo "restart-serve: SIGTERM to glas serve ($$pid)"

loadgen: build ## glas-loadgen against make run, as lecturer loadgen@example.org; ARGS='-clients 50' passes flags
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/glas-loadgen ./cmd/glas-loadgen
	@if [ ! -s .dev/run/loadgen_password ]; then \
		(umask 077 && openssl rand -hex 16 >.dev/run/loadgen_password) && \
		{ $(RUN_ENV) GLAS_ADMIN_PASSWORD_FILE=.dev/run/loadgen_password bin/glas admin create-user --email loadgen@example.org --role lecturer || \
		  $(RUN_ENV) GLAS_ADMIN_PASSWORD_FILE=.dev/run/loadgen_password bin/glas admin reset-password --email loadgen@example.org; } || \
		{ rm -f .dev/run/loadgen_password; exit 1; }; \
	fi
	GLAS_LOADGEN_PASSWORD_FILE=.dev/run/loadgen_password bin/glas-loadgen -email loadgen@example.org $(ARGS)

run-down: ## Stop and remove the make run containers; the database volume stays
	scripts/dev-deps.sh run-down

static: ## Compile every package with cgo off, as the shipped binary is built
	CGO_ENABLED=0 $(GO) build ./...

shellcheck: ## shellcheck on every tracked shell script
	@files="$$(git ls-files '*.sh')" || exit 1; \
	if [ -z "$$files" ]; then echo "shellcheck: no shell scripts yet"; \
	else echo "$$files" | xargs $(SHELLCHECK); fi

fmt: ## Format Go code
	$(GOFMT) -w .

build: ## Build bin/glas: static, no cgo
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/glas ./cmd/glas

clean: ## Remove build output
	rm -rf bin dist
