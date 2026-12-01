# 設計決策紀錄（ADR）

記錄做過的技術取捨：考慮過哪些方案、為什麼選這個、錯了要付什麼代價。
spec 只寫結論，這份補上「沒選的那些」和理由。

每條的格式：

- **決定**：選了什麼
- **考慮過的方案**
- **為什麼**
- **錯了的代價**：什麼情況下要回頭改
- **面試怎麼講**

---

## D1 — 只有三層：handler → service → store

- **決定**：每個功能一個 package，裡面只有 handler、service、store 三層，加上純 Go 的領域型別。
- **考慮過的方案**：
  - 教科書式 Clean Architecture：domain / usecase / repository / handler 四層，各有介面
  - 按技術層切資料夾（`handler/`、`service/`、`repository/`）
- **為什麼**：四層在 Go 常變成「一行邏輯配四五行接線」——use case 只把請求原封不動轉給 repository。
  Go 的介面不用宣告就成立，應該由使用的一方在需要時定義，不必每層預先準備。只留有判斷的層。
  按功能切，改一個功能只動一個資料夾。
- **錯了的代價**：如果出現跨多個功能的流程（例如一次動筆記與帳單），可能需要一個協調層；到時再加。
- **面試怎麼講**：Clean Architecture 的重點是依賴方向往內、業務規則不依賴框架，不是層數。
  我留下三層，每一層都有自己的判斷：handler 管 HTTP、service 管業務規則、store 管 SQL。

## D2 — sqlc 之上只加一個 Store 介面，不另包 repository

- **決定**：service 宣告它需要的 `Store` 介面，`store.go` 實作它並呼叫 sqlc 產生的查詢。
- **考慮過的方案**：
  - service 直接呼叫 sqlc 的 `Queries`
  - 另包一層通用 repository
- **為什麼**：「先簡單，痛了再抽象」。這裡的痛點是具體的：service 的業務規則（作者才能改、404 vs 403）
  要能不連資料庫做單元測試，所以需要一個介面。介面定義在使用它的 service 那一側，只列 service 真的用到的方法。
  假 Store（`notetest.MemStore`）放在獨立的 `notetest` package、不放在 `_test.go` 裡，是因為 Task 6 的
  router 測試也要用它——`_test.go` 裡的東西，別的 package 看不到。
- **錯了的代價**：Store 介面如果長得跟 sqlc 的 `Queries` 一模一樣，就只是轉手；那時改成直接用 sqlc，
  業務規則改用 testcontainers 測。
- **面試怎麼講**：抽象要有理由。這個介面存在是為了讓業務規則能快速、不依賴資料庫地測試，
  而且它由使用者定義，不是 store 自己宣告一個大介面。

## D3 — 登入交給 Keycloak，API 只驗 token

- **決定**：Keycloak 當 OIDC 身分提供者；API 用 `coreos/go-oidc` 驗證 token、檢查權限。
- **考慮過的方案**：
  - API 自己簽發 JWT（argon2id、refresh token 輪替與重複使用偵測）
  - 兩者都做
- **為什麼**：貼近企業的真實架構——身分集中管理，各服務只負責信任 token 與授權。
  簽章驗證與 JWKS 交給經過審查的套件，不自己寫（`principles/go/auth.md`）。
- **錯了的代價**：repo 裡看不到密碼雜湊與 token 簽發的實作；要展示這部分得另做。
- **面試怎麼講**：跟我在前公司用 Cognito 的架構相同：身分提供者發 token，API 驗簽章、issuer、audience、過期，
  再把 claims 對應到權限。這次換成可以自己架的 Keycloak，而且所有驗證設定都明確寫出來，不依賴預設值。

## D4 — 沒有自己的 users 資料表

- **決定**：分享直接用對方的 Keycloak `sub`，不在 API 端存使用者。
- **考慮過的方案**：
  - 第一次請求時把使用者寫進本地 users 表，分享時檢查對象存在
  - 分享時呼叫 Keycloak 管理 API 確認對象存在
- **為什麼**：兩種做法都多一個依賴或一份要同步的資料；第二種還要給 API 一組 Keycloak 管理權限，擴大被攻擊的面。
  對一個以分層與權限為重點的範例不划算。
- **錯了的代價**：可以分享給不存在的 ID，API 擋不住；做「分享時用 username 搜尋對象」這類功能時要回頭加。
- **面試怎麼講**：我知道這個缺口，也知道補法；選擇不補是因為補的成本（多一組高權限憑證）比缺口本身大。

## D5 — 沒權限讀的筆記回 404，不回 403

- **決定**：讀不到的筆記一律 404；讀得到但不是作者、卻要修改時才回 403。
- **考慮過的方案**：一律照語意回 403。
- **為什麼**：回 403 等於告訴對方「這個 ID 存在」，可以拿來列舉資源。GitHub 對私有 repo 也是回 404。
- **錯了的代價**：除錯時比較難分辨「不存在」和「沒權限」；靠 log 與 trace 補。
- **面試怎麼講**：狀態碼本身會洩漏資訊。對看不到的資源，最安全的答案是「不存在」。

## D6 — issuer 與 JWKS 網址分開設定，不走 discovery

- **決定**：`auth.NewVerifier` 吃 `issuerURL` 與 `jwksURL` 兩個值，用 `oidc.NewRemoteKeySet` 直接指向 JWKS，
  不呼叫 `oidc.NewProvider`。
- **考慮過的方案**：
  - discovery（`/.well-known/openid-configuration`）自動取得 jwks_uri
  - discovery 加 `oidc.InsecureIssuerURLContext`，讓抓設定的網址與 token 的 iss 不同
- **為什麼**：token 的 iss 是瀏覽器看到的 `http://localhost:8081/realms/notes`，API 在容器裡要用
  `http://keycloak:8080/...` 才連得到 Keycloak。discovery 要求兩者一致，不然就是拿到一個容器內連不到的 jwks_uri；
  第二個方案名字裡就寫著 Insecure，等於把 issuer 檢查的一部分關掉。分開設定兩個網址，iss 照樣精確比對。
- **錯了的代價**：換身分提供者時要手動設兩個網址，不會自己跟著設定文件變。另外，啟動時自己抓的那一次 JWKS
  填不進 go-oidc 的金鑰快取（不匯出），所以 Verifier 建好之後、第一次驗 token 之前 Keycloak 若掛了，
  連合法 token 也會被拒；這交給 compose 的健康檢查，不自己維護一份金鑰快取。
- **面試怎麼講**：容器網路裡「服務自己看到的位址」和「使用者看到的位址」常常不同。我讓 iss 照使用者看到的比對，
  金鑰從容器內的位址抓，兩個值都明確設定，不靠 discovery 猜。

## D7 — 認證失敗的原因多一種 `bad_issuer`

- **決定**：`auth.Reason` 有五種：`expired`、`bad_signature`、`bad_audience`、`bad_issuer`、`malformed`，
  比 spec §8.2 多 `bad_issuer`。
- **考慮過的方案**：照 spec 四種，issuer 錯誤歸進 `bad_signature` 或 `malformed`。
- **為什麼**：issuer 錯通常是設定問題（環境指錯 realm、網址打錯），混進簽章錯誤會讓人以為被攻擊，
  混進 malformed 會讓人去查客戶端。多一種 label 基數仍然很低。
- **錯了的代價**：接受與否只看 go-oidc，分類是被拒之後才讀**未驗證**的 claims。所以「簽章錯且 iss 也錯」的
  偽造 token 會被記成 `bad_issuer`——label 可以被送 token 的人影響，接受與否不受影響。
  若 metrics 要拿 `bad_signature` 當攻擊警報，得記得這一點。
- **面試怎麼講**：metrics 的 label 是給人除錯用的，要能把人指到對的地方；但我也清楚它讀的是沒驗證過的資料，
  只拿來分類，從不拿來做決定。

## D8 — service 宣告的介面叫 `Storage`，不叫 `Store`

- **決定**：D2 說的那個介面在 `service.go` 裡命名為 `Storage`；PostgreSQL 實作保留 `store.go` 的 `type Store struct`，
  由 `var _ Storage = (*Store)(nil)` 確認兩者對得上。編號跳過 D6、D7，因為計畫已把它們留給 Task 4。
- **考慮過的方案**：
  - 把 `store.go` 的 struct 改名，讓介面叫 `Store`——要改 Task 2 已完成的 `store.go` 與它的驗收測試
  - `Repository`——跟 D2「不另包 repository」打架
  - `NoteStore`——在 package `note` 裡讀成 `note.NoteStore`，重複
  - 不匯出的 `storage`——`notetest` 就寫不了 `var _ note.storage = …` 的編譯期檢查
- **為什麼**：同一個 package 不能同時有 `type Store struct` 與 `type Store interface`。
  已經完成、有測試鎖住的實作不為一個名字改；`Storage` 保留「存放」的意思，介面仍由 service 那一側宣告，D2 的論點不變。
- **錯了的代價**：改名一次，只動 `service.go` 與 `notetest/memstore.go`；後續 task 都沒有寫出介面的名字。
- **面試怎麼講**：Go 的介面看行為不看名字。實作叫 `Store`、需求叫 `Storage`，
  `var _ Storage = (*Store)(nil)` 讓編譯器保證兩者一直對得上。

## D9 — RED 指標沿用 otelhttp 的標準 histogram

- **決定**：RED 用 otelhttp 內建的 `http.server.request.duration`（Prometheus 上是 `http_server_request_duration_seconds`），
  不另做一套；label 是 otelhttp 的確切狀態碼 `http_response_status_code`，加上 `observability.RouteTag` 補的 `http_route`
  （chi 的路由樣板，沒比對到記 `unmatched`）。span 名稱同樣由 `RouteTag` 定成「方法 樣板」，沒比對到是 `GET unmatched`
  這種形狀，`http.route` 屬性也是 `unmatched`。`observability.Setup` 把 tracer／meter provider 設成全域，
  而且**必須在 `server.NewServer` 之前呼叫**。
- **考慮過的方案**：
  - 自己定義 `notes_http_requests_total{route,method,status_class}` 與對應的 duration histogram
  - exporter 的 `WithNamespace("notes")`，讓所有指標都帶 `notes_` 前綴
- **為什麼**：spec §8.2 寫「狀態碼類別」，otelhttp 給確切狀態碼；狀態碼是有限集合、基數夠低，dashboard 用正規式分組成
  2xx／4xx／5xx 即可。沿用標準名稱，現成的 dashboard 與 exemplar 直接可用。`notes_` 前綴規則（計畫 Global Constraints）
  管的是本服務自己定義的指標，otelhttp 的標準名稱是例外；`WithNamespace` 會連 `notes_` 開頭的再加一次前綴，也會改掉
  其他指標的標準名稱。全域 provider 是計畫指定的（Task 7），而 otelhttp 的 meter 在 `NewMiddleware` 建構時就從全域綁定、
  `Deps` 又沒有 provider 欄位，所以「先 Setup 再 NewServer」是硬性順序，不是偏好——這是「不用全域變數」的一個明定例外。
- **錯了的代價**：
  - otelhttp 的 `server.address`／`server.port` 取自請求的 `Host` 標頭，任何人換 `Host` 就能在 histogram 上造新序列。
    要修得在 `otelhttp.NewMiddleware` 給含 port 的 `WithServerName`，或讓 `Deps` 帶設定；本票只填兩個預留位置，留給後續。
  - 若先 `NewServer` 再 `Setup`，histogram 綁到預設的委派 provider；目前的 otel 版本會轉發給之後設定的那個，
    但那是 otel 的內部行為，不要依賴。
  - 確切狀態碼讓序列數是「路由 × 方法 × 實際出現的狀態碼」，比狀態碼類別多幾倍。
- **面試怎麼講**：我沿用 OpenTelemetry 的標準 HTTP 指標，換來現成的 dashboard 與 exemplar；代價是 label 形狀跟 spec
  的字面不同，我把差異、基數和「Setup 必須先跑」這個順序寫下來，而不是另造一套指標。

## D10 — handler 用 strict server；健康檢查不進產生的程式碼

- **決定**：編號跳過 D9，因為計畫已把它留給 Task 7。oapi-codegen 產生 `models` + `chi-server` + `strict-server`
  （`oapi-codegen.yaml`，由 `api/embed.go` 的 `//go:generate` 觸發）；`note.Handler` 實作 `StrictServerInterface`，
  七個方法一律「請求物件進、回應物件出」，錯誤一律回 `error` 交給 `ErrorHandler` 對應成 Problem Details；
  請求 body 解不開時 strict server 呼叫的是 `RequestErrorHandler`，它把錯誤包上 `ErrInvalid` 再交給 `ErrorHandler`，
  所以是 400 而不是 500。`/healthz`、`/readyz` 在契約裡標 `security: []` 與 tag `ops`，再用 `exclude-tags: [ops]`
  排除在產生碼之外，由 Task 6 手寫在公開路由群組。handler 宣告的介面叫 `NoteService`（同 package 已有 `type Service struct`，跟 D8 同一種衝突）。
- **考慮過的方案**：
  - 只產 `chi-server`——handler 自己解 body、自己寫回應與狀態碼，型別錯了要到執行期才知道
  - 健康檢查也進產生碼——產生的路由就不能整包掛在 `RequireUser` 底下，得在 middleware 裡比對路徑開例外
  - `/metrics` 進契約——它是 Prometheus 文字格式，不是這份 API 的一部分
  - 讓 `ErrorHandler` 同時當兩個 hook（計畫原寫法）——壞 JSON 會變 500
- **為什麼**：strict 讓方法簽名本身就是契約，回應型別對不上就編譯失敗；產生的路由全部受保護，可以整包掛在
  `RequireUser` 底下，公開與受保護用路由分組表達（spec §4.3），不在 middleware 裡維護第二份路由表。
- **錯了的代價**：
  - strict 方法拿不到 `ResponseWriter`，要設標頭就得在契約宣告（201 的 `Location` 就是這樣做的）
  - chi wrapper 的路徑／查詢參數綁定錯誤（`{id}` 不是 UUID、`limit=abc`）預設回純文字 400，
    要 Task 6 改用 `HandlerWithOptions` 的 `ErrorHandlerFunc` 才會變成 problem+json
  - `notes_shares_total` 算的是**成功的分享請求**：重複分享在 service 是冪等的、handler 分不出來，所以也算一次，
    不是「新增的分享列數」
  - D8 寫的「後續 task 都沒有寫出介面的名字」在有了 `NoteService` 之後已不完全成立；本條不改舊條目
- **面試怎麼講**：我讓 OpenAPI 契約產生介面、handler 去實作它，所以契約和程式碼不會各說各話；
  而所有錯誤都匯流到同一個地方變成 RFC 9457，500 只記 log、不把原始錯誤交給客戶端。

## D11 — 路由組裝與 middleware 鏈裡計畫沒定的細節

- **決定**：Task 6 組裝 `internal/server` 與 `internal/platform/httpx` 時，下列幾件事計畫沒寫，照這裡做：
  1. **kin-openapi 明確指定 v0.153.0**：nethttp-middleware v1.3.1 經 MVS 只會帶到 v0.152.0，照 Tech Stack 指定；
     連帶 jsonpointer 升到 v1.0.0。已確認 `go generate ./api/` 後 `noteapi.gen.go` 沒有差異，oapi-codegen 與 sqlc 工具都建得起來。
  2. **`AuthenticationFunc` 明確設 `openapi3filter.NoopAuthenticationFunc`**。spec §4.3 與 Go 語言原則說「沒設就全部放行」，
     但本機 v0.142.0／v0.153.0 沒設時回 `ErrAuthenticationServiceMissing`，是**全部拒絕**。兩個方向都說明同一件事：不能靠預設。
  3. **validator 失敗一律回 400 problem**，不照 nethttp-middleware 建議的狀態碼；detail 取錯誤訊息第一行，不送整段 schema。
  4. **路徑／查詢參數綁定錯誤接 `note.Handler.RequestErrorHandler`**（`ChiServerOptions.ErrorHandlerFunc`），
     不註冊 kin-openapi 的 `uuid` format 驗證器——那是 package 層級的全域狀態。壞 UUID 一樣得到 400 problem。
  5. **`httpx.Annotate` 的呼叫者是 `internal/server` 的 `annotateUser`**，掛在全域鏈、緊接 `Authenticate` 之後：auth 不 import httpx，
     帶有效 token 的請求（含 404、405）都帶 `user_id`，匿名請求沒有。
  6. **存取 log 的 `route` 讀 chi 的 `RoutePattern()`**（httpx 因此 import chi），沒比對到記 `unmatched`，不記實際路徑。
  7. **自訂 405 用 `Mux.Match` 逐一試方法補回 `Allow` 標頭**：換成 problem 輸出後 chi 不會再幫你帶。
  8. **`X-Request-Id` 的「可列印」= ASCII 0x20–0x7E**（含空白），1–64 位元組；其餘改用 `uuid.NewV7()`。
  9. **`Deps` 不完整時 `NewServer` 回錯**（`errors.Join` 列出每一項）；`OnAuthFail` 可為 nil。
  10. **`/readyz` 的 503 detail 固定為 `database unavailable`**，Ping 的錯誤只進 log。
- **考慮過的方案**：
  - 2：不設、靠預設——在這個版本會擋掉所有請求，換版本又可能變成全放
  - 3：照 `opts.StatusCode` 回——漏設 2 時，帶有效 token 的壞 body 會變 401，把「驗證層在做認證」藏起來
  - 4：`openapi3.DefineStringFormatValidator("uuid", …)`——改的是整個程式共用的狀態
  - 5：放進受保護群組——被 `RequireUser` 擋下的請求就沒有 user_id；或改 auth 讓它自己 Annotate——auth 會依賴 httpx
  - 6：記 `r.URL.Path`——路徑裡有 UUID，跟 metrics label 不放實際路徑同一個理由
  - 8：`unicode.IsPrint`——非 ASCII 進回應標頭沒有可靠的編碼
- **為什麼**：每一條都是「出錯往拒絕的方向」或「錯誤回應一律 problem+json」的直接推論；nil 依賴在啟動時擋下，
  比第一個請求才被 Recover 變成 500 好查。
- **錯了的代價**：
  - 3 讓 validator 找不到路由（chi 與 gorillamux 比對規則不一致時）也回 400 而不是 404
  - 4 讓 `{id}` 格式錯的 detail 來自產生碼的綁定錯誤，而不是 kin-openapi，字面不同
  - 全域 `Authenticate` 也跑在公開路由上：帶壞 token 打 `/healthz` 會 401（spec §4.3 的設計，不開例外）
  - Recover 不處理「標頭送出後才 panic」：回應維持原狀態碼，net/http 記一行 superfluous WriteHeader
- **面試怎麼講**：第三方套件的預設值我一律當成不存在，用測試鎖住結果——這次讀原始碼發現 kin-openapi 的預設跟
  安全公告描述的方向剛好相反，正好證明「明確設定」才是唯一可靠的寫法。

## D13 — 本機部署（Dockerfile、compose、Keycloak realm、Makefile）計畫沒定的細節

- **決定**：編號跳過 D12，那一條留給 GCN-8 的人工決定。Task 9 的取捨如下：
  1. **四個 image 都寫死確切版本，且發佈滿 14 天（2026-11-30 查各 registry 的公開 API）**：`golang:1.27.4-alpine3.24`（11-16）、
     `postgres:18.6-alpine`（11-11，跟 `dbtest.go` 同一個）、`quay.io/keycloak/keycloak:26.8.2-2`（11-12；`26.8.2` 這個 tag 在 11-19 被重推過，
     `-2` 是不會再動的建置編號）。distroless 沒有版本號 tag，只有會被重建覆蓋的 `nonroot`，所以用 digest 釘住（11-12 那一版，
     最新的 11-22 還不滿 14 天）。官方 golang image 的 `GOTOOLCHAIN=local`，建置用的 Go 必須 ≥ `go.mod` 的 1.27。
  2. **`go.yaml.in/yaml/v3` 從間接依賴升成直接依賴**（只有 `deploy/deploy_test.go` import）：版本不變、`go.sum` 不變；
     2026-10-13 發佈、repo 未封存。`gopkg.in/yaml.v3` 的 repo 已封存所以不選。
  3. **`make token` 的 `AS` 只認命令列**（`$(origin AS)`）：`AS` 是 GNU make 的內建變數，預設值 `as`，環境裡的 `AS` 也會被 make 拿去用，
     「是不是空的」永遠不成立。檢查寫成 make 層級的 `$(error)`，`make -n` 才驗得到。
  4. **api 也等 postgres 的 healthcheck**（票只寫 keycloak）；**不持久化**：Keycloak 用 `start-dev` 內建的 H2，`make down` 連 volume 一起清，
     因為 `--import-realm` 只在 realm 不存在時匯入。
  5. **`make token` 用 `sed` 取 `access_token`，不用 `jq`**：`jq` 不是 macOS 內建，會變成跑 `make token` 的人的前置需求。
     失敗時 stdout 為空、非零結束、不重試。
  6. **多一個 `wait-ready` target**（有上限：`READY_TRIES` 次、間隔 `READY_INTERVAL` 秒），`make e2e` 依賴它；
     拆出來是為了不起容器就能驗「等 `/readyz`」有上限。
  7. **新增 `.dockerignore`**（計畫的檔案清單沒有）：擋掉 `.git` 與 `.docker-isolated/`（裡面有指向 `~/.docker/cli-plugins` 的 symlink）。
  8. **compose 頂層 `name: go-clean-notes-api`**：不寫的話專案名取目錄名，worktree 與主 checkout 會是兩套互搶 8082／8081 的環境。
- **考慮過的方案**：
  - 2：用 `strings.Contains` 掃 YAML——斷言太弱；自己寫解析——自己造輪子
  - 3：`ifndef AS`、`$(if $(AS),,…)`——內建預設值讓它永遠不成立
  - 5：`jq`；一小段 Go——都多一個前置需求
  - 4：具名 volume 保留 Keycloak 資料——改 `realm.json` 之後要記得清，不如每次都是乾淨的
- **為什麼**：每一條都是「讓錯誤在最早、最便宜的地方現形」：版本與 digest 寫死，換版本是一次有意識的改動；
  `AS` 沒給就在 make 解析階段失敗；等待有上限，環境起不來是失敗而不是掛住。
- **錯了的代價**：
  - 1 的版本會隨時間過期，distroless 的 digest 需要人手動換
  - 4 的不持久化代表 `make down` 之後所有筆記都沒了（本機環境，可接受）
  - 5 的 `sed` 假設 token 回應是緊湊的 JSON（Keycloak 現在是）；格式改了會「取不到 token」而失敗，不會印出錯的東西
  - Keycloak 26.8 對 `KC_BOOTSTRAP_ADMIN_*`、管理埠 9000、完整網址的 `KC_HOSTNAME` 的行為是否如預期，要靠 `make e2e` 實際驗
- **面試怎麼講**：環境腳本我當成程式來測：`make token` 與 `wait-ready` 對一台假的 HTTP 服務真的執行，
  其餘檔案解析後比對值，所以不起容器也能在紅綠證據鏈裡驗到它們寫對了；真正整套跑得起來，留給 `make e2e` 與人。

## D14 — 觀測堆疊（Alloy、Loki、Tempo、Prometheus、Grafana、k6）計畫沒定的細節

- **決定**：
  1. **連線池「等待中」用 `rate(pgxpool_empty_acquire_total[…])`**：otelpgx 沒有「正在等待」的 gauge，只有累計次數。
     它的意思是「每秒有幾次取連線必須等」，不是「此刻有幾個在排隊」。不改 `internal/`、`cmd/`。
  2. **`/readyz` 告警用 `max(up{job="notes-api"}) or vector(0)` < 1 持續 1 分鐘**：沒有任何指標直接對應 `/readyz`。
     **已知缺口**：資料庫掛掉時 `/metrics` 仍回 200、`up` 仍是 1，而 `/readyz` 已經 503，這條不會觸發。
  3. **Alloy 掛 `/var/run/docker.sock`**：`:ro` 只擋檔案寫入，不限制 Docker API 呼叫，Alloy 等於拿到 daemon 的完整權限。
  4. **Tempo 選 2.10、k6 選 1.8，不選更新的大版本（3.x、2.x）**：大版本的設定與行為我沒辦法在不起容器的情況下驗證；
     六個 image 都寫死確切版本且發佈滿 14 天（2026-12-01 查 Docker Hub）。
  5. **Loki 用 image 內建的 `/etc/loki/local-config.yaml`**：單機、檔案系統儲存、不驗證身分，不另寫設定檔。
  6. **測試讀 `config.alloy` 用手寫的區塊切分器（自己造輪子）**：沒有可用的 Alloy／HCL 解析器，票又禁止加依賴；
     它只懂大括號、字串與 `//` 註解，不是 Alloy 解析器。代價是設定檔要照固定寫法（一行一個屬性、被鎖的行後面不接註解）。
  7. **Grafana 匿名登入為 Viewer、只發佈 3000**：打開頁面就看得到 dashboard 與告警；改設定要用 admin 登入。其餘服務不發佈 port。
  8. **k6 用 `docker run --network go-clean-notes-api_default`，不加進 compose**：票要的是五個新服務；
     `make load` 的 `docker run` 寫在同一個實體行，因為測試逐行找 image 與旗標。
- **考慮過的方案**：
  - 1：改 `internal/` 加一個 gauge——排除條款禁止；用 `empty_acquire_wait_time`（累計等待時間）——不是「幾個」，也不直觀
  - 2：加 blackbox exporter 打 `/readyz`——Tech Stack 沒有、票沒要；把 `/readyz` 設成第二個 scrape 路徑——回的是 `ok`，不是 metrics
  - 3：改走 TCP socket 或 socket proxy——多一個服務與暴露面，本機示範不值得
  - 4：用最新的大版本——設定格式沒驗證過，出錯時沒有人在場
- **為什麼**：每一條都是「在不改程式碼、不加依賴的前提下，讓畫面上的數字誠實」：
  標題寫的是它真正量到的東西，量不到的缺口寫在這裡，而不是讓一條永遠不會亮的告警看起來像有在保護。
- **錯了的代價**：
  - 1 的數字在池子很空時恆為 0，看不出「差一點就要等」；2 的缺口代表 DB 掛掉時沒有告警（只有 `/readyz` 本身 503）
  - 3 在共用的機器上是真的權限提升；本機示範可接受，不可照搬到共用主機
  - 4 的版本會隨時間過期；6 的切分器遇到沒預期的寫法會誤判，要跟著設定檔一起維護
  - 認證告警能不能在 3 分鐘壓測內進 Firing 是推算（抓取 5s、評估 10s、`for: 2m`），不是量測，要靠人工驗收
- **面試怎麼講**：觀測不是把工具裝起來，而是每個圖與每條告警都講得出它量的是什麼、量不到什麼；
  量不到的地方我把缺口寫下來，並且用測試鎖住「只能用 api 真的吐出來的指標名稱」。
