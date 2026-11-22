# 開發與測試

怎麼跑測試、專屬的不變條件 analyzer、CI 跑什麼。

push 之前想一次跑過本機跑得動的所有閘門，在專案根執行：

```bash
./check.sh                 # build / vet / test / 覆蓋率地板 / typecheck / i18n / invariants
FORUM_RACE=1 ./check.sh    # 加上 -race（需 gcc/CGO）
./check.sh backend         # 只跑一組：backend | files | frontend | invariants
```

它刻意不跑需要真實 MySQL 的 `migrations`、需要完整 git 歷史的 `secrets`，以及本機 Windows 通常沒 gcc 的 `-race`；這三樣由 CI 負責。`check.sh` 的每一條指令都與 `.github/workflows/ci.yml` 對應。

- [測試](#測試)
- [不變條件 analyzer](#不變條件-analyzer)
- [CI](#ci)
- [靜態檢查與格式](#靜態檢查與格式)

---

## 測試

後端與檔案服務都有 Go 測試，**前端沒有單元測試** —— 前端的測試是**型別檢查**加上編譯期保證的翻譯完整性（`Record<MessageKey, string>` 讓漏翻譯與用錯鍵在編譯期就失敗）。

```bash
# 後端
cd backend
go test ./...                # 全域
go test ./forum/config/...   # 設定解析（限流兜底、管理員白名單正規化、TTL 守門）
go test ./forum/auth/...     # OAuth（開放轉向防護、state 往返、四種上游失敗）
go test ./forum/logger/...   # 欄位清洗（含日誌注入）、兩種格式、分級、併行安全
go test ./forum/session/...  # Session 列舉與撤銷（miniredis）
go test ./forum/ipban/...    # IP 封鎖名單（miniredis）
go test ./forum/audit/...    # 稽核（CSV 防護、佔位符、截斷）
go test ./forum/es/...       # ES 傳輸層（httptest 假伺服器）
go test ./forum/httpapi/...  # HTTP 層（用假的資料庫替身，不需要 MySQL）
go test .                    # 監聽逾時、優雅停止、-check 報告（package main）

# 檔案服務（上傳／刪除／token 驗證／路徑穿越／圖片正規化與格式拒收）
cd files_server && go test ./...

# 需要真實 MySQL 的遷移測試（未設定 DSN 時會自動跳過）
FORUM_TEST_MYSQL_DSN='root:root@tcp(127.0.0.1:3306)/?parseTime=true&loc=UTC&multiStatements=true' \
  go test ./backend/forum/data/...

# 翻譯目錄與 README 語系宣稱（可從任何目錄執行）
node tools/i18n/verify-catalogs.mjs
```

`verify-catalogs.mjs` 同時比對**README 宣稱的語系數量與清單** —— 新增或刪除語系而沒更新 README 那兩處數字時，它會指名 README 的哪一處過期（CI 會跑這一步）。

### 沒有 MySQL 怎麼測 handler

`forum/httpapi` 有一個**假的資料庫**（`cov_harness_test.go`）：它是一個註冊在
`database/sql/driver` 上的極簡驅動，查詢預設回空結果集、寫入預設成功、交易
可以開也可以結束。要讓某一條查詢回資料時，用 `h.rows("FROM forum_posts", 欄位,
列)` 登記結果集即可（欄位順序必須與 handler 的 `Scan` 對應）。

它與 `go-sqlmock` 的差別是**寬鬆**：不要求每一筆查詢都被預期，也不檢查順序。
因此 handler 只要走到某條路徑，就不會因為「少登記一筆查詢」而失敗；代價是它
不適合用來斷言 SQL 形狀 —— 那種斷言請用 `go-sqlmock` 或既有的 `*_mysql_test.go`。

`package main` 那一側有同樣的思路：啟動流程（OAuth → Session → Server → 背景
工作）抽成 `startServices` 之後，可以在同一個行程裡用替身（假的 `*sql.DB`、
miniredis）直接執行，不需要真的監聽任何連接埠。

---

## 不變條件 analyzer

這個專案有四條**專屬**的不變條件。它們約束的不是「型別對不對」或「有沒有測試」，因此通用工具抓不到 —— 一個 handler 從 0% 變成 30% 覆蓋，與「`Commit` 之前有沒有檢查稽核錯誤」毫無關係。

| 不變條件 | 由什麼守住 |
| --- | --- |
| 稽核與操作同生共死：`beginAdminTx` → **檢查** `recordAdminAction` 的錯誤 → `tx.Commit()` | `auditcheck` analyzer |
| `/api/admin/*` 的 handler 在 method 分派**之前**呼叫 `requireAdminForum` | `adminauth` analyzer |
| `withBlocklistHandler` 只在 `applyRateLimit` 內被呼叫（單一掛載點） | `blocklistmount` analyzer |
| 十九個 HTML 殼在三處同步 | `frontend_shells_test.go` |

前三條是 `tools/invariants` 這個獨立 Go 模組裡的 `go/analysis` analyzer。**失敗模式是編譯失敗**（`go vet` 回報），而不是「有人沒注意到」。

```bash
cd tools/invariants && go build -o invariants .
cd ../../backend && go vet -vettool=<abs>/tools/invariants/invariants ./...
cd ../tools/invariants && go test ./...   # 含負向測試：刻意寫違規程式碼，確認會被報

# 覆蓋率地板（backend/tools/coveragefloor）
cd ../backend && go run ./tools/coveragefloor <合併後的 coverage.out> 75.0
cd ../backend && go run ./tools/coveragefloor <單一模組的 coverage.out> 75.0 --per-package
```

它刻意是**獨立的 Go 模組**：它需要 `golang.org/x/tools`，而 backend 的相依項刻意維持在四個（miniredis、mysql、go-redis、oauth2）。把分析工具的相依塞進 runtime 相依裡，等於讓每個部署環境都多下載一份只有 CI 需要的程式碼。

（這一段講的是 `tools/invariants`，**不是** `backend/tools/coveragefloor`：後者只用到標準函式庫（`bufio`／`fmt`／`io`／`os`／`sort`／`strconv`／`strings`），而且住在 backend 模組裡（`forum/tools/coveragefloor`）—— 因為它要讀的是 backend 產出的 cover profile，而工具本身沒有任何 runtime 相依的需求。另外，backend 的直接相依現在是**六個**（多了測試用的 `go-sqlmock` 與 `gorilla/websocket`）。）

第四條跨越 Go / TypeScript / HTML 三種語言，`go/analysis` 表達不了，因此它是**一個測試**而不是 analyzer。兩種失敗模式（編譯失敗 vs 測試失敗）刻意不混在同一個工具裡，以免搞混哪一條失效了。

---

## CI

`.github/workflows/ci.yml` 有八個 job：

| job | 做什麼 |
| --- | --- |
| `backend` | build、`go vet`、`go test -race`（CGO 開啟就是為了它）、逐套件覆蓋率地板 |
| `files_server` | 同上 |
| `frontend` | `npm ci`、`typecheck`、`build`、`verify-catalogs` |
| `ios` | 在 macOS runner 上 `npm run build:ios` + `cap sync ios` + `xcodebuild` 模擬器編譯（不簽章，理由見 `ci.yml`） |
| `coverage-floor` | 合併兩個模組的覆蓋率，檢查是否 ≥ **75.0** |
| `invariants` | 建置並執行分析器，加上分析器自測 |
| `migrations` | 起真實 MySQL 8.0.29，跑 `forum/data` 的遷移測試，以及 `forum/httpapi`、`forum/purge`、`forum/audit`、`forum/metrics` 裡需要真實 MySQL 的那幾組 |
| `secrets` | 確認 `config.conf` 從未被追蹤、範本檔的憑證鍵仍是佔位符（附反向自我測試） |

兩件事值得知道：

- `secrets` 用 `fetch-depth: 0` 掃**整份歷史** —— 只掃工作區的話，一個「刪掉檔案」的 commit 就足以讓真正的憑證留在倉庫裡。
- **覆蓋率地板的作用是防止退化，不是製造動機。** 地板是 **75.0**，而且是**逐套件**量的：每個套件都要 ≥ 75.0%，`backend` 與 `files_server` 各自的 job 各量一次，`coverage-floor` job 另外量合併後的總數。兩道閘門擋的不是同一種退化 —— 總數看不見「某個套件被掏空」，而那正是會出事的地方。
- **第三道閘門補上那兩道都量不到的一種退化。** 一個套件的測試被**整包刪掉**時，它不會以 0% 出現在 cover profile 裡，而是**從 profile 裡消失** —— 因此逐套件地板量不到它（它已經不在被量的集合裡），而總覆蓋率甚至會因為分母變小而**上升**。因此 `coveragefloor` 另有 `--expect-packages`：CI 把 `go list` 的輸出交給它，少了哪一個套件就 fail。

  清單用的過濾是 `{{if and .GoFiles (or .TestGoFiles .XTestGoFiles)}}`，而且 `ci.yml` 裡的 `go test` 與 `--expect-packages` 用同一個條件（兩邊不一致就等於閘門自己騙自己）。這個條件的兩個部分是必要的：

  - `.GoFiles` 排除只含測試檔的套件（例如 `forum/forum/logcaller`）：它沒有敘述，不會出現在 profile 裡，把它算進去就是一次誤報。
  - `or .TestGoFiles .XTestGoFiles` 排除**完全沒有測試**的套件。`go test ./...` 在 Go 1.26 會把沒有測試檔的套件也編成測試二進位並以 **0.0%** 進場（2026-10-28 實測），因此 `forum/tools/avatar` 與 `forum/tools/seed` 兩個 CLI 工具讓逐套件地板從 commit `97620e6` 起一直紅燈（CI run 30、31、32）。地板值不動 —— 改的是「哪些套件被量」：沒有測試的套件不是「測試被刪掉」那種退化，而它們能編譯已經由 `build` 與 `go vet` 兩個步驟保證。只寫外部測試（`package x_test`）的套件由 `.XTestGoFiles` 涵蓋，仍然被算在內。

  目前實測（2026-10-21，本機 `go test ./...`，不含真實 MySQL）：

  | 套件 | 覆蓋率 | 套件 | 覆蓋率 |
  | --- | --- | --- | --- |
  | `forum/forum/data` | 98.6% | `forum/forum/config` | 89.0% |
  | `forum/forum/audit` | 97.0% | `forum/forum/session` | 88.3% |
  | `forum/forum/purge` | 93.5% | `forum/forum/httpapi` | 87.0% |
  | `forum/forum/ipban` | 92.9% | `forum`（main） | 78.5% |
  | `forum/forum/es` | 92.8% | `forum/forum/metrics` | 76.9% |
  | `forum/forum/logger` | 91.1% | `forum/tools/coveragefloor` | 98.1% |
  | `forum/forum/auth` | 92.0% | `files_server` | 91.6% |

  backend 合計 **87.4%**、files_server **91.6%**、合併 **87.7%**（`forum/forum/logcaller` 沒有敘述，不列入）。

  2026-10-28 重測（本機 `go test`，只量有測試的套件，不含真實 MySQL）：backend 合計 **86.5%**，逐套件最低的是 `forum`（main）75.8%、`forum/forum/data` 75.9%、`forum/forum/metrics` 75.9%，其餘皆 ≥ 86%。`forum/forum/data` 那一個是貼著地板的：第 39 步與作者識別碼回填加了約 128 個敘述，而那些敘述只在有真實 MySQL 時才會被走到（`migrations` job 有 MySQL，但它的 profile 刻意不合併，見 `ci.yml`）。因此 `data` 的覆蓋率本質上是「本機能看到的那部分」，動到那個套件時要留意它離地板只有 0.9 個百分點。

  2026-10-29 重測 `files_server`（本機 `go test -coverprofile`，不含真實 Redis 與 S3）：**90.4%**。那個數字在中間一度是 **84.8%** —— 加入 `imagepolicy.go` 之後，那幾條「半壞的檔案被拒而不是被截斷」的錯誤分支沒有測試，而那些正是這個功能最安靜的失效方式（截斷一份半壞的 GIF 會得到一個「存在但播不出來」的檔案，而掛在貼文上的症狀是破圖，沒有任何錯誤）。補上 malformed GIF／WebP／VP8X／VP8L 與 corrupt JPEG／PNG 的拒收測試之後回到 90.4%。剩下未覆蓋的分支是**防禦性的**：`jpeg.Encode`／`png.Encode` 的失敗回傳、`fitSize` 裡那两個「夾到上限」的分支（`scale` 是從兩個上限取較小的那個，因此 `w*scale ≤ maxWidth` 恒成立，走不到）、`gifIsLoopApp` 的截斷分支（`gifSubBlocks` 已經先驗過長度）。留著它們而不是刪掉，是因為改四捨五入或改走位時它們就會變成有意義的那一條。

  2026-11-20 重測（本機 `go test -coverprofile`，不含真實 MySQL）：backend 合計 **85.6%**、files_server **90.4%**、合併 **86.0%**，皆高於 75.0 地板。逐套件：`forum`（main）75.2%、`audit` 97.1%、`auth` 88.6%、`config` 87.2%、`data` 84.5%、`es` 92.8%、`httpapi` 85.6%、`idgen` 88.6%、`ipban` 92.9%、`logger` 86.8%、`metrics` 75.9%、`purge` 86.3%、`push` 88.7%、`session` 87.7%、`coveragefloor` 98.0%。

  跟上面的 10-28 快照相比有兩個新套件：`idgen`（積雪演算法）與 `push`（FCM，11-15 的 commit 加入）。`push` 一開始只有 **74.2%**，低於逐套件地板 75.0 —— 也就是說它在 CI 上會讓 backend job 紅燈，而 `coveragefloor` 的 `--expect-packages` 擋不到這件事（套件還在，只是覆蓋率不夠）。補上三個有行為斷言的測試（`Error()` 的文字、`parseError` 的非 JSON／截斷降級、service account 檔案的合法路徑）後回到 88.7%；補的是檔頭註解寫了卻沒人測的分支，不是為了把數字湊高。這個例子是逐套件地板存在的理由：總覆蓋率那時候是 85.5%，完全看不出有一個套件已經低於地板。

  **本機跑不了 CI 那條 `-race`。** `go test -race` 需要 `CGO_ENABLED=1`，而 Windows 上沒有 C 編譯器時它直接失敗（實測：`go: -race requires cgo; enable cgo by setting CGO_ENABLED=1`）。CI 在 Linux runner 上跑它，因此這裡的本地結果與 CI 的差別只有 race，不是測試內容。要在本機驗 race 需要裝一個 C 編譯器（`go env -w CGO_ENABLED=1` 加上可用的 gcc），或在本機跑 `FORUM_RACE=1 ./check.sh`。

---

## 靜態檢查與格式

這個專案**刻意沒有** gofmt / golangci-lint 的閘門。理由不是懶，而是它們會在第一次執行時擋下 25 個既有檔案，而那些格式差異是**行尾（CRLF）**造成的 —— 在一個以 Windows 為主的開發環境裡，那會讓每一個開發者第一次推上去時都被擋，而他們完全無法理解原因。

`go vet` 有閘門（它找的是真問題，不是排版）。
