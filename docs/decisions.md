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

<!-- D6、D7 已由 Task 4 預留，之後補上；D8 先寫在這裡。 -->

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
