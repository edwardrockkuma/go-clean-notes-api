GOLANGCI_LINT_VERSION := v2.15.0
GOVULNCHECK_VERSION   := v1.9.0

DOCKER_ISOLATED := .docker-isolated

.PHONY: generate test lint vuln docker-config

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
