# go-clean-notes-api

[繁體中文](README.zh-TW.md)

A small notes API in Go that exists to show three things:

1. **Clean Architecture the Go way**: dependencies point inward, interfaces are declared by the side that uses them, types are converted at each boundary, and there are only three layers (handler → service → store).
2. **An external identity provider**: Keycloak handles login; the API only verifies OIDC tokens and checks permissions.
3. **Observability**: structured logs, OpenTelemetry traces and Prometheus metrics that can be correlated with each other.

The business domain is deliberately small (notes plus read-only sharing), so the attention stays on layering, authorization and observability.

## Status and to-do

Work in progress.

Done:

- [x] Notes API with read-only sharing, contract-first from `api/openapi.yaml`
- [x] Keycloak (OIDC) authentication and per-note authorization
- [x] PostgreSQL persistence with `sqlc` and `goose` migrations
- [x] Instrumentation: JSON logs carrying trace IDs, OpenTelemetry traces, Prometheus metrics at `/metrics`
- [x] Local Docker stack and end-to-end tests (`make e2e`)

To do:

- [ ] **Prometheus**: scrape the API's `/metrics`, with exemplar storage on so a latency point links to the trace behind it
- [ ] **Logs and traces pipeline**: Grafana Alloy ships the API's container logs to Loki and receives OTLP traces for Tempo
- [ ] **Grafana**: provisioned data sources that link logs, traces and metrics to each other; an "API overview" dashboard (request rate, 5xx ratio, p95 latency with exemplars, connection pool) and an "Authentication" dashboard (failures by reason)
- [ ] **Alert rules**: 5xx ratio above 5% for 5 minutes, p95 above 500 ms for 5 minutes, authentication failures above 1/s for 2 minutes, readiness down for 1 minute
- [ ] **Load test**: `make load` runs a k6 script that mixes normal traffic with expired and tampered tokens and forbidden edits, so the dashboards and alerts have something to show
- [ ] **CI**: GitHub Actions running gofmt, `go vet`, golangci-lint, the race-enabled tests, govulncheck, a check that generated code is up to date, and a Docker build; fix the findings the stricter linters report
- [ ] **Docs**: a final pass on this README, including a Grafana walkthrough

## Architecture

```mermaid
flowchart LR
    client[Client] -->|Bearer token| mw[HTTP middleware<br/>recover · request ID · log · timeout · tracing]
    mw --> authn[auth middleware<br/>internal/auth]
    authn -->|JWKS| kc[(Keycloak)]
    authn --> handler[handler<br/>internal/note/handler.go]
    handler --> service[service<br/>internal/note/service.go]
    service --> store[store<br/>internal/note/store.go]
    store --> pg[(PostgreSQL)]
```

- The API contract is `api/openapi.yaml`; `oapi-codegen` generates the server interface and types, and requests are validated against the spec.
- SQL lives in `internal/note/queries.sql`; `sqlc` generates the query code; migrations run with `goose` at startup.
- Dependencies are wired by hand in `cmd/api/main.go` (no DI framework).

## Quick start

Requirements: Go 1.27, Docker with Compose v2, `make` and `curl`.

```sh
cp .env.example .env    # optional: change the API's host port (default 8082)
make up                 # PostgreSQL, Keycloak and the API, in the background
make wait-ready         # wait until /readyz answers 200 (Keycloak takes a while on first start)
```

Get a token and call the API (local users: `alice`, `bob`, and `admin` with the `notes-admin` role):

```sh
TOKEN=$(make -s token AS=alice)

curl -i -X POST localhost:8082/notes \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"title":"hello","body":"first note"}'

curl localhost:8082/notes -H "Authorization: Bearer $TOKEN"
```

Share a note read-only with another user (`<user-id>` is the `sub` claim of that user's token):

```sh
curl -i -X PUT localhost:8082/notes/<note-id>/shares/<user-id> -H "Authorization: Bearer $TOKEN"
```

Stop everything and remove the volumes:

```sh
make down
```

Every `docker compose` call made by the Makefile uses an isolated Docker client config (`.docker-isolated/`), so it never reads your `~/.docker/config.json` or asks your credential helper for registry logins.

## Configuration

`.env.example` lists what the local stack reads:

| Variable | Default | Meaning |
|---|---|---|
| `API_PORT` | `8082` | Host port the API is published on (the container listens on 8080) |

The API itself is configured with environment variables (set by `docker-compose.yml` locally):

| Variable | Default | Meaning |
|---|---|---|
| `HTTP_ADDR` | `:8080` | Listen address |
| `DATABASE_URL` | required | PostgreSQL connection string |
| `OIDC_ISSUER_URL` | required | Expected token issuer |
| `OIDC_JWKS_URL` | required | Where the signing keys are fetched from |
| `OIDC_AUDIENCE` | `notes-api` | Expected token audience |
| `REQUEST_TIMEOUT` | `10s` | Per-request timeout |
| `SHUTDOWN_TIMEOUT` | `20s` | Graceful shutdown limit |

## API

| Method | Path | What it does |
|---|---|---|
| `POST` | `/notes` | Create a note |
| `GET` | `/notes` | List your notes and notes shared with you, newest first; `limit`, `cursor`; `scope=all` lists every note (`notes-admin` only) |
| `GET` | `/notes/{id}` | Read a note you own or that was shared with you |
| `PATCH` | `/notes/{id}` | Update your note |
| `DELETE` | `/notes/{id}` | Delete your note |
| `PUT` | `/notes/{id}/shares/{userId}` | Share read-only; idempotent |
| `DELETE` | `/notes/{id}/shares/{userId}` | Stop sharing; idempotent |
| `GET` | `/healthz` | Liveness |
| `GET` | `/readyz` | Readiness (checks the database) |
| `GET` | `/metrics` | Prometheus metrics |

Errors are RFC 9457 Problem Details. A note that is not visible to you is `404`, not `403`.

## Development

```sh
make test       # go test -race ./...
make lint       # golangci-lint
make vuln       # govulncheck
make generate   # regenerate oapi-codegen and sqlc code
make e2e        # start the stack, wait for it, run the end-to-end tests (leaves it running)
```

## Where to look

| Topic | Files |
|---|---|
| Layering | `internal/note/` (`handler.go` → `service.go` → `store.go`, domain types in `note.go`) |
| Authentication and authorization | `internal/auth/`, `internal/server/routes.go`, `internal/server/routes_test.go` |
| Observability | `internal/platform/observability/` |
| HTTP plumbing and Problem Details | `internal/platform/httpx/` |
| Local deployment | `Dockerfile`, `docker-compose.yml`, `deploy/keycloak/realm.json` |
| Design and decisions | `docs/superpowers/specs/`, `docs/decisions.md` |

## Not included

- Registration, login pages and passwords: all handled by Keycloak
- Editable shares: sharing is always read-only
- Note history, full-text search, filtering beyond pagination
- A users table of its own (see `docs/decisions.md`)
- A frontend

## Security notes

- The `notes-cli` client uses Direct Access Grants (username and password) only to make local testing easy. A real client should use the Authorization Code flow with PKCE.
- `/metrics` is unauthenticated; in production, expose it only on an internal network.
- Every password in this repository (`local-dev-only`) is for local development only.

## License

MIT, see [LICENSE](LICENSE).
