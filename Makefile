GOLANGCI_LINT_VERSION := v2.15.0
GOVULNCHECK_VERSION   := v1.9.0

DOCKER_ISOLATED := .docker-isolated

# Local overrides (copy .env.example to .env). Optional; compose reads the
# same file for its own interpolation, and the export below covers a value
# given on the make command line instead.
-include .env
API_PORT ?= 8082
export API_PORT

# Every compose command runs with the repo's isolated docker config (an
# absolute path, so it holds from any directory) and never reads
# ~/.docker/config.json. All of these can be overridden on the command line.
COMPOSE        = DOCKER_CONFIG=$(CURDIR)/.docker-isolated docker compose
KEYCLOAK_URL  ?= http://localhost:8081
API_URL       ?= http://localhost:$(API_PORT)
READY_TRIES   ?= 90
READY_INTERVAL ?= 2

LOAD_KEYCLOAK_URL ?= http://keycloak:8080
LOAD_API_URL      ?= http://api:8080
K6_IMAGE          := grafana/k6:1.8.3

.PHONY: generate test lint vuln docker-config up down token wait-ready e2e load

generate:
	go generate ./...

test:
	go test -race ./...

lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

# docker-config writes an isolated docker CLI config so tools that read it
# never touch ~/.docker/config.json (and its keychain credential helper).
# An empty {} would make the CLI fall back to the platform credential helper,
# hence the placeholder auths entry. `ln -sfn` keeps a rerun idempotent:
# without -n, a second run would follow the existing symlink and create a
# link inside the real ~/.docker/cli-plugins.
docker-config:
	mkdir -p $(DOCKER_ISOLATED)
	printf '%s\n' '{"auths":{"isolation.invalid":{}}}' > $(DOCKER_ISOLATED)/config.json
	if [ -d "$(HOME)/.docker/cli-plugins" ]; then ln -sfn "$(HOME)/.docker/cli-plugins" $(DOCKER_ISOLATED)/cli-plugins; fi

# up starts the whole stack in the background. It does not wait for it:
# the api has no healthcheck (distroless has no shell to run one), so
# wait-ready does the waiting.
up: docker-config
	$(COMPOSE) up -d --build

# down also removes the volumes: Keycloak imports realm.json only when the
# realm does not exist yet, so a changed realm.json needs a fresh start.
down: docker-config
	$(COMPOSE) down --volumes --remove-orphans

# token prints one access token for the user given as AS (not USER, which is
# the login name in the shell). AS is a built-in make variable whose default
# is "as", and it can also arrive from the environment, so only the command
# line counts as "given". The check is made by make itself so that `make -n`
# fails on it too. Every recipe line starts with @ so stdout carries only the
# token; sed rather than jq keeps jq from becoming a prerequisite.
token:
	@$(if $(findstring command line,$(origin AS)),,$(error AS is required: make token AS=alice))
	@resp=$$(curl -fsS --data-urlencode grant_type=password --data-urlencode client_id=notes-cli --data-urlencode "username=$(AS)" --data-urlencode password=local-dev-only "$(KEYCLOAK_URL)/realms/notes/protocol/openid-connect/token") || exit 1; \
	tok=$$(printf '%s' "$$resp" | sed -n 's/.*"access_token":"\([^"]*\)".*/\1/p'); \
	if [ -z "$$tok" ]; then echo "make token: no access_token in the response" >&2; exit 1; fi; \
	printf '%s\n' "$$tok"

# wait-ready polls /readyz up to READY_TRIES times and fails if it never
# answers 200. The defaults give 3 minutes: Keycloak's cold start, and the
# api restarting until it can reach Keycloak and the database.
wait-ready:
	@i=0; \
	while [ $$i -lt $(READY_TRIES) ]; do \
		i=$$((i + 1)); \
		if curl -fs -o /dev/null "$(API_URL)/readyz"; then exit 0; fi; \
		if [ $$i -lt $(READY_TRIES) ]; then sleep $(READY_INTERVAL); fi; \
	done; \
	echo "wait-ready: $(API_URL)/readyz did not answer 200 in $(READY_TRIES) tries" >&2; \
	exit 1

# e2e leaves the stack running afterwards. -count=1 because the tests talk to
# a live stack, and a cached pass says nothing about the one that is up now.
e2e: up wait-ready
	E2E_API_URL=$(API_URL) go test -tags e2e -count=1 ./e2e/

# load runs k6 for 3 minutes against the stack that `up` started. k6 runs inside
# the compose network, so it reaches Keycloak and the api by service name; the
# token's iss is fixed by KC_HOSTNAME and reads the same from either address.
# k6 exits non-zero when a check fails (see load/k6.js). The docker run must
# stay on ONE line: make -n prints a backslash continuation as several lines and
# deploy/observability_test.go looks for the image and the flags on one.
load: up wait-ready
	DOCKER_CONFIG=$(CURDIR)/.docker-isolated docker run --rm --network go-clean-notes-api_default -v $(CURDIR)/load:/scripts:ro -e KEYCLOAK_URL=$(LOAD_KEYCLOAK_URL) -e API_URL=$(LOAD_API_URL) $(K6_IMAGE) run /scripts/k6.js
