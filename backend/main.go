/*
main 是 forum 論壇後端的執行進入點（package main，不可被其他套件 import）。

【職責】
本檔只做「組裝與啟動」，不承載任何業務邏輯。啟動順序固定為：
讀取設定 → 初始化日誌 → 連線 Redis → 連線 MySQL → schema 遷移
→ 初始化 Google OAuth2 → 建立 Session Manager → 掛載 HTTP Handler → 監聽，
收到停止訊號後依 shutdown.go 的流程排空在途請求再結束。
逾時取值、訊號處理與監聽等待位於同模組的 shutdown.go。

【對外介面：HTTP 路由】
路由全部在 httpapi.Server.Handler() 註冊，main 本身不註冊任何路由。
GET /healthz 健康檢查，同時 ping MySQL 與 Redis。
GET /auth/google 導向 Google 授權頁。
GET /auth/callback OAuth2 回呼，換取 session cookie 後導回登入前頁面。
POST /api/logout 登出，需通過 TrustedOrigins 的來源檢查。
GET /api/check 查詢目前登入狀態與是否為管理員。
GET /api/forum/search 貼文全文搜尋（ES 不可用時降級為 MySQL 關鍵字比對）。
GET 與 POST /api/forum/posts[/{id}] 論壇貼文的讀取、建立、更新、刪除。
POST /api/forum/images 上傳貼文附圖，轉呼叫外部檔案伺服器。
POST /api/forum/image-tokens/release 釋放已不再使用的圖片存取 token。
GET /api/forum/profile 目前使用者個人資料。
GET /api/forum/public-profile 他人的公開資料。
/api/admin/forum/**、/api/admin/users/**、/api/admin/tags/** 後臺管理 API。
GET /api/admin/monitor 監控資料（Go 執行期、MySQL 連線池、Redis、搜尋引擎、
請求統計與限流器計數），供 /admin/monitor 頁顯示。
GET /api/admin/log 管理員操作稽核紀錄（含欄位級 diff），供 /admin/log 頁顯示。
GET /api/admin/stats 內容趨勢統計（日別新增量與三份排行），供 /admin/stats 頁顯示。
其餘路徑由 ServeMux 的 "/" catch-all 提供前端靜態檔案。
本套件沒有匯出符號。

【速率限制】
寫入型端點依成本分成三組獨立額度（內容寫入、圖片上傳、OAuth），全部以
用戶端 IP 為單位，只擋非 GET 請求 —— 讀取端點對匿名訪客開放，限流它們會
直接壞掉首頁。超額回 429 並附 Retry-After。三組限流器的背景清理 goroutine
由本檔在啟動時呼叫 httpapi.Server.StartRateLimitCleanup 啟動，並共用同一個
可取消的背景 context（見 main 的 stopBackground 說明）。

【監控與持久化】
每個請求都會被 metrics 套件計數（正規化後的路由、狀態碼分類、延遲直方圖、
分鐘桶）。記憶體保留最近 120 分鐘；已結束的分鐘由背景 goroutine 每 20 秒寫進
forum_request_metrics，保留 MONITOR_RETENTION_HOURS 小時（預設 24）後刪除。
啟動時先把保留期內的既有彙總讀回記憶體，因此監控頁的時間軸在重啟後不會變空白。

【停止流程】
背景 goroutine（限流清理、監控落盤、ES 索引重建、ES 索引對帳、稽核清理、軟刪除貼文清理、日別彙總刷新、封鎖清理）共用一個
context.WithCancel 建立的 context。優雅停止的順序是「停止接受新請求 → 等在途
請求 → 取消背景 context → 同步寫出最後一次分鐘彙總」，四步的順序本身是這段程式
唯一需要注意的地方，理由見各步旁的註解。

【主要依賴】
forum/forum/config 設定檔解析。
forum/forum/logger 全域 logger，其 Fatalf 會記錄後直接 os.Exit(1)。
forum/forum/data MySQL 連線池與建表遷移。
forum/forum/session 以 Redis 儲存 session 的 cookie 管理器。
forum/forum/auth Google OAuth2 授權碼流程。
forum/forum/es Elasticsearch 傳輸層（貼文搜尋與索引重建）。
forum/forum/metrics 請求統計容器與分鐘彙總的持久化。
forum/forum/audit 管理員操作稽核的寫入、查詢與依時間清理。
forum/forum/purge 軟刪除貼文的保留期清理（硬刪過期列與回收附圖）。
forum/forum/httpapi 路由、中介層與請求/回應格式。
github.com/redis/go-redis/v9 Redis 用戶端。
golang.org/x/oauth2 為間接依賴，經由 forum/forum/auth 使用。

【關鍵設計決策與限制】
啟動順序是硬性相依，不可任意調換。logger 必須最先完成，否則後續任何
logger.Fatalf 都會寫進預設 stdout，設定的日誌檔拿不到真正的原因；MigrateMySQL
必須在開始服務之前完成，否則第一批請求可能撞到尚未建好的資料表。

每一個相依元件失敗都以 logger.Fatalf 快速失敗（exit code 1），刻意不做降級：
設定檔遺失、Redis 或 MySQL 連不上都屬於「不啟動比錯誤啟動好」的情況。因為
logger.Fatalf 走 os.Exit(1)，被呼叫點之後的 defer 都不會執行，下方的 defer
只在正常流程走到底時才有意義。

優雅停止由 notifyOnSignal 與 http.Server.Shutdown 組成：收到 SIGINT／SIGTERM 後
先停止接受新連線，再等在途請求完成（上限 SHUTDOWN_TIMEOUT_SECONDS），最後才讓
背景 goroutine 停止並寫出最後一次監控彙總。沒有這個流程時，部署（重啟、容器
更新、systemd restart）會直接中斷進行中的請求 —— 症狀是使用者看到「貼文貼到
一半不見了」、圖片上傳失敗，而且沒有任何錯誤訊息。

http.Server 刻意只設定 ReadHeaderTimeout 與 IdleTimeout，不設定 ReadTimeout 與
WriteTimeout。前者是 Slowloris 的解藥；後者兩者會誤傷貼文附圖的上傳路徑
（本文可達 50 MB，且後端還要轉送給檔案伺服器），那是全站最長單一請求。
沒有逾時的代價由 IdleTimeout 收斂：keep-alive 連線不會無限期佔住 goroutine。

設定檔路徑由 filepath.Join("config", "config.conf") 相對於「行程的工作目錄」
組成，而不是執行檔所在目錄。好處是切換環境只需換工作目錄，代價是必須從
backend 目錄啟動，否則會因找不到設定檔而 Fatal。使用 filepath.Join 也讓此路徑
在 Windows 與 POSIX 上都能正確組出分隔符。

依賴注入採「值 / 單一實例」風格：Config 以值傳遞（淺複製，slice 欄位仍共用
底層陣列），*sql.DB 與 *redis.Client 以指標共用。沒有介面抽象，因此無法注入
測試替身。
*/
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"forum/forum/audit"
	"forum/forum/auth"
	"forum/forum/config"
	"forum/forum/data"
	"forum/forum/es"
	"forum/forum/httpapi"
	"forum/forum/idgen"
	"forum/forum/ipban"
	"forum/forum/logger"
	"forum/forum/metrics"
	"forum/forum/purge"
	"forum/forum/session"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"time"

	// 空白匯入：驅動透過 init() 向 database/sql 註冊，因此 main 只需要
	// sql.Open 就能連線。這個空白匯入**必須**存在，否則 sql.Open("mysql", …)
	// 會回 "unknown driver"，而那個錯誤訊息完全不會指向「忘了匯入驅動」。
	_ "github.com/go-sql-driver/mysql"

	"github.com/redis/go-redis/v9"
)

// configPath 是設定檔相對於工作目錄的路徑。
//
// 抽成常量的理由：main 與 checkConfig 兩處都要用它，而它錯了之後的症狀是
// 「設定檔載入失敗」—— 那個訊息不會告訴人「你的工作目錄不對」。讓兩處共用
// 同一個常量的話，改路徑時不會漏掉其中一處。
const configPath = "config/config.conf"

// backgroundWG 追蹤背景 goroutine 的結束。
//
// 為什麼需要它：stopBackground() 只是取消 context，而被取消的 goroutine 需要
// 一點時間才會真的回來 —— 它可能正處在一次資料庫呼叫的中間。main 隨後
// return，defer 就會關掉 DB 與 Redis；那一刻還在跑的 goroutine 會拿到
// 「sql: database is closed」，而它的成果（清理掉的一批列、寫出的一批統計）
// 就白做了。
//
// 這是 package 層級的變數而不是 startServices 的回傳值：背景 goroutine 有
// 六個，分散在 startServices 的各處，而「停止時要等它們」是整個行程的性質
// 而不是某一個函式的。
//
// 刻意不涵蓋限流清理（httpapi 內部）：那一支只動記憶體，不碰資料庫與
// Redis，因此資料庫關掉之後它跑完或被砍掉都沒有差別。
var backgroundWG sync.WaitGroup

// backgroundStopTimeout 是等待背景工作收尾的上限；與 flushTimeout 併行。
//
// 有上限是因為背景工作不該讓停止流程卡住：部署端在超時之後會強制殺掉
// 行程，而那個結局比「一個背景查詢失敗」更糟。3 秒足以讓一次資料庫寫入
// 走完，也足以讓排程類的迴圈看到 ctx 的取消；停止流程的總預算是
// SHUTDOWN_TIMEOUT_SECONDS + 3 秒（預設 18 秒，小於 compose 的 20 秒）。
const backgroundStopTimeout = 3 * time.Second

// waitBackground 等背景 goroutine 結束，最多等 timeout。
//
// 超時時只記警告：行程即將結束，而強制中斷一個還在跑的背景工作沒有任何
// 更好的替代方案 —— 那條 goroutine 寫出去的資料本來就是「best-effort」。
func waitBackground(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		backgroundWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		logger.Warnf("[SERVER] 背景工作在 %s 內沒有全部結束（資料庫連線將被關閉）", timeout)
	}
}

// main 依固定順序建立所有相依元件，最後進入阻塞監聽直到收到停止訊號。
//
// 回傳值：無。三條離開路徑的差別是本函式唯一需要留意的地方：
//   - -check：輸出設定報告後正常返回，exit code 0 或 1（見 checkConfig）。
//   - 監聽期間發生錯誤（埠被占用等）→ logger.Fatalf，exit code 1。
//   - 收到 SIGINT／SIGTERM → 走完優雅停止流程後正常返回，exit code 0。
//     因此部署端看到 exit code 0 才知道「停止是走完流程的」，而不是被中途砍掉。
func main() {
	// -check 在最前面處理：它的整個目的就是「不解開任何相依元件就檢查設定」，
	// 因此它必須在連 MySQL / Redis 之前就結束掉流程。
	//
	// 刻意用自訂的 -config 旗標而不是接受位置參數：位置參數會讓
	// 「-check config/config.conf」與「config/config.conf -check」兩種順序都被
	// 接受，而 flag 只認得前者 —— 這是刻意的，因為 flag 遇到未知的位置參數會
	// 直接報錯，而不是被忽略。
	checkOnly := flag.Bool("check", false, "只讀設定檔並輸出報告，不啟動服務（診斷「設定寫錯了但服務不報錯」用）")
	healthOnly := flag.Bool("healthz", false, "探測相依服務並回報健康狀態後結束（供容器 healthcheck 使用）")
	configFlag := flag.String("config", configPath, "設定檔路徑（相對於工作目錄）")
	flag.Parse()

	if *checkOnly {
		// 刻意不在這裡印錯誤：checkConfig 已經把結論與原因寫在報告的最後一段，
		// 由它再印一次只會產生「設定檢查失敗：設定檢查失敗（1 項）」這種
		// 重複輸出，而且它會出現在報告的中間（stdout 與 stderr 交錯），
		// 讓人讀不到結論。
		if err := checkConfig(*configFlag); err != nil {
			os.Exit(1)
		}
		return
	}

	if *healthOnly {
		if err := reportHealth(*configFlag); err != nil {
			fmt.Fprintf(os.Stderr, "[HEALTH] unhealthy: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// 設定檔路徑相對於工作目錄（見檔案層說明），不是執行檔目錄。
	cfg, err := config.Load(*configFlag)
	if err != nil {
		// 設定檔讀不到就無法推導出任何組態，連「先跑起來再說」都不可行，直接終止。
		logger.Fatalf("[CONFIG] Failed to load config.conf: %v", err)
	}

	// 必須排在所有其他初始化之前：後續每一步的失敗都會走 logger.Fatalf，
	// 若 logger 還沒就緒，錯誤原因會被寫到預設 stdout 而不進日誌檔。
	if err := logger.Init(cfg.LogLevel, cfg.LogFile, cfg.LogFormat, cfg.LogMaxSizeMB, cfg.LogMaxFiles); err != nil {
		logger.Fatalf("[LOGGER] Failed to initialize logger: %v", err)
	}
	// 正常結束時關閉日誌檔句柄；Fatalf 走 os.Exit(1)，不會觸發這個 defer。
	defer logger.Close()

	/*
	 * 設定檔的「會靜默失效」檢查。
	 *
	 * 排在 logger 就緒之後、任何其他相依元件之前：這一項的失敗是「設定寫錯了」，
	 * 與 Redis / MySQL 連不連得上無關，因此沒有理由讓它排在後面 —— 若設定本身
	 * 有問題，先連資料庫只會多花幾秒去確認一件與本錯誤無關的事。
	 *
	 * 為什麼要視為致命（Fatalf 而非 Warnf）：這個專案既有的立場是「不啟動比錯誤
	 * 啟動好」。目前 Validate 檢查的項目（媒體 token TTL 沿用 30 天兜底值）在啟動
	 * 之後完全不會產生任何症狀 —— 服務正常回應、日誌乾淨、HTTP 狀態碼全對 ——
	 * 唯一的表現是「圖片的存取權杖一個月不失效」，而且要等有人回報才會知道。
	 * 降級成警告等於把一個部署時就能攔下的問題，換成一個沒有人會去看的訊息。
	 */
	if err := cfg.Validate(); err != nil {
		logger.Fatalf("[CONFIG] %v", err)
	}

	/*
	 * 設定主鍵產生器的節點編號。
	 *
	 * 必須排在 MigrateMySQL 之前：遷移的第 38 步會用同一隻產生器替既有資料
	 * 重新編號，而那個時候的節點編號必須已經是最終值 —— 否則同一個資料庫裡
	 * 會出現兩個節點編號產生的 id，而那正是 SNOWFLAKE_NODE_ID 要避免的事。
	 *
	 * Validate 已經檢查過範圍；這裡再呼叫一次 Configure 是為了讓「設定值」
	 * 只有一個進入產生器的入口，而不是在兩個地方各驗一次。
	 */
	if err := idgen.Configure(int64(cfg.SnowflakeNodeID)); err != nil {
		logger.Fatalf("[IDGEN] %v", err)
	}

	// 同一個 Redis 實例被兩處共用，肩負兩種職責：
	//   1. session 儲存（交給 session.Manager，key 前綴 "forum:session:"）
	//   2. 論壇圖片存取 token（httpapi 內以 mediaRedis 持有同一個 Client）
	// 因此 Redis 不可用等同整站不可用，不存在「只掛掉其中一項」的中間狀態。
	redisClient := redis.NewClient(&redis.Options{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
	})
	// 啟動時主動 Ping：go-redis 預設是 lazy dial，不探測的話第一個 HTTP 請求
	// 才會發現連不上，症狀會被誤判成「使用者未登入」而難以排查。
	if err := redisClient.Ping(context.Background()).Err(); err != nil {
		logger.Fatalf("[REDIS] Connection failed: %v", err)
	}
	defer redisClient.Close()

	// sql.DB 是連線池而非單一連線；OpenMySQL 內部設定池上限、連線最大存活時間並 Ping，
	// 失敗時回傳 nil，此處的 err 判斷因此是必要的。
	db, err := data.OpenMySQL(cfg.DbDSN, cfg.DbMaxOpenConns, cfg.DbMaxIdleConns, cfg.DbConnMaxLifetimeMinutes)
	if err != nil {
		logger.Fatalf("[DB] 資料庫連線開啟失敗: %v", err)
	}
	// 由 main 承擔關閉責任：*sql.DB 被所有 handler 共用，沒有單一持有者適合 defer 關閉，
	// 而 main 是唯一能確定「所有請求都結束」的時點。
	defer db.Close()

	// 啟動時執行 schema 遷移（CREATE TABLE IF NOT EXISTS / 欄位與索引的 information_schema 探測），
	// 讓部署不必另外跑 migration 步驟。刻意不引入版本號管理：代價是無法 downgrade，
	// 且遷移語句必須永遠保持冪等，才能在每次啟動時安全重跑。
	if err := data.MigrateMySQL(db); err != nil {
		logger.Fatalf("[DB] Create MySQL tables failed: %v", err)
	}

	/*
	 * 回填公開識別碼的 HMAC 欄位（forum_profiles.public_key_hmac，MigrateMySQL 第 39 步）。
	 *
	 * 排在開始服務之前：那兩個查識別碼的公開端點（/api/forum/public-profile 與
	 * /api/forum/public-posts）如果看到空欄位，會落到有界掃描的退路 —— 功能還在，
	 * 但成本變成掃一遍作者清單。先把欄位補齊，讓公開端點走索引。
	 *
	 * 未設定 AUTHOR_KEY_SECRET 時這個呼叫不做任何事（keyFor 是 nil）：那是舊形態的
	 * 部署，欄位本來就該保持空字串。失敗只記警告，不讓啟動失敗 —— 缺了回填的後果
	 * 是「公開個人頁走退路」，不是功能消失；而讓一個衍生欄位的回填拖垮整個啟動，
	 * 與本站「衍生資料可重建」的取向不符。
	 */
	if cfg.AuthorKeySecret != "" {
		if err := data.BackfillProfileAuthorKeys(context.Background(), db, func(email string) string {
			return httpapi.DeriveAuthorKey(cfg.AuthorKeySecret, email)
		}); err != nil {
			logger.Warnf("[DB] 公開識別碼回填失敗（公開個人頁會走退路掃描，直到下次啟動補齊）: %v", err)
		}
	}

	/*
	 * 回填日別彙總表（forum_daily_stats）。
	 *
	 * 同步執行、排在開始服務之前：回填的量有界（「有資料的天數」），而若
	 * 交給背景，統計頁的頭幾次請求會看到空表——日別序列全是 0，而「全 0」
	 * 在圖上看起來像「這站沒有內容」，不是「彙總還沒建立」。
	 * 失敗只記警告：彙總表是純衍生資料，刷新排程（下方）會在下一個 tick
	 * 重算最近幾天，更早的日期則永遠由下一次啟動的回填補上。
	 */
	if err := data.BackfillDailyStats(context.Background(), db); err != nil {
		logger.Warnf("[STATS] 日別彙總回填失敗（內容趨勢頁將不完整，直到刷新排程追上）: %v", err)
	}

	// 背景工作的唯一取消管道。八個背景 goroutine（限流清理、監控落盤、
	// ES 索引重建、ES 索引對帳、稽核清理、軟刪除貼文清理、日別彙總刷新、封鎖清理）共用它，因此「停止」是一個決定而不是
	// 五個。
	//
	// 為什麼不用 context.Background()：那會讓每個 goroutine 各自為政，而
	// context 正是它們唯一能響應停止的機制 —— 取消之後就會自己結束，不必等
	// 行程被 OS 收掉。
	//
	// 取消時機刻意放在 http.Server.Shutdown **之後**（見檔案層的停止流程）：
	// 在途請求還在服務中時，限流清理與監控落盤都還有用（尤其是落盤 ——
	// 排空期間結束的分鐘桶要有人寫出去），先取消只會讓監控少一段資料。
	//
	// defer 只是保險：正常路徑會在停止流程裡明確呼叫 stopBackground。
	backgroundCtx, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()
	srv, registry := startServices(backgroundCtx, cfg, db, redisClient)

	// 逾時設定集中在 newHTTPServer 裡，這裡只負責組裝與啟動。
	httpSrv := newHTTPServer(cfg, srv.Handler())
	// 訊號處理必須在開始監聽**之前**就緒：容器環境的停止訊號可能在啟動的
	// 瞬間就送達，若先 ListenAndServe 再註冊，那段空窗期內的訊號會依預設
	// 行為直接終止行程（等於回到沒有優雅停止的狀態）。
	sigCh := make(chan os.Signal, 1)
	notifyOnSignal(sigCh)
	defer signal.Stop(sigCh)

	// 這是全流程唯一一行「啟動完成」。它排在訊號處理註冊之後、ListenAndServe
	// 之前：往後每一行都不會再印（見上面搜尋索引那段之後的說明），因此「這行
	// 出現了卻聽不到請求」可以直接指向 ListenAndServe 或埠的問題。
	logger.Infof("[SERVER] Forum server started at %s", cfg.ServerPort)

	/*
	 * 進入監聽，收到停止訊號才返回。
	 *
	 * 這裡的順序是整個停止流程的起點：先讓 ListenAndServe 跑在 goroutine，
	 * 再用 select 等「伺服器錯誤」或「停止訊號」兩者之一。
	 *
	 * 刻意讓 serveUntilSignal 自己開 goroutine（而不是在 main 裡 go 出去再
	 * 開 channel 回傳）：錯誤與訊號誰先到是不確定的，而這個函式必須把
	 * 「監聽期間就出錯」與「被要求停止」這兩件事分開回報 —— 前者是致命錯誤
	 * （exit 1），後者要走完排空流程（exit 0）。
	 */
	if err := serveUntilSignal(httpSrv, sigCh); err != nil {
		// 綁定埠失敗（例如埠已被占用）屬於不可降級的致命錯誤。
		logger.Fatalf("[SERVER] Server stopped: %v", err)
	}

	/*
	 * 優雅停止：先停止接受新連線，再等在途請求完成。
	 *
	 * 為什麼不能反過來（先取消背景 ctx 再 Shutdown）：在途請求還在服務中，
	 * 限流與監控落盤都還有作用 —— 尤其監控，排空期間結束的分鐘桶要有人寫
	 * 出去，先取消只會讓監控圖少一段。
	 *
	 * 逾時上限取自 SHUTDOWN_TIMEOUT_SECONDS：Shutdown 一旦逾時就會立即返回
	 * error，而此時連線仍開著，因此必須補一次 Close 強制中斷，否則在途
	 * 請求會一直吊住行程到部署端自己動手殺掉。
	 */
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancelShutdown()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warnf("[SERVER] 優雅停止未能在 %s 內完成（%v），仍有在途請求將被中斷", cfg.ShutdownTimeout, err)
		if closeErr := httpSrv.Close(); closeErr != nil {
			logger.Warnf("[SERVER] 強制關閉連線時發生錯誤: %v", closeErr)
		}
	} else {
		logger.Infof("[SERVER] 在途請求已全部完成")
	}

	// 背景工作收尾。放在 Shutdown 之後：此時不會再有任何請求進來，清理
	// goroutine 停止才不會漏掉東西。
	stopBackground()

	/*
	 * 等背景工作回來，同時做最後一次分鐘彙總寫入。
	 *
	 * 兩者刻意**併行**：
	 *
	 *  1. FlushPending 在鎖內先把候選分鐘標記成 flushed 再送出，與背景
	 *     flusher 同時呼叫時各取各的、互不重疊。
	 *  2. 循序執行的最壞情況是 SHUTDOWN_TIMEOUT_SECONDS + 3 + 3，預設
	 *     21 秒，已經超過 compose 的 stop_grace_period 20 秒 —— 部署端
	 *     會在最後一次寫入完成前送 SIGKILL。併行後上限是 15 + 3 = 18 秒，
	 *     留 2 秒給訊號處理與關閉連線。
	 *
	 * 背景工作仍必須在 defer 的 db.Close() 之前結束：某個 goroutine 若正
	 * 處在一次資料庫呼叫的中間，db.Close() 會讓它拿到「database is closed」，
	 * 它的成果就白做了。最後一次彙總也必須發生在 db.Close() 之前。
	 */
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		if registry == nil {
			return
		}
		// 用全新的 context：排空逾時不代表資料庫不可寫入，而這個 context
		// 只服務一次寫入，不需要與請求共用期限。
		flushCtx, cancelFlush := context.WithTimeout(context.Background(), flushTimeout)
		defer cancelFlush()
		if written := registry.FlushPending(flushCtx, db); written > 0 {
			logger.Infof("[MONITOR] 停止前已寫出最後 %d 分鐘的請求統計", written)
		}
	}()

	waitBackground(backgroundStopTimeout)
	<-flushDone

	logger.Infof("[SERVER] Forum server stopped")
}

/*
startServices 組裝 HTTP handler 與所有背景工作，回傳 Server 與監控容器。

【為什麼這一段要抽成函式】
main() 的職責是「組裝與啟動」，而組裝本身沒有分支可測：它一旦離開設定檔
載入，就會一路走到監聽或 os.Exit。把這些步驟內嵌在 main 裡時，「啟動順序
是否正確」只能在真的連上 MySQL、Redis 之後才可能被觀察到 —— 而那正是測試
環境最難提供的前提（沒有 MySQL 時整段連執行機會都沒有）。

抽成函式之後，這一段可以在同一個行程裡以替身（假的 *sql.DB、miniredis）
直接執行：組裝的順序、背景工作的啟動、以及 context 取消後的收尾都能被
驗證，而且不必真的監聽任何連接埠。

【行為不變】
函式內的每一行都與原本在 main 內的版本逐字相同，差別只有「在哪裡」與
「由誰回傳組裝結果」。啟動順序（OAuth → Session → Server → 背景工作）
也完全一致：呼叫端在呼叫這個函式之前就已經備妥背景 context，因此背景
工作拿到的仍是同一個可取消的 context。

【回傳值】
  - Server：主流程需要它來掛載 Handler 與組裝 HTTP server。
  - Registry：監控容器（可能為 nil），主流程在優雅停止時要再寫出最後一次
    分鐘彙總，因此必須把它帶回來。
*/
func startServices(backgroundCtx context.Context, cfg config.Config, db *sql.DB, redisClient *redis.Client) (*httpapi.Server, *metrics.Registry) {
	// auth.Init 把 OAuth2 設定寫進 auth 套件的全域變數。
	// 不呼叫的話 /auth/google 會因為 OauthConfig 為 nil 而回 500，
	// 且 GetUserEmail 會在解參考時 panic，所以這一步不能省略也不能延後到請求期間。
	auth.Init(cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.GoogleRedirectURL)

	// Session 本體存在 Redis，cookie 只承載 24 bytes 隨機 token（hex 後 48 字元），
	// 因此伺服器端可以主動撤銷。cookieSecure 由設定檔的 COOKIE_SECURE 控制：
	// 本機以 http 測試時必須為 false，否則瀏覽器不會回傳帶 Secure 的 cookie。
	sessions := session.NewManager(cfg.CookieName, cfg.SessionExpire, cfg.CookieSecure, redisClient)

	// Handler() 內含 session 續期、安全標頭、來源檢查（CSRF）、請求日誌
	// 與靜態檔案掛載等中介層，因此建構 Server 後不需要再額外包一層 middleware。
	srv := httpapi.NewServer(cfg, db, sessions, redisClient)

	// 啟動限流器的背景清理。三個限流器各自在記憶體裡保存「最近視窗內各次
	// 請求的時間戳」，而 Allow 只會把某個 key 的 slice 縮短、不會刪掉 key，
	// 因此沒有這道定期掃描，map 會隨時間只增不減（見 ratelimit.go 檔頭）。
	//
	// 清理頻率刻意等於視窗長度：視窗過了，最老那筆紀錄就會自然過期，
	// 此刻掃一次就能把它連同 key 一起回收。再更頻繁只是徒增鎖競爭。
	//
	// 這裡傳入 backgroundCtx（而非 context.Background()）：優雅停止時它會被取消，
	// 三條清理 goroutine 因此自動停止，不必修改 httpapi 套件。
	//
	// 延遲啟動而非在 NewServer 內啟動：NewServer 刻意不開背景 goroutine，
	// 「何時開始有背景工作」應該是呼叫端明確的決定，而不是建構式的副作用。
	srv.StartRateLimitCleanup(backgroundCtx, cfg.RateLimitWindow)

	/*
	 * 啟動後在背景重建 Elasticsearch 的貼文索引。

	 * 為什麼要重建：ES 是可拋棄的衍生資料（內容的真相在 MySQL），
	 * 但它不會自己知道「MySQL 多了哪些貼文」—— 服務停機期間發的文、
	 * 索引被誤刪、或第一次接上 ES 的部署，索引都會落後於資料庫。
	 * 每次啟動重建一次以消除這個落差，之後的增量維護由各寫入路徑即時處理
	 * （createForumPost / handleAdminForumPost 的 PUT 與 DELETE / createAdminUserPost）。

	 * 為什麼在 goroutine 裡而不是啟動流程中：重建是 O(全部貼文) 的操作，
	 * 就算只有幾百篇也不該讓服務「啟動中」長達數秒。更重要的是它是
	 * best-effort 的——ES 掛掉時這裡只會留下警告日誌，論壇照常服務，
	 * 搜尋則降級為 MySQL LIKE（見 search.go）。

	 * 用可取消的 backgroundCtx：優雅停止時索引重建會被中斷。這是刻意的取捨 ——
	 * 重建是 O(全部貼文) 的工作，讓它跑完可能還要數秒，而那一刻行程本來就要
	 * 結束；下次啟動時會再重建一次，因此中斷它不會留下永久性的落後狀態。
	 */
	backgroundWG.Add(1)
	go func() {
		defer backgroundWG.Done()
		if cfg.ESURL != "" {
			// 驗證種類先記下來：它只有三個值、不含任何機密內容。要記它是因為
			// 「ES 開了安全性但我們沒給驗證」這個組合失效時，每個請求都只會
			// 安靜地退回 MySQL LIKE —— 那條降級路徑本身完全正常，因此唯一的
			// 跡象就是啟動時這一行。
			logger.Infof("[SEARCH] Elasticsearch 索引 %s（驗證 %s）", cfg.ESIndex, esAuthFrom(cfg).Kind())
		}
		indexed, err := srv.RebuildSearchIndex(backgroundCtx)
		if err != nil {
			// errors.Is 判定 ErrDisabled：那是「設定檔沒填 ES_URL」的預期情況，
			// 用 Info 記錄即可（等同於這台站沒有啟用搜尋），不該報錯嚇到維運。
			if errors.Is(err, es.ErrDisabled) {
				logger.Info("[SEARCH] 未設定 ES_URL，搜尋將使用 MySQL 關鍵字比對")
				return
			}
			logger.Warnf("[SEARCH] 貼文索引重建失敗（搜尋將降級為 MySQL 關鍵字比對）: %v", err)
			return
		}
		logger.Infof("[SEARCH] 貼文索引重建完成，共 %d 篇", indexed)
	}()

	/*
	 * 啟動 ES 索引與 MySQL 的定期對帳。
	 *
	 * 存在的理由：unindexForumPost 是 best-effort，ES 短暫不可用時貼文刪除
	 * 成功而索引留下幽靈文件；全量重建只補索引、不刪多出來的文件，所以
	 * 幽靈只能靠「定期比較兩邊、刪多出來的」收斂（見 search.go 的
	 * ReconcileSearchIndex）。
	 *
	 * 六小時一次是取捨：幽靈只影響 total 多算幾筆與「搜得到但點進去 404」
	 * 的邊界情形，而每輪對帳是一次全表主鍵掃描加一次索引全量分頁——對一個
	 * 論壇的規模，這個成本在六小時的間隔下可以忽略，而縮短間隔換到的
	 * 收斂速度對使用者幾乎不可見。
	 */
	if srv.SearchEnabled() {
		backgroundWG.Add(1)
		go func() {
			defer backgroundWG.Done()
			ticker := time.NewTicker(6 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-backgroundCtx.Done():
					return
				case <-ticker.C:
					removed, err := srv.ReconcileSearchIndex(backgroundCtx)
					if err != nil {
						logger.Warnf("[SEARCH] 索引對帳失敗（下一輪再試）: %v", err)
						continue
					}
					if removed > 0 {
						logger.Infof("[SEARCH] 索引對帳完成，移除 %d 筆幽靈文件", removed)
					}
				}
			}
		}()
	}

	/*
	 * 「啟動完成」這行日誌只在最下面、真正進入監聽**之前**印一次（見下面
	 * sigCh 附近）。這裡刻意不再印一次：兩行字樣完全相同的訊息會讓人以為
	 * 站台被啟動了兩次，而它們的真正差異是 —— 第一行在監聽開始前，
	 * 第二行（唯一的第二行）在訊號處理註冊完、ListenAndServe 之前。
	 * 差別只對「啟動過程卡在後半段」的排查有意義，而那只需要一行。
	 */

	/*
	 * 啟動監控統計的持久化。
	 *
	 * 兩件事，順序有意義：
	 *
	 *  1. 先讀回重啟前的分鐘彙總（LoadHistory）。它只是把資料載進記憶體，
	 *     失敗時只會讓監控頁少了重啟前的曲線 —— 因此錯誤只記警告，不影響
	 *     服務啟動。監控是診斷工具，它自己缺一塊資料不該讓論壇開不了。
	 *
	 *  2. 再啟動定期寫入（StartFlusher）。放在 Handler() 之後才啟動是刻意的：
	 *     從這一行開始，mux 才真的開始收請求；先啟動 flusher 只會讓第一個
	 *     分鐘的桶多一點點內容，沒有實質差別，但「服務開始服務的時刻」因此
	 *     仍然是一個明確的分界。
	 *
	 * ctx 傳 backgroundCtx：優雅停止時它會被取消，StartFlusher 收到
	 * ctx.Done() 會再做一次收尾寫入。停止流程仍會在 main 裡同步補一次
	 * FlushPending（理由見該處），兩者不重複計數的保證來自 flushed 旗標
	 * 是在鎖內先標記再送出。
	 *
	 * 寫入週期 20 秒刻意不等於一分鐘：它寫的是「已結束的分鐘」，所以週期
	 * 只影響「資料落盤的延遲上限」與「最壞情況下重啟會遺失多久的資料」。
	 * 20 秒讓最壞情況是一分鐘（當前分鐘）加上零到 20 秒的排隊延遲，而不是
	 * 一分鐘加上最多一整分鐘的 tick 延遲。
	 */
	registry := srv.Metrics()
	if registry != nil {
		// since 對齊「時間軸實際會顯示的區間」，而不是 MONITOR_RETENTION_HOURS。
		//
		// 這個差別不是小數點：時間軸只有 TimelineMinutes 格（預設 120 分鐘），
		// 因此讀回 24 小時的 1440 列會在 20 秒內被 pruneLocked 裁到 120 列 ——
		// 其餘 1320 列純屬白讀（一次 DB 往返）、白佔記憶體，且沒有任何作用。
		// 用保留期當 since 也會讓 log 裡「已讀回 N 分鐘」變成一個與畫面
		// 完全無關的數字。
		since := time.Now().Add(-time.Duration(registry.TimelineMinutes()) * time.Minute)
		if loaded, err := registry.LoadHistory(context.Background(), db, since); err != nil {
			// 表不存在（首次部署尚未跑遷移）或權限不足都會走到這裡。監控頁
			// 仍會顯示「本次啟動以來」的即時曲線，因此這是警告而不是錯誤。
			logger.Warnf("[MONITOR] 無法讀回歷史請求統計（監控頁將只顯示本次啟動的資料）: %v", err)
		} else if loaded > 0 {
			logger.Infof("[MONITOR] 已讀回 %d 分鐘的歷史請求統計", loaded)
		}
		if err := registry.StartFlusher(backgroundCtx, metrics.FlusherOptions{
			DB:             db,
			Interval:       20 * time.Second,
			RetentionHours: cfg.MonitorRetentionHours,
			// 把 flusher 納入等待：它在 ctx 被取消時會做一次收尾寫入，而
			// 那次寫入必須發生在資料庫連線被關掉**之前**（否則「停止前的
			// 最後一段流量」會少一截）。
			WG: &backgroundWG,
		}); err != nil {
			// 拿不到 *sql.DB 只會發生在 main 的組裝被改動時；此時監控頁
			// 仍可用（只是沒有重啟前的歷史），因此記警告即可。
			logger.Warnf("[MONITOR] 請求統計持久化未啟用: %v", err)
		}
	}

	/*
	 * 啟動稽核紀錄的定期清理。
	 *
	 * 這裡刻意不設任何中斷條件：稽核紀錄的寫入發生在每個後台操作裡（有交易
	 * 保護），清理卻與論壇功能無關 —— 它只是讓這張表不會無限長大。若清理
	 * 因為資料庫暫時不可用而停下來，後台操作本身完全不受影響，只是紀錄會
	 * 暫時變多。因此用獨立的 goroutine 而不併入 metrics 的 flusher：
	 * 兩者的失敗語意不同，綁在一起會讓其中一個的問題被誤判成另一個的。
	 *
	 * 清理週期一小時一次。稽核紀錄的用途是「有人來查」的時候還查得到，
	 * 而多存幾小時完全沒有差別，因此小時級的粒度對這個用途綽綽有餘。
	 *
	 * ctx 傳 backgroundCtx：停止時清理迴圈會立刻結束。這裡沒有像監控落盤那樣
	 * 另做收尾寫入 —— 稽核紀錄的寫入發生在請求裡（在途請求完成後資料就已在
	 * 資料庫），清理本身沒有任何待收的東西。
	 */
	backgroundWG.Add(1)
	go func() {
		defer backgroundWG.Done()
		audit.NewPruner(db, time.Duration(cfg.AuditRetentionDays)*24*time.Hour, time.Hour).Run(backgroundCtx)
	}()

	/*
	 * 啟動軟刪除貼文的定期清理（保留期到期後硬刪）。
	 *
	 * 與稽核清理同一個形状：清理與論壇功能無關，失敗只記日誌，下一次 tick
	 * 再試；貼文列與它的留言／按讚／收藏／檢舉在同一個交易裡消失，附圖的
	 * 檔案回收在 Commit 之後（外部系統的故障不影響列的清理，見 purge 套件
	 * 檔頭）。
	 *
	 * 檔案刪除能力來自 srv.DeleteFile（httpapi.Server 持有檔案伺服器的位址
	 * 與 token）。檔案伺服器故障時列照刪，檔名留在 forum_media_deletions
	 * 佇列，下一個 tick 重試。
	 */
	backgroundWG.Add(1)
	go func() {
		defer backgroundWG.Done()
		purge.NewPruner(db, srv, time.Duration(cfg.PostRetentionDays)*24*time.Hour, time.Hour).Run(backgroundCtx)
	}()

	/*
	 * 啟動日別彙總（forum_daily_stats）的刷新排程。
	 *
	 * 每十分鐘重算最近三天（為什麼是「重算」而不是「累加」、窗口為什麼是
	 * 三天，見 data/rollup.go 的檔頭）。失敗只記日誌：下一 tick 會重試，
	 * 而彙總表缺一段只是統計頁少一段資料，不影響論壇的任何功能。
	 */
	backgroundWG.Add(1)
	go func() {
		defer backgroundWG.Done()
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-backgroundCtx.Done():
				return
			case <-ticker.C:
				if err := data.RefreshDailyStats(backgroundCtx, db); err != nil {
					logger.Warnf("[STATS] 日別彙總刷新失敗（下一輪再試）: %v", err)
				}
			}
		}
	}()

	/*
	 * 啟動 IP 封鎖名單的定期清理。
	 *
	 * 清理的必要性：封鎖名單是 Redis sorted set，member 是 IP、score 是到期
	 * 秒數。查詢時（ipban.IsBanned）會正確地把已過期的項目視為未封鎖，因此
	 * **不清理不會造成功能錯誤** —— 它只會讓 ZSET 慢慢長大，而那個增長是
	 * 單調的。一小時清理一次的寫入量可以忽略（見 ipban.NewPruner）。
	 *
	 * 與 session 的 StartCleanup 一樣：都交給呼叫端決定何時停止，這裡傳
	 * backgroundCtx。
	 *
	 * 這裡的 go 關鍵字不可省略：Pruner.Run 與 metrics flusher 一樣是「阻塞
	 * 在 select 上直到 ctx 被取消」的迴圈，忘了 go 會讓主流程停在這裡，
	 * 連 http.ListenAndServe 都還沒被呼叫 —— 症狀是行程活著、日誌印出
	 * 「Forum server started」（那行在更前面）、但埠上沒有任何監聽，
	 * 而且接下來的啟動日誌一條都不會再出現。與上面的稽核清理同一個寫法。
	 */
	if srv.Blocks() != nil {
		backgroundWG.Add(1)
		go func() {
			defer backgroundWG.Done()
			ipban.NewPruner(srv.Blocks(), time.Hour).Run(backgroundCtx,
				func(removed int, err error) {
					if err != nil {
						logger.Warnf("[BLOCKLIST] 無法清理過期封鎖: %v", err)
						return
					}
					if removed > 0 {
						logger.Infof("[BLOCKLIST] 已清理 %d 筆過期封鎖", removed)
					}
				})
		}()
		logger.Infof("[BLOCKLIST] IP 封鎖名單已啟用")
	} else {
		logger.Warnf("[BLOCKLIST] 未啟用 IP 封鎖名單（缺少 Redis 連線）")
	}

	logger.Infof("[AUDIT] 稽核紀錄保留 %d 天，過期紀錄每小時清理一次", cfg.AuditRetentionDays)
	logger.Infof("[PURGE] 軟刪除貼文保留 %d 天，過期貼文每小時清理一次", cfg.PostRetentionDays)
	return srv, registry
}

// ---------------------------------------------------------------------------
// -check：設定檔報告
// ---------------------------------------------------------------------------

/*
checkConfig 讀設定檔、套用兜底值、跑一次 Validate，並把結果寫成一份人可讀的報告。

【為什麼需要它】
這個專案最大的失敗模式不是「服務掛掉」，而是「服務看起來正常，行為卻是錯的」。
ROADMAP.md 的 Phase 0.5 是一個具體例子：媒體 token TTL 沿用 30 天兜底值時，
啟動之後完全沒有症狀 —— 服務正常回應、日誌乾淨、HTTP 狀態碼全對 —— 唯一的
表現是「圖片的存取權杖一個月不失效」，而且要等有人回報才知道。

而「部署當下就跑一次檢查」與「有人日後回報圖片壞掉、但查不出原因」之間的差距，
就是這個旗標存在的理由。

【刻意不做的事】
  - **不連 MySQL、不連 Redis、不探測檔案伺服器。** 那會讓這個旗標變成一個
    「健康檢查」，而健康檢查有它自己的位置（容器的 healthcheck）。這裡只回答
    「這個行程會以什麼組態啟動」。
  - **不印任何憑證。** 報告裡的 DSN、client secret、Redis 密碼、token 一律
    只印「有設定 / 沒設定」。理由不是謹慎而已：-check 的輸出會出現在 CI 日誌、
    issue 回報與截圖裡，而這些地方經常沒有存取控制。

【退出碼】

	0	報告完成，沒有發現問題
	1	報告完成，但 Validate 找到了問題（部署者必須先修）
	1	設定檔讀不到或解析失敗（訊息會說明是哪一個）
*/
func checkConfig(path string) error {
	out := os.Stdout

	fmt.Fprintf(out, "設定檔檢查：%s\n", path)
	fmt.Fprintf(out, "（本檢查不連線任何外部服務；它回答的是「這個行程會以什麼組態啟動」）\n\n")

	// 檔案層級的問題先處理：解析失敗時沒有任何設定值可報，而那個錯誤
	// （檔案不存在、key=value 語法錯誤）本身就是要回報的結論。
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintf(out, "結論：不通過\n  無法讀取或解析設定檔：%v\n", err)
		fmt.Fprintf(out, "\n  請確認：檔案存在、工作目錄正確（設定檔路徑是 %q，相對於工作目錄）、格式是 key=value。\n", path)
		return err
	}

	// 1. 環境判斷 —— 它決定了後面哪些預設值是「可接受的開發便利」、
	//    哪些是「正式環境不該出現的東西」。
	fmt.Fprintf(out, "環境\n")
	fmt.Fprintf(out, "  判定為正式環境     : %v\n", cfg.IsProduction())
	fmt.Fprintf(out, "  依據              : COOKIE_SECURE=%v, PUBLIC_BASE_URL 的協定\n", cfg.CookieSecure)
	if !cfg.IsProduction() {
		fmt.Fprintf(out, "  注意              : 非正式環境下會採用開發用的兜底值；正式部署必須啟用 HTTPS\n")
	}
	// 這一條是 L-02（2026-10-27 稽核）的提示層：站上寫著對外是 HTTPS，而 cookie
	// 沒有標 Secure 時，那支 cookie 會在明文連線上送出，而 HSTS 也不會送
	// （見 securityheaders.go：HSTS 的條件就是 CookieSecure）。
	// 刻意只警告而不讓 Validate 失敗：本機開發走 http 時 COOKIE_SECURE 必須是
	// false，把 false 當成致命錯誤會讓開發環境起不來。
	if !cfg.CookieSecure && strings.HasPrefix(strings.ToLower(cfg.PublicBaseURL), "https://") {
		fmt.Fprintf(out, "  警告              : PUBLIC_BASE_URL 是 HTTPS 但 COOKIE_SECURE=false ——"+
			"session cookie 會在明文連線上送出，且不會送 Strict-Transport-Security。"+
			"正式部署請設 COOKIE_SECURE=true\n")
	}
	fmt.Fprintln(out)

	// 2. 網路與路由。這一組錯了的症狀最明顯，但也是最常見的打錯字來源。
	fmt.Fprintf(out, "網路\n")
	fmt.Fprintf(out, "  監聽位址           : %s\n", cfg.ServerPort)
	fmt.Fprintf(out, "  對外根網址         : %s\n", cfg.PublicBaseURL)
	fmt.Fprintf(out, "  允許的來源         : %s\n", strings.Join(cfg.TrustedOrigins, ", "))
	if cfg.TrustedOrigins == nil || len(cfg.TrustedOrigins) == 0 {
		fmt.Fprintf(out, "  警告              : 來源白名單為空 = 所有來源視為可信 = CSRF 防護形同關閉\n")
	}
	// 代理信任的預設值（空）代表「標頭優先」，而那在真的有一道代理擋在後面時
	// 會讓限流與 IP 封鎖都可被單一偽造標頭繞過。因此值得單獨一行。
	//
	// 警告的條件刻意不再是 IsProduction()：那個判斷的依據是 COOKIE_SECURE 與
	// PUBLIC_BASE_URL，而一個「沒有標 Secure cookie、網址寫著 http，但實際被
	// 代理接到公網」的部署（正是 2026-10-27 線上那份的形狀）會被它判成非正式
	// 環境，於是這一行完全不出現。白名單是「有代理就要設」的東西，跟環境名字
	// 無關，所以這裡直接對所有未設定的情況警告。
	if cfg.TrustedProxyCIDRs == "" {
		fmt.Fprintf(out, "  可信任代理位址段   : （未設定 = 採信 X-Forwarded-For）\n")
		fmt.Fprintf(out, "  警告              : 只要有任何代理或公網入口接在這支服務前面，"+
			"未設定 TRUSTED_PROXY_CIDRS 就代表限流與 IP 封鎖能用一個偽造的 X-Forwarded-For 繞過；"+
			"只有「確定沒有任何代理（本機開發直連）」時才可以留空\n")
	} else {
		fmt.Fprintf(out, "  可信任代理位址段   : %s\n", cfg.TrustedProxyCIDRs)
	}
	fmt.Fprintln(out)

	// 3. 限流。刻意逐組印出：它們是四個獨立的額度，站方常常只知道其中一個。
	fmt.Fprintf(out, "限流（每組為獨立額度；超出的部分直接丟棄，不排隊）\n")
	fmt.Fprintf(out, "  內容寫入           : %d 次 / %s\n", cfg.RateLimitRequests, cfg.RateLimitWindow)
	fmt.Fprintf(out, "  圖片上傳           : %d 次 / %s\n", cfg.RateLimitUploadRequests, cfg.RateLimitUploadWindow)
	fmt.Fprintf(out, "  OAuth              : %d 次 / %s\n", cfg.RateLimitAuthRequests, cfg.RateLimitAuthWindow)
	// 讀取額度在這裡也印得出來：它是唯一一組「正常瀏覽也會用到」的額度，
	// 而站方收到「載入更多失敗」的回報時，第一個要看的就是這組有沒有被打滿。
	fmt.Fprintf(out, "  分頁讀取           : %d 次 / %s\n", cfg.RateLimitReadRequests, cfg.RateLimitReadWindow)
	fmt.Fprintln(out)

	// 4. 相依端點。憑證只報「有無」，不報內容。
	fmt.Fprintf(out, "相依端點\n")
	fmt.Fprintf(out, "  MySQL              : %s\n", dbEndpoint(cfg.DbDSN))
	fmt.Fprintf(out, "  連線池             : 開 %d / 閒置 %d / 存活 %s\n",
		cfg.DbMaxOpenConns, cfg.DbMaxIdleConns, cfg.DbConnMaxLifetimeMinutes)
	// 節點編號要在啟動報告裡看得到：多實例部署時它必須每個實例不同，
	// 而寫錯的症狀是「偶爾撞主鍵」，沒有任何日誌會指向設定。
	fmt.Fprintf(out, "  主鍵節點編號       : %d（SNOWFLAKE_NODE_ID）\n", cfg.SnowflakeNodeID)
	fmt.Fprintf(out, "  Redis              : %s (db %d)\n", cfg.RedisAddr, cfg.RedisDB)
	fmt.Fprintf(out, "  檔案伺服器（後台） : %s\n", cfg.FilesServerURL)
	fmt.Fprintf(out, "  檔案伺服器（對外） : %s\n", cfg.FilesServerPublicURL)
	// ES 那一行同時報驗證種類。理由：ES 開了安全性而這裡沒有任何憑證時，
	// 每個請求都會拿到 401，而搜尋會**持續退回 MySQL LIKE** —— 網站看起來
	// 完全正常，只是搜尋品質悄悄變差。這個狀態必須在啟動報告裡看得見。
	esAuthKind := esAuthFrom(cfg).Kind()
	if cfg.ESURL == "" {
		fmt.Fprintf(out, "  Elasticsearch      : %s\n", orNotSet(cfg.ESURL, "未設定 → 搜尋功能不會啟用，會退回 MySQL 的 LIKE 比對"))
	} else {
		fmt.Fprintf(out, "  Elasticsearch      : %s（索引 %s · 驗證 %s）\n", cfg.ESURL, cfg.ESIndex, esAuthKind)
	}
	// Android 推播（FCM HTTP v1）。不連線，只報「設定檔有沒有指到一份讀得到的
	// service account JSON」—— 這個狀態會直接決定推播功能是否啟用，而啟用與否
	// 的症狀是「手機收不到通知」而非任何錯誤，因此必須在啟動報告裡看得見。
	// 內容一律不報（那是憑證）。
	if strings.TrimSpace(cfg.PushFCMServiceAccountFile) == "" {
		fmt.Fprintf(out, "  Android 推播       : %s\n", orNotSet(cfg.PushFCMServiceAccountFile, "未設定 PUSH_FCM_SERVICE_ACCOUNT_FILE → 推播停用（其他功能不受影響）"))
	} else if _, statErr := os.Stat(cfg.PushFCMServiceAccountFile); statErr != nil {
		fmt.Fprintf(out, "  Android 推播       : 設定了 %q 但讀不到（%v）→ 推播停用\n",
			cfg.PushFCMServiceAccountFile, statErr)
	} else {
		fmt.Fprintf(out, "  Android 推播       : 已設定 %q（FCM HTTP v1）\n", cfg.PushFCMServiceAccountFile)
	}
	fmt.Fprintln(out)

	// 5. 憑證。只報有無 —— 見函式檔頭的說明。
	//
	// 刻意「不」對欄位名做 %-Ns 的對齊：Go 的 fmt 依**位元組**計算寬度，而這些
	// 標籤是中文，因此任何以位元組對齊的嘗試都會產生錯位的欄位。改用一個分隔
	// 點「·」讓眼睛有錨點，而不追求機械對齊。
	fmt.Fprintf(out, "憑證（只報有無，不報內容）\n")
	for _, c := range []struct{ name, value string }{
		{"GOOGLE_CLIENT_ID", cfg.GoogleClientID},
		{"GOOGLE_CLIENT_SECRET", cfg.GoogleClientSecret},
		{"GOOGLE_REDIRECT_URL", cfg.GoogleRedirectURL},
		{"FILES_SERVER_TOKEN", cfg.FilesServerToken},
		{"REDIS_PASSWORD", cfg.RedisPassword},
		{"DB_DSN 內含帳密", cfg.DbDSN},
		{"AUTHOR_KEY_SECRET", cfg.AuthorKeySecret},
		{"ES_USERNAME", cfg.ESUsername},
		{"ES_PASSWORD", cfg.ESPassword},
		{"ES_API_KEY", cfg.ESAPIKey},
	} {
		fmt.Fprintf(out, "  %s · %s\n", c.name, present(c.value))
	}
	// 這兩項的關係是「一起才有意義」，因此不只報有無，還要報對不對得上。
	if cfg.GoogleClientID != "" && cfg.GoogleRedirectURL == "" {
		fmt.Fprintf(out, "  警告              : 有 client id 卻沒有回呼網址，登入會以 500 結束\n")
	}
	if cfg.IsProduction() && cfg.FilesServerToken == "" {
		fmt.Fprintf(out, "  警告              : 正式環境未設定 FILES_SERVER_TOKEN —— "+
			"上傳端點會接受任何來源的請求\n")
	}
	// 未設定 AUTHOR_KEY_SECRET 時，對外的作者識別碼仍是未加鹽的 SHA-256(email)：
	// 任何持有候選信箱的人都能離線比對還原作者身分（稽核 F-03）。刻意只警告而不讓
	// Validate 失敗 —— 本機開發與既有部署都還在舊形態，換成 HMAC 是部署者要做的
	// 決定，而且換那把秘密會讓舊的公開連結失效（舊連結仍由 public_key 欄位解析）。
	if cfg.AuthorKeySecret == "" {
		fmt.Fprintf(out, "  警告              : 未設定 AUTHOR_KEY_SECRET —— 對外作者識別碼仍為 SHA-256(email)，"+
			"持有候選信箱者可離線還原作者；設定一把秘密後改為 HMAC\n")
	}
	// ES 的三個驗證欄位是「配對設定」，而每一種不對稱的組合都有不同的症狀，
	// 且全部是靜默的（搜尋只是安靜地退回 MySQL LIKE）。分開報而不是合成一句
	// 「ES 驗證設定有問題」：那一句會讓人回到逐項比對設定檔。
	esAuthProvided := cfg.ESUsername != "" || cfg.ESPassword != "" || cfg.ESAPIKey != ""
	switch {
	case cfg.ESURL == "" && esAuthProvided:
		fmt.Fprintf(out, "  警告              : 有 ES 驗證資訊但 ES_URL 留空 —— 搜尋功能未啟用，這些憑證不會被使用\n")
	case esAuthKind == es.AuthKindBasic && cfg.ESPassword == "":
		fmt.Fprintf(out, "  警告              : 只設了 ES_USERNAME 沒有 ES_PASSWORD —— "+
			"以空密碼送 Basic Auth，ES 會回 401 並讓搜尋退回 MySQL\n")
	case esAuthKind == es.AuthKindNone && esAuthProvided:
		fmt.Fprintf(out, "  警告              : 設了 ES 帳密卻組不成一組 Basic Auth（ES_USERNAME 留空）—— "+
			"不會送出任何驗證標頭\n")
	case esAuthKind == es.AuthKindAPIKey && cfg.ESUsername != "":
		// 不是警告，是事實陳述：兩個都給了的時候採 APIKey（見 es.Auth）。
		// 不印出來的話，部署者會以為送出去的是那一組帳密。
		fmt.Fprintf(out, "  備註              : ES_USERNAME 與 ES_API_KEY 都設了 —— 實際送出的是 API key\n")
	case cfg.ESURL != "" && esAuthKind == es.AuthKindNone:
		fmt.Fprintf(out, "  備註              : ES_URL 已設定但沒有任何驗證資訊，將以無驗證方式連線；"+
			"ES 若啟用了安全性，所有請求會以 401 失敗並讓搜尋退回 MySQL\n")
	}
	fmt.Fprintln(out)

	// 6. 媒體 token。TTL 的「有無」是這份報告裡最重要的一行。
	fmt.Fprintf(out, "媒體存取權杖\n")
	fmt.Fprintf(out, "  Redis key 前綴     : %s\n", cfg.MediaTokenKeyPrefix)
	fmt.Fprintf(out, "  TTL                : %d 秒 · %s\n", cfg.MediaTokenTTLSecs, humanizeSeconds(cfg.MediaTokenTTLSecs))
	if !cfg.MediaTokenTTLExplicit {
		fmt.Fprintf(out, "  來源              : 設定檔未明確設定，採用開發用兜底值\n")
		if cfg.IsProduction() {
			fmt.Fprintf(out, "  錯誤              : 正式環境不接受兜底值，請設定 MEDIA_TOKEN_TTL_SECONDS\n")
		}
	} else {
		fmt.Fprintf(out, "  來源              : 設定檔明確設定\n")
	}
	// 前綴與 session 共用同一個 Redis，因此互相覆蓋是一個靜默的嚴重錯誤。
	if cfg.MediaTokenKeyPrefix == "" || strings.Contains(cfg.MediaTokenKeyPrefix, "session") {
		fmt.Fprintf(out, "  錯誤              : 媒體 token 的前綴不得為空，也不得含 \"session\" —— "+
			"兩種資料共用同一個 Redis，前綴重疊會互相覆寫\n")
	}
	fmt.Fprintln(out)

	// 7. 逾時。這一組是「部署端與程式端必須對齊」的值，因此印出來讓人比對。
	fmt.Fprintf(out, "逾時（必須大於部署端的停止上限，否則排空會被從中途砍掉）\n")
	fmt.Fprintf(out, "  讀取標頭           : %s\n", cfg.ReadHeaderTimeout)
	fmt.Fprintf(out, "  優雅停止排空       : %s\n", cfg.ShutdownTimeout)
	fmt.Fprintln(out)

	// 8. 管理員白名單。列出實際存進去的值（已經過正規化）——
	//    這正是部署者要確認的東西：「我寫的那個信箱，真的在名單裡嗎」。
	fmt.Fprintf(out, "管理員白名單（%d 筆，已去除空白並轉小寫）\n", len(cfg.AllowedAdminEmail))
	if len(cfg.AllowedAdminEmail) == 0 {
		fmt.Fprintf(out, "  （空白）\n")
		fmt.Fprintf(out, "  警告              : 沒有管理員就沒有人能進後台；"+
			"白名單不動是刻意的安全預設值\n")
	}
	sorted := append([]string(nil), cfg.AllowedAdminEmail...)
	sort.Strings(sorted)
	for _, email := range sorted {
		fmt.Fprintf(out, "  - %s\n", email)
	}
	fmt.Fprintln(out)

	// 9. 保留期與站名。這兩組的失效都是靜默的（稽核頁看起來正常、頁面標題
	//    用著預設站名），所以值得各佔一行。
	fmt.Fprintf(out, "資料保留與站名\n")
	fmt.Fprintf(out, "  稽核紀錄保留       : %d 天\n", cfg.AuditRetentionDays)
	fmt.Fprintf(out, "  監控彙總保留       : %d 小時\n", cfg.MonitorRetentionHours)
	fmt.Fprintf(out, "  站名               : %s\n", cfg.ForumName)
	fmt.Fprintf(out, "  標誌短名           : %s\n", cfg.ForumShortName)
	fmt.Fprintln(out)

	// 10. 日誌。
	fmt.Fprintf(out, "日誌\n")
	fmt.Fprintf(out, "  等級 / 格式        : %s / %s\n", cfg.LogLevel, cfg.LogFormat)
	fmt.Fprintf(out, "  輸出檔案           : %s\n", orNotSet(cfg.LogFile, "未設定 → 只輸出到 stdout"))
	// 輪替的兩個值刻意也印出來：它們的失效是**靜默的**（設定成 0 或太小都
	// 不會讓服務啟動失敗，只是日誌檔案在磁碟滿之前會先長到撐滿空間）。
	// 而報告存在的理由就是「回答這個行程會以什麼組態啟動」。
	if cfg.LogMaxSizeMB <= 0 {
		fmt.Fprintf(out, "  輪替上限           : 不輪替（LOG_MAX_SIZE_MB = 0）\n")
	} else {
		fmt.Fprintf(out, "  輪替上限           : %d MB\n", cfg.LogMaxSizeMB)
	}
	fmt.Fprintf(out, "  保留的輪替檔       : %d 檔\n", cfg.LogMaxFiles)
	fmt.Fprintln(out)

	// 11. 軟刪除貼文的保留期。
	//
	// 這一組一定要印：它是全站唯一會**不可逆地刪掉使用者內容**的設定，
	// 而它的失效完全沒有症狀 —— 服務正常啟動、正常回應，只有背景排程會
	// 在 N 天後把軟刪除的貼文（連同留言、按讚、收藏、檢舉與不再被引用的
	// 附圖）硬刪掉。設定成 7 與設定成 90 的差別，在啟動之後就看不到了。
	fmt.Fprintf(out, "資料保留\n")
	fmt.Fprintf(out, "  軟刪除貼文保留     : %d 天（到期後硬刪，之後無法還原）\n", cfg.PostRetentionDays)
	fmt.Fprintln(out)

	// 最後跑一次 Validate —— 上面那些是人可讀的資訊，這一個是機器可判定的結論，
	// 而它的判定標準（含「正式環境不接受 30 天兜底值」）不在上面任何一組裡。
	//
	// 刻意在這裡就把結論與原因印完，而不是讓呼叫端去印：報告是一份要被「從頭
	// 讀到尾」的東西，結論夾在中間或跑到 stderr 都不是好形式。
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(out, "結論：不通過\n\n%v\n\n", err)
		fmt.Fprintf(out, "  這些設定不會讓服務啟動失敗 —— 服務會啟動，但行為是錯的。\n")
		fmt.Fprintf(out, "  請依上面列出的項目修正設定檔後重跑一次。\n")
		return err
	}
	fmt.Fprintf(out, "結論：通過 —— 這個設定檔可以讓服務正常啟動。\n")
	fmt.Fprintf(out, "      （本檢查沒有驗證 MySQL／Redis／檔案伺服器是否連得上；"+
		"那三件事各自有獨立的失敗訊息，症狀不會與設定問題混淆。）\n")
	return nil
}

// dbEndpoint 從 DSN 取出主機與埠，不含帳密。
//
// 刻意不印整個 DSN：它含帳密，而 -check 的輸出經常被貼進 issue 或截圖。
// 手寫解析而不是用 mysql.ParseDSN，是為了讓這個檢查不依賴驅動套件 ——
// 它必須在「設定有問題」的情況下仍然能跑。
func dbEndpoint(dsn string) string {
	if dsn == "" {
		return "（未設定）"
	}
	at := strings.LastIndex(dsn, "@")
	rest := dsn
	if at >= 0 {
		rest = dsn[at+1:]
	}
	// 形如 "tcp(host:port)/dbname?params"
	if open := strings.Index(rest, "("); open >= 0 {
		if closeIdx := strings.Index(rest[open:], ")"); closeIdx > 0 {
			return rest[open+1 : open+closeIdx]
		}
	}
	return "（無法解析 DSN）"
}

// esAuthFrom 從設定檔組出 ES 的驗證資訊。
//
// 刻意只做欄位搬運，「哪一種驗證會真的被採用」一律交給 es.Auth.Kind 判定 ——
// 那條規則（API key 優先於基本帳密）必須只有一個事實來源，否則報告會宣稱
// 送的是 basic 而程式實際送出 apikey，而那種不一致沒有任何症狀。
func esAuthFrom(cfg config.Config) es.Auth {
	return es.Auth{
		Username: cfg.ESUsername,
		Password: cfg.ESPassword,
		APIKey:   cfg.ESAPIKey,
	}
}

// present 把一個值轉成「已設定（長度 N）」或「未設定」。
//
// 刻意連長度都印出：維運需要它來確認「設定檔裡那一行有沒有被讀到」，
// 而長度不足以洩漏內容。
func present(value string) string {
	if value == "" {
		return "未設定"
	}
	return fmt.Sprintf("已設定（%d 個字元）", len(value))
}

// orNotSet 把空字串換成帶說明的文字。
//
// 為什麼不共用一個空白佔位符：ES_URL 與 LOG_FILE 為空時的**後果完全不同** ——
// 一個是搜尋功能不啟用，另一個是日誌只進 stdout。共用一個「（未設定）」會讓
// 讀者以為兩者的嚴重程度相同，而它們不是。
func orNotSet(value, reason string) string {
	if value == "" {
		return "（" + reason + "）"
	}
	return value
}

// humanizeSeconds 把秒數轉成人看得懂的描述。
//
// 刻意特別處理 2592000 這個數字（30 天）：它是開發用兜底值，而它在報告裡
// 最需要被一眼認出來 —— 一個寫著「2592000 秒」的 TTL 很容易被讀者當成一個
// 刻意設定的數字而放過。
func humanizeSeconds(seconds int) string {
	switch {
	case seconds <= 0:
		return "無限期"
	case seconds%86400 == 0 && seconds >= 86400:
		days := seconds / 86400
		if days == 30 {
			return "30 天 —— 這是開發用兜底值，正式環境應設成秒數級"
		}
		return fmt.Sprintf("%d 天", days)
	case seconds%3600 == 0 && seconds >= 3600:
		return fmt.Sprintf("%d 小時", seconds/3600)
	case seconds%60 == 0 && seconds >= 60:
		return fmt.Sprintf("%d 分鐘", seconds/60)
	default:
		return fmt.Sprintf("%d 秒", seconds)
	}
}

// ---------------------------------------------------------------------------
// -healthz：容器健康檢查
// ---------------------------------------------------------------------------

/*
reportHealth 探測 MySQL 與 Redis，兩者都通就回傳 nil。

【為什麼要獨立一個模式，而不是讓 healthcheck 打 /healthz】
那是最直覺的做法，而且它對「服務本身活著」這件事是正確的判斷。但容器的
healthcheck 需要一個**存在於容器內**的指令，而 backend 映像是 distroless
（沒有 shell、沒有 curl）。要讓 healthcheck 走 HTTP 就得放一個 HTTP 探測
工具進去，那要嘛增加一個相依，要嘛寫一支二進位。

把探測交給執行檔本身有兩個好處：零新增相依、而且探測的是「這個行程即將
使用的相依」而不是「某個埠有東西在聽」—— 後者在 port-forward 或 sidecar
存在時會給出錯誤的健康判定。

【探測什麼、不探測什麼】
探測：MySQL（Ping）、Redis（Ping）。
不探測：
  - Elasticsearch —— 它是可選的（ES_URL 留空就是未啟用），而未啟用時把它算
    成不健康會讓一個完全正常的部署永遠顯示 unhealthy。
  - 檔案伺服器 —— 它每次上傳都會用，而「上傳失敗」的診斷訊息遠比 healthcheck
    的結論有價值。把一個非同步的依賴塞進同步的健康檢查只會讓重啟迴圈。
  - 前端靜態檔 —— 那是資產存在性，不是相依服務。

【逾時】
每個探測各自 2 秒，總計最多 4 秒。這個數字必須小於 healthcheck 的 timeout
（compose 裡是 5 秒），否則探測本身還沒結束容器就被判定為 unhealthy —— 而
那會產生一個沒有任何資訊的重啟迴圈。
*/
func reportHealth(path string) error {
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("設定檔不可用：%w", err)
	}

	// 探測本身不需要一個共用的 context：每個探測各自開一個（見下），
	// 因此這裡沒有 ctx 可取消。

	// MySQL。刻意開一個**獨立的**連線而不是重用任何全域狀態：healthcheck 是
	// 另一個行程（Docker 每次探測都重新執行 CMD），它必須能獨立運作。
	if cfg.DbDSN == "" {
		// 沒有 DSN 時不能判斷健康 —— 但也不能因此報 unhealthy：後端理論上
		// 可以在沒有資料庫的情況下啟動（部分功能會失敗）。把這個情況報成
		// 「無法驗證」而不是「不健康」，否則一個純快取式的部署會永遠不健康。
		fmt.Println("[HEALTH] MySQL: 未設定 DSN，跳過探測（無法驗證）")
	} else {
		db, err := sql.Open("mysql", cfg.DbDSN)
		if err != nil {
			return fmt.Errorf("MySQL DSN 無法使用：%w", err)
		}
		// 設定上限，避免 Ping 逾時時連線池無限增長。
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(0)
		// 每個探測各自一個 context：共用一個的話，MySQL 慢下來時會吃掉 Redis
		// 的預算（1.9 秒的 MySQL 會讓 Redis 只剩 0.1 秒，而 Redis 其實完全
		// 正常 —— 症狀是一個沒有任何資訊的 unhealthy）。
		pingCtx, cancelPing := context.WithTimeout(context.Background(), healthProbeTimeout)
		pingErr := db.PingContext(pingCtx)
		cancelPing()
		_ = db.Close()
		if pingErr != nil {
			return fmt.Errorf("MySQL 不可用：%w", pingErr)
		}
		fmt.Println("[HEALTH] MySQL: OK")
	}

	if cfg.RedisAddr == "" {
		fmt.Println("[HEALTH] Redis: 未設定位址，跳過探測（媒體 token 驗證會停用）")
	} else {
		client := redis.NewClient(&redis.Options{
			Addr:     cfg.RedisAddr,
			Password: cfg.RedisPassword,
			DB:       cfg.RedisDB,
		})
		// 與 MySQL 同一個理由：各自一個 context。
		pingCtx, cancelPing := context.WithTimeout(context.Background(), healthProbeTimeout)
		pingErr := client.Ping(pingCtx).Err()
		cancelPing()
		_ = client.Close()
		if pingErr != nil {
			return fmt.Errorf("Redis 不可用：%w", pingErr)
		}
		fmt.Println("[HEALTH] Redis: OK")
	}

	return nil
}

// healthProbeTimeout 是每個相依探測的期限。
//
// 刻意小於 compose healthcheck 的 timeout（5 秒）：探測必須在逾時之前回應，
// 否則結果會是「探測被中斷」而那與「相依不可用」無法區分。
const healthProbeTimeout = 2 * time.Second
