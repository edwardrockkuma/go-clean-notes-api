# go-clean-notes-api

[English](README.md)

一個用 Go 寫的小型筆記 API，用來展示三件事：

1. **Go 慣用的 Clean Architecture**：依賴方向往內、介面由使用的一方宣告、在每個邊界轉換型別，而且只有三層（handler → service → store）。
2. **接外部身分提供者**：Keycloak 負責登入，API 只驗證 OIDC token 並檢查權限。
3. **可觀測性**：結構化 log、OpenTelemetry trace 與 Prometheus metrics，三者可以互相對應。

業務本身刻意做得很小（筆記加上唯讀分享），讓注意力留在分層、權限與可觀測性上。

## 目前狀態與待辦

開發中。

已完成：

- [x] 筆記 API 與唯讀分享，以 `api/openapi.yaml` 為契約先行
- [x] Keycloak（OIDC）認證，與每則筆記的權限檢查
- [x] PostgreSQL 資料存取，使用 `sqlc` 與 `goose` migration
- [x] 觀測埋點：帶 trace ID 的 JSON log、OpenTelemetry trace、`/metrics` 的 Prometheus metrics
- [x] 本機 Docker 環境與端到端測試（`make e2e`）

待辦：

- [ ] **Prometheus**：抓 API 的 `/metrics`，並開啟 exemplar 儲存，讓延遲圖上的點可以連到背後那條 trace
- [ ] **log 與 trace 管線**：Grafana Alloy 把 API 容器的 log 送進 Loki，並接收 OTLP trace 送進 Tempo
- [ ] **Grafana**：自動佈建的資料來源，讓 log、trace、metrics 互相連得到；「API 總覽」dashboard（請求率、5xx 比例、含 exemplar 的 p95 延遲、連線池）與「認證」dashboard（依原因分的失敗次數）
- [ ] **告警規則**：5xx 比例 5 分鐘內超過 5%、p95 超過 500 ms 持續 5 分鐘、認證失敗每秒超過 1 次持續 2 分鐘、就緒檢查失敗持續 1 分鐘
- [ ] **壓測**：`make load` 跑一支 k6 腳本，在正常流量裡混入過期與被竄改的 token、以及沒有權限的修改，讓 dashboard 與告警有東西可以看
- [ ] **CI**：GitHub Actions 跑 gofmt、`go vet`、golangci-lint、開 race 的測試、govulncheck、檢查產生的程式碼是否最新、以及 Docker build；修掉較嚴格的 linter 報出的問題
- [ ] **文件**：最後整理這份 README，加上 Grafana 的操作導覽

## 架構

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

- API 契約是 `api/openapi.yaml`；`oapi-codegen` 產生 server 介面與型別，request 會照 spec 驗證。
- SQL 寫在 `internal/note/queries.sql`；`sqlc` 產生查詢程式碼；啟動時用 `goose` 跑 migration。
- 依賴在 `cmd/api/main.go` 手動組裝，不用 DI 框架。

## 快速開始

需要：Go 1.27、有 Compose v2 的 Docker、`make` 和 `curl`。

```sh
cp .env.example .env    # 選用：改 API 對外的 port（預設 8082）
make up                 # 在背景啟動 PostgreSQL、Keycloak 與 API
make wait-ready         # 等 /readyz 回 200（Keycloak 第一次啟動比較久）
```

拿 token 打 API（本機帳號：`alice`、`bob`，以及有 `notes-admin` 角色的 `admin`）：

```sh
TOKEN=$(make -s token AS=alice)

curl -i -X POST localhost:8082/notes \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"title":"hello","body":"first note"}'

curl localhost:8082/notes -H "Authorization: Bearer $TOKEN"
```

把筆記唯讀分享給另一個使用者（`<user-id>` 是那個使用者 token 裡的 `sub`）：

```sh
curl -i -X PUT localhost:8082/notes/<note-id>/shares/<user-id> -H "Authorization: Bearer $TOKEN"
```

全部停掉並刪除 volume：

```sh
make down
```

Makefile 呼叫的每個 `docker compose` 都使用隔離的 Docker client 設定（`.docker-isolated/`），不會讀你的 `~/.docker/config.json`，也不會向 credential helper 要 registry 的登入資料。

## 設定

`.env.example` 列出本機環境會讀的變數：

| 變數 | 預設 | 意思 |
|---|---|---|
| `API_PORT` | `8082` | API 對外的 port（容器裡固定聽 8080） |

API 本身用環境變數設定（本機由 `docker-compose.yml` 提供）：

| 變數 | 預設 | 意思 |
|---|---|---|
| `HTTP_ADDR` | `:8080` | 監聽位址 |
| `DATABASE_URL` | 必填 | PostgreSQL 連線字串 |
| `OIDC_ISSUER_URL` | 必填 | 預期的 token 發行者 |
| `OIDC_JWKS_URL` | 必填 | 簽章金鑰從哪裡取得 |
| `OIDC_AUDIENCE` | `notes-api` | 預期的 token audience |
| `REQUEST_TIMEOUT` | `10s` | 每個 request 的逾時 |
| `SHUTDOWN_TIMEOUT` | `20s` | graceful shutdown 的上限 |

## API

| 方法 | 路徑 | 做什麼 |
|---|---|---|
| `POST` | `/notes` | 新增筆記 |
| `GET` | `/notes` | 列出你的筆記和分享給你的筆記，新的在前；`limit`、`cursor`；`scope=all` 列出全部筆記（限 `notes-admin`） |
| `GET` | `/notes/{id}` | 讀一則你的、或分享給你的筆記 |
| `PATCH` | `/notes/{id}` | 修改你的筆記 |
| `DELETE` | `/notes/{id}` | 刪除你的筆記 |
| `PUT` | `/notes/{id}/shares/{userId}` | 唯讀分享；重複呼叫結果相同 |
| `DELETE` | `/notes/{id}/shares/{userId}` | 取消分享；重複呼叫結果相同 |
| `GET` | `/healthz` | 存活檢查 |
| `GET` | `/readyz` | 就緒檢查（會檢查資料庫） |
| `GET` | `/metrics` | Prometheus metrics |

錯誤一律是 RFC 9457 Problem Details。你看不到的筆記回 `404`，不是 `403`。

## 開發

```sh
make test       # go test -race ./...
make lint       # golangci-lint
make vuln       # govulncheck
make generate   # 重新產生 oapi-codegen 與 sqlc 的程式碼
make e2e        # 啟動環境、等它就緒、跑端到端測試（跑完不關）
```

## 從哪裡看起

| 主題 | 檔案 |
|---|---|
| 分層 | `internal/note/`（`handler.go` → `service.go` → `store.go`，領域型別在 `note.go`） |
| 認證與授權 | `internal/auth/`、`internal/server/routes.go`、`internal/server/routes_test.go` |
| 可觀測性 | `internal/platform/observability/` |
| HTTP 基礎設施與 Problem Details | `internal/platform/httpx/` |
| 本機部署 | `Dockerfile`、`docker-compose.yml`、`deploy/keycloak/realm.json` |
| 設計與取捨 | `docs/superpowers/specs/`、`docs/decisions.md` |

## 不做的事

- 註冊、登入頁、密碼：全部交給 Keycloak
- 可編輯的分享：分享一律唯讀
- 筆記版本紀錄、全文搜尋、分頁以外的篩選
- 自己的 users 資料表（見 `docs/decisions.md`）
- 前端

## 安全註記

- `notes-cli` 這個 client 用 Direct Access Grants（帳號密碼直接換 token），只是為了方便本機測試。正式的 client 應該用 Authorization Code 流程加 PKCE。
- `/metrics` 不需要認證；正式環境只應該開在內網。
- 這個 repo 裡的密碼（`local-dev-only`）全部只用於本機開發。

## 授權

MIT，見 [LICENSE](LICENSE)。
