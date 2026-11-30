# go-clean-notes-api — 設計規格

日期：2026-11-30
狀態：待審

## 1. 目的與範圍

一個筆記 API，用來展示三件事，並作為公開作品（取代 GitHub 上舊的 `go-clean-restful-api`）：

1. **Go 慣用的 Clean Architecture**：依賴方向往內、介面定義在使用的一方、在邊界轉換型別，而且只有三層（handler → service → store）。
2. **接外部身分提供者**：Keycloak 負責登入，API 只驗證 OIDC token 並檢查權限。
3. **完整的可觀測性**：log、metrics、tracing 互相連得到；Grafana dashboard 與告警規則以檔案管理、進版控。

業務本身刻意很小（筆記＋唯讀分享），讓注意力留在分層、權限與可觀測性上。

**不做**（README 會寫明）：

- 註冊、登入頁、密碼：全部交給 Keycloak
- 可編輯的分享：分享一律唯讀
- 筆記版本紀錄、全文搜尋、分頁以外的篩選
- 自己的 users 資料表（見第 4.4 節與 `docs/decisions.md`）
- 前端

## 2. 技術棧

| 項目 | 選擇 |
|---|---|
| 語言 | Go，版本依 `go.mod`；寫 code 前先套用 `modern-go-guidelines`，並遵守 `backend-harness/principles/go.md` 列的新寫法 |
| 路由 | chi |
| API 契約 | OpenAPI-first：`api/openapi.yaml` → `oapi-codegen` 產生 chi server 介面與型別 |
| 資料庫 | PostgreSQL；`sqlc` 產生查詢程式碼；driver `pgx`；migration `goose` |
| 認證 | Keycloak（OIDC）；API 端用 `coreos/go-oidc` 的 RemoteKeySet（JWKS）與 token 驗證 |
| 可觀測性 | `log/slog`（JSON）、OpenTelemetry（traces + metrics）、Grafana Alloy、Loki、Tempo、Prometheus、Grafana |
| 依賴注入 | 在 `cmd/api/main.go` 手動組裝，不用 Wire |
| 壓測 | k6 |

**套件規矩**（`principles/go/auth.md`）：新加的依賴發佈滿 14 天才用、加之前看 diff、不用已封存的套件；CI 跑 `govulncheck`。具體版本在實作計畫中確認。

## 3. 架構

### 3.1 目錄

```
cmd/api/main.go           只呼叫 run()；run() 讀設定、組裝依賴、啟動與 graceful shutdown
api/openapi.yaml          API 契約（唯一來源）
internal/
  note/
    note.go               領域型別（Note、Share、NoteID…）與領域錯誤；純 Go，不 import 框架
    service.go            業務邏輯與「這筆是不是你的」檢查；宣告它需要的 Store 介面
    store.go              Store 實作：呼叫 sqlc 產生的查詢，轉換 DB 型別 ↔ 領域型別
    handler.go            實作 oapi-codegen 產生的介面；宣告它需要的 Service 介面；
                          轉換 API 型別 ↔ 領域型別；領域錯誤 → HTTP
  auth/                   authenticate、requireUser、requireRole、context 存取（User, bool）
  platform/
    config/               環境變數設定與啟動驗證
    db/                   pgx 連線池（含 tracing）、goose migration（migrations/ 以 embed 打包）
    observability/        slog、OpenTelemetry provider、metrics 定義
    httpx/                recover、request ID、log、timeout middleware；Problem Details 輸出
  server/routes.go        所有路由與 middleware 集中在這；NewServer(deps…) 回傳 http.Handler
internal/note/queries.sql   sqlc 的 SQL（migration 放在 internal/platform/db/migrations/，因為 go:embed 不能往上層目錄讀）
deploy/
  keycloak/realm.json     realm 匯出檔
  grafana/                datasources、dashboards、alert rules（provisioning）
  alloy/                  收集器設定
  prometheus/             抓取設定
docker-compose.yml
docs/decisions.md         ADR
```

### 3.2 分層原則（`principles/go/layout.md`）

- **最多三層**：handler → service → store。不加只轉呼叫的 use case 層。
- **介面定義在使用的一方**：`handler.go` 宣告 `Service` 介面；`service.go` 宣告 `Store` 介面。
- **service 有 Store 介面的理由**：讓 service 的業務規則能不連資料庫做單元測試。這是「真的需要 mock 時才在 sqlc 之上加抽象」的例外條件，記為 ADR。
- **在邊界轉換型別**：OpenAPI 產生的型別只出現在 `handler.go`；sqlc 產生的型別只出現在 `store.go`；service 只看得到領域型別。
- **依賴當參數傳入**：不用全域變數、不用 `init()` 接線。
- **service 不知道 HTTP**：只回傳領域錯誤，由 handler 轉成狀態碼。

## 4. 認證與授權

### 4.1 Keycloak 設定（全部以檔案管理）

- `deploy/keycloak/realm.json` 在 compose 啟動時自動匯入，不需手動設定後台。
- realm `notes`：
  - client `notes-api`：代表 API；加 audience mapper，讓 token 的 `aud` 含 `notes-api`
  - client `notes-cli`：本機開發拿 token 用，開啟 Direct Access Grants。**只用於本機**，README 寫明正式環境應改用 Authorization Code + PKCE
  - realm 角色 `notes-admin`
  - 預設使用者：`alice`、`bob`（一般）、`admin`（有 `notes-admin`）；密碼只用於本機，寫在 README
- `make token AS=alice` 印出 access token（不用 `USER=`，會跟 shell 內建的 `$USER` 撞名）。

### 4.2 Token 驗證

- 用 `coreos/go-oidc`，**每項驗證都明確設定**：issuer、audience 必須是 `notes-api`、只接受 RS256、檢查 `exp`。不依賴套件預設值當閘門。
- **issuer 與 JWKS 網址分開設定**（`OIDC_ISSUER_URL`、`OIDC_JWKS_URL`），不走 discovery：token 裡的 `iss` 是瀏覽器看到的公開網址（`localhost:8081`），API 在容器裡要用內部網址（`keycloak:8080`）抓金鑰。記為 ADR。
- JWKS 由套件快取，Keycloak 輪替金鑰時自動更新。
- **啟動時抓不到 JWKS、或設定缺漏，就啟動失敗**（出錯往拒絕的方向）。
- 從 token 取：`sub` → 使用者 ID；`realm_access.roles` → 角色；`preferred_username` → 只用於 log。

### 4.3 Middleware

順序：recover → request ID → tracing → 路由標記 → log → timeout → `authenticate` → 路由。log 放在 tracing 之後，每行 log 才拿得到 `trace_id`。

- `authenticate`（每個請求）：有 `Authorization: Bearer` 就驗證，通過後把 `User` 放進 context；**沒帶就當匿名、放行**；**帶了但無效（過期、簽章錯、audience 錯、格式錯）就 401**。
- `requireUser`：掛在 `/notes` 群組，匿名回 401。
- 目前唯一的角色檢查（`scope=all` 要 `notes-admin`）在 service，見 4.4；不另做 `requireRole` middleware（沒有整條路由只限 admin 的操作）。
- 公開與受保護用路由分組表達，不在 middleware 裡比對路徑字串。
- 401 回應帶 `WWW-Authenticate: Bearer`；先判 401 再判 403。
- context key 用不匯出的型別；`auth.UserFrom(ctx)` 回傳 `(User, bool)`。**只在 handler 取出一次**，之後當參數傳給 service。
- **OpenAPI 請求驗證 middleware 只負責格式**：明確設定不做認證（kin-openapi 沒設 `AuthenticationFunc` 時預設全部放行，GHSA-r277-6w6q-xmqw），認證只交給 `authenticate`，並以測試鎖住。

### 4.4 授權規則

| 操作 | 誰可以 | 不行時 |
|---|---|---|
| 建立筆記 | 登入使用者 | — |
| 列出筆記 | 登入使用者：自己寫的 ＋ 分享給自己的 | — |
| 列出全部（`?scope=all`） | `notes-admin` | 403 |
| 讀單篇 | 作者、被分享的人、`notes-admin` | **404**（不洩漏存在與否） |
| 修改、刪除 | 只有作者 | 讀得到但不是作者：403；讀不到：404 |
| 分享、取消分享 | 只有作者 | 同上 |

- **權限檢查都在 service**：「這筆是不是你的」要先讀到資料才能判斷；`scope=all` 要 admin 也放 service，讓所有授權規則集中在一處、都能用單元測試鎖住。middleware 只負責「你是誰」。
- 讀取權限用一條 SQL 判斷（作者是我，或分享表有我），不先撈出再在 Go 裡過濾。
- **沒有 users 資料表**：分享直接用對方的 Keycloak `sub`。代價是可以分享給不存在的 ID；要擋就得查 Keycloak 管理 API，多一個依賴與一組權限，不划算。記為 ADR。

## 5. API

契約唯一來源是 `api/openapi.yaml`。

| 方法與路徑 | 說明 |
|---|---|
| `POST /notes` | 建立；body：`title`（1–200 字）、`body`（≤100 KB）；回 201 ＋ `Location` |
| `GET /notes` | 列出；`?limit`（預設 20、最大 100）、`?cursor`、`?scope=all`（admin） |
| `GET /notes/{id}` | 讀單篇，含分享對象清單（只有作者看得到清單） |
| `PATCH /notes/{id}` | 只改有帶的欄位（`title`、`body`） |
| `DELETE /notes/{id}` | 刪除；回 204 |
| `PUT /notes/{id}/shares/{userId}` | 分享（唯讀）；**冪等**，重複分享回 204；分享給自己回 400 |
| `DELETE /notes/{id}/shares/{userId}` | 取消分享；不存在也回 204 |
| `GET /healthz` | 服務活著（公開） |
| `GET /readyz` | 資料庫連得上（公開） |
| `GET /metrics` | Prometheus 抓取（公開；README 註明正式環境應限制在內網） |

**分頁**：cursor 由 `(created_at, id)` 組成，編碼成不透明字串（base64url）；格式錯誤回 400。

## 6. 資料

```sql
CREATE TABLE notes (
  id          uuid        PRIMARY KEY,          -- UUIDv7，由應用程式產生
  author_id   text        NOT NULL,             -- Keycloak sub
  title       text        NOT NULL,
  body        text        NOT NULL,
  created_at  timestamptz NOT NULL,
  updated_at  timestamptz NOT NULL
);
CREATE INDEX notes_author_created_idx ON notes (author_id, created_at, id);

CREATE TABLE note_shares (
  note_id     uuid        NOT NULL REFERENCES notes(id) ON DELETE CASCADE,
  user_id     text        NOT NULL,
  created_at  timestamptz NOT NULL,
  PRIMARY KEY (note_id, user_id)
);
CREATE INDEX note_shares_user_idx ON note_shares (user_id);
```

- 長度限制同時在 OpenAPI（擋請求）與資料表 `CHECK`（最後防線）。
- 分享的冪等用 `INSERT … ON CONFLICT DO NOTHING`。

## 7. 錯誤處理

- 錯誤格式統一用 **RFC 9457 Problem Details**（`application/problem+json`）：`type`、`title`、`status`、`detail`，加上擴充欄位 `trace_id`。
- 領域錯誤 → HTTP（在 `handler.go`）：

  | 領域錯誤 | 狀態碼 |
  |---|---|
  | `ErrNotFound` | 404 |
  | `ErrForbidden` | 403 |
  | `ErrInvalid` | 400 |
  | 其他 | 500 |

- 未預期的錯誤：log 記完整內容；回應只給通用訊息與 `trace_id`，不帶 SQL、stack trace。
- panic：最外層 recover middleware 接住，回 500 並記錄。
- graceful shutdown：收到 SIGTERM 後停止接新請求、等進行中的請求完成（有上限），再關閉連線池與 OpenTelemetry provider（flush）。

## 8. 可觀測性

### 8.1 三種訊號

| 訊號 | 產生 | 去處 |
|---|---|---|
| log | `slog` JSON 到 stdout；每行帶 `trace_id`、`span_id`、`request_id`、`user_id` | Alloy 讀容器 log → Loki |
| tracing | OpenTelemetry：每個 HTTP 請求一個 span（名稱用路由樣板，如 `PATCH /notes/{id}`）；每個 SQL 查詢一個 span（pgx tracer） | OTLP → Alloy → Tempo |
| metrics | OpenTelemetry metrics，`/metrics` 給 Prometheus 抓 | Prometheus |

### 8.2 指標

- **RED**：每條路由的請求數、錯誤數、延遲 histogram（label：路由樣板、方法、狀態碼類別）
- **認證失敗，依原因**：`expired`、`bad_signature`、`bad_audience`、`malformed`
- **業務**：建立筆記數、分享數
- **連線池**：使用中、閒置、等待中
- **label 一律低基數**：不用實際路徑、不放使用者 ID。

### 8.3 互相連結

- Loki 的 `trace_id` 欄位 → 跳到 Tempo 的 trace
- Tempo 的 trace → 列出同一 trace 的 Loki log
- 延遲 histogram 帶 exemplar → 跳到 trace
- 錯誤回應的 `trace_id` 可直接查

### 8.4 以檔案管理（`deploy/grafana/`）

- datasources（含上面的跳轉設定）
- dashboards：「API 總覽」（RED ＋ 連線池）、「認證」（失敗原因分佈）
- alert rules：5xx 比例過高、p95 延遲過高、認證失敗暴增、`/readyz` 失敗

### 8.5 示範流量

`make load`：k6 打混合流量，故意夾帶過期 token 與無權限請求，讓 dashboard 有資料、告警觸發得到。

## 9. 測試

| 種類 | 測什麼 | 依賴 |
|---|---|---|
| 單元 | service 業務規則（作者才能改、分享給自己 400、冪等分享、404 vs 403） | 手寫假 Store |
| auth | **透過組好的整個 router**：① 讀 `openapi.yaml` 列出所有操作，逐一確認不帶 token 回 401（公開的除外），新增 API 自動涵蓋；② 過期、簽章錯、audience 錯、格式錯都 401；③ 一般使用者 `scope=all` 回 403；④ 驗證 middleware 不會放行認證 | 測試內的假 OIDC 簽發者（`httptest`＋測試產生的 RSA 金鑰） |
| middleware | `authenticate` 單獨測：沒帶、帶錯、帶過期、帶對 | 同上 |
| store | 讀取權限查詢、cursor 分頁邊界、刪除連帶刪分享、長度 CHECK | testcontainers 起 PostgreSQL |
| 端對端 | compose 整套：真 Keycloak 拿 token → 打 API 主要流程 | docker compose |

**Docker 憑證隔離**（使用者全域規則）：

- testcontainers 測試在程式碼內 `t.Setenv("DOCKER_AUTH_CONFIG", `{"auths":{}}`)`，直接 `go test` 也有效；這些測試不用 `t.Parallel()`。
- Makefile 跑 compose 與 build 時用隔離的 `DOCKER_CONFIG`（內含假的 `auths` 項目與 `cli-plugins` symlink），不讀使用者的 `~/.docker/config.json`。

測試用 `t.Context()`。

## 10. CI 與交付

GitHub Actions：

1. `gofmt`、`go vet`、`golangci-lint`
2. `go test -race ./...`（含 testcontainers）
3. `govulncheck ./...`
4. **產生的程式碼是最新的**：重跑 `sqlc generate`、`oapi-codegen`，`git diff --exit-code`
5. 建 Docker image：多階段、distroless、非 root

## 11. Repo

- 名稱 `go-clean-notes-api`，MIT 授權。
- `README.md`（英文）＋ `README.zh-TW.md`：架構圖、怎麼跑起來、三件展示重點各看哪裡。**不放 AI 分工表**。
- `docs/decisions.md`：ADR，取捨在做決定當下寫入。
- 上線後再決定舊 repo `go-clean-restful-api` 改 private 或刪除。

## 12. 驗收

- `docker compose up` 後：`make token USER=alice` 拿得到 token，能完成建立 → 分享給 bob → bob 讀得到、改不了 → admin `scope=all` 看得到全部。
- `make load` 後，Grafana 兩個 dashboard 有資料；從一行 log 能跳到 trace、從 trace 能跳回 log、從延遲圖的 exemplar 能跳到 trace；至少一條告警觸發。
- 第 9 節所有測試與第 10 節 CI 全綠。
