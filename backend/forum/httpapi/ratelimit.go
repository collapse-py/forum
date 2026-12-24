package httpapi

/*
本檔案實作以「每個用戶端 IP 為單位」的記憶體限流，供中介層擋掉過度頻繁的請求。

演算法選擇：滑動視窗日誌（sliding window log）
  - 固定視窗（fixed window）實作最簡單，但存在跨視窗邊界的 2 倍突發：
    視窗結尾打滿 limit、下一秒是新視窗又能再打滿，實際上短時間內可達兩倍。
  - 令牌桶（token bucket）能平滑輸出並允許一定程度的突發，但每個用戶端
    仍需保存浮點狀態，且難以給出「任意連續 window 內不超過 limit 次」這個
    容易向用戶說明、也容易稽核的保證。
  - 本檔案的做法是替每個用戶端保存「最近 window 內各次請求的時間戳」，
    每次請求先剔除 cutoff 之前的紀錄，再看剩餘筆數是否已達 limit。
    優點是判定精確（無邊界突發）、不需要浮點運算；代價是每個用戶端要保存
    最多 limit 筆時間戳。判定本身以環狀佇列實作（見 ringBuffer），
    剔除與追加都是 O(1) 均攤，不再隨 limit 線性成長。
  - 預設 limit 只有 10，因此這個代價在實務上非常小。

資料結構與併發安全
  - hits 是 map[key]*ringBuffer，key 為用戶端識別值，環內的時間戳依時間
    由舊到新排列（head 指向最舊、尚未被覆寫的那一格）。
  - Allow 對同一個 key 做「剔除 → 計數 → 追加」三個步驟，這是一個不可分割的
    讀取‑修改‑寫入。若沒有鎖，兩個同時進來的請求可能都讀到尚未達上限的長度
    而同時被放行，限流就被繞過了。因此 mu 涵蓋整個判定區段。
  - 用 sync.Mutex 而非 RWMutex：每次 Allow 都必然寫入 map，讀鎖帶來不了任何
    好處，反而增加額外成本。
  - 鎖是行程層級的，不跨行程。負載平衡器後面若有 N 個執行個體（例如
    Kubernetes Pod），實際上限會是 limit × N。要做到全站一致就得把計數器
    放進 Redis，但那會讓每個請求多一次網路往返，與本檔案「純記憶體」的
    取捨相反。

記憶體成長的風險與緩解
  - hits 本身若沒有淘汰機制，map 的項目永遠不會被刪除：某個 key 的時間戳會在
    window 過去後被剔除並縮回 0 筆，但「key → 空 slice」這個項目本身還在。
    長時間執行、且持續接觸大量不同來源位址的話（例如公開入口被爬蟲掃過），
    map 會持續成長。這對論壇這類公開入口尤其明顯，因為 clientIP 優先採信
    X-Forwarded-For —— 見 clientIP 內的說明。
  - 緩解方式是 Cleanup：定期掃描並刪除已無資料的項目。它同時把仍然有效的
    環就地剔除過期紀錄，讓 map 的值不會長期停在過期內容上。
  - 由 StartCleanup 以背景 goroutine 定期呼叫；interval 由呼叫端決定，
    通常設為與 window 同級的時間尺度即可（每分鐘掃一次對應一分鐘的視窗）。
  - 殘餘風險：攻擊者若能旋轉來源位址，仍可以在一次掃描間隔內塞入大量新 key。
    這是「掃描式清理」的固有極限，徹底解決需要改用有 TTL 的外部儲存（Redis）。

時鐘
  - Allow 與 Cleanup 都透過 rl.now() 取得當前時間，預設指向 time.Now。
  - 抽出這個欄位（而不是直接呼叫 time.Now）純粹為了測試：限流是「時間往前
    走就會放行」的邏輯，注入假時鐘才能把視窗邊界行為寫成確定性的單元測試，
    不必真的等待一分鐘。setClock 就是為此存在，正式程式碼不應呼叫它。
  - now 與 cutoff 在進鎖之前算好：window 通常很短，這點時間差可忽略，
    而把時間計算留在鎖外能縮短臨界區。

per-client 而不是全域
  - 全域計數器會讓單一來源打光所有人的額度（noisy neighbor），一個惡意或
    誤寫的腳本就能讓整站被擋。
  - 改為 per-client 後，單一用戶端只會影響自己。代價是 key 空間無上限
    （見上），且攻擊者只要輪換來源位址就能重置自己的額度。
  - 已知取捨：以 IP 為 key 代表同一個 NAT／辦公室出口後的所有使用者共享
    一份額度。對「註冊 Google 帳號才能發文」的論壇而言影響有限（正常使用
    不會在分鐘內連續發十篇），因此保留簡單的 IP 維度；真要改以登入身分為
    key，Middleware 需改為接受自訂 key 函式（見 Middleware 的說明）。

掛載位置
  - 限流只套在高成本端點：內容寫入（發文、留言、按讚、檢舉）、圖片上傳
    （會呼叫外部檔案伺服器並在 Redis 建立存取 token）、以及 OAuth 登入跳轉。
  - 讀取端點（GET /api/forum/posts、留言列表、靜態資產）刻意不掛：它們是
    匿名訪客也要能用的公開內容，若一併限流，使用者按「載入更多」就會被擋。
  - 實際掛在哪幾條路由上由 server.go 決定，限流器本身對路由一無所知。
*/

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// RateLimiter 是以滑動視窗日誌為基礎的行程內限流器，欄位語意如下：
//
//	mu     保護 hits 與 allowed/blocked 計數的鎖。鎖定範圍是 Allow 與 Cleanup
//	       中「剔除過期 → 計數 → 追加」的整段，不可只鎖其中一步，否則會出現
//	       同時放行超過上限的情形。
//	hits   用戶端 key 到「最近 window 內各次請求時間戳」的對應，值是一個
//	       ringBuffer：固定容量的環狀佇列，依時間由舊到新排列（tail 指向最舊）。
//	       追加覆寫最舊的格子、剔除只移動 head，兩者在均攤下都是 O(1)，
//	       不會像 slice 版本那樣每次剔除都複製視窗內所有時間戳。
//	       容量按需增長且上限為 limit（見 ringBuffer 的說明）。
//	limit  單一視窗內允許的最大請求數。
//	window 滑動視窗的長度。
//	now    取當前時間的函式，建構後固定指向 time.Now，除非測試以 setClock 換掉。
//	allowed/blocked 允許與被拒絕的累計次數，供監控頁顯示。它們與 hits 共用
//	       同一把鎖而不是用 atomics：允許／阻擋的計數只在 Allow 內發生，而
//	       Allow 本來就必須持有 mu，因此多一對 atomics 只會讓「這兩個數字
//	       與 hits 是否一致」變成一個需要推理的問題。
//
// limit、window 與 now 三個欄位在建構後皆不再變更（setClock 僅限測試使用），
// 可安全地被多個 goroutine 併發讀取。hits、allowed/blocked 與 mu 則由所有
// 存取路徑的鎖保護（ring 的內容也一律在鎖內存取）。
type RateLimiter struct {
	mu      sync.Mutex
	hits    map[string]*ringBuffer
	allowed uint64
	blocked uint64
	limit   int
	window  time.Duration
	now     func() time.Time
	// resolveIP 決定額度的分攤鍵（見 Middleware）。預設是 legacyClientIP 的
	// 「標頭優先」行為，NewServer 會把它換成 Server.clientIP —— 那才是會讀
	// TRUSTED_PROXY_CIDRS 的那一份。
	//
	// 為什麼是欄位而不是 Middleware 的參數：Middleware 是在 Handler 建構路由
	// 時呼叫一次並回傳一個長久存在的閉包，把信任模型放進參數等於讓它「在
	// 建構時被記住」—— 而建構期正是唯一能安全讀取設定的時候。
	// 設值只在建構期發生（NewRateLimiter 之後、服務開始之前），之後不再變更，
	// 因此讀取不需要鎖。
	resolveIP func(r *http.Request) string
}

// LimiterStats 是限流器可供觀察的累計計數。
type LimiterStats struct {
	// Allowed 是本次啟動以來被放行的請求數。
	Allowed uint64
	// Blocked 是本次啟動以來因超出額度而被拒絕（回 429）的請求數。
	Blocked uint64
}

// Stats 回傳目前的累計計數，並以一份快照的形式一次取得兩個值。
//
// 兩個值刻意在同一把鎖內讀出：分開呼叫兩次會得到「可能對不上」的組合
// （允許數已更新、阻擋數還沒），而儀表板上並排顯示的兩個數字必須彼此一致。
func (rl *RateLimiter) Stats() LimiterStats {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return LimiterStats{Allowed: rl.allowed, Blocked: rl.blocked}
}

// Limit 回傳單一視窗內允許的最大請求數。建構後固定不變，可無鎖讀取。
func (rl *RateLimiter) Limit() int {
	return rl.limit
}

// Window 回傳滑動視窗長度。建構後固定不變，可無鎖讀取。
func (rl *RateLimiter) Window() time.Duration {
	return rl.window
}

// TrackedKeys 回傳目前 map 中的 key 數量，並在讀取期間持有 mu。
//
// 存在的理由：StartCleanup 會讓背景 goroutine 與呼叫端同時觸及 hits。
// 測試若直接讀 len(rl.hits) 就是未同步的存取，`go test -race` 會報出資料
// 競爭 —— 而且那不是誤報，是真的競爭。正式程式碼若要觀察限流狀態（例如
// 監控頁的 metrics）也應走這個方法，不要直接碰 hits。
//
// 這個數字是「記憶體裡正在被追蹤的用戶端數」，不是「曾經出現過的使用者數」：
// 已無視窗內紀錄的 key 會被 Cleanup 刪掉，因此它同時也是限流器記憶體佔用
// 的直接指標 —— 這個值一路上升就代表 Cleanup 沒跟上（見檔頭的成長說明）。
func (rl *RateLimiter) TrackedKeys() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.hits)
}

// NewRateLimiter 建立限流器。limit 與 window 若為非正值會被改用預設值
// （10 次 / 1 分鐘），避免設定缺漏或解析失敗時變成「全部放行」或「全部拒絕」
// —— 尤其 limit <= 0 會讓每個請求的計數都 >= limit，等於整站被封鎖。
// 這個函式不做任何 I/O，也不啟動背景 goroutine；定期清理要另外呼叫 StartCleanup。
func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	if limit <= 0 {
		limit = 10
	}
	if window <= 0 {
		window = time.Minute
	}
	return &RateLimiter{
		hits:   make(map[string]*ringBuffer),
		limit:  limit,
		window: window,
		// 明確指定 time.Now 而非留 nil：Allow 與 Cleanup 會無條件呼叫 rl.now()，
		// 留 nil 會在第一個請求就 panic。
		now: time.Now,
		// 預設值刻意保留舊的「標頭優先」行為，讓單獨使用 NewRateLimiter 的
		// 呼叫端（例如測試）不需要知道信任模型的存在。
		resolveIP: func(r *http.Request) string {
			ip, _ := legacyClientIP(r, peerIP(r))
			return ip
		},
	}
}

// SetIPResolver 設定額度的分攤鍵來源。
//
// 只應在 NewRateLimiter 之後、開始服務之前呼叫一次：它是建構期的一次性接線，
// 之後讀取不再需要鎖。傳 nil 會退回預設的「標頭優先」行為。
func (rl *RateLimiter) SetIPResolver(resolve func(r *http.Request) string) {
	if resolve == nil {
		return
	}
	rl.resolveIP = resolve
}

// setClock 替換取時間的函式，只為讓測試能確定性地推進視窗邊界。
// 非測試用途：正式程式碼不應呼叫它，換掉時鐘等於讓限流在真實流量下失效。
func (rl *RateLimiter) setClock(now func() time.Time) {
	rl.now = now
}

// Allow 記錄一次針對 key 的請求，回傳是否允許以及「若被拒絕，還要等多久可以再試」。
//
// 回傳值語意：
//   - allowed 為 true 時，retryAfter 固定為 0（此時呼叫端不應使用它）。
//   - allowed 為 false 時，retryAfter 是距離「視窗內最老一筆記錄滑出」還有的
//     時間，也就是呼叫端最快可以再次嘗試的時刻。它是精確值而非上限估計，
//     因為滑動視窗的判定完全由最老的那筆決定。
//
// 時間複雜度 O(1) 均攤：剔除（advanceRing）與追加（push）都只移動指標、
// 寫一個格子，不再掃描整個視窗（見 ringBuffer 的說明）。
// 副作用：會寫入 hits，必須在持有 mu 的情況下呼叫（此方法自行加鎖）。
func (rl *RateLimiter) Allow(key string) (bool, time.Duration) {
	now := rl.now()
	// cutoff 是「仍算在視窗內」的分界點：以 ts > cutoff 判斷，落在分界點
	// 上的紀錄視為已過期。
	cutoff := now.Add(-rl.window)

	// 整段判定都在鎖內，保證剔除、計數與追加對其他 goroutine 是原子的。
	// defer 而非手動 Unlock：即使日後在這段加入會 panic 的程式碼，鎖仍會釋放。
	rl.mu.Lock()
	defer rl.mu.Unlock()

	ring := rl.hits[key]
	if ring == nil {
		// 環的容量按需增長、上限為 limit，因此 limit 很大（例如 60000）時
		// 不會在第一個請求就配一大塊。
		ring = newRing(rl.limit)
		rl.hits[key] = ring
	}
	ring.advanceRing(cutoff)
	// 達到上限就拒絕。被拒絕的請求不寫入時間戳，因此不會延長封鎖時間 ——
	// 使用者最多等最老的紀錄滑出視窗就可再次通過，不會因持續重試而被
	// 永久鎖住。
	if ring.count >= rl.limit {
		// ring.buf[head] 必然存在：len >= limit 且 limit 至少為 1
		//（NewRateLimiter 已兜底）。留一個防禦性分支只是避免日後有人放寬
		// limit 的下限時在這裡 panic。
		if ring.count == 0 {
			rl.blocked++
			return false, rl.window
		}
		// 最早滑出視窗的時刻 = 最老一筆記錄 + window。減去 now 就是還要等多久。
		// 這個差值恆為正：ring 裡每一筆都滿足 ts.After(cutoff)，
		// 而 cutoff = now - window。
		oldest := ring.buf[ring.head]
		rl.blocked++
		return false, oldest.Add(rl.window).Sub(now)
	}
	// 通過時才追加本次時間戳。
	ring.push(now)
	rl.allowed++
	return true, 0
}

// Cleanup 移除所有已無視窗內紀錄的 key，並就地剔除仍有資料的環裡過期的紀錄。
// 回傳被刪除的項目數，供呼叫端記錄日誌或讓測試斷言。
//
// 之所以需要它：Allow 只會把某個 key 的環剔到空，卻不會把 key 從 map 刪掉。
// 對一個長期運作、面對不斷輪替來源位址的公開入口，這會讓 map 只增不減。
//
// 整段掃描都在鎖內，期間會阻擋所有 Allow。單一 key 的環最多 limit 筆
// （預設 10），因此總成本是 O(len(hits) × limit)；interval 設成與 window
// 同級（一分鐘量級）時，這段停滯遠小於兩次請求之間的自然間隔。
func (rl *RateLimiter) Cleanup() int {
	now := rl.now()
	cutoff := now.Add(-rl.window)

	rl.mu.Lock()
	defer rl.mu.Unlock()

	removed := 0
	// 迭代中刪除 map 的項目是 Go 明文允許的：被刪掉的 key 不會再被後續迭代
	// 取出，因此不需要另外收集要刪的清單。
	for key, ring := range rl.hits {
		ring.advanceRing(cutoff)
		if ring.count == 0 {
			delete(rl.hits, key)
			removed++
		}
	}
	return removed
}

// ringBuffer 是滑動視窗日誌的環狀佇列（circular queue）實作：
// buf 是底層陣列，head 指向「最舊且仍未被覆寫」的那一格，len 是目前有效的
// 時間戳數，max 是容量上限（= RateLimiter.limit，見下）。元素依寫入順序排列
// （時間單調遞增），因此最舊的一筆恆在 buf[head]，覆寫 head 即淘汰最舊的紀錄。
//
// 為什麼不用 slice：slice 版的剔除（pruneExpired）每次請求都複製視窗內所有
// 時間戳，是 O(limit) 的鎖內工作；limit 大時（讀取限流可設到 60000）高 QPS
// 下會在鎖裡做大量搬移。環的剔除與追加都只移動指標、寫一個格子，
// 均攤 O(1)，且底層陣列只在按需增長時重新配置。
//
// 容量策略：newRing 不依 limit 預先配置（limit 可能很大，而冷啟動時視窗內
// 通常只有少數幾筆），而是由小容量按需增長 —— 每次擴為兩倍，但以 limit 封頂，
// 因此 limit 很大時記憶體仍隨「實際使用量」而非 limit 成長。環滿（len == max）
// 時 push 直接覆寫 head（最舊的一筆被新一筆取代）；呼叫端保證只在
// len < limit 時 push，因此覆寫一次最多發生一格。
//
// 併發安全：與 RateLimiter 的其餘欄位相同，一律在 mu 之下存取，環本身不帶鎖。
type ringBuffer struct {
	buf   []time.Time
	head  int
	count int
	max   int
}

// ringInitialCapacity 是新環的起始容量。取 4 而不是 1：讓最開始的幾次請求
// 不用立刻增長；固定取小而不依 limit 配置，則是讓 limit 很大時記憶體跟隨
// 實際使用量成長（見 ringBuffer 的容量策略）。
const ringInitialCapacity = 4

// newRing 建立一個空環，max 為容量上限（呼叫端傳 RateLimiter.limit）。
// 底層陣列延遲到第一次 push 時才配置：冷啟動不付出配置成本。
func newRing(max int) *ringBuffer {
	return &ringBuffer{max: max}
}

// push 追加一個時間戳。呼叫端必須先 advanceRing 且保證 count < max。
func (r *ringBuffer) push(ts time.Time) {
	if r.buf == nil {
		initial := ringInitialCapacity
		if initial > r.max {
			initial = r.max
		}
		if initial < 1 {
			initial = 1
		}
		r.buf = make([]time.Time, initial)
	}
	if r.count == len(r.buf) {
		if len(r.buf) < r.max {
			r.grow()
		} else {
			r.buf[r.head] = ts
			r.head = (r.head + 1) % len(r.buf)
			return
		}
	}
	tail := (r.head + r.count) % len(r.buf)
	r.buf[tail] = ts
	r.count++
}

// grow 把底層陣列容量加倍，以 max 封頂：min(目前容量 × 2, max)。
// 既有的元素依新舊順序搬進新的陣列，head 恆為 0。
func (r *ringBuffer) grow() {
	want := len(r.buf) * 2
	if want > r.max {
		want = r.max
	}
	if want < 1 {
		want = 1
	}
	next := make([]time.Time, want)
	for i := 0; i < r.count; i++ {
		next[i] = r.buf[(r.head+i)%len(r.buf)]
	}
	r.buf = next
	r.head = 0
}

// advanceRing 把 head 之前所有不晚於 cutoff 的紀錄剔除。
func (r *ringBuffer) advanceRing(cutoff time.Time) {
	for r.count > 0 && !r.buf[r.head].After(cutoff) {
		r.buf[r.head] = time.Time{}
		r.head = (r.head + 1) % len(r.buf)
		r.count--
	}
	if r.count == 0 {
		r.head = 0
	}
}

// StartCleanup 以背景 goroutine 定期呼叫 Cleanup，直到 ctx 被取消。
//
// 為什麼用 ctx 而非單純的 time.Ticker：main 的優雅停止流程（shutdown.go）
// 只取消一個 context，這裡因此能在停止時自動退出，不必修改 httpapi 套件。
//
// interval <= 0 時退回一分鐘。這個函式立刻返回，不會阻塞呼叫端；
// ctx 已取消時它直接返回而不啟動 goroutine，避免關閉流程中反而多一個
// 永遠不會退出的執行緒。
func (rl *RateLimiter) StartCleanup(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	if ctx.Err() != nil {
		return
	}
	go func() {
		// defer ticker.Stop() 而非在 select 各分支個別呼叫：無論從哪一條路徑
		// 離開迴圈，ticker 都一定被釋放。
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rl.Cleanup()
			}
		}
	}()
}

// pruneExpired 就地剔除 times 中不晚於 cutoff 的紀錄，回傳保留下來的前綴切片。
//
// 「就地」是重點：kept 與 times 共用同一個底層陣列，只是把要留的元素搬到前面
// 並把長度縮短，因此不會配置新 slice。這是安全的，因為呼叫端（Allow、Cleanup）
// 都在持有 mu 的情況下呼叫它，且元素只往前搬、不會被讀到尚未寫好的位置。
//
// 之所以獨立成函式：Allow 與 Cleanup 都需要這段完全相同的邏輯，複製兩份
// 只會讓未來修正其中一份時漏掉另一份。
func pruneExpired(times []time.Time, cutoff time.Time) []time.Time {
	kept := times[:0]
	// 由舊到新掃描，剔除所有早於 cutoff 的紀錄。時間戳本來就是遞增的，
	// 理論上可在遇到第一筆過期時就 break，但此處保留完整掃描以確保健壯。
	for _, ts := range times {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	return kept
}

// Middleware 是限流用的中介層：來源超出額度時以 429 拒絕且不呼叫 next。
//
// key 採 resolveIP（見 RateLimiter 的說明）：它是「一個 IP 一份額度」的分攤單位，
// 而「哪裡才是這個 IP」是一個信任模型問題，不是一個字串問題。
// 若日後要改成以登入身分為 key（例如放寬 NAT 共用出口的額度），把 resolveIP
// 換成一個接受 *http.Request 的函式即可，Allow 本身對 key 的語意完全不敏感。
func (rl *RateLimiter) Middleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 以用戶端 IP 作為額度的分攤單位，理由見檔頭的 per-client 說明。
		key := rl.resolveIP(r)
		allowed, retryAfter := rl.Allow(key)
		if !allowed {
			// Retry-After（RFC 9110 §10.2.3）告知用戶端多久後可以再試，
			// 讓遵循標準的爬蟲與瀏覽器擴充套件能自動退避，而不是反覆重試
			// 讓封鎖持續延長。
			// 向上取整到整秒：該表頭的 delta-seconds 形式只接受整數，直接
			// 取整會讓宣告的等待時間比實際短到不足一秒。前面的 +1s-1ns 與
			// 後面的 /1s 都是整數運算，不經浮點，因此不會有四捨五入誤差。
			seconds := int((retryAfter + time.Second - 1) / time.Second)
			// 下限保護：Allow 在理論上保證 retryAfter > 0，但若時鐘被設成
			// 單調遞減的自訂來源（測試常見），取整後仍可能得到 0。宣告
			// Retry-After: 0 等於叫客戶端立刻重試，會讓 429 變成忙迴圈。
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			// 429 沿用 writeError，讓前端拿到與其他錯誤一致的結構。
			writeError(w, http.StatusTooManyRequests, "too many requests")
			return
		}
		next(w, r)
	}
}

// clientIPDetail 決定限流計數用的用戶端識別值，並一併回報它是從哪裡來的。
//
// 信任模型與為什麼要一份設定檔，見 trustedproxy.go。回傳的 source 讓呼叫端
// （每 IP 監控）能把這個假設暴露出來。
//
// 回傳的 source 給「每 IP 監控」使用，讓介面能標示這個位址的可信度（xff /
// real-ip / peer）。刻意不讓 clientIP 回傳兩個值：那個函式被三個地方當成單值
// 純函式使用（Middleware、withBlocklistHandler、限流統計），為了它們多寫一次
// `_, _ :=` 會讓「取得來源」變成一個比實際需要更麻煩的呼叫。
//
// 這裡刻意是方法而不是自由函式：信任模型是 Server 的設定（TRUSTED_PROXY_CIDRS），
// 而把它做成參數會讓每個呼叫端都要記得傳，且漏傳時默默退回不安全模式 ——
// 那正是要消除的失敗模式。
func (s *Server) clientIPDetail(r *http.Request) (string, string) {
	return resolveClientIP(r, s.trustedProxies)
}

// clientIP 只取用戶端識別值，等同 clientIPDetail 的第一個回傳值。
func (s *Server) clientIP(r *http.Request) string {
	ip, _ := s.clientIPDetail(r)
	return ip
}

// splitComma 以逗號切分表頭值，只保留非空片段。
// 自行實作而非使用 strings.Split：後者會配置包含所有片段（含空字串）的
// 切片，而這裡只用到第一項，逐一掃描即可，省下配置與垃圾。
func splitComma(s string) []string {
	// cap 2 是對「代理層數」的猜測；XFF 片段更多時切片會自動擴充。
	parts := make([]string, 0, 2)
	start := 0
	// 迴圈條件用 i <= len(s) 而非 <，讓 i == len(s) 的情況（字串結尾剛好是
	// 逗號，或沒有尾端逗號的最後一段）也能被處理到。
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			part := trimSpace(s[start:i])
			// 略過空片段，因此 "a,,b" 得到 2 項而不是 3 項。
			if part != "" {
				parts = append(parts, part)
			}
			// 跳過逗號本身，讓下一段從 i + 1 開始。
			start = i + 1
		}
	}
	return parts
}

// trimSpace 去除字串兩端與中間的空白（僅限半形空格與水平 tab）。
// 不用 strings.TrimSpace：後者依 Unicode 規範還會處理 \n、\r、\v、\f 等
// 空白字元並逐字元解碼，而表頭值在實務上只會有空格與 tab，逐位元組處理
// 既正確又省事。兩端各用一個迴圈，條件都先檢查長度以免空字串出錯。
func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}

// lastIndexByte 從字串結尾往前找出最後一個符合的位元組位置，找不到回傳 -1。
// 以位元組而非字元為單位，不需處理 UTF-8；呼叫端依 -1 這個慣例決定是否
// 保留原字串。
func lastIndexByte(s string, c byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == c {
			return i
		}
	}
	return -1
}
