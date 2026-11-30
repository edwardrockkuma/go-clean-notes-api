# go-clean-notes-api 實作計畫

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.
>
> 本計畫**不含程式碼**：每一步只寫要做的決定（檔案、名稱與簽名、spec 定死的值、哪支測試證明它）。函式本體由實作者寫。

**Goal**：做出 spec 描述的筆記 API——三層 Clean Architecture、Keycloak OIDC 驗 token、Grafana 全套可觀測性——並通過第 12 節驗收。

**Architecture**：單一功能 package `internal/note`（handler → service → store），認證在 `internal/auth`，橫切關注點在 `internal/platform/*`，路由與 middleware 集中在 `internal/server/routes.go`，`cmd/api/main.go` 手動組裝。OpenAPI 與 sqlc 產生的程式碼各放一個子 package，只在各自的邊界檔案被 import。

**Tech Stack**：Go 1.27；chi v5.5.0；oapi-codegen v2.8.2（runtime v1.9.0、nethttp-middleware v1.3.1、kin-openapi v0.153.0）；go-oidc v3.21.0、go-jose v4.1.9；pgx v5.13.0、sqlc v1.31.1、goose v3.30.1；OpenTelemetry v1.47.0（prometheus exporter v0.69.0、otelhttp v0.72.0、otelpgx v0.13.0）；testcontainers-go v0.45.0；govulncheck v1.9.0；golangci-lint v2.15.0；k6。

**Spec**：`docs/superpowers/specs/2026-11-30-go-clean-notes-api-design.md`（以下「spec §N」指它的章節）。取捨紀錄：`docs/decisions.md`。

## Global Constraints

- `go.mod` 宣告 `go 1.27`。寫 Go 前先叫 `modern-go-guidelines:use-modern-go`，並遵守 `~/Github/AI-Era/backend-harness/principles/go.md`、`go/layout.md`、`go/auth.md`
- 1.27 必用：ID 用標準庫 `uuid.NewV7()`（不引入 `github.com/google/uuid` 到自己的程式碼）；新 JSON 用 `encoding/json/v2`；JSON tag 的零值省略用 `omitzero`；`errors.AsType`、`cmp.Or`、`new(運算式)`、`wg.Go`、`t.Context()`
- 依賴版本照上面 Tech Stack，**不升不降**；新增清單外的依賴要發佈滿 14 天、看過 diff、未封存，並在該 task 的 commit message 寫理由
- docker image tag 一律寫死確切版本（不用 `latest`），選發佈滿 14 天的版本
- 型別邊界：`noteapi`（OpenAPI 產生）只被 `internal/note/handler.go` 與 `internal/server` import；`notedb`（sqlc 產生）只被 `internal/note/store.go` import；`service.go` 只看領域型別
- 不用全域變數、不用 `init()` 接線；`main` 只呼叫 `run()`
- 錯誤回應一律 `application/problem+json`（RFC 9457），欄位 `type`、`title`、`status`、`detail`、`trace_id`；不得帶 SQL 或 stack trace
- metrics 名稱前綴 `notes_`；label 不放實際路徑、不放使用者 ID
- Docker 憑證隔離：testcontainers 測試在程式碼內 `t.Setenv("DOCKER_AUTH_CONFIG", …)`（值為空的 auths 物件）、不用 `t.Parallel()`；Makefile 跑 docker／compose 一律用 repo 內 `.docker-isolated/`（含假的 `auths` 項目 `isolation.invalid` 與 `cli-plugins` symlink），**不用空物件 `{}`**
- 取捨在做決定的 task 裡當下寫進 `docs/decisions.md`（沿用 D1–D5 的五欄格式，編號接 D6）
- 公開 README 不放 AI 分工表

## Review Focus

1. **中文內容逼近大小上限**：body 是 34,000 多個中文字（約 102 KB）時，OpenAPI 的 `maxLength` 算字數會放行，但資料表 `CHECK` 算位元組會擋——使用者應拿到 400，不是 500。→ Task 3 的 service 先用位元組檢查，Task 2 測 `CHECK` 本身
2. **被竄改的 cursor**：base64url 合法、但內容不是「時間＋UUID」——應回 400，不是 500。→ Task 5
3. **admin 想改別人的筆記**：admin 讀得到（200）但改、刪、分享都應 403，不是 200 也不是 404。→ Task 3
4. **取消分享或作者刪除之後**：被分享的人再讀應 404、列表裡也消失。→ Task 2（SQL）、Task 3（service）
5. **token 的 `kid` 不在 JWKS 而 Keycloak 剛好連不上**：應在請求逾時內回 401（原因 `bad_signature`），不能 500 或卡住。→ Task 4

---

### Task 1：專案骨架與設定

**Files:**
- Create：`go.mod`、`LICENSE`（MIT）、`.gitignore`（含 `.docker-isolated/`、`bin/`）、`Makefile`、`cmd/api/main.go`、`internal/platform/config/config.go`、`internal/platform/config/config_test.go`

**Interfaces:**
- Produces：
  - `config.Config{HTTPAddr string; DatabaseURL string; OIDCIssuerURL string; OIDCJWKSURL string; OIDCAudience string; RequestTimeout time.Duration; ShutdownTimeout time.Duration}`
  - `config.Load(getenv func(string) string) (Config, error)`
  - 環境變數與預設：`HTTP_ADDR`（`:8080`）、`DATABASE_URL`（必填）、`OIDC_ISSUER_URL`（必填）、`OIDC_JWKS_URL`（必填）、`OIDC_AUDIENCE`（`notes-api`）、`REQUEST_TIMEOUT`（`10s`）、`SHUTDOWN_TIMEOUT`（`20s`）；OTel 走 SDK 標準變數 `OTEL_EXPORTER_OTLP_ENDPOINT`，不進 Config
  - Makefile target：`generate`、`test`、`lint`、`vuln`、`docker-config`（建立 `.docker-isolated/`；CI 沒有 `~/.docker/cli-plugins` 時跳過 symlink），之後的 task 往裡加
  - oapi-codegen、sqlc 用 `go.mod` 的 `tool` 指令固定版本，以 `go tool` 呼叫；golangci-lint、govulncheck 用 `go run …@版本`

- [ ] **Step 1：寫失敗的測試** `config_test.go`
  - `TestLoad_Defaults`：只給三個必填值，其餘欄位等於上面的預設
  - `TestLoad_MissingRequired`：三個必填都空 → 回錯誤，錯誤訊息**同時**列出三個變數名（一次講完，不是一次一個）
  - `TestLoad_BadDuration`：`REQUEST_TIMEOUT=abc` → 錯誤含變數名
  - `TestLoad_NonPositiveDuration`：`SHUTDOWN_TIMEOUT=0s` → 錯誤
- [ ] **Step 2：跑 `go test ./internal/platform/config/`**，預期編譯失敗（`Load` 未定義）
- [ ] **Step 3：實作 `config.Load`**；錯誤用 `errors.Join` 收集，預設值用 `cmp.Or`
- [ ] **Step 4：`cmd/api/main.go`**：`main` 只呼叫 `run(ctx, os.Getenv, os.Stdout) error`，失敗時印錯誤並 `os.Exit(1)`；此 task 的 `run` 只做 `config.Load`
- [ ] **Step 5：跑 `make test`、`make lint`**，預期全過
- [ ] **Step 6：Commit** `chore: scaffold module, config loading and Makefile`

---

### Task 2：資料表、sqlc 與 store

**Files:**
- Create：`internal/note/note.go`、`internal/note/queries.sql`、`internal/note/store.go`、`internal/note/store_test.go`、`internal/note/notedb/`（sqlc 產生）、`sqlc.yaml`、`internal/platform/db/db.go`、`internal/platform/db/migrations/00001_notes.sql`、`internal/platform/db/dbtest/dbtest.go`

**Interfaces:**
- Produces（`note.go`，純 Go，只 import 標準庫）：
  - `type Note struct{ID uuid.UUID; AuthorID, Title, Body string; CreatedAt, UpdatedAt time.Time; SharedWith []string}`（`SharedWith` 只有作者讀取時才填）
  - `type Cursor struct{CreatedAt time.Time; ID uuid.UUID}`
  - `type Actor struct{ID string; Admin bool}`
  - `ErrNotFound`、`ErrForbidden`、`ErrInvalid`（`errors.New` 哨兵值；帶細節時用 `%w` 包）
  - 常數：`MaxTitleRunes = 200`、`MaxBodyBytes = 102400`、`MaxLimit = 100`、`DefaultLimit = 20`
- Produces（`store.go`）：`NewStore(pool *pgxpool.Pool) *Store`，方法（Task 3 的 `Store` 介面照抄這組）：
  - `Insert(ctx, Note) error`
  - `GetVisible(ctx, id uuid.UUID, viewer string, all bool) (Note, error)` —— 看不到回 `ErrNotFound`
  - `ListVisible(ctx, viewer string, all bool, after *Cursor, limit int) ([]Note, error)`
  - `Update(ctx, Note) error` —— 0 列受影響回 `ErrNotFound`
  - `Delete(ctx, id uuid.UUID) error`
  - `AddShare(ctx, id uuid.UUID, userID string, at time.Time) error`
  - `RemoveShare(ctx, id uuid.UUID, userID string) error`
  - `ListShares(ctx, id uuid.UUID) ([]string, error)`
- Produces（`db.go`）：`db.Open(ctx, url string) (*pgxpool.Pool, error)`（掛 otelpgx tracer，Task 7 才接上 provider，這裡先掛）、`db.Migrate(ctx, pool) error`（goose，migrations 以 `//go:embed` 打包）
- Produces（`dbtest.go`）：`dbtest.New(t *testing.T) *pgxpool.Pool` —— 先 `t.Setenv("DOCKER_AUTH_CONFIG", …)`，起 PostgreSQL 容器、跑 migration、`t.Cleanup` 收掉

決定：
- 資料表照 spec §6 原文，外加 `CHECK`：`char_length(title) BETWEEN 1 AND 200`、`octet_length(body) <= 102400`
- 列表排序**新的在前**：`ORDER BY created_at DESC, id DESC`，下一頁條件用列比較 `(created_at, id) < (cursor 的兩個值)`；多抓一筆判斷有沒有下一頁的事交給 service（store 照 `limit` 抓）
- 「看得到」用一條 SQL：`all` 為真不過濾；否則作者是我，或 `note_shares` 有我。不在 Go 裡過濾
- 分享冪等用 `INSERT … ON CONFLICT DO NOTHING`
- sqlc 的 UUID 欄位產生 `pgtype.UUID`，在 `store.go` 轉成標準庫 `uuid.UUID`（兩者都是 16 bytes）；時間用 `pgtype.Timestamptz` 一樣在這裡轉

- [ ] **Step 1：寫 migration、`queries.sql`、`sqlc.yaml`，跑 `make generate`**，預期產生 `internal/note/notedb/`
- [ ] **Step 2：寫失敗的測試** `store_test.go`（全部用 `dbtest.New`）
  - `TestGetVisible`：alice 寫的筆記——alice 看得到；bob 看不到（`ErrNotFound`）；分享給 bob 後 bob 看得到；`all=true` 時誰都看得到
  - `TestGetVisible_AfterUnshare`：分享後再取消，bob 回 `ErrNotFound`、`ListVisible` 裡也沒有（Review Focus 4）
  - `TestListVisible_OwnAndShared`：alice 列表含自己的與分享給她的，不含其他人的
  - `TestListVisible_CursorBoundary`：五筆中有三筆 `created_at` 完全相同；每頁兩筆一路翻完，拿到全部五筆、不重複不漏、順序是新到舊
  - `TestDelete_CascadesShares`：刪除有分享的筆記後 `ListShares` 為空，bob 讀回 `ErrNotFound`
  - `TestAddShare_Idempotent`：同一人分享兩次都無錯、`ListShares` 只有一筆
  - `TestCheckConstraints`：直接 Insert 標題 201 字、空標題、body 102,401 bytes 都回錯；標題 200 個中文字成功
  - `TestUpdate_Missing`：更新不存在的 ID 回 `ErrNotFound`
- [ ] **Step 3：跑 `go test ./internal/note/ -run Store`**，預期失敗（方法未實作）
- [ ] **Step 4：實作 `store.go`、`db.go`、`dbtest.go`**
- [ ] **Step 5：跑 `go test -race ./internal/...`**，預期全過
- [ ] **Step 6：Commit** `feat(note): add schema, sqlc queries and store`

---

### Task 3：service 與業務規則

**Files:**
- Create：`internal/note/service.go`、`internal/note/service_test.go`、`internal/note/notetest/memstore.go`
- Modify：`docs/decisions.md`（D2 補一句：假 Store 放 `notetest` 是因為 Task 6 的 router 測試也要用）

**Interfaces:**
- Consumes：Task 2 的領域型別與 store 方法組
- Produces：
  - `service.go` 宣告 `type Store interface{…}`，方法照 Task 2 那八個
  - `NewService(s Store, now func() time.Time) *Service`
  - `Create(ctx, a Actor, title, body string) (Note, error)`
  - `List(ctx, a Actor, all bool, after *Cursor, limit int) (notes []Note, next *Cursor, err error)`
  - `Get(ctx, a Actor, id uuid.UUID) (Note, error)`
  - `Update(ctx, a Actor, id uuid.UUID, title, body *string) (Note, error)`
  - `Delete(ctx, a Actor, id uuid.UUID) error`
  - `Share(ctx, a Actor, id uuid.UUID, userID string) error`
  - `Unshare(ctx, a Actor, id uuid.UUID, userID string) error`
  - `notetest.NewMemStore() *MemStore`：滿足 `note.Store` 的記憶體實作，看得到規則與排序跟 Task 2 的 SQL 一致

規則（spec §4.4）：
- 修改類操作（Update、Delete、Share、Unshare）的順序固定為：`GetVisible(id, a.ID, a.Admin)`（看不到 → `ErrNotFound`）→ 作者不是 `a.ID` → `ErrForbidden` → 才動資料。admin 因此讀得到別人的筆記、改的時候拿到 403 而不是 404
- `all=true` 但不是 admin → `ErrForbidden`
- `limit` 為 0 用 `DefaultLimit`，超過 `MaxLimit` 夾到 `MaxLimit`（不報錯）；向 store 要 `limit+1` 筆決定 `next`
- 標題以字數（rune）檢查 1–200、body 以**位元組**檢查 ≤ `MaxBodyBytes`，違反回 `ErrInvalid`；`Update` 兩個都是 nil 也回 `ErrInvalid`
- 分享給自己回 `ErrInvalid`；`userID` 空字串回 `ErrInvalid`
- `Get` 只有作者才呼叫 `ListShares` 填 `SharedWith`
- ID 用 `uuid.NewV7()`，時間用注入的 `now`

- [ ] **Step 1：寫失敗的測試** `service_test.go`（用 `notetest.NewMemStore`，固定 `now`）
  - `TestCreate_Validation`：標題空、201 字 → `ErrInvalid`；200 個中文字成功；body 34,134 個中文字（102,402 bytes）→ `ErrInvalid`（Review Focus 1）
  - `TestGet_Visibility`：作者讀到且有 `SharedWith`；被分享者讀到但 `SharedWith` 為空；陌生人 `ErrNotFound`；admin 讀到
  - `TestUpdate_NonAuthor`：被分享者改 → `ErrForbidden`；陌生人改 → `ErrNotFound`；admin 改 → `ErrForbidden`（Review Focus 3）
  - `TestDelete_And_Share_NonAuthor`：同上三種身分對 `Delete`、`Share`、`Unshare` 的結果相同
  - `TestUpdate_Partial`：只帶 title 時 body 不變、`UpdatedAt` 等於新的 `now`；兩個都 nil → `ErrInvalid`
  - `TestShare_Self`：分享給自己 → `ErrInvalid`
  - `TestShare_Idempotent`：分享兩次都 nil
  - `TestUnshare_ThenRead`：取消分享後被分享者 `Get` → `ErrNotFound`（Review Focus 4）
  - `TestList_ScopeAll`：非 admin `all=true` → `ErrForbidden`；admin 看到全部
  - `TestList_LimitAndNext`：25 筆、limit 0 → 20 筆且有 `next`；limit 500 → 夾到 100；最後一頁 `next` 為 nil
- [ ] **Step 2：跑 `go test ./internal/note/ -run Service`**，預期失敗
- [ ] **Step 3：實作 `service.go` 與 `notetest/memstore.go`**
- [ ] **Step 4：跑 `go test -race ./internal/note/...`**，預期全過
- [ ] **Step 5：Commit** `feat(note): add service with authorization rules`

---

### Task 4：auth——token 驗證、middleware、假簽發者

**Files:**
- Create：`internal/auth/user.go`、`internal/auth/verifier.go`、`internal/auth/middleware.go`、`internal/auth/verifier_test.go`、`internal/auth/middleware_test.go`、`internal/auth/authtest/issuer.go`
- Modify：`docs/decisions.md`（新增 D6：issuer 與 JWKS 網址分開、不走 discovery——內容照 spec §4.2；新增 D7：認證失敗多一個原因 `bad_issuer`，見下）

**Interfaces:**
- Produces：
  - `type User struct{ID, Username string; Roles []string}`、`(User) HasRole(string) bool`
  - `WithUser(ctx, User) context.Context`、`UserFrom(ctx) (User, bool)`；context key 是不匯出的型別
  - `type Reason string`，值：`expired`、`bad_signature`、`bad_audience`、`bad_issuer`、`malformed`
  - `NewVerifier(ctx, issuerURL, jwksURL, audience string, hc *http.Client) (*Verifier, error)`：**建構時主動抓一次 JWKS**，抓不到、非 200、或沒有任何 RSA 金鑰就回錯（spec「啟動時抓不到就啟動失敗」；go-oidc 的 RemoteKeySet 是延遲抓取，不能靠它）
  - `(*Verifier) Verify(ctx, raw string) (User, Reason, error)`：成功時 Reason 為空
  - `Authenticate(v *Verifier, onFail func(context.Context, Reason), unauthorized http.HandlerFunc) func(http.Handler) http.Handler`
  - `RequireUser(unauthorized http.HandlerFunc) func(http.Handler) http.Handler`
  - 兩者回 401 時先設 `WWW-Authenticate: Bearer`，再呼叫 `unauthorized` 寫 body。body 格式由 Task 6 組裝時傳入 problem 寫法——auth 不 import `httpx`，避免依賴 Task 5
  - `authtest.NewIssuer(t) *Issuer`：`httptest` 伺服器提供 JWKS、測試產生的 RSA 金鑰；`(*Issuer).IssuerURL()`、`JWKSURL()`、`Token(t, TokenOpts) string`；`TokenOpts{Subject, Username string; Roles []string; Audience []string; Issuer string; Expiry time.Time; SignWithOtherKey bool; KID string}`，零值給合理預設（aud `notes-api`、1 小時後過期）；`(*Issuer).Close()` 讓 JWKS 變成連不上

決定：
- go-oidc 的 `oidc.Config` **每一項都明確寫**：`ClientID` = audience、`SupportedSigningAlgs` = 只有 RS256、`SkipClientIDCheck`／`SkipExpiryCheck`／`SkipIssuerCheck` 明寫 false
- **接受與否只看 go-oidc 的 `Verify`**。原因分類只為了 metrics：先用 go-jose 只允許 RS256 解析，失敗 → `malformed`；`Verify` 失敗時，`*oidc.TokenExpiredError` → `expired`；否則讀**未驗證**的 claims：`iss` 不符 → `bad_issuer`、`aud` 不含 audience → `bad_audience`、其餘 → `bad_signature`。D7 寫明：spec §8.2 列四種，issuer 錯誤若歸進其他類會誤導，所以多一類
- claims 對應：`sub` → `ID`、`preferred_username` → `Username`、`realm_access.roles` → `Roles`；`sub` 空字串視為 `malformed`
- `Authorization` 標頭用 `strings.CutPrefix` 取 `Bearer `；有標頭但前綴不對 → 401 `malformed`
- JWKS 抓取用傳入的 `hc`，逾時受請求 context 限制

- [ ] **Step 1：寫 `authtest/issuer.go`**（測試工具，本身不另寫測試）
- [ ] **Step 2：寫失敗的測試** `verifier_test.go`
  - `TestNewVerifier_JWKSUnreachable`：JWKS 網址連不上 → 回錯；JWKS 回空金鑰集 → 回錯
  - `TestVerify_Valid`：拿到 ID、Username、Roles
  - `TestVerify_Reasons`（table）：過期 → `expired`；別的金鑰簽 → `bad_signature`；aud 是 `other` → `bad_audience`；iss 不符 → `bad_issuer`；`not-a-jwt` → `malformed`；HS256 簽的 → `malformed`；`alg: none` → `malformed`
  - `TestVerify_UnknownKIDWhileJWKSDown`：建好 Verifier 後關掉簽發者，送未知 `kid` 的 token，在 2 秒 context 內回錯且 Reason 為 `bad_signature`（Review Focus 5）
- [ ] **Step 3：寫失敗的測試** `middleware_test.go`（spec §9 middleware 列）
  - `TestAuthenticate_NoHeader`：下一層被呼叫、`UserFrom` 回 false、`onFail` 沒被叫
  - `TestAuthenticate_Invalid`：過期、壞簽章、`Basic xxx` → 401、有 `WWW-Authenticate: Bearer`、下一層沒被呼叫、`onFail` 收到對應 Reason
  - `TestAuthenticate_Valid`：下一層拿得到 User
  - `TestRequireUser`：匿名 → 401 帶 `WWW-Authenticate`；有 User → 放行
- [ ] **Step 4：跑 `go test ./internal/auth/...`**，預期失敗
- [ ] **Step 5：實作 `user.go`、`verifier.go`、`middleware.go`**
- [ ] **Step 6：跑 `go test -race ./internal/auth/...`**，預期全過
- [ ] **Step 7：Commit** `feat(auth): verify Keycloak tokens and add authenticate middleware`

---

### Task 5：OpenAPI 契約、handler、Problem Details

**Files:**
- Create：`api/openapi.yaml`、`api/embed.go`、`oapi-codegen.yaml`、`internal/note/noteapi/`（產生）、`internal/note/handler.go`、`internal/note/cursor.go`、`internal/note/handler_test.go`、`internal/platform/httpx/problem.go`、`internal/platform/httpx/problem_test.go`
- Modify：`docs/decisions.md`（D8：用 strict server；健康檢查不進產生的程式碼，見下）

**Interfaces:**
- Consumes：Task 3 的 `Service` 方法組、Task 4 的 `auth.UserFrom`
- Produces：
  - `api.Spec []byte`（`//go:embed openapi.yaml`）
  - `httpx.WriteProblem(w http.ResponseWriter, r *http.Request, status int, detail string)`：`type` 用 `about:blank`、`title` 用標準狀態文字、`trace_id` 從 `r.Context()` 的 span 取（沒有就省略）；用 `encoding/json/v2` 的 `MarshalWrite`
  - `handler.go` 宣告 `type Service interface{…}`，方法照 Task 3 那七個
  - `NewHandler(s Service, m Metrics) *Handler`，`Handler` 實作 `noteapi.StrictServerInterface`；`type Metrics interface{ NoteCreated(ctx); NoteShared(ctx) }`（Task 7 實作，測試用假的）
  - `(*Handler) ErrorHandler(w, r, err error)`：給 strict server 的 `ResponseErrorHandlerFunc` 與 `RequestErrorHandlerFunc` 用，對應 spec §7 的表；其他錯誤先 `slog.ErrorContext` 記完整內容，回應只給「internal error」
  - `EncodeCursor(Cursor) string`、`DecodeCursor(string) (Cursor, error)`（失敗包 `ErrInvalid`）

決定：
- oapi-codegen 產生 `models` ＋ `chi-server` ＋ `strict-server`，輸出到 `internal/note/noteapi/noteapi.gen.go`
- `openapi.yaml` 寫入 spec §5 全部端點；全域 `security: [bearerAuth]`；`/healthz`、`/readyz` 標 `security: []` 與 tag `ops`，**codegen 設 `exclude-tags: [ops]`**，由 Task 6 手寫在公開群組——這樣產生的路由全部是受保護的，可以整包掛在 `RequireUser` 底下。`/metrics` 不寫進契約（Prometheus 格式不是 JSON API）
- 驗證規則寫進契約：`title` minLength 1、maxLength 200；`body` maxLength 102400；`limit` 1–100；`scope` enum `[all]`；`PATCH` body `minProperties: 1`；`userId` minLength 1、maxLength 255；`id` `format: uuid`
- 產生的 UUID 型別在 handler 轉成標準庫 `uuid.UUID`（都是 16 bytes 陣列，直接型別轉換）
- `POST /notes` 回 201 加 `Location: /notes/{id}`
- 回應的 `shared_with` 用 `omitzero`，非作者不出現
- cursor 格式：`created_at` 的 RFC3339Nano 與 UUID 以 `|` 相接、base64url（無 padding）；解碼用 `strings.Cut`

- [ ] **Step 1：寫 `openapi.yaml`、`oapi-codegen.yaml`、`api/embed.go`，跑 `make generate`**，預期產生 `noteapi`
- [ ] **Step 2：寫失敗的測試**
  - `problem_test.go` `TestWriteProblem`：Content-Type 是 `application/problem+json`、四個欄位齊全、有 span 時帶 `trace_id`
  - `handler_test.go`（假 Service、在 context 放 `auth.User`，透過 `noteapi.NewStrictHandlerWithOptions` ＋ `HandlerFromMux` 打）：
    - `TestCreate`：201、`Location` 正確
    - `TestErrorMapping`（table）：假 Service 回 `ErrNotFound`／`ErrForbidden`／`ErrInvalid`／任意錯誤 → 404／403／400／500；500 的 body 不含原始錯誤字串
    - `TestCursor_Tampered`：`?cursor=` 給「合法 base64url 但內容是 `hello`」與「非 base64」→ 400（Review Focus 2）
    - `TestCursor_RoundTrip`：`EncodeCursor` 再 `DecodeCursor` 得到相同值（時間到奈秒）
    - `TestGet_SharedWithOnlyForAuthor`：假 Service 回空 `SharedWith` 時 JSON 沒有 `shared_with` 欄位
    - `TestDelete`、`TestShare`、`TestUnshare`：204
- [ ] **Step 3：跑 `go test ./internal/note/ ./internal/platform/httpx/`**，預期失敗
- [ ] **Step 4：實作 `problem.go`、`cursor.go`、`handler.go`**
- [ ] **Step 5：跑 `go test -race ./...`**，預期全過
- [ ] **Step 6：Commit** `feat(note): add OpenAPI contract and HTTP handler`

---

### Task 6：路由組裝、middleware 鏈與整個 router 的 auth 測試

**Files:**
- Create：`internal/server/routes.go`、`internal/server/health.go`、`internal/server/routes_test.go`、`internal/platform/httpx/middleware.go`、`internal/platform/httpx/middleware_test.go`

**Interfaces:**
- Consumes：Task 4 的 `Authenticate`、`RequireUser`、`authtest`；Task 5 的 `Handler`、`ErrorHandler`、`api.Spec`、`WriteProblem`；Task 3 的 `notetest.NewMemStore`
- Produces：
  - `server.Deps{Notes *note.Handler; Verifier *auth.Verifier; DB Pinger; Metrics http.Handler; OnAuthFail func(context.Context, auth.Reason); Logger *slog.Logger; RequestTimeout time.Duration}`、`type Pinger interface{ Ping(ctx) error }`
  - `server.NewServer(d Deps) (http.Handler, error)`（載入 OpenAPI spec 失敗回錯）
  - `httpx.Recover(log *slog.Logger)`、`httpx.RequestID`、`httpx.Log(log *slog.Logger)`、`httpx.Timeout(d time.Duration)`，形狀都是 `func(http.Handler) http.Handler`
  - `httpx.Annotate(ctx, key string, value any)`：讓內層（`Authenticate` 成功後）把 `user_id` 寫進外層 log middleware 準備的欄位容器

決定（spec §4.3）：
- 全域順序：Recover → RequestID → 追蹤（Task 7 填入，這裡留位置）→ 路由標記（Task 7）→ Log → Timeout → Authenticate
- 公開群組：`GET /healthz`（永遠 200）、`GET /readyz`（`Ping` 加 2 秒逾時，失敗 503 problem）、`GET /metrics`
- 受保護群組：`RequireUser` → OpenAPI 請求驗證（`nethttp-middleware`，`Options.AuthenticationFunc` 明確設 `openapi3filter.NoopAuthenticationFunc`、`ErrorHandlerWithOpts` 輸出 problem 400）→ 產生的路由。**驗證放在 `RequireUser` 之後**，所以「沒帶 token 又帶壞 body」回 401 不是 400
- chi 的 `NotFound`、`MethodNotAllowed` 改用 problem 輸出
- RequestID：沿用請求的 `X-Request-Id`（超過 64 字元或含非可列印字元就重新產生），回應也帶此標頭；產生值用 `uuid.NewV7()`
- Recover：記錄 panic 值與 stack 到 log，回 500 problem
- Log：請求結束時一行，欄位 `method`、`route`、`status`、`duration_ms`、`request_id`、`user_id`（Annotate 來的）
- Timeout：只設 context 截止時間，不另寫回應

- [ ] **Step 1：寫失敗的測試** `middleware_test.go`
  - `TestRecover`：下一層 panic → 500 problem、log 有一行含 panic 值
  - `TestRequestID`：沒帶 → 產生並回在標頭；帶合法值 → 原樣沿用；帶 200 字元 → 換掉
  - `TestLog_IncludesAnnotatedUser`：內層 `Annotate` 的 `user_id` 出現在外層那行 log
  - `TestTimeout`：下一層看到的 context 有截止時間
- [ ] **Step 2：寫失敗的測試** `routes_test.go`（spec §9 auth 列，全部透過 `NewServer` 組出的 handler；Service 用 `notetest.NewMemStore`；Verifier 指向 `authtest`）
  - `TestEveryProtectedOperationRequiresToken`：解析 `api.Spec`，逐一走每個 operation，跳過 `security: []` 的，路徑參數填合法值、需要 body 的填合法 body，不帶 token → 401 且帶 `WWW-Authenticate: Bearer`；同時斷言「走到的 operation 數 ≥ 7」，避免解析失敗變成空迴圈
  - `TestInvalidTokens`（table）：過期、壞簽章、aud 錯、格式錯 → 401，且 `OnAuthFail` 收到對應 Reason
  - `TestScopeAllForbiddenForUser`：一般使用者 `GET /notes?scope=all` → 403；admin → 200
  - `TestValidatorDoesNotAuthenticate`：不帶 token、body 違反契約（標題 300 字）→ 401 不是 400；帶有效 token、同樣 body → 400
  - `TestPublicRoutes`：`/healthz` 200、`/readyz` 在 Ping 失敗時 503、`/metrics` 不帶 token 200
  - `TestUnknownRoute`：404 且是 problem 格式
- [ ] **Step 3：跑 `go test ./internal/server/ ./internal/platform/httpx/`**，預期失敗
- [ ] **Step 4：實作 `middleware.go`、`health.go`、`routes.go`**
- [ ] **Step 5：跑 `go test -race ./...`**，預期全過
- [ ] **Step 6：Commit** `feat(server): wire routes, middleware chain and router-level auth tests`

---

### Task 7：可觀測性——slog、traces、metrics

**Files:**
- Create：`internal/platform/observability/log.go`、`internal/platform/observability/otel.go`、`internal/platform/observability/metrics.go`、`internal/platform/observability/observability_test.go`
- Modify：`internal/server/routes.go`（填入追蹤與路由標記兩個位置）、`internal/server/routes_test.go`、`docs/decisions.md`（D9：RED 指標沿用 otelhttp 的標準 histogram，見下）

**Interfaces:**
- Produces：
  - `observability.NewLogger(w io.Writer) *slog.Logger`：JSON handler 外包一層，從 context 補 `trace_id`、`span_id`
  - `observability.Setup(ctx, serviceName string) (metricsHandler http.Handler, shutdown func(context.Context) error, err error)`：建立 TracerProvider（OTLP gRPC exporter，讀 `OTEL_EXPORTER_OTLP_ENDPOINT`）與 MeterProvider（prometheus exporter），設為全域 provider；回傳的 handler 給 `/metrics`
  - `observability.NewMetrics(meter metric.Meter) (*Metrics, error)`：實作 Task 5 的 `note.Metrics`，加上 `AuthFailed(ctx, auth.Reason)`（給 `Deps.OnAuthFail`）
  - `observability.RouteTag(next http.Handler) http.Handler`：呼叫下一層**之後**讀 chi 的路由樣板，改 span 名稱為「方法 樣板」、設 `http.route` 屬性、經 `otelhttp.LabelerFromContext` 加進 metric label；沒比對到路由時樣板記為 `unmatched`

指標（spec §8.2）：
- RED：用 otelhttp 內建的 `http.server.request.duration`（histogram，數量即請求數，錯誤用狀態碼篩）。D9 記錄：spec 寫「狀態碼類別」，otelhttp 給的是確切狀態碼；狀態碼本身是有限集合、基數夠低，dashboard 以正規式分組成 2xx／4xx／5xx，不另做一套
- `notes_auth_failures_total{reason}`、`notes_created_total`、`notes_shares_total`
- 連線池：`otelpgx.RecordStats(pool)`（Task 8 呼叫）
- exemplar：prometheus exporter 在 OpenMetrics 格式輸出；Task 10 的 Prometheus 要開 `exemplar-storage`

- [ ] **Step 1：寫失敗的測試** `observability_test.go`
  - `TestLogger_AddsTraceIDs`：context 有 span 時那行 JSON 含 `trace_id`、`span_id`；沒有時不含
  - `TestMetrics_AuthFailedLabel`：用 SDK 的 `ManualReader` 收集，`notes_auth_failures_total` 有 `reason="expired"` 的資料點
  - `TestRouteTag`：用記憶體 span exporter，請求 `PATCH /notes/{uuid}` 後 span 名稱是 `PATCH /notes/{id}`；`/nope` 的 span 是 `unmatched`
- [ ] **Step 2：在 `routes_test.go` 加** `TestMetricsEndpointExposesRED`：打一次 `GET /notes` 後 `/metrics` 內容含 `http_server_request_duration` 且 `http_route="/notes"`，不含任何實際 UUID
- [ ] **Step 3：跑 `go test ./internal/platform/observability/ ./internal/server/`**，預期失敗
- [ ] **Step 4：實作三個檔案，把 `otelhttp.NewMiddleware` 與 `RouteTag` 接進 routes.go 的預留位置**
- [ ] **Step 5：跑 `go test -race ./...`**，預期全過
- [ ] **Step 6：Commit** `feat(observability): add slog trace correlation, OTel traces and metrics`

---

### Task 8：`run()` 組裝與 graceful shutdown

**Files:**
- Modify：`cmd/api/main.go`
- Create：`cmd/api/main_test.go`

**Interfaces:**
- Consumes：前面所有 task 的建構函式
- Produces：`run(ctx context.Context, getenv func(string) string, stdout io.Writer) error`

組裝順序：Load 設定 → Logger → `observability.Setup` → `db.Open` → `db.Migrate` → `otelpgx.RecordStats` → `auth.NewVerifier`（失敗就回錯，啟動失敗）→ `note.NewStore` → `NewService(store, time.Now)` → `NewHandler` → `server.NewServer` → `http.Server{ReadHeaderTimeout: 5s}`

Shutdown：`signal.NotifyContext`（SIGINT、SIGTERM）→ `srv.Shutdown`（上限 `ShutdownTimeout`）→ `pool.Close()` → OTel `shutdown`（flush）；各步錯誤用 `errors.Join` 收齊回傳

- [ ] **Step 1：寫失敗的測試** `main_test.go`
  - `TestRun_FailsWhenJWKSUnreachable`：`dbtest` 的資料庫＋指向不存在的 JWKS 網址 → `run` 回錯、錯誤訊息提到 JWKS，且不會開始監聽
  - `TestRun_ServesAndShutsDown`：`authtest` 簽發者＋`dbtest` 資料庫；測試先用 `net.Listen("tcp", "127.0.0.1:0")` 找一個空的 port、關掉後把位址當 `HTTP_ADDR` 傳入；輪詢到 `/healthz` 回 200 後取消 context，`run` 在 `ShutdownTimeout` 內回 nil
- [ ] **Step 2：跑 `go test ./cmd/api/`**，預期失敗
- [ ] **Step 3：實作 `run`**
- [ ] **Step 4：跑 `go test -race ./...`**，預期全過
- [ ] **Step 5：Commit** `feat(cmd): assemble dependencies and add graceful shutdown`

---

### Task 9：Docker image、compose、Keycloak 與端對端測試

**Files:**
- Create：`Dockerfile`、`docker-compose.yml`、`deploy/keycloak/realm.json`、`e2e/e2e_test.go`
- Modify：`Makefile`（`up`、`down`、`token`、`e2e`）

決定：
- Dockerfile 多階段：建置階段 `CGO_ENABLED=0`；執行階段 distroless `static` 的 `nonroot` 版本
- compose 服務（這個 task 只放）：`postgres`、`keycloak`（`start-dev --import-realm`，對外 `8081:8080`，開 `KC_HEALTH_ENABLED`）、`api`（對外 `8080`）。Task 10 再加觀測堆疊
- `api` 環境：`OIDC_ISSUER_URL=http://localhost:8081/realms/notes`、`OIDC_JWKS_URL=http://keycloak:8080/realms/notes/protocol/openid-connect/certs`；`depends_on` keycloak `service_healthy` ＋ `restart: on-failure`
- Keycloak 的 healthcheck：image 裡沒有 curl，用 bash 的 `/dev/tcp` 打管理埠 9000 的 `/health/ready`
- 為了讓容器內抓 JWKS 時 Keycloak 的 issuer 仍是 `localhost:8081`，Keycloak 設 `KC_HOSTNAME=http://localhost:8081`
- `realm.json` 照 spec §4.1：realm `notes`、client `notes-api`（bearer-only）、`notes-cli`（public、Direct Access Grants 開、加 audience mapper 讓 token 的 `aud` 含 `notes-api`）、realm 角色 `notes-admin`、使用者 `alice`／`bob`／`admin`（admin 有 `notes-admin`），密碼只用於本機
- `make token AS=alice`：對 `localhost:8081` 做 password grant，只印 access token；`AS` 沒給就報錯
- 所有 docker／compose 指令前置 `DOCKER_CONFIG=$(CURDIR)/.docker-isolated`，並依賴 `docker-config` target
- e2e 測試用 build tag `e2e`，`make e2e` = `up` → 等 `/readyz` → `go test -tags e2e ./e2e/` → 保留環境（方便看 Grafana）

- [ ] **Step 1：寫失敗的測試** `e2e_test.go`（從真 Keycloak 拿 token，打 `localhost:8080`）
  - `TestAcceptanceFlow`：alice 建立 → 分享給 bob（bob 的 `sub` 由 bob 的 token 解出）→ bob 讀到 200 → bob PATCH 403 → admin `?scope=all` 看得到該筆 → alice 刪除 → bob 讀 404
  - `TestNoTokenIs401`：`GET /notes` 不帶 token → 401
- [ ] **Step 2：跑 `make e2e`**，預期失敗（compose 還沒寫）
- [ ] **Step 3：寫 Dockerfile、compose、realm.json、Makefile target**
- [ ] **Step 4：跑 `make e2e`**，預期通過；再手動跑 `make token AS=alice` 確認只輸出一行 token
- [ ] **Step 5：Commit** `feat(deploy): add Dockerfile, compose with Keycloak realm and e2e test`

---

### Task 10：觀測堆疊、dashboard、告警與示範流量

**Files:**
- Create：`deploy/alloy/config.alloy`、`deploy/prometheus/prometheus.yml`、`deploy/tempo/tempo.yaml`、`deploy/grafana/provisioning/datasources/datasources.yaml`、`deploy/grafana/provisioning/dashboards/dashboards.yaml`、`deploy/grafana/dashboards/api-overview.json`、`deploy/grafana/dashboards/auth.json`、`deploy/grafana/provisioning/alerting/rules.yaml`、`load/k6.js`
- Modify：`docker-compose.yml`（加 `alloy`、`loki`、`tempo`、`prometheus`、`grafana`）、`Makefile`（`load`）、`api` 服務加 `OTEL_EXPORTER_OTLP_ENDPOINT` 指向 alloy、`deploy/keycloak/realm.json`（加 `notes-load`）

決定：
- spec §3.1 沒列 `deploy/tempo/`，但 Tempo 需要設定檔，加這個資料夾
- Alloy：讀 docker socket 的容器 log 只收 `api` 服務，解析 JSON 把 `level` 設成 label、`trace_id` 留在內容 → Loki；OTLP 接收 → Tempo
- Prometheus：抓 `api:8080/metrics`，啟動參數加 `--enable-feature=exemplar-storage`
- Grafana datasources（spec §8.3）：Loki 的 derived field 以 `trace_id` 跳 Tempo；Tempo 的 traces-to-logs 用 `trace_id` 查 Loki；Prometheus 的 exemplar 目的地指向 Tempo
- dashboard「API 總覽」：每條路由的請求率、5xx 比例、p95 延遲（顯示 exemplar）、連線池三個數字；「認證」：`notes_auth_failures_total` 依 `reason` 堆疊
- 告警（spec §8.4）：5xx 比例 5 分鐘內 > 5%、p95 > 500ms 持續 5 分鐘、認證失敗率 > 1/s 持續 2 分鐘、`/readyz` 對應的 up 指標為 0 持續 1 分鐘。門檻要讓 `make load` 觸發得到至少「認證失敗暴增」這一條
- 過期 token 的來源：`realm.json` 加一個只給壓測用的 client `notes-load`（public、Direct Access Grants 開、同樣的 audience mapper），access token 壽命 30 秒。k6 開跑時用它拿一顆 token 留著，30 秒後持續拿來打，就是真的過期 token（`expired`）。`notes-cli` 維持 Keycloak 預設壽命，`make token` 拿到的不受影響
- k6：用 `notes-cli` 拿 alice、bob、admin 三個 token，混合建立／列表／讀／改／分享；固定比例夾帶上面的過期 token、竄改最後一段簽章的 token（`bad_signature`），以及 bob 改 alice 筆記（403）；跑 3 分鐘
- `make load` 用 k6 的官方 image 跑，同樣走隔離的 `DOCKER_CONFIG`

- [ ] **Step 1：寫全部設定檔，`make up`**，預期全部容器 healthy、Grafana 打開有兩個 dashboard 與四條告警規則
- [ ] **Step 2：跑 `make load`**，預期 k6 結束時 checks 通過率 100%（預期內的 401／403 算通過）
- [ ] **Step 3：照 spec §12 手動驗收並記錄結果到 commit message**：兩個 dashboard 有資料；Loki 一行 log 跳到 Tempo；Tempo 跳回 Loki；延遲圖的 exemplar 跳到 trace；「認證失敗暴增」進入 Firing
- [ ] **Step 4：Commit** `feat(observability): add Grafana stack, dashboards, alerts and k6 load`

---

### Task 11：CI

**Files:**
- Create：`.github/workflows/ci.yml`、`.golangci.yml`

決定（spec §10）：一個 workflow、在 `push` 與 `pull_request` 跑；Go 版本讀 `go.mod`；步驟依序為 `gofmt -l` 有輸出就失敗、`go vet`、golangci-lint v2.15.0、`go test -race ./...`（testcontainers 在 ubuntu runner 上直接可用）、`govulncheck ./...`、`make generate` 後 `git diff --exit-code`、`docker build`（不推送）

- [ ] **Step 1：本機先跑一遍等同的指令**：`make lint test vuln generate` 且 `git diff --exit-code` 無差異
- [ ] **Step 2：寫 workflow 與 `.golangci.yml`**（啟用 errcheck、staticcheck、gosec、revive 的預設組）
- [ ] **Step 3：Commit** `ci: add lint, test, vuln, codegen drift and image build`
- [ ] **Step 4：等 repo 有 remote 後**確認第一次 CI 全綠（目前沒有 remote，這步由 Edward 決定何時推）

---

### Task 12：README 與文件收尾

**Files:**
- Create：`README.md`（英文）、`README.zh-TW.md`
- Modify：`docs/decisions.md`（檢查 D1–D9 都反映實際做法）、spec §12（`make token USER=alice` 改成 `AS=alice`，與 §4.1 一致）

README 內容（spec §11）：
- 架構圖（Mermaid）：handler → service → store、auth middleware、Keycloak、觀測堆疊
- 怎麼跑：`make up`、`make token AS=alice`、curl 範例、`make load`、Grafana 網址與本機帳密
- 三件展示重點各自指到哪個檔案：分層（`internal/note/`）、認證（`internal/auth/`、`internal/server/routes_test.go`）、可觀測性（`deploy/grafana/`）
- 「不做」清單照 spec §1
- 安全註記：`notes-cli` 的 Direct Access Grants 只限本機、正式環境用 Authorization Code ＋ PKCE；`/metrics` 正式環境應限內網；預設密碼只用於本機
- 不放 AI 分工表

- [ ] **Step 1：寫兩份 README**，中英段落一一對應
- [ ] **Step 2：照 README 從零跑一遍**（`make down -v` 後重來），每個指令都能照抄成功
- [ ] **Step 3：Commit** `docs: add README in English and Traditional Chinese`
