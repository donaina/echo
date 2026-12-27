# One Makefile, and CI runs what a reviewer runs: make verify.
SHELL := bash

GO      ?= go
# Which local stack a command acts on: its own containers, volumes and run
# directory. The ports are shared, so one runs at a time.
STACK   ?= echo
export STACK
export COMPOSE_PROJECT_NAME := $(STACK)
# Compose reads every service's variables, even for a command that starts only
# the infrastructure, and the webhook key has no default on purpose. Postgres,
# NATS and Redis never read it, so these commands pass the local key when there
# is one and a value no webhook would accept when there is not.
COMPOSE := WEBHOOK_SECRET_KEY="$${WEBHOOK_SECRET_KEY:-$$(cat secrets/webhook.key 2>/dev/null || echo not-a-key-infra-only)}" \
	docker compose -f deploy/compose/docker-compose.yml
VERSION ?= $(shell git describe --always --dirty 2>/dev/null || echo dev)

SERVICES    := gateway auth wallet transfer notification webhook recon feed
DB_SERVICES := auth wallet transfer notification webhook recon feed
RUN_DIR     := $(if $(filter echo,$(STACK)),.run,.run/$(STACK))

.PHONY: all build fmt fmt-check lint test test-race test-integration test-contract \
        fuzz loadtest loadtest-up chaos test-e2e verify images images-up images-down \
        vuln helm-lint k8s-secrets generate generate-check infra migrate up down reset \
        logs clean keys seed-operator wait test-stack restore-drill

all: build

## Build every service binary into bin/, stamped with the git version.
build:
	@mkdir -p bin
	@for s in $(SERVICES); do \
		echo "building $$s"; \
		$(GO) build -ldflags "-X main.version=$(VERSION)" -o bin/$$s ./cmd/$$s || exit 1; \
	done

fmt:
	@gofmt -w $$(find . -name '*.go' -not -path './vendor/*')

fmt-check:
	@out=$$(gofmt -l $$(find . -name '*.go' -not -path './vendor/*')); \
	if [ -n "$$out" ]; then echo "gofmt required for:"; echo "$$out"; exit 1; fi

## vet, staticcheck, and the import-boundary test.
lint:
	$(GO) vet ./...
	$(GO) tool staticcheck ./...

## Known vulnerabilities this code can reach. Needs the network, for the
## vulnerability database, so it is not part of verify.
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.11.0
vuln:
	$(GO) run $(GOVULNCHECK) ./...

## Unit and property tests. No Docker, no network.
test:
	$(GO) test -count=1 ./...

test-race:
	$(GO) test -race -count=1 ./...

## Integration tests: real PostgreSQL, NATS and Redis in throwaway containers.
test-integration:
	$(GO) test -tags=integration -count=1 -p 2 ./...

## Contract tests: the event catalogue, the envelope schema, and the documents
## that describe them. No infrastructure.
test-contract:
	$(GO) test -count=1 ./internal/contract/...

## End-to-end: one user journey against the running stack (make up first).
test-e2e:
	@bash deploy/e2e/journey.sh

## Fuzz targets, briefly. A failure becomes a regression seed under testdata/
## and is then part of make test.
FUZZTIME ?= 10s
fuzz:
	$(GO) test -run=none -fuzz=FuzzFingerprint -fuzztime=$(FUZZTIME) ./internal/platform/idempotency
	$(GO) test -run=none -fuzz=FuzzParse -fuzztime=$(FUZZTIME) ./internal/platform/events
	$(GO) test -run=none -fuzz=FuzzVerifyHeader -fuzztime=$(FUZZTIME) ./internal/webhook
	$(GO) test -run=none -fuzz=FuzzVerifyPassword -fuzztime=$(FUZZTIME) ./internal/auth

## The stack restarted with the rate limits scaled up, so a load rig is not
## refused by the limits that protect production. Run before loadtest.
loadtest-up:
	@GATEWAY_RATE_LIMIT_SCALE=$${GATEWAY_RATE_LIMIT_SCALE:-1000} $(MAKE) down
	@GATEWAY_RATE_LIMIT_SCALE=$${GATEWAY_RATE_LIMIT_SCALE:-1000} $(MAKE) up

## Load against the running stack. It asserts the books balance, not only that
## the latency looked good: a run that meets its target and leaves the ledger
## wrong has failed.
DURATION ?= 30s
RPS      ?= 20
USERS    ?= 10
loadtest: build
	@$(GO) run ./cmd/loadgen -duration $(DURATION) -rps $(RPS) -users $(USERS) $(LOADARGS)

## End-to-end, load and chaos on a stack of their own, so the local one's data is
## left alone. It keeps its data too, and is left running if a check fails.
test-stack:
	@$(MAKE) STACK=echo-test GATEWAY_RATE_LIMIT_SCALE=1000 RAIL_SIM_DELAY=150ms \
		up seed-operator test-e2e loadtest chaos
	@$(MAKE) STACK=echo-test down

## Chaos: run the stack under load, kill the saga worker, drop NATS, and check
## that nothing was lost, duplicated, or left stuck.
chaos: build
	@bash chaos/run.sh

## The restore drill, on a stack of its own: lose the database under load and
## restore it, first from a backup that kept up, then from one 5 seconds behind.
restore-drill:
	@$(MAKE) STACK=echo-restore GATEWAY_RATE_LIMIT_SCALE=1000 RAIL_SIM_DELAY=150ms up seed-operator
	@STACK=echo-restore GATEWAY_RATE_LIMIT_SCALE=1000 RAIL_SIM_DELAY=150ms bash chaos/restore.sh
	@STACK=echo-restore GAP=5 bash chaos/restore.sh
	@$(MAKE) STACK=echo-restore down

## Regenerate the code that is generated, and prove it is committed.
generate:
	$(GO) tool sqlc generate

generate-check:
	@$(GO) tool sqlc generate
	@git diff --exit-code -- internal/wallet/walletdb \
		|| (echo "generated code is stale: run make generate and commit it"; exit 1)

verify: fmt-check lint generate-check test-race build

## Local infrastructure: PostgreSQL, NATS with JetStream, Redis.
infra:
	$(COMPOSE) up -d --wait postgres nats redis

## Build one image per service, tagged with the git version.
TAG ?= $(shell git describe --always --dirty 2>/dev/null || echo dev)
IMAGES := gateway auth wallet transfer notification webhook recon feed
# Some Docker Desktop setups need the module proxy pinned for the build; pass
# DOCKER_BUILD_FLAGS="--add-host proxy.golang.org:<ip> --add-host sum.golang.org:<ip>".
DOCKER_BUILD_FLAGS ?=
images:
	@for s in $(IMAGES); do \
		echo "building payments/$$s:$(TAG)"; \
		docker build -q $(DOCKER_BUILD_FLAGS) --build-arg SERVICE=$$s --build-arg VERSION=$(TAG) \
			-t payments/$$s:$(TAG) . || exit 1; \
	done

## The whole platform from images: infrastructure, migrations, every service.
images-up: images
	@TAG=$(TAG) WEBHOOK_SECRET_KEY="$$(cat secrets/webhook.key)" \
		docker compose -f deploy/compose/docker-compose.yml --profile app up -d --wait
	@echo "gateway: http://localhost:8080/healthz (seed the operator per deploy/README.md)"

images-down:
	@docker compose -f deploy/compose/docker-compose.yml --profile app down

## Kubernetes: lint the chart with Helm in a container, nothing to install.
helm-lint:
	@docker run --rm -v $(PWD)/deploy/helm:/charts alpine/helm:3.16.2 lint /charts/payments
	@# lint accepts two objects run together in one document, which drops the first.
	@docker run --rm -v $(PWD)/deploy/helm:/charts alpine/helm:3.16.2 template payments /charts/payments \
		| awk '/^---$$/ {docs++} /^kind:/ {kinds++} \
			END { if (!kinds || docs != kinds) { printf "chart: %d objects in %d documents\n", kinds, docs; exit 1 } }'

## Kubernetes: the Secrets the chart expects, built from files in secrets/.
POSTGRES_HOST ?= postgres
k8s-secrets:
	@kubectl create secret generic payments-signing \
		--from-file=auth-jwt.pem=secrets/jwt/auth.pem \
		--from-file=gateway.pem=secrets/caller/gateway.pem \
		--from-file=transfer.pem=secrets/caller/transfer.pem \
		--from-file=notification.pem=secrets/caller/notification.pem \
		--from-file=recon.pem=secrets/caller/recon.pem \
		--dry-run=client -o yaml | kubectl apply -f -
	@kubectl create secret generic payments-trust \
		--from-file=secrets/trust \
		--dry-run=client -o yaml | kubectl apply -f -
	@set --; for f in secrets/jwt/*.pub.pem; do set -- "$$@" --from-file="$$f"; done; \
	kubectl create secret generic payments-jwt-public "$$@" \
		--dry-run=client -o yaml | kubectl apply -f -
	@kubectl create secret generic payments-config \
		--from-literal=WEBHOOK_SECRET_KEY="$$(cat secrets/webhook.key)" \
		--from-literal=RAIL_INBOUND_TOKEN="$${RAIL_INBOUND_TOKEN:-change-me-rail-token}" \
		--dry-run=client -o yaml | kubectl apply -f -
	@set --; for s in auth wallet transfer notification webhook recon feed; do \
		url="postgres://echo_$${s}_app:echo_$${s}@$(POSTGRES_HOST):5432/echo_$${s}?sslmode=disable"; \
		key="$$(echo $$s | tr '[:lower:]' '[:upper:]')_DATABASE_URL"; \
		set -- "$$@" --from-literal="$$key=$$url"; \
	done; \
	kubectl create secret generic payments-db "$$@" \
		--dry-run=client -o yaml | kubectl apply -f -

## Development keys: an Ed25519 token key for auth, and a caller key for each
## service that calls another. Never overwrites an existing key.
keys:
	@go run ./cmd/devkeys -dir secrets

## The local operator accounts. The demo funds wallets with the first; settling
## an unknown transfer takes both. Safe to run twice.
seed-operator: build
	@for email in "$${AUTH_OPERATOR_EMAIL:-ops@echo.local}" "$${AUTH_SECOND_OPERATOR_EMAIL:-ops2@echo.local}"; do \
		AUTH_DATABASE_URL="postgres://echo_auth_app:echo_auth@localhost:5432/echo_auth?sslmode=disable" \
		AUTH_REDIS_URL="redis://localhost:6379" \
		AUTH_SIGNING_KEY_FILE=secrets/jwt/auth.pem \
		AUTH_OPERATOR_EMAIL="$$email" \
		AUTH_OPERATOR_PASSWORD="$${AUTH_OPERATOR_PASSWORD:-operator password one}" \
		./bin/auth -seed-operator || exit 1; \
	done

## Apply every service's embedded migrations to the local databases.
migrate: build
	@for s in $(DB_SERVICES); do \
		url="postgres://echo_$${s}_app:echo_$${s}@localhost:5432/echo_$${s}?sslmode=disable"; \
		echo "migrating $$s"; \
		env "$$(echo $$s | tr '[:lower:]' '[:upper:]')_DATABASE_URL=$$url" ./bin/$$s -migrate || exit 1; \
	done

## The whole platform on localhost: stack, binaries, migrations, services.
up: infra build migrate
	@mkdir -p $(RUN_DIR)
	@for s in $(SERVICES); do \
		if [ -f $(RUN_DIR)/$$s.pid ] && kill -0 "$$(cat $(RUN_DIR)/$$s.pid)" 2>/dev/null; then \
			echo "$$s already running"; continue; \
		fi; \
		url="postgres://echo_$${s}_app:echo_$${s}@localhost:5432/echo_$${s}?sslmode=disable"; \
		nohup env "$$(echo $$s | tr '[:lower:]' '[:upper:]')_DATABASE_URL=$$url" \
			WALLET_INTERNAL_ADDR="$${WALLET_INTERNAL_ADDR:-:8182}" \
			CORE_MODE="$${CORE_MODE:-mock}" \
			WALLET_TRUST_DIR="$${WALLET_TRUST_DIR:-secrets/trust}" \
			WALLET_URL="$${WALLET_URL:-http://localhost:8182}" \
			TRANSFER_INTERNAL_ADDR="$${TRANSFER_INTERNAL_ADDR:-:8183}" \
			TRANSFER_SIGNING_KEY_FILE="$${TRANSFER_SIGNING_KEY_FILE:-secrets/caller/transfer.pem}" \
			TRANSFER_TRUST_DIR="$${TRANSFER_TRUST_DIR:-secrets/trust}" \
			RAIL_MODE="$${RAIL_MODE:-sim}" \
			RAIL_INBOUND_TOKEN="$${RAIL_INBOUND_TOKEN:-local-dev-rail-token}" \
			RAIL_OPEN_HOUR_UTC="$${RAIL_OPEN_HOUR_UTC:-0}" \
			RAIL_CUTOFF_HOUR_UTC="$${RAIL_CUTOFF_HOUR_UTC:-24}" \
			RAIL_BANK_CODE="$${RAIL_BANK_CODE:-000}" \
			RAIL_HOLIDAYS="$${RAIL_HOLIDAYS:-}" \
			RAIL_SIM_JOURNAL="$${RAIL_SIM_JOURNAL:-$(RUN_DIR)/switch}" \
			WALLET_STATEMENTS_DIR="$${WALLET_STATEMENTS_DIR:-$(RUN_DIR)/statements}" \
			AUTH_SIGNING_KEY_FILE="$${AUTH_SIGNING_KEY_FILE:-secrets/jwt/auth.pem}" \
			AUTH_PUBLIC_KEYS_DIR="$${AUTH_PUBLIC_KEYS_DIR:-secrets/jwt}" \
			AUTH_TRUST_DIR="$${AUTH_TRUST_DIR:-secrets/trust}" \
			AUTH_REDIS_URL="$${AUTH_REDIS_URL:-redis://localhost:6379}" \
			NATS_URL="$${NATS_URL:-nats://localhost:4222}" \
			AUTH_URL="$${AUTH_URL:-http://localhost:8081}" \
			NOTIFICATION_SIGNING_KEY_FILE="$${NOTIFICATION_SIGNING_KEY_FILE:-secrets/caller/notification.pem}" \
			NOTIFICATION_TRUST_DIR="$${NOTIFICATION_TRUST_DIR:-secrets/trust}" \
			NOTIFICATION_PROVIDER="$${NOTIFICATION_PROVIDER:-file}" \
			NOTIFICATION_MESSAGE_DIR="$${NOTIFICATION_MESSAGE_DIR:-$(RUN_DIR)/mail}" \
			WEBHOOK_SECRET_KEY="$$(cat secrets/webhook.key 2>/dev/null || (mkdir -p secrets && openssl rand -hex 32 > secrets/webhook.key && cat secrets/webhook.key))" \
			WEBHOOK_TRUST_DIR="$${WEBHOOK_TRUST_DIR:-secrets/trust}" \
			WEBHOOK_ALLOW_PRIVATE_HOSTS="$${WEBHOOK_ALLOW_PRIVATE_HOSTS:-127.0.0.1}" \
			GATEWAY_AUTH_URL="$${GATEWAY_AUTH_URL:-http://localhost:8081}" \
			GATEWAY_WALLET_URL="$${GATEWAY_WALLET_URL:-http://localhost:8182}" \
			GATEWAY_TRANSFER_URL="$${GATEWAY_TRANSFER_URL:-http://localhost:8183}" \
			GATEWAY_NOTIFICATION_URL="$${GATEWAY_NOTIFICATION_URL:-http://localhost:8084}" \
			GATEWAY_WEBHOOK_URL="$${GATEWAY_WEBHOOK_URL:-http://localhost:8085}" \
			GATEWAY_RECON_URL="$${GATEWAY_RECON_URL:-http://localhost:8086}" \
			GATEWAY_FEED_URL="$${GATEWAY_FEED_URL:-http://localhost:8087}" \
			RECON_SIGNING_KEY_FILE="$${RECON_SIGNING_KEY_FILE:-secrets/caller/recon.pem}" \
			RECON_TRUST_DIR="$${RECON_TRUST_DIR:-secrets/trust}" \
			FEED_TRUST_DIR="$${FEED_TRUST_DIR:-secrets/trust}" \
			RECON_CORE_STATEMENT_URL="$${RECON_CORE_STATEMENT_URL:-}" \
			RECON_TRANSFER_URL="$${RECON_TRANSFER_URL:-http://localhost:8183}" \
			RECON_MOCK_DROP_REFERENCES="$${RECON_MOCK_DROP_REFERENCES:-}" \
			CORE_TOKEN="$${CORE_TOKEN:-}" \
			RECON_CURRENCY="$${RECON_CURRENCY:-NGN}" \
			RECON_DAILY_HOUR="$${RECON_DAILY_HOUR:-23}" \
			RECON_INTRADAY_INTERVAL="$${RECON_INTRADAY_INTERVAL:-15m}" \
			RECON_HIGH_VALUE_MINOR="$${RECON_HIGH_VALUE_MINOR:-1000000}" \
			GATEWAY_REDIS_URL="$${GATEWAY_REDIS_URL:-redis://localhost:6379}" \
			GATEWAY_RATE_LIMIT_SCALE="$${GATEWAY_RATE_LIMIT_SCALE:-1}" \
			GATEWAY_SIGNING_KEY_FILE="$${GATEWAY_SIGNING_KEY_FILE:-secrets/caller/gateway.pem}" \
			./bin/$$s >>$(RUN_DIR)/$$s.log 2>&1 & \
		echo $$! > $(RUN_DIR)/$$s.pid; \
		echo "$$s started (log: $(RUN_DIR)/$$s.log)"; \
	done
	@$(MAKE) -s wait
	@echo "health: http://localhost:8080/healthz   metrics: http://localhost:9080/metrics"
	@echo "public API: http://localhost:8080/v1 (sign in at /v1/auth/login)"
	@echo "wallet internal API: http://localhost:8182 (signed caller required)"
	@echo "transfer internal API: http://localhost:8183 (signed caller required)"

## Wait until every service says it is ready, and name the one that does not.
wait:
	@w="$${WALLET_HTTP_ADDR:-:8082}"; \
	for s in auth:8081 wallet:$${w##*:} transfer:8083 notification:8084 webhook:8085 recon:8086 feed:8087 gateway:8080; do \
		n=0; until curl -sf -m 2 -o /dev/null "http://localhost:$${s##*:}/readyz"; do \
			n=$$((n + 1)); \
			if [ $$n -ge 60 ]; then echo "$${s%%:*} is not ready; see $(RUN_DIR)/$${s%%:*}.log"; exit 1; fi; \
			sleep 0.5; \
		done; \
	done

## Stop the services we started, then the stack. Data is kept.
down:
	@for s in $(SERVICES); do \
		if [ -f $(RUN_DIR)/$$s.pid ]; then \
			kill "$$(cat $(RUN_DIR)/$$s.pid)" 2>/dev/null || true; \
			rm -f $(RUN_DIR)/$$s.pid; \
		fi; \
	done
	@$(COMPOSE) down

## Stop everything, delete the volumes, and start again. The init script only
## runs against an empty volume, so this is how a fresh database is built.
reset:
	@$(MAKE) down
	@$(COMPOSE) down -v
	@$(MAKE) up

logs:
	@tail -f $(RUN_DIR)/*.log

clean:
	@rm -rf bin $(RUN_DIR)
