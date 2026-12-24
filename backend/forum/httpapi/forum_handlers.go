/*
本檔案是論壇「一般使用者端」的 HTTP 處理層，只負責公開 API 與前端頁面的組版；
管理員後台的路由在 forum_admin_handlers.go 與 user_admin_handlers.go，
路由註冊、登入與停權中介層在 server.go，共用回應輔助函式在 response.go，
Origin 檢查在 csrf.go。

一、HTTP 路由對照（註冊於 server.go 的 Handler()）

	GET  /api/forum/posts                     -> listForumPosts          列出文章（分頁）
	POST /api/forum/posts                     -> createForumPost         建立文章
	POST /api/forum/images                    -> handleForumImageUpload  上傳附圖並轉發檔案伺服器
	POST /api/forum/image-tokens/release      -> handleForumImageTokensRelease 釋放圖片存取 token
	GET  /api/forum/posts/{id}                -> handleForumPostDetail   單篇文章（永久連結頁）
	PUT  /api/forum/posts/{id}                -> handleForumPostUpdate   編輯本人貼文本文
	DELETE /api/forum/posts/{id}              -> handleForumPostDelete   軟刪除本人貼文（deleted_at，資料保留）
	*    /api/forum/posts/{id}/comments       -> handleForumComments     留言列表／新增留言
	PUT  /api/forum/posts/{id}/comments/{cid} -> handleForumCommentUpdate 編輯本人留言
	DELETE /api/forum/posts/{id}/comments/{cid} -> handleForumCommentDelete 刪除本人留言
	*    /api/forum/posts/{id}/comments/{cid}/report -> handleForumReport(targetType="comment")
	POST /api/forum/posts/{id}/like           -> handleForumPostLike     按讚／取消按讚（切換）
	POST /api/forum/posts/{id}/report         -> handleForumReport(targetType="post")
	GET  /api/forum/public-profile?key=       -> handleForumPublicProfile 依 publicKey 讀取公開資料
	GET  /api/forum/public-posts?user=        -> handleForumPublicPosts 依 publicKey 讀取該使用者的貼文分頁
	GET|PUT /api/forum/profile                -> handleForumProfile      讀取／更新自己的資料
	GET  /api/forum/my-posts                  -> handleForumMyPosts      讀取自己的貼文分頁
	GET|POST /api/forum/follows               -> listForumFollows / toggleForumFollow 追蹤清單與切換
	GET  /api/forum/following/posts           -> handleForumFollowingPosts 追蹤者的貼文動態
	GET|POST /api/forum/notifications         -> handleForumNotifications 我的通知／標記已讀
	GET  /api/forum/notifications/unread-count -> handleForumNotificationUnreadCount 未讀數
	GET  /forum/login                         -> handleForumLoginPage    登入頁殼
	GET  /forum, /forum/new,
	     /forum/profile, /forum/others-profile,
	     /forum/following, /forum/notifications -> handleForumPage         論壇前端 SPA 殼

子資源（comments / like / report）都掛在同一個 /api/forum/posts/ 註冊點上，

	由 handleForumPostAction 依路徑後綴分派，詳見該函式說明。
	追蹤的兩個端點在 forum_follow_handlers.go，不在本檔案。

	/forum/following 沒有另註冊路由：它落在 server.go 的 /forum/ 子樹樣式上，
	而那條路由掛了 requireLogin，因此未登入者會先被導去登入頁。

	/forum/post/{id}（永久連結頁）同樣落在 /forum/ 子樹，但 server.go 另外註冊了
	一條公開的 /forum/post/ —— 它掛 requireLogin，而永久連結是給「收到連結的
	人」看的，要求對方先登入等於讓這條連結對匿名訪客失效。

二、資料表依賴

	    forum_posts                文章主檔（image_url 只存檔名，完整網址由應用層組成；
	                               deleted_at 非 NULL 代表已軟刪除，任何讀取端都看不到）
	forum_post_likes           按讚，主鍵 (post_id, author_email)，天然去重
	forum_post_comments        留言，無外鍵，需自行檢查父文章存在
	forum_reports              檢舉，唯一鍵 (reporter_email, target_type, target_id)
	forum_profiles             暱稱、簡介與頭像，主鍵 author_email、public_key 有索引
	forum_follows              追蹤，主鍵 (follower_email, target_email)（在 forum_follow_handlers.go）
	forum_user_tags /
	forum_user_tag_assignments 使用者標籤（由管理員指派），僅在文章列表回傳
	forum_users                帳號狀態；停權檢查由 server.go 的 requireLogin 執行，本檔案不查

三、關鍵設計決策
 1. 權限分層：登入與停權判定放在中介層（requireLogin / requireLoginForWrite），
    本檔案在每個 handler 開頭再做一次輕量檢查，屬縱深防禦，避免日後有人
    註冊新路由時漏掉中介層就意外開放寫入。
 2. 縱深防禦不取代 Origin 檢查：所有會改動資料的分支都另外呼叫 isTrustedOrigin，
    因為中介層的判斷依據是 session cookie，而 cookie 會隨跨站表單 POST 一起送出。
 3. 個資不外洩：email 永不出現在回應中，對外一律以 forumAuthorKey（部署秘密的
    HMAC；未設定秘密時為 email 的 SHA-256 十六進位，見 DeriveAuthorKey）代表身分，
    顯示名稱則取暱稱或隨機匿名代號。
 4. 圖片不落地論壇服務：檔案交給獨立的檔案伺服器，論壇只保存它的檔名；
    完整網址在回應時才以 FILES_SERVER_PUBLIC_URL 組出，資料庫不存環境相關資訊。
    讀取圖片需要短效 token，token 存在 Redis，由本服務簽發、也由本服務刪除。
 5. 分頁採 OFFSET + hasMore 推測而非游標分頁，因為論壇貼文是 append-only 且
    會持續有新文插入，游標分頁在此情境反而容易漏讀；代價見 listForumPosts 說明。
 6. 只有「讀取狀態再寫入」的切換需要交易（按讚、追蹤），其餘寫入都是單一語句，
    額外開交易只增加往返次數。
 7. 所有 DB 錯誤都先寫入 logger，再對外回傳固定的通用訊息，避免把 SQL 與
    schema 細節洩漏給使用者。
 8. 貼文的刪除是軟刪除（UPDATE forum_posts.deleted_at，見 MigrateMySQL 第 30 步）：
    「刪除」的對外語意是這篇不再出現，而不是這一列從資料庫消失。本檔的每一條
    貼文讀取路徑都因此帶著 deleted_at IS NULL，而這條過濾由 loadForumPosts 統一
    組裝（見 forumPostVisible），不讓個別呼叫端各自記得。留言的子資源（列表、
    編輯、刪除）同樣以母文章的可見性把關（forumPostVisibleByID，或在寫入語句
    裡以 EXISTS 帶上同一個條件）—— 否則刪除只做到「從頁面藏起來」，留言仍會
    沿著 /comments 這個再也沒有人會去的端點繼續被讀到。

四、已知限制（刻意保留，非本檔文件可自行修正）
  - 本檔文件**每一條會改動資料的端點都已掛限流**（掛載點在 server.go 的
    Handler()，說明見該處的「限流的四個要點」）：/api/forum/posts、
    /api/forum/posts/{id}... 掛 write 額度，/api/forum/images 與
    /api/forum/image-tokens/release 掛 upload 額度，/api/forum/profile 與
    /api/forum/follows 掛 write 額度。唯一在此範圍內卻**刻意不限流**的是
    /api/forum/public-profile 與 /api/forum/public-posts —— 它們是設計給
    未登入訪客看的唯讀查詢，限流會直接擋掉正常瀏覽（理由見 server.go 的註解）。
    /api/forum/my-posts 同樣刻意不限流，但理由不同：它掛在 requireLogin 之後，
    匿名訪客本來就進不來，因此「限流 GET 的前提」不成立（與
    /api/forum/following/posts 同一組判斷）。
    限流用量本身由設定檔控制（見上方 Server 的三個限流器欄位），因此本檔文件
    不得假設任何固定的額度數值。
  - MySQL schema 未定義外鍵，父資源存在性一律以 SELECT COUNT(*) 檢查，
    交易隔離層級為預設的 REPEATABLE READ，理論上仍可能出現競態（見 handleForumPostLike）。
*/
package httpapi

import (
	"context"
	"crypto/hmac"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"forum/forum/idgen"
	"forum/forum/logger"

	"github.com/go-sql-driver/mysql"
)

// forumPost 是文章列表與建立文章回應共用的傳輸物件。
//
// 隱私設計：Author 是「顯示名稱」而非 email，AuthorKey 是 email 派生的公開識別碼
// （forumAuthorKey，見 DeriveAuthorKey），前端以 AuthorKey 當 React/Vue 的 key，
// 並以它呼叫 /api/forum/public-profile，這樣公開 API 全程不需要也不會洩漏 email。
//
// 欄位說明（註解刻意置於型別之外，避免打斷欄位原本的欄位對齊排版）：
//
//	ID           對應 forum_posts.id，由應用層的雪花演算法產生。
//	Author       顯示名稱：優先取 forum_profiles.nickname，取不到則為隨機匿名代號。
//	AuthorKey    forumAuthorKey(email) 的結果，長度固定 64 個十六進位字元。
//	AuthorTags   管理員指派的標籤；未指派時為空切片，因 omitempty 而省略欄位。
//	Content      貼文本文，伺服器端已 TrimSpace 且限制在 10000 個 rune 以內。
//	CreatedAt    直接對應 forum_posts.created_at，時區格式化交給前端。
//	LikeCount    該文的按讚總數，由 SQL 的相關子查詢即時 COUNT 而非快取欄位。
//	Liked        「目前這個請求的登入者」是否已按讚；未登入時恆為 false。
//	Bookmarked   「目前這個請求的登入者」是否已收藏；未登入時恆為 false。
//	             與 Liked 同一個契約（恆送出，讓前端不必區分「沒有這個欄位」
//	             與「未收藏」）。
//	CommentCount 留言總數；刻意同時回傳，讓前端未展開留言時就能顯示數字，
//	              避免為了顯示計數而額外請求一次留言列表。
//	ImageURL     由庫中檔名組出的公開網址（已附加 token）；無圖時為空字串，
//	             因 omitempty 而省略。
//	AuthorAvatar 作者的頭像網址（同樣是「庫中檔名 + token」現組出來的值）。
//	             沒有頭像時為空字串而省略，前端因此退回顯示暱稱首字 ——
//	             與「這張卡沒有附圖」是同一種「省略即沒有」的契約。
//	Pinned       是否為管理員置頂。省略未置頂的（false + omitempty）而不是恆
//	             送出 false，讓「一般的貼文」在 JSON 裡沒有這個欄位 —— 那是
//	             佔多數的情況，不該讓它們的每筆回應都多一個欄位。
//	Edited       作者是否曾經編輯過這一篇。與 Pinned 同一個省略理由，且省略
//	             的那一種是「從未被編輯」—— 那是這個欄位在沒有編輯功能之前的
//	             全部內容，因此「看不到這個欄位」與「看到 true」都不需要
//	             任何額外說明。
//	Category     所屬的分類（id / slug / name）。未分類時整個欄位省略，理由
//	             同 Pinned 與 Edited：未分類是這個欄位在沒有分類功能之前的
//	             全部內容，也是目前多數貼文的狀態。
//	RepostCount  轉發總數，與 LikeCount 一樣由相關子查詢即時 COUNT。
//	Reposted     「目前這個請求的登入者」是否已轉發；未登入時恆為 false。
//	QuotedPost   被引用的貼文（最小欄位集合）；未引用或被引用者已刪除時省略。
type forumPost struct {
	ID           int64     `json:"id"`
	Author       string    `json:"author"`
	AuthorKey    string    `json:"authorKey"`
	AuthorTags   []string  `json:"authorTags,omitempty"`
	AuthorAvatar string    `json:"authorAvatar,omitempty"`
	Content      string    `json:"content"`
	CreatedAt    time.Time `json:"createdAt"`
	LikeCount    int       `json:"likeCount"`
	Liked        bool      `json:"liked"`
	Bookmarked   bool      `json:"bookmarked"`
	RepostCount  int       `json:"repostCount"`
	Reposted     bool      `json:"reposted"`
	Pinned       bool      `json:"pinned,omitempty"`
	Edited       bool      `json:"edited,omitempty"`
	CommentCount int       `json:"commentCount"`
	ImageURL     string    `json:"imageUrl,omitempty"`
	ImageURLs    []string  `json:"imageUrls,omitempty"`
	// Category  所屬分類；未分類（category_id = 0）時省略。
	//
	// 用指標 + omitempty 而不是「恆定送出的零值物件」：未分類是多數貼文的狀態，
	// 而那一筆回應裡沒有任何欄位需要它。送出 `category: {id: 0}` 會讓前端必須
	// 判斷「id 為 0 代表沒有分類」這個只有後端知道的約定。
	Category *forumPostCategory `json:"category,omitempty"`
	// QuotedPost 是引用貼文時內嵌的被引用內容。刻意用另一個型別而不是遞迴
	// 的 forumPost：引用只顯示作者、時間、文字與首圖，不需要按讚數、留言數、
	// 引用巢狀（避免 JSON 無限遞迴），也不含任何 email。
	QuotedPost *forumQuotedPost `json:"quotedPost,omitempty"`
	// authorEmail 是 scanForumPostRow 暫存的原始 author_email（庫值）：呼叫端
	// 以它算 AuthorKey 與批次查標籤，Author 欄位對外只能放顯示名稱。不帶 json
	// 標籤 —— 未匯出的欄位不會進 JSON，email 因此不會外洩到回應裡。
	authorEmail string
	// quotedPostID 是庫值 quoted_post_id（0 = 無引用），供 loadForumPosts
	// 批次補上 QuotedPost；不進 JSON。
	quotedPostID int64
}

// forumQuotedPost 是貼文回應裡內嵌的被引用貼文摘要。
//
// 刻意不包含 authorEmail、likeCount、commentCount 等欄位：引用卡片只需要
// 回答「這篇在引用誰、說了什麼」，而公開 API 永遠不輸出 email。
type forumQuotedPost struct {
	ID           int64     `json:"id"`
	Author       string    `json:"author"`
	AuthorKey    string    `json:"authorKey"`
	AuthorAvatar string    `json:"authorAvatar,omitempty"`
	Content      string    `json:"content"`
	CreatedAt    time.Time `json:"createdAt"`
	ImageURL     string    `json:"imageUrl,omitempty"`
}

// forumPostCategory 是貼文回應裡內嵌的分類。
//
// 只帶三個欄位（id / slug / name），不帶 description 與 sort_order：這是本張卡片
// 要用的最小集合 —— id 給前端組連結、slug 組網址、name 顯示。把整份 forumCategory
// 塞進每一篇貼文，等於讓「首頁有 25 篇貼文」變成 25 份重複的分類說明文字。
//
// 它是獨立型別而不是沿用 forumCategory：後者帶 postCount，而這個數字在卡片上
// 沒有意義（每一列都顯示「這一區有幾篇」是 25 次同樣的強調）。共用一個型別會讓
// 「少填一個欄位」變成 TypeError 以外的東西 —— 一個恆為 0 的 postCount。
type forumPostCategory struct {
	ID   int64  `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// forumComment 是留言列表與新增留言回應共用的傳輸物件。
// 欄位刻意比 forumPost 少：留言不顯示標籤，也不回傳按讚狀態。
//
//	ID        對應 forum_post_comments.id。
//	Author    顯示名稱，語意與 forumPost.Author 相同。
//	AuthorKey email 派生的公開識別碼（forumAuthorKey），供前端作為穩定識別碼。
//	AuthorAvatar 作者的頭像網址；語意與 forumPost.AuthorAvatar 相同（無頭像時省略）。
//	Content   留言本文，已 TrimSpace 且限制在 2000 個 rune 以內。
//	CreatedAt 對應 forum_post_comments.created_at；列表以它遞增排序。
//	Edited    作者是否曾經編輯過這一則（語意與 forumPost.Edited 相同）。
//	ParentID  所回覆的留言 id；0 代表直接貼在文章下的第一層（語意與
//	          forum_post_comments.parent_id 的 0 相同）。省略 0 而不是讓每一個
//	          第一層留言都帶一個 parentId:0 —— 那會是多數列。
//	Depth     層級，1..forumCommentMaxDepth（見該常數）。刻意一定送出而不是省略：
//	          前端要靠它決定「這一則還能不能被回覆」，而「省略」與「第一層」在
//	          這裡無法區分 —— 第一層正是那個不出現的值。
type forumComment struct {
	ID           int64     `json:"id"`
	Author       string    `json:"author"`
	AuthorKey    string    `json:"authorKey"`
	AuthorAvatar string    `json:"authorAvatar,omitempty"`
	Content      string    `json:"content"`
	CreatedAt    time.Time `json:"createdAt"`
	Edited       bool      `json:"edited,omitempty"`
	ParentID     int64     `json:"parentId,omitempty"`
	Depth        int       `json:"depth"`
}

// forumCommentMaxDepth 是留言的層級上限（第一層留言本身算第 1 層）。
//
// 三層的結構是：貼文 → 留言（1）→ 回覆留言（2）→ 回覆回覆（3）。第三層不能再被
// 回覆，因此這個數字同時就是「這個站允許的討論深度」。
//
// 它與 schema 的關係只有一條：forum_post_comments.depth 由應用層寫入（父留言的
// depth + 1），沒有 CHECK 約束，唯一的執行點是 handleForumComments 的 POST 分支。
// 把上限放在常數而不是讓 SQL、handler 與介面各寫一個 3，是因為「層級上限改成四
// 層」這種決定應該只需要改一個地方。
const forumCommentMaxDepth = 3

// createForumCommentRequest 是 POST /api/forum/posts/{id}/comments 的請求主體。
//
//	Content  去除前後空白後必須為 1 至 2000 個 rune，驗證規則在 handler 內。
//	ParentID 所回覆的留言 id；0 或省略代表第一層留言。非 0 時該留言必須屬於同一篇
//	          貼文，且層級必須還沒到上限（見 handler 的 404 / 400 分支）。
type createForumCommentRequest struct {
	Content  string `json:"content"`
	ParentID int64  `json:"parentId"`
}

// updateForumCommentRequest 是 PUT /api/forum/posts/{id}/comments/{cid} 的請求主體。
//
// 欄位與 createForumCommentRequest 完全相同，但刻意不共用同一個型別：建立與
// 修改是兩條路由、兩種授權檢查（日後可能分歧），共用一個型別會讓「新增時
// 多了某個欄位」不知不覺地也出現在修改路徑上。
type updateForumCommentRequest struct {
	Content string `json:"content"`
}

// updateForumPostRequest 是 PUT /api/forum/posts/{id} 的請求主體。
//
//	Content  去除前後空白後必須為 1 至 10000 個 rune，驗證規則與 createForumPost
//	         相同（見 handleForumPostUpdate）。
//	ImageURL 附圖的三態（指標區分「沒送」與「送空字串」，這正是它是指標而不是
//	         字串的原因）：
//	           nil    = 不改變目前的附圖；
//	           ""     = 移除附圖（舊檔在更新成功後回收，見 releaseForumImage）；
//	           其他值 = 換成這張圖（先過 forumFileAttachable 的所有權檢查）。
//
//	CategoryID 分類的三態，與 ImageURL 同構但第三個值不同：
//	           nil = 不改變所屬分類；
//	           0   = 移到未分類；
//	           其他值 = 移到這個分類（必須存在，否則回 400）。
//	         「0」在這裡是一個有意義的值，因此不能像 ImageURL 那樣用空字串表達 ——
//	         而指標正是讓「沒送」與「送到 0」成為兩個不同狀態的那個機制。
//
//	         JSON 的 null 與省略欄位都會解成 nil，兩者同義：不變更（與 ImageURL
//	         同一個規則）。
type updateForumPostRequest struct {
	Content    string    `json:"content"`
	ImageURL   *string   `json:"imageUrl"`
	ImageURLs  *[]string `json:"imageUrls"`
	CategoryID *int64    `json:"categoryId"`
}

// createForumPostRequest 是 POST /api/forum/posts 的請求主體。
//
//	Content  去除前後空白後必須為 1 至 10000 個 rune。
//	ImageURL 為 /api/forum/images 上傳後回傳的網址；寫入前只做 TrimSpace
//	         並取出檔名，取不到就回 400（不接受第三方網址，見 createForumPost）。
//	CategoryID 所屬的分類；0 或省略代表未分類。非 0 時該分類必須存在，否則回
//	         400 —— 與附圖同一個原則：寫入當下就擋掉不可能正確的值，而不是
//	         存進去之後讓某一頁少顯示一篇貼文。
type createForumPostRequest struct {
	Content      string   `json:"content"`
	ImageURL     string   `json:"imageUrl"`
	ImageURLs    []string `json:"imageUrls"`
	CategoryID   int64    `json:"categoryId"`
	QuotedPostID int64    `json:"quotedPostId"`
}

// forumReportRequest 是檢舉端點的請求主體，post 與 comment 共用。
//
//	Reason 去除前後空白後長度須介於 1 至 500 個 rune，
//	       上限與 forum_reports.reason VARCHAR(500) 的字元語意一致。
type forumReportRequest struct {
	Reason string `json:"reason"`
}

// forumProfileRequest 是 PUT /api/forum/profile 的請求主體。
//
//	Nickname  去除前後空白後須為 1 至 30 個 rune；
//	          forum_profiles.nickname 有 UNIQUE 索引 uq_forum_profiles_nickname，撞名會回 409。
//	Bio       可為空字串，非空時不得超過 500 個 rune。
//	AvatarURL 為 /api/forum/images 上傳後回傳的網址；可為空字串代表「移除頭像」。
//	          與 Bio 同樣是「整份覆寫」語意 —— 省略這個欄位等同送空字串，
//	          因此呼叫端每次都要把自己現在的頭像一起送回來（前端 ProfilePage
//	          正是這麼做）。這與 Bio 的既有契約一致，而不是新的特殊規則。
//
// 換頭像的副作用：被替換掉的舊圖檔會由 handleForumProfile 在更新成功後嘗試
// 回收（releaseForumImage：只在沒有人再引用它時才真的刪除）。使用者也可以
// 用 POST /api/forum/images/delete 主動刪除自己上傳、且未被引用的檔案。
type forumProfileRequest struct {
	Nickname  string `json:"nickname"`
	Bio       string `json:"bio"`
	AvatarURL string `json:"avatarUrl"`
}

// handleForumPosts 是 /api/forum/posts 的單一進入點，依 HTTP 方法分派。
//
// 登入與停權由 server.go 的 requireLoginForWrite 負責：GET 允許未登入者閱讀
// （但 liked 會是 false），其餘方法必須已登入且未被停權。
func (s *Server) handleForumPosts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listForumPosts(w, r)
	case http.MethodPost:
		s.createForumPost(w, r)
	default:
		// 沒有在此處補 Allow 標頭，直接以 405 結束，前端只需處理單一錯誤路徑。
		methodNotAllowed(w)
	}
}

// forumPostProjection 是公開頁所有貼文查詢共用的 SELECT 欄位清單。
//
// 為什麼是常數而不是各查詢各寫一份：動態列表、追蹤動態與搜尋結果三者都會把
// 結果交給同一支前端元件渲染，因此欄位集合必須完全一致。少一欄不會讓編譯器
// 或任何測試失敗，只會讓該欄在某一種來源下恆為零值 —— 例如後來加上
// 「我是否追蹤了這位作者」時漏改搜尋那一處，症狀是「搜尋結果裡的追蹤鈕永遠
// 顯示未追蹤」，而且只在特定頁面出現。寫成單一字串之後，欄位集合不再是三份
// 需要各記各的約定。
//
// 佔位符有三個，都是「目前這個請求的登入者」：liked_by_me、bookmarked_by_me
// 與 reposted_by_me 各一個。呼叫端必須把它放在所有 condition 佔位符之前，而且
// 要傳**三次**同一個值；未登入時傳空字串，三個 EXISTS 子查詢自然恆為 false，
// 因此讀取端點不需要額外的登入判斷。刻意不把狀態合成一個查詢參數（例如讓參數
// 只出現一次再在 SQL 裡重複引用）——MySQL 的 ? 是位置式的，SQL 裡出現兩次就
// 得傳兩個值，這裡的三個 ? 正是它實際的形狀。
//
// author_avatar 與 author_nickname 是這兩個欄位的例外：它们都不在 forum_posts
// 上，因此投影必須靠 LEFT JOIN forum_profiles 才拿得到（見下方 forumPostFrom
// 的說明）。把它們放進投影而不是讓每個呼叫端各自補一次 per-row 查詢
// （forumAuthor 的 N+1），是「三種來源回同一種欄位」這條規則的直接延伸 ——
// 少了它們的症狀不會是編譯錯誤，而是「搜尋結果裡的作者沒有頭像與暱稱」。
// nickname 可能為 NULL（作者沒有個人資料列）或空白，退化規則（空/空白時用
// publicForumAuthor(email)）與 forumAuthor 相同，由 scanForumPostRow 套用。
//
// 追蹤狀態刻意不在這裡：它是「頁面層的一次查詢結果」（見 forum_follow_handlers.go
// 的 handleForumFollows），不是每篇貼文的屬性。放進這個投影會讓三個查詢各多一
// 個相關子查詢，卻換不來任何好處 —— 同一頁的追蹤清單只讀一次就夠了。
//
// updated_at 也刻意在這個投影裡，理由是它屬於同一類辯論的反面：它是**貼文的
// 屬性**，而且「三種來源回同一種欄位」正是這個常數存在的原因。若只在動態查詢
// 帶它，症狀會是「這篇文章在首頁有『已編輯』標記、在搜尋結果裡沒有」，而那
// 只會出現在特定頁面。scan 端因此多一個 sql.NullTime（NULL = 從未編輯，見
// MigrateMySQL 第 28 步）。
const forumPostProjection = `fp.id, fp.author_email, pr.avatar_url AS author_avatar, pr.nickname AS author_nickname, fp.content, fp.created_at, fp.image_url, fp.pinned, fp.updated_at,
		(SELECT COUNT(*) FROM forum_post_likes WHERE post_id = fp.id) AS like_count,
		(SELECT COUNT(*) FROM forum_post_comments WHERE post_id = fp.id) AS comment_count,
		CASE WHEN EXISTS (
		    SELECT 1 FROM forum_post_likes
		    WHERE post_id = fp.id AND author_email = ?
		) THEN 1 ELSE 0 END AS liked_by_me,
		CASE WHEN EXISTS (
		    SELECT 1 FROM forum_post_bookmarks
		    WHERE post_id = fp.id AND author_email = ?
		) THEN 1 ELSE 0 END AS bookmarked_by_me,
		(SELECT COUNT(*) FROM forum_post_reposts WHERE post_id = fp.id) AS repost_count,
		CASE WHEN EXISTS (
		    SELECT 1 FROM forum_post_reposts
		    WHERE post_id = fp.id AND author_email = ?
		) THEN 1 ELSE 0 END AS reposted_by_me,
		fp.category_id, c.slug AS category_slug, c.name AS category_name,
		fp.quoted_post_id`

// forumPostFrom 是所有公開貼文查詢共用的 FROM 子句。
//
// 為什麼需要它而不是讓每個呼叫端寫自己的 FROM：投影裡的 author_avatar 住在
// forum_profiles（見 MigrateMySQL 第 29 步），少了這個 JOIN，那一個欄位在 SQL
// 層就直接不存在。而兩個讀這個投影的呼叫端（loadForumPosts、search 的
// loadForumPostsByIDs）各寫一次 JOIN 的症狀正是這個常數存在要避免的那一件事 ——
// 其中一處漏寫時編譯器不會說話，只有那種來源的作者永遠沒有頭像。
//
// LEFT JOIN 而不是 INNER JOIN：一位從未儲存過個人資料的使用者在 forum_profiles
// 裡沒有列，而他的貼文**必須**出現在動態裡。INNER JOIN 會讓那些貼文整筆消失，
// 而那正是這個站最常見的情況（多數人只發文、不填資料）。
//
// ON 的條件是 author_email 等值比對：forum_profiles 的主鍵就是 author_email，
// 因此這是一對一查找，不會複製文章列。它也會走主鍵，不會讓這條查詢多一次全表
// 掃描 —— 代價是三張表各多一次主鍵查找，與 forumAuthor 的 per-row 查詢同層級，
// 但整頁只做一次 JOIN 而不是每篇各一次往返。
//
// 第二個 JOIN 是 forum_categories（分類），理由與上面完全相同：category_name 是
// 卡片上「這一區」那顆膠囊要用的文字，而它不在 forum_posts 上。category_id 為 0
// （未分類）時 LEFT JOIN 給 NULL，scan 端因此得到空字串而不是錯誤。
//
// 兩個 JOIN 的先後順序不影響語意（都是 ONE 對 ONE 的等值查找，不會複製列），
// 但分類刻意放在最後：它是三者裡唯一「沒有對應列也不算錯誤」的（未分類是正常
// 狀態），而放在最後讓「少這一個 JOIN 會壞在哪裡」保持單一。
const forumPostFrom = `FROM forum_posts fp
		LEFT JOIN forum_profiles pr ON pr.author_email = fp.author_email
		LEFT JOIN forum_categories c ON c.id = fp.category_id `

// forumPostVisible 是所有公開貼文查詢共用的可見性條件。
//
// 刪除是軟刪除（MigrateMySQL 第 30 步）：deleted_at 非 NULL 的貼文在任何
// 讀取端都必須不存在。把條件寫在這裡而不是讓每個呼叫端各自加上，是因為它
// 漏掉的症狀不會是錯誤 —— 只是某一個頁面（例如追蹤動態）繼續顯示一篇作者
// 已經按了刪除的貼文，而那沒有任何人會回報。
//
// 用 fp. 前綴而不是裸欄位：這個條件會被拼進帶著 JOIN 的查詢，裸 deleted_at
// 在有第二張表也有同名的可能性下是歧義的（論壇目前只有 forum_posts 有這個
// 欄位，但條件字串不該依賴那件事）。
const forumPostVisible = `fp.deleted_at IS NULL`

// forumPostVisibleByID 回傳「這篇貼文存在，而且還沒有被軟刪除」。
//
// 為什麼需要一支函式而不是讓呼叫端各自寫 SELECT：刪除是軟刪除（MigrateMySQL
// 第 30 步），因此「存在」在本站是**兩件事**—— 那一列在，而且 deleted_at 還是
// NULL。只檢查「那一列在」的話，一篇作者已經按了刪除的貼文仍會通過檢查，然後
// 它的留言、按讚、內容就沿著那條路繼續被讀寫。
//
// 用 COUNT(*) 而非 SELECT 1：兩者成本相同（都走主鍵），COUNT 的語意在這裡更直觀。
// 回傳 bool 而不是自己寫回應：404 的文案因端點而異（留言與按讚都回
// "post not found"，與 handleForumPostDetail 同一種措辭），由呼叫端決定。
//
// 只查 forum_posts 這一張表：留言子表的 post_id 沒有外鍵（見 MigrateMySQL 第 4 步
// 的說明），因此「這篇貼文還活著嗎」只能由這裡回答。
func (s *Server) forumPostVisibleByID(ctx context.Context, postID int64) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM forum_posts WHERE id = ? AND deleted_at IS NULL`, postID).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// forumPostFeedOrder 是公開動態的排序。
//
// pinned DESC 在最前面，因此「置頂」對首頁是有效的（置頂的文章永遠在第一頁，
// 不會被新文章擠到第二頁去）。c1/c2 分開寫而不合併成 `c1 DESC, c2 DESC`：
// 兩種寫法在這個 MySQL 版本上等價，而分開寫讓「三欄都遞減」這件事一眼看得出來
// —— 而它必須與 idx_forum_posts_feed 的定義完全一致，否則查詢最佳化器會判定
// 索引用不上而退回 filesort（正確但慢，且這正是加索引要避免的）。
//
// 追蹤動態（handleForumFollowingPosts）刻意用**同一個**排序：兩個動態的
// 置頂語意若不一致，會出現「這篇在我的首頁置頂、在某人的首頁不置頂」而沒有人
// 能解釋那個差異。
const forumPostFeedOrder = `fp.pinned DESC, fp.created_at DESC, fp.id DESC`

// errMediaTokenUnavailable 表示簽發圖片存取 token 失敗（通常是 Redis 不可用）。
//
// 存在的理由是狀態碼要分開：Redis 掛掉代表檔案伺服器將拒絕這批圖片，屬上游故障，
// 因此以 502（Bad Gateway）表達才不會被誤讀成「本站的資料庫有問題」而讓維運
// 查錯方向。共用流程把錯誤往上收之後，若不帶著這個區別，呼叫端就只能一律回 500。
var errMediaTokenUnavailable = errors.New("unable to create media token")

// rowScanner 是 *sql.Row 與 *sql.Rows 唯一都具備的方法。
//
// 存在的理由只有一個：scanForumPostRow 要能被這兩者共用，而簽一個只含 Scan
// 的介面比讓呼叫端多寫一次類型轉換乾淨（也讓這個函式不必知道自己是哪一種）。
type rowScanner interface {
	Scan(dest ...interface{}) error
}

// scanForumPostRow 依 forumPostProjection 的欄位順序讀出一篇貼文。
//
// 為什麼值得抽出來：投影是一個常數，但掃描目標是一串位置參數 —— 兩者不是同一
// 件事，卻必須永遠同步。論壇有三處讀這個投影（動態、追蹤動態、依 ID 組出
// 搜尋結果），每加一個欄位就要在三處各改一次，而漏改的那一處症狀是
// 「runtime error: index out of range」或「欄位整欄錯位」—— 錯位更糟，因為
// 它不會出錯，只會把 likeCount 顯示成 commentCount。
//
// 頭像與暱稱多了必須同步的事：author_avatar 與 author_nickname 都住在
// forum_profiles，因此掃描進來的值必須是 sql.NullString —— LEFT JOIN 對
// 「沒有個人資料列」的作者給 NULL，直接掃進 string 會讓那一篇貼文所屬的
// 整個列表端點回 500（理由見 forumPostFrom）。nickname 的退化規則
// （NULL／空／純空白 → publicForumAuthor(email)）與 forumAuthor 一致，
// 也在此處套用 —— 這正是投影取代 per-row forumAuthor 查詢的那一步。
//
// post.Author 在此暫存的是**原始 author_email**（庫值），由呼叫端先取走、
// 覆寫成顯示名稱之後才送出去：這個「先存 email 再覆寫」的模式與呼叫端的
// AuthorKey／標籤批次查詢共用同一個 email，也避免把 email 外洩到回應裡。
func scanForumPostRow(row rowScanner) (forumPost, error) {
	var post forumPost
	// CASE WHEN EXISTS 的結果以 0/1 呈現，MySQL 沒有原生布林型別。
	var liked, bookmarked, reposted, pinned int
	// updated_at 可為 NULL（「從未被編輯」，見 MigrateMySQL 第 28 步），因此
	// 必須用可空型別掃描：直接掃進 time.Time 會讓每一篇未編輯過的貼文都變成
	// 掃描錯誤，而症狀是整個列表端點回 500。
	var updatedAt sql.NullTime
	// author_avatar 的 NULL 來自 LEFT JOIN 而不是欄位本身（avatar_url 是
	// NOT NULL，見 MigrateMySQL 第 29 步）：這位作者從未建過個人資料。
	var authorAvatar sql.NullString
	// author_nickname 的 NULL 同樣來自 LEFT JOIN；而且欄位本身可能是空白
	// 字串（早期資料或只填了 bio），兩種都要退化（見 forumAuthor）。
	var authorNickname sql.NullString
	// category_slug / category_name 的 NULL 來自 LEFT JOIN：category_id 為 0
	// （未分類）時 forum_categories 裡沒有 id = 0 的那一列。兩者必須用
	// 可空型別掃描 —— 直接掃進 string 會讓**每一篇未分類的貼文**都變成掃描
	// 錯誤，而症狀是整個列表端點回 500。
	var categorySlug, categoryName sql.NullString
	// category_id 本身不是 NULL（欄位 NOT NULL DEFAULT 0），因此用 int64。
	var categoryID int64
	if err := row.Scan(&post.ID, &post.Author, &authorAvatar, &authorNickname, &post.Content, &post.CreatedAt, &post.ImageURL,
		&pinned, &updatedAt, &post.LikeCount, &post.CommentCount, &liked, &bookmarked,
		&post.RepostCount, &reposted, &categoryID, &categorySlug, &categoryName, &post.quotedPostID); err != nil {
		return forumPost{}, err
	}
	post.Liked = liked == 1
	post.Bookmarked = bookmarked == 1
	post.Reposted = reposted == 1
	post.Pinned = pinned == 1
	post.Edited = updatedAt.Valid
	// 此刻存的是庫值（純檔名），完整網址由呼叫端與附圖共用同一把 token 現組
	// （見 loadForumPosts）。scan 端因此不必知道 token 的存在。
	post.AuthorAvatar = authorAvatar.String
	// 呼叫端（loadForumPosts、loadForumPostsByIDs）需要原始 email 去算
	// AuthorKey 與批次查標籤，因此 scan 先把庫值存進 authorEmail，Author
	// 欄位暫時也放同一個 email —— 顯示名稱由呼叫端覆寫（「先存 email 再覆寫」
	// 的既有模式，見 loadForumPosts）。
	post.authorEmail = post.Author
	// 顯示名稱在此套好：有非空白的 nickname 就用它，否則退化成匿名代號，
	// 與 forumAuthor 的退化規則一致（NULL／空／純空白都算沒設定）。
	// 呼叫端取走 authorEmail 之後會把 Author 換回 email 去算 key，最後再由
	// 批次結果補顯示名稱 —— email 因此不會外洩到回應裡。
	if nickname := strings.TrimSpace(authorNickname.String); nickname != "" {
		post.Author = nickname
	} else {
		post.Author = publicForumAuthor(post.authorEmail)
	}
	// category_id 為 0 時不組 Category：那代表「未分類」，而它不是一個分類列。
	//
	// slug 或 name 為 NULL 但 id 不為 0 是資料異常（分類列被刪掉了、而貼文還
	// 指著它 —— 正常路徑下刪除會在同一個交易裡歸零）。此時仍然組出 Category，
	// 只是缺的那一個欄位留空：那篇貼文顯示的是一個沒有名字的分類，而不是整篇
	// 從清單裡消失。後者會讓使用者以為自己的貼文被刪了。
	if categoryID != 0 {
		post.Category = &forumPostCategory{ID: categoryID, Slug: categorySlug.String, Name: categoryName.String}
	}
	return post, nil
}

// loadForumPosts 執行一條公開頁的貼文查詢並把結果組成可送出的 []forumPost。
//
// condition 與 conditionArgs 是「這一次要看的哪一批貼文」：全站（空字串）、
// 追蹤中的人（`fp.author_email IN (SELECT target_email FROM forum_follows WHERE
// follower_email = ?)`）。刻意讓呼叫端以條件字串表達而不是傳一個函式過來，
// 是因為兩種條件的差異只在 WHERE 子句，而其餘流程（計數、去識別化、圖片 token）
// 完全相同 —— 讓它們共用這一支，欄位與處理順序就不可能漂移。
//
// condition 是**不帶 WHERE 的謂詞**（`fp.id = ?`、`fp.author_email = ?`）：
// WHERE 關鍵字與 forumPostVisible 由這裡組裝，因此呼叫端不可能忘記軟刪除
// 過濾，也不可能寫出兩個 WHERE。若讓呼叫端連 WHERE 一起給，這裡就得判斷
// 「它有沒有以 WHERE 開頭」——那種解析正是讓過濾條件被悄悄繞過的原因。
//
// 逐列查詢的 N+1 處理：暱稱已改由 projection 的 LEFT JOIN 一次帶回
// （author_nickname，退化規則在 scanForumPostRow 內套用），不再逐篇呼叫
// forumAuthor；標籤改以 forumAuthorTagsBatch 用**一個 IN 查詢**取回整頁
// 所有作者的標籤（去重 email、空清單不查 DB），不再逐篇呼叫 forumAuthorTags。
// 剩下的 per-row 工作只有圖片 token，而它整頁共用一把、只在真的有圖時簽發。
// 標籤沒有 join 進主查詢：那會因一對多而複製文章列，反而更貴。
func (s *Server) loadForumPosts(r *http.Request, condition string, conditionArgs []interface{}, pageSize, offset int) ([]forumPost, error) {
	ctx := r.Context()
	// 參數順序即 SQL 裡 ? 的出現順序：投影的 currentUser × 3（liked_by_me、
	// bookmarked_by_me 與 reposted_by_me）→ condition → LIMIT/OFFSET。
	// ResolveUser 只呼叫一次：三處的 ? 是同一個值，再解析一次只是同一個 lookup
	// 做兩遍。
	viewer := s.sessions.ResolveUser(r)
	args := make([]interface{}, 0, len(conditionArgs)+5)
	args = append(args, viewer, viewer, viewer)
	args = append(args, conditionArgs...)
	args = append(args, pageSize, offset)

	// 可見性條件永遠在場，呼叫端的條件接在後面：兩者都是 fp. 前綴的謂詞，
	// 因此順序不影響語意，而把可見性放前面讓「先過濾掉刪除的」先發生。
	filters := forumPostVisible
	if condition != "" {
		filters += " AND " + condition
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+forumPostProjection+`
		`+forumPostFrom+`
		WHERE `+filters+`
		ORDER BY `+forumPostFeedOrder+` LIMIT ? OFFSET ?`, args...)
	if err != nil {
		// 先記錄原始錯誤再回通用訊息：使用者不需要知道是哪一段 SQL 失敗，
		// 但維運需要看到足以定位的資訊。
		logger.ErrorfContext(ctx, "[FORUM] 載入文章失敗: %v", err)
		return nil, err
	}
	// rows 必須在函式返回前關閉，否則連線不會歸還連線池。
	defer rows.Close()

	// 用 make(..., 0) 而非 var：空結果會序列化成 [] 而不是 null，前端可直接 map 而不必防禦 null。
	posts := make([]forumPost, 0)
	// 整頁共用同一個 media token。前端離開頁面時只呼叫一次 release 就能釋放整頁圖片，
	// 也讓每個列表請求在 Redis 只增加一個 key。
	mediaToken := ""
	// 先收集這頁的所有 author_email，迴圈結束後用**一個** IN 查詢批次取回
	// 標籤（forumAuthorTagsBatch），取代逐篇的 forumAuthorTags N+1。
	// 去重在收集階段完成：同一位作者可能發了多篇，IN 裡不需要重複的值。
	authorEmails := make([]string, 0, pageSize)
	for rows.Next() {
		post, err := scanForumPostRow(rows)
		if err != nil {
			logger.ErrorfContext(ctx, "[FORUM] 讀取文章失敗: %v", err)
			return nil, err
		}

		// 先把庫值（純檔名）取出來，並用它判斷「這頁有沒有圖」：舊資料若存的是
		// 無法辨識的值，這裡會得到空字串，而不會為了它去簽發一個沒人用得到的
		// token。token 延遲到真的有圖片時才簽發，純文字頁完全不碰 Redis。
		imageNames := s.forumImageFileNames(post.ImageURL)
		// 頭像與附圖**共用同一把** token：一頁一把，前端離開時一次釋放全部
		// （見 useMediaTokenRelease）。這也代表「只有作者有頭像」的純文字動態
		// 仍然需要一把 token —— 少了這個判斷，那一頁的頭像會全部載不出來。
		avatarName := s.forumImageFileName(post.AuthorAvatar)
		hasImage := len(imageNames) > 0
		if (hasImage || avatarName != "") && mediaToken == "" {
			mediaToken, err = s.createMediaToken(ctx)
			if err != nil {
				logger.ErrorfContext(ctx, "[FORUM] 建立圖片 token 失敗: %v", err)
				return nil, fmt.Errorf("%w: %v", errMediaTokenUnavailable, err)
			}
		}
		// 庫值只是檔名，給瀏覽器的完整網址在此現組：公開主機 + /files/ + 檔名
		// + token。任何一步失敗都會得到空字串（前端因此不顯示縮圖），
		// 絕不會把內部位址送出去。頭像走的是同一個函式與同一把 token。
		imageURLs := make([]string, 0, len(imageNames))
		for _, name := range imageNames {
			imageURLs = append(imageURLs, s.forumImageURL(name, mediaToken))
		}
		post.ImageURLs = imageURLs
		if len(imageURLs) > 0 {
			post.ImageURL = imageURLs[0]
		} else {
			post.ImageURL = ""
		}
		post.AuthorAvatar = s.forumImageURL(avatarName, mediaToken)
		// 顯示名稱已由 projection 的 author_nickname 在 scan 階段套好（含退化
		// 規則），這裡只收走原始 email 去算 AuthorKey 與批次查標籤 —— 不再逐篇
		// 呼叫 forumAuthor。
		authorEmails = append(authorEmails, post.authorEmail)
		post.AuthorKey = s.forumAuthorKey(post.authorEmail)
		// 逐筆 INFO 記錄已移除：每頁 25 筆的同步寫入在高流量時拖慢回應，
		// 異常流量仍可由監控頁的 per-route 統計察覺。
		posts = append(posts, post)
	}
	// rows.Err() 必須在迴圈結束後另外檢查：迭代過程中斷（例如連線被回收）
	// 不會讓 Next() 回傳 false 以外的訊號，漏掉這一檢查會把部分結果當成完整結果。
	if err := rows.Err(); err != nil {
		logger.ErrorfContext(ctx, "[FORUM] 讀取文章串流失敗: %v", err)
		return nil, err
	}
	// 批次補標籤：一個 IN 查詢取回整頁所有作者的標籤，再依 email 分組回填。
	// 標籤是裝飾性資訊，但此處選擇讓整個請求失敗而非安靜地省略，
	// 避免同一篇文章在不同請求中出現不同欄位組合而干擾前端渲染。
	tagsByEmail, err := s.forumAuthorTagsBatch(ctx, authorEmails)
	if err != nil {
		logger.ErrorfContext(ctx, "[FORUM] 讀取用戶標籤失敗: %v", err)
		return nil, err
	}
	for index := range posts {
		posts[index].AuthorTags = tagsByEmail[posts[index].authorEmail]
	}
	// 批次補引用貼文：一個 IN 查詢取回整頁被引用的貼文摘要，再依 quotedPostID
	// 回填。沒有引用時不查 DB；有引用附圖或頭像時沿用整頁那把 media token。
	if mediaToken, err = s.attachQuotedPosts(ctx, posts, mediaToken); err != nil {
		logger.ErrorfContext(ctx, "[FORUM] 讀取引用貼文失敗: %v", err)
		return nil, err
	}
	return posts, nil
}

// forumQuotedPostRow 是批次查詢被引用貼文時的中間結果：ImageURL 與
// AuthorAvatar 仍是庫值（檔名／JSON），由 attachQuotedPosts 用整頁的 media
// token 換成可讀網址。AuthorEmail 只在後端用來算 AuthorKey，永不進 JSON。
type forumQuotedPostRow struct {
	ID           int64
	AuthorEmail  string
	AuthorAvatar sql.NullString
	AuthorName   sql.NullString
	Content      string
	CreatedAt    time.Time
	ImageURL     string
}

// loadForumQuotedPostRows 以單一 IN 查詢取回一批被引用貼文的可見摘要。
//
// 被引用貼文已軟刪除時不回傳：引用卡片因此只剩外層貼文，不會把作者已經刪掉
// 的內容繼續留在公開頁面。這裡刻意只 JOIN forum_profiles 取暱稱與頭像，不
// 計算按讚／留言／轉發數 —— 引用卡片不需要那些欄位。
func (s *Server) loadForumQuotedPostRows(ctx context.Context, ids []int64) (map[int64]forumQuotedPostRow, error) {
	result := make(map[int64]forumQuotedPostRow, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	placeholders := make([]string, 0, len(ids))
	args := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT fp.id, fp.author_email, pr.avatar_url, pr.nickname, fp.content, fp.created_at, fp.image_url
		FROM forum_posts fp
		LEFT JOIN forum_profiles pr ON pr.author_email = fp.author_email
		WHERE fp.deleted_at IS NULL AND fp.id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row forumQuotedPostRow
		if err := rows.Scan(&row.ID, &row.AuthorEmail, &row.AuthorAvatar, &row.AuthorName,
			&row.Content, &row.CreatedAt, &row.ImageURL); err != nil {
			return nil, err
		}
		result[row.ID] = row
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// attachQuotedPosts 把 posts 裡 quotedPostID 對應的摘要補上 QuotedPost。
//
// mediaToken 以值傳入、以值回傳：呼叫端原本可能已經為整頁的其他圖片簽過
// token，這裡沿用同一把；若引用貼文帶圖而整頁還沒有 token，則在這裡補簽。
// 回傳的 token 讓呼叫端後續（例如搜尋結果的重排）仍可沿用。
func (s *Server) attachQuotedPosts(ctx context.Context, posts []forumPost, mediaToken string) (string, error) {
	ids := make([]int64, 0)
	seen := make(map[int64]bool)
	for index := range posts {
		id := posts[index].quotedPostID
		if id > 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return mediaToken, nil
	}
	rowsByID, err := s.loadForumQuotedPostRows(ctx, ids)
	if err != nil {
		return mediaToken, err
	}
	for index := range posts {
		row, ok := rowsByID[posts[index].quotedPostID]
		if !ok {
			continue
		}
		imageNames := s.forumImageFileNames(row.ImageURL)
		avatarName := s.forumImageFileName(row.AuthorAvatar.String)
		if (len(imageNames) > 0 || avatarName != "") && mediaToken == "" {
			token, err := s.createMediaToken(ctx)
			if err != nil {
				return mediaToken, fmt.Errorf("%w: %v", errMediaTokenUnavailable, err)
			}
			mediaToken = token
		}
		author := strings.TrimSpace(row.AuthorName.String)
		if author == "" {
			author = publicForumAuthor(row.AuthorEmail)
		}
		quoted := &forumQuotedPost{
			ID:        row.ID,
			Author:    author,
			AuthorKey: s.forumAuthorKey(row.AuthorEmail),
			Content:   row.Content,
			CreatedAt: row.CreatedAt,
		}
		if avatarName != "" {
			quoted.AuthorAvatar = s.forumImageURL(avatarName, mediaToken)
		}
		if len(imageNames) > 0 {
			quoted.ImageURL = s.forumImageURL(imageNames[0], mediaToken)
		}
		posts[index].QuotedPost = quoted
	}
	return mediaToken, nil
}

// listForumPosts 回傳依 created_at DESC, id DESC 排序的文章分頁（全站動態）。
//
// 分頁設計：呼叫端只給 offset，沒有 page 參數。hasMore 以「回傳筆數是否等於
// pageSize」推導——滿頁即猜測還有下一頁，寧可多給一次空結果，也不要為了確認
// 尾端而多跑一次 COUNT(*)。
//
// 為什麼不用游標分頁（keyset pagination）：論壇貼文是只增不改的，理論上適合
// keyset，但論壇的使用情境包含「回到上一頁重看」與分享特定頁面，游標分頁必須
// 由呼叫端保存游標，實作與前端狀態都更複雜；而貼文表已有 idx_forum_posts_created_at
// 且單頁僅 25 筆，OFFSET 的代價（Server 端仍須掃過並丟棄前 offset 筆）在這個規模
// 可接受。offset 未設上限是刻意的：上限會讓深翻頁靜默失效，不如由呼叫端自律。
func (s *Server) listForumPosts(w http.ResponseWriter, r *http.Request) {
	// 單頁筆數。與前端 FeedPage 的初始抓取量一致，25 筆足以填滿一頁又不至於
	// 讓 loadForumPosts 的 per-row 查詢（暱稱、標籤）爆炸。
	// 追蹤動態（handleForumFollowingPosts）刻意用同一個常數：兩個動態的
	// 單頁成本完全相同，給不同的值只會讓「兩種動態的分頁行為」產生無意義的差異。
	const pageSize = 25
	const pageMore = pageSize

	offset, ok := forumOffsetParam(w, r)
	if !ok {
		return
	}

	// ?category=<slug> 把這一頁縮到某一個分類。
	//
	// 這裡刻意用 slug 而不是 id：網址是使用者會複製、分享、手動修改的東西，而
	// 「?category=tech」唸得出來、「?category=7」唸不出來。id 只出現在資料庫與
	// 寫入路徑（建立貼文時帶的 categoryId）裡。
	//
	// 找不到時回 404 而不是回一份空清單：這一區不存在與「這一區還沒有貼文」是
	// 兩件事，而空清單會讓前者看起來像後者 —— 使用者會以為分類被刪了，或是自己
	// 打錯了字但沒有任何提示。
	var condition string
	var conditionArgs []interface{}
	if slug, ok := forumCategorySlugParam(w, r); !ok {
		return
	} else if slug != "" {
		categoryID, err := s.forumCategoryIDBySlug(r.Context(), slug)
		if err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 查詢分類失敗 slug=%s: %v", slug, err)
			internalError(w, "unable to load forum category")
			return
		}
		if categoryID == 0 {
			writeError(w, http.StatusNotFound, "category not found")
			return
		}
		condition = "fp.category_id = ?"
		conditionArgs = []interface{}{categoryID}
	}

	posts, err := s.loadForumPosts(r, condition, conditionArgs, pageSize, offset)
	if err != nil {
		s.writeForumPostLoadError(w, err, "unable to load forum posts")
		return
	}

	writeOK(w, map[string]interface{}{
		"items":   posts,
		"hasMore": len(posts) == pageMore,
	})
}

// writeForumPostLoadError 把 loadForumPosts 的錯誤翻譯成對外的回應。
//
// 唯一需要分流的是 errMediaTokenUnavailable（上游 Redis／檔案伺服器故障 → 502），
// 其餘一律 500 + 通用訊息。抽出來是為了讓追蹤動態與搜尋結果共用同一組判斷，
// 免得三處各自記得「哪一種錯誤該回 502」。
func (s *Server) writeForumPostLoadError(w http.ResponseWriter, err error, message string) {
	if errors.Is(err, errMediaTokenUnavailable) {
		writeError(w, http.StatusBadGateway, "unable to create media token")
		return
	}
	internalError(w, message)
}

// forumOffsetParam 解析 ?offset=，非法值直接寫出 400 回應並回傳 false。
//
// 三個列表端點（動態、追蹤動態、追蹤清單）共用這一段：負數或非數字一律 400，
// 讓 offset 一路帶進 SQL 會產生語意不明的查詢，與其在 DB 層才發現錯誤，
// 不如在入口擋掉。上限刻意不設 —— 上限會讓深翻頁靜默失效，不如由呼叫端自律。
func forumOffsetParam(w http.ResponseWriter, r *http.Request) (int, bool) {
	if r.URL.Query().Get("offset") == "" {
		return 0, true
	}
	parsed, err := strconv.Atoi(r.URL.Query().Get("offset"))
	if err != nil || parsed < 0 {
		badRequest(w, "invalid offset")
		return 0, false
	}
	return parsed, true
}

// forumUploadMaxBytes 是後端這一側對上傳本文的硬性上限。
//
// 與 files_server 的 Upload.MaxSize（預設 50MB）對齊：兩邊門檻不一致時，使用者
// 會看到「檔案伺服器拒絕了圖片」（502）而不是「圖片太大」（413），那是一個把人
// 導去檢查檔案格式而非尺寸的錯誤訊息。
const forumUploadMaxBytes = 50 << 20

// forumUploadMemoryThreshold 是 ParseMultipartForm 的記憶體門檻：低於這個值的
// 檔案留在記憶體，高於它的檔案落到暫存檔。
//
// 刻意遠低於 forumUploadMaxBytes。本 handler 接著會把檔案串流轉發（見
// handleForumImageUpload 的 io.Pipe），把 50MB 留在記憶體對轉發毫無幫助，
// 只是讓每個並行上傳多佔幾十 MB。
const forumUploadMemoryThreshold = 4 << 20

// handleForumImageUpload 接收瀏覽器選定的圖片，轉發給獨立的檔案伺服器保存，
// 然後回傳一個「已附加短效 token」的公開網址給前端。
//
// 回傳的網址是「FILES_SERVER_PUBLIC_URL + /files/ + 檔名 + ?token=」，
// 與資料庫的儲存契約（只存檔名）互相配合：前端把這個值送回
// createForumPost 時，後端只會取出其中的檔名寫入庫中。
//
// 為什麼不直接寫本機磁碟：論壇服務只負責業務邏輯，檔案實際存放在
// files_server（可設定為本機磁碟或 S3）。如此一來擴充多個論壇實例時
// 圖片不會被綁死在單一機器的本機檔案系統上，也能把上傳的驗證
// （副檔名白名單、大小）集中在一處。
//
// 前端絕不會看到 s.cfg.FilesServerToken，那個共用密鑰只存在後端與檔案伺服器之間。
func (s *Server) handleForumImageUpload(w http.ResponseWriter, r *http.Request) {
	// 路由雖已用 requireLogin 包住，仍重複檢查方法，理由同其他 handler：
	// 讓 handler 本身自足，日後改動路由註冊時不易出現意外開放。
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	// 上傳者身分是 forum_media 的內容（見 MigrateMySQL 第 33 步），因此這裡
	// 就必須拿得到 email；拿不到代表 session 有問題，回 401 而不是寫一筆
	// 沒有擁有者的紀錄。
	email := s.sessions.ResolveUser(r)
	if email == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}
	// 跨站表單 POST 會帶著 session cookie，因此上傳這種會消耗磁碟／儲存體的動作
	// 必須另外驗 Origin。
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}
	// 硬性大小上限。原本這裡只有 ParseMultipartForm 的「記憶體門檻」，那是一個
	// 暫存策略而不是上限：超過門檻的內容會被 Go 寫進系統暫存檔，因此一個超大
	// 上傳會先被完整落地到磁碟，然後再由本 handler 讀回來轉發。與 F-01 那類
	// 「輪替 X-Forwarded-For 換掉限流桶」疊加時，上傳額度就變成不限次數，
	// 磁碟與記憶體都變成攻擊者可放大的維度。
	//
	// MaxBytesReader 放在 ParseMultipartForm **之前**（與 files_server 的
	// uploadHandler 同一個順序）：它讓 net/http 在讀到第 50MB 時就中止，而不是
	// 先把本文吃進暫存檔。兩邊的門檻刻意對齊，避免使用者等檔案伺服器回 413
	// 才知道圖片太大。
	r.Body = http.MaxBytesReader(w, r.Body, forumUploadMaxBytes)
	// maxMemory 是「多大的檔案留在記憶體、其餘落到暫存檔」的分界，與上面的
	// 硬上限是兩件事。刻意給一個小值：這裡接著會把檔案**串流**轉發（見下方
	// io.Pipe），留在記憶體裡對轉發沒有任何幫助，只是讓 50 個並行上傳各吃
	// 幾 MB。
	if err := r.ParseMultipartForm(forumUploadMemoryThreshold); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			// 413 而不是 400：這是「太大」，前端與使用者都該看到一個能理解的
			// 原因，而不是「表單無效」這種把人導去檢查檔案格式的訊息。
			writeError(w, http.StatusRequestEntityTooLarge, "image too large")
			return
		}
		badRequest(w, "invalid image upload")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		badRequest(w, "image file is required")
		return
	}

	// 把已解析的檔案重新包裝成一份新的 multipart body 再送給檔案伺服器。
	// 這一步不是多餘：它同時做了三件事——
	//   (1) 只轉送 "file" 這一個欄位，攻擊者夾帶的其他表單欄位不會被轉發；
	//   (2) 檔名以 filepath.Base 正規化，剝掉 ../../etc/passwd 這類路徑片段
	//       （檔案伺服器正是以檔名作為儲存鍵）；
	//   (3) 產生新的 boundary 與 Content-Type，避免直接沿用外部請求的邊界。
	//
	// 為什麼用 io.Pipe 而不是 bytes.Buffer：bytes.Buffer 會把整份檔案在記憶體裡
	// 再存一份（原本那份已經在暫存檔或記憶體裡），也就是「50MB 的檔案吃 100MB」
	// 再加上轉發期間的持有時間。Pipe 讓「寫出新表單」與「送出 HTTP 請求」兩端
	// 直接相連，峰值記憶體是幾個 32KB 的 chunk 而不是整份檔案。
	//
	// 代價是這個形状不能「先組好再送出」：寫表單的 goroutine 必須與請求的讀取
	// 併行運行，且**一定**要關閉 pipe，否則呼叫端會永遠等在那裡。三個失敗路徑
	// 都CloseWithError（或 defer 的 Close），而 pipe 的讀端是 http.Client，
	// 它看到錯誤時會把 Do 回成 error —— 那就是下面那條 500/轉發失敗的分支。
	pipeReader, pipeWriter := io.Pipe()
	writer := multipart.NewWriter(pipeWriter)
	go func() {
		// file 必須在這裡關閉而不是在呼叫端：FormFile 回傳的檔案是由這個
		// goroutine 讀完的，呼叫端先返回就先把檔案關掉的話，這裡的 Copy 會讀到
		// 「use of closed file」。
		defer file.Close()
		defer pipeWriter.Close()

		part, err := writer.CreateFormFile("file", filepath.Base(header.Filename))
		if err != nil {
			pipeWriter.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, file); err != nil {
			// 讀取失敗代表 client 提前斷線或暫存檔有問題。這個錯誤會讓上面的
			// http.Client.Do 回 error，因此不需要另開一個錯誤通道。
			pipeWriter.CloseWithError(err)
			return
		}
		// 必須 Close 才會寫出結尾邊界，否則檔案伺服器解析不到表單結尾。
		// defer 的 Close 會把「已正常結尾」變成 ErrClosed 之前的結尾邊界已經寫出，
		// 因此這裡的 Close 必須在 defer 之前完成；CloseWithError 之後 defer 的
		// Close 只是重複關閉，對讀端沒有影響。
		if err := writer.Close(); err != nil {
			pipeWriter.CloseWithError(err)
			return
		}
	}()

	// FilesServerURL 是內網位址（例：192.168.66.5:7070），瀏覽器無法直接連線，
	// 這正是論壇服務充當轉發點的原因。TrimRight 避免設定值尾斜線造成 //upload。
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(s.cfg.FilesServerURL, "/")+"/upload", pipeReader)
	if err != nil {
		internalError(w, "unable to create image upload request")
		return
	}
	// boundary 只能由 writer 產生，因此 Content-Type 必須在建立 body 之後才設定。
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if s.cfg.FilesServerToken != "" {
		// 未設定時不送這個標頭，檔案伺服器端 Upload.Token 為空等同關閉上傳驗證。
		req.Header.Set("X-Upload-Token", s.cfg.FilesServerToken)
	}
	// 60 秒上限涵蓋檔案伺服器連線 S3 的最壞情況；逾時視為上游故障。
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 圖片上傳失敗: %v", err)
		internalError(w, "unable to upload image")
		return
	}
	defer resp.Body.Close()
	// 檔案伺服器可能以 401（token 不符）、413（過大）、415（副檔名不允許）回應。
	// 這些都不該洩漏細節給使用者，但必須和「自己出錯」區隔開，所以用 502。
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.ErrorfContext(r.Context(), "[FORUM] 檔案伺服器回應錯誤 status=%d", resp.StatusCode)
		writeError(w, http.StatusBadGateway, "file server rejected image")
		return
	}
	// 只取 url 欄位，其餘欄位（若日後新增）一律忽略，避免上游擴充欄位就影響本檔案。
	var result struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || result.URL == "" {
		// 上游回應格式不符預期時視為故障，並在 log 留下 err 供排查。
		internalError(w, "invalid file server response")
		return
	}
	// 檔案伺服器回傳的 url 有兩種形貌：本機儲存時 getBaseURL() 為空字串，
	// url 只有 "/files/xxx"；S3 儲存時則是完整的物件網址。兩者都由
	// forumImageFileName 收斂成純檔名——不接受其他主機，避免有人日後把
	// FILES_SERVER_URL 指向別的服務時，攻擊者就能指定任意網址被存進庫中。
	// 副檔名也在這裡就被擋掉（允許清單見 validForumImageFileName），
	// 不信任上游的驗證結果。
	name := s.forumImageFileName(result.URL)
	if name == "" {
		logger.ErrorfContext(r.Context(), "[FORUM] 檔案伺服器回傳無法辨識的圖片網址: %q", result.URL)
		internalError(w, "invalid uploaded image URL")
		return
	}
	token, err := s.createMediaToken(r.Context())
	if err != nil {
		// 檔案已存檔但取不到 token，此時使用者拿不到網址，會看到錯誤並重新上傳。
		// 這條路徑上的檔案沒有任何用途（連上傳者都沒有它的網址），因此直接
		// 回收（best-effort），而不是像以前那樣留給檔案伺服器的 TTL。
		logger.ErrorfContext(r.Context(), "[FORUM] 建立圖片 token 失敗: %v", err)
		s.discardForumUpload(r.Context(), name)
		writeError(w, http.StatusBadGateway, "unable to create media token")
		return
	}
	// 所有權紀錄（見 MigrateMySQL 第 33 步）。少了這一列，這個檔案就再也無法
	// 被它的上傳者刪除（刪除端點要求所有權），也無法被掛進任何貼文或頭像
	// （attach 檢查會拒絕沒有紀錄的檔名）—— 它會變成一個只進不出的孤兒。
	// 因此寫不進去就把剛上傳的檔案刪掉並回 500：讓上傳失敗，使用者重試一次。
	if err := s.forumRecordUploadedImage(r.Context(), name, email); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 寫入圖片紀錄失敗 filename=%s: %v", name, err)
		s.discardForumUpload(r.Context(), name)
		internalError(w, "unable to record image upload")
		return
	}
	// 立刻簽發 token，讓上傳後的預覽可以馬上載入，不必等貼文建立後重新列表。
	// 回傳的是公開網址（FILES_SERVER_PUBLIC_URL），前端拿到的這個值會原樣
	// 送回 createForumPost，而後者只取其中的檔名寫入資料庫。
	writeJSON(w, http.StatusCreated, map[string]string{"url": s.forumImageURL(name, token)})
}

// createMediaToken 產生一組 32 個亂數位元的 token，寫入 Redis 並回傳其十六進位字串。
//
// 這個 token 是檔案伺服器存取 /files/ 資源的憑證：檔案伺服器的中介層會
// 檢查查詢字串的 token 是否存在於 Redis（且兩邊的 key 前綴必須一致）。
// 存 Redis 而非簽章，是為了能主動刪除——見 handleForumImageTokensRelease。
//
// 副作用：在 mediaRedis 建立一個帶 TTL 的 key。TTL 由 MediaTokenTTLSecs 決定
// （實務設定為 60 秒），即使前端從未呼叫釋放，token 也會自動過期。
func (s *Server) createMediaToken(ctx context.Context) (string, error) {
	// mediaRedis 為 nil 代表建構時就沒連上 Redis；此時寧可回錯讓呼叫端顯示
	// 502，也不要發出一個永遠無效的 token 讓前端載入失敗。
	if s.mediaRedis == nil {
		return "", fmt.Errorf("media token service unavailable")
	}
	rawToken := make([]byte, 32)
	// 使用 crypto/rand 而非 math/rand：這是存取憑證，必須密碼學安全且不可預測。
	if _, err := cryptorand.Read(rawToken); err != nil {
		return "", err
	}
	// 32 bytes → 64 個十六進位字元。這個長度同時被釋放端點的格式驗證倚賴。
	token := hex.EncodeToString(rawToken)
	// Redis 是網路 I/O，設 2 秒上限避免拖慢整個列表回應；沿用呼叫端的 ctx
	// 讓上游取消（client 斷線）時也能一併中止。
	redisCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.mediaRedis.Set(redisCtx, s.cfg.MediaTokenKeyPrefix+token, "1", time.Duration(s.cfg.MediaTokenTTLSecs)*time.Second).Err(); err != nil {
		return "", err
	}
	return token, nil
}

// handleForumImageTokensRelease 讓前端在「已經看完圖片」之後提早作廢存取 token。
//
// 為什麼需要釋放：token 是在把圖片網址交給瀏覽器時簽發的，但那份 HTML／
// SPA 狀態可能只是被關閉、可能使用者放棄一篇草稿。若只靠 TTL，孤立檔案
// 仍會在 TTL 內保持可被持有該網址者存取。前端在 pagehide 時以 sendBeacon
// 呼叫本端點（forum.js），或在放棄預覽圖片時呼叫（forum-new.js），
// 讓存取權提早失效——屬於 fail-closed：提前失效只會讓圖片看不見，
// 不會讓任何人獲得額外存取。
func (s *Server) handleForumImageTokensRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	// 這條路徑也會改變狀態（下面對 mediaRedis 執行 DEL），因此依 csrf.go 的不變
	// 條件必須驗來源。sendBeacon 與 fetch 送出的 POST 都帶 Origin，因此這個
	// 檢查擋不到前端自己的正常使用，只擋得掉跨站呼叫。
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}
	if s.mediaRedis == nil {
		// 沒有 Redis 就無從談釋放，語意等同全部過期，不該報錯打斷前端流程。
		internalError(w, "media token service unavailable")
		return
	}
	var request struct {
		Tokens []string `json:"tokens"`
	}
	// 64KB 上限：sendBeacon 會夾帶整頁圖片的 token 清單，數十筆綽綽有餘，
	// 上限可擋下惡意塞滿 body 的請求。
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&request); err != nil {
		badRequest(w, "invalid media token request")
		return
	}
	keys := make([]string, 0, len(request.Tokens))
	for _, token := range request.Tokens {
		// 嚴格驗證：長度必須 64，且去除所有十六進位字元後必須變成空字串。
		// 這是必要的，因為下一行會把字串直接拼成 Redis key。若不驗，
		// 呼叫端就能用任意字串構造出攻擊者選擇的 key，交給 DEL 刪除——
		// 也就是把一個「釋放自己的 token」的端點變成「刪除任意 Redis key」。
		if len(token) != 64 || strings.Trim(token, "0123456789abcdef") != "" {
			continue
		}
		keys = append(keys, s.cfg.MediaTokenKeyPrefix+token)
	}
	if len(keys) == 0 {
		// 全部被格式檢查淘汰時直接回 0，讓前端可以無條件把結果當成功處理。
		writeOK(w, map[string]int{"deleted": 0})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	// 單次 DEL 接受多個 key，比逐筆呼叫省往返；Redis 會回傳實際刪除數，
	// 因此重複釋放同一個 token 不會造成錯誤。
	deleted, err := s.mediaRedis.Del(ctx, keys...).Result()
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 刪除圖片 token 失敗: %v", err)
		writeError(w, http.StatusBadGateway, "unable to release media tokens")
		return
	}
	writeOK(w, map[string]int64{"deleted": deleted})
}

// firstForumImageName 回傳清單中第一張「可對應到本站檔案伺服器」的圖片檔名，
// 整份清單都沒有可用圖片時回傳空字串。
//
// 用途是決定值不值得簽發 media token：呼叫端據此跳過 createMediaToken，
// 讓純文字頁完全不碰 Redis（與 listForumPosts 的延遲簽發同一個考量）。
func (s *Server) firstForumImageName(posts []adminForumPost) string {
	for _, post := range posts {
		for _, raw := range append([]string{post.ImageURL}, post.ImageURLs...) {
			if name := s.forumImageFileName(raw); name != "" {
				return name
			}
		}
		names := s.forumImageFileNames(post.ImageURL)
		if len(names) > 0 {
			return names[0]
		}
	}
	return ""
}

// forumImageFileName 把 image_url 的值正規化為「純檔名」，無法對應到本站
// 檔案伺服器上的圖片時回傳空字串。
//
// forum_posts.image_url 的儲存契約只放檔名（例如 "9f8c1a.png"），完整的存取
// 網址一律由 forumImageURL 以 FILES_SERVER_PUBLIC_URL 組出來。這樣換網域
// 只需改設定、不必搬資料，也不會讓內部位址（http://192.168.66.5:7070）
// 洩漏進資料庫。
//
// 為了相容改契約之前既有的資料，這裡除了純檔名，也接受三種舊寫法並取其檔名：
// 絕對路徑（/files/x.png）、檔案伺服器的內部位址（FILES_SERVER_URL 或
// localhost／127.0.0.1／::1）、以及公開網域。查詢字串（?token=…）一律丟棄。
// 舊資料因此不必等遷移跑完才正確顯示，兩邊可以各自演進。
//
// 其他主機一律視為「不是本站的圖片」：這同時讓舊版允許的第三方圖片連結失效
// （CSP 的 img-src 本來就擋掉它們，只是當時未回 400 而已）。
func (s *Server) forumImageFileName(imageURL string) string {
	value := strings.TrimSpace(imageURL)
	if value == "" {
		return ""
	}
	// 純檔名：新契約的正常寫法。這裡就擋掉含路徑分隔符與查詢字串的值，
	// 讓帶 "/" 的舊資料一定會走下面的解析路徑，不會被誤認為檔名。
	if !strings.ContainsAny(value, "/?#") {
		return validForumImageFileName(value)
	}

	// url.Parse 對 "://" 這種沒有合法 scheme 前綴的字串會回傳錯誤而不是 panic。
	parsed, err := url.Parse(value)
	// 只有 /files/ 底下的路徑才是我們的媒體；其他路徑（空字串、上傳端點本身）
	// 沒有對應的靜態檔案，不做猜測。
	if err != nil || !strings.HasPrefix(parsed.Path, "/files/") {
		return ""
	}
	// 絕對網址必須屬於自己的檔案伺服器：公開網域、內部上傳位址與本機測試位址。
	if parsed.IsAbs() && !s.isOwnFilesHost(parsed.Hostname()) {
		return ""
	}
	// path.Base 而非 filepath.Base：這裡處理的是 URL 路徑，必須永遠以 "/" 分隔，
	// 用 filepath 會在 Windows 上把 "\" 也當分隔符，語意與部署平台綁定。
	name := path.Base(parsed.Path)
	// 只接受「/files/<單一檔名>」這種形狀：多層路徑與 ".." 一律拒絕，
	// 否則 "/files/../secret.png" 會被默默指向另一個檔案。檔案伺服器存檔時
	// 影像一律直接放在 /files/ 底下，因此這不會擋掉任何合法上傳。
	if parsed.Path != "/files/"+name {
		return ""
	}
	return validForumImageFileName(name)
}

// isOwnFilesHost 判斷某個主機名稱是否為本站檔案伺服器（公開或內部）。
//
// 公開網域與內部上傳位址是同一台服務的兩種稱呼；另含三種本機寫法，因為
// 開發者用本機檔案伺服器測試時，存進庫的會是 localhost:7070 或 127.0.0.1。
// 刻意不比對埠號：PORT 有可能與反向代理不同，且比對主機名稱已足以分辨
// 「是不是自己人」。
func (s *Server) isOwnFilesHost(host string) bool {
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	for _, raw := range []string{s.cfg.FilesServerPublicURL, s.cfg.FilesServerURL} {
		parsed, err := url.Parse(strings.TrimRight(raw, "/"))
		// 設定值解析失敗或沒有 host 時跳過該筆，讓比對繼續看下一筆。
		if err != nil || parsed.Host == "" {
			continue
		}
		if parsed.Hostname() == host {
			return true
		}
	}
	return false
}

// validForumImageFileName 檢查檔名是否為「單一檔名」且是允許的圖片類型，
// 合法則原樣回傳，否則回傳空字串。
//
// 限制比檔案伺服器實際會存檔的範圍更嚴，是刻意的縱深防禦：handler 收到的是
// 使用者可控的字串，萬一日後放寬別的輸入來源，這裡仍擋得住「../..」這類
// 路徑穿越與非圖片檔名。前導「.」一律拒絕，理由是隱藏檔與點開頭的相對路徑
// 片段都不是合法的圖片名。
func validForumImageFileName(name string) string {
	if name == "" || len(name) > 128 || strings.HasPrefix(name, ".") {
		return ""
	}
	for _, r := range name {
		isAllowed := r >= 'a' && r <= 'z' ||
			r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' ||
			r == '.' || r == '_' || r == '-'
		if !isAllowed {
			return ""
		}
	}
	// 副檔名白名單刻意不含 svg：SVG 可以內嵌腳本，放行等於開放儲存型 XSS。
	// 這裡的清單必須與檔案伺服器 upload.allowed_files 相同，否則會出現
	// 「寫得進、載不出」或反之的不一致。
	switch {
	case strings.HasSuffix(name, ".jpg"), strings.HasSuffix(name, ".jpeg"),
		strings.HasSuffix(name, ".png"), strings.HasSuffix(name, ".gif"),
		strings.HasSuffix(name, ".webp"):
		return name
	}
	return ""
}

// forumImageURL 把資料庫存的檔名組成瀏覽器可存取的公開網址。
//
// 完整網址一律在這裡現組：FILES_SERVER_PUBLIC_URL + /files/ + 檔名（+ token）。
// 這是「資料庫不存環境相關資訊」的具體實作 —— 對外網域改版時只要改設定。
//
// 任何無法對應到允許圖片的值都回傳空字串（含附圖本身的空字串），呼叫端因此
// 不必分辨「沒有圖」與「圖壞了」：兩者在 JSON 都是省略 imageUrl、在畫面上
// 都是不顯示縮圖。公開位址設定無效時同樣回傳空字串，寧可看不到圖，也不要
// 產生一個壞掉的網址寫進瀏覽器歷史。
// forumImageFileNames 把資料庫的 image_url 欄位（可能是單一檔名、舊式網址或
// JSON 陣列）解析成純檔名切片。空值回傳 nil。
func (s *Server) forumImageFileNames(raw string) []string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil
	}
	// JSON 陣列（新制）。
	if strings.HasPrefix(value, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(value), &arr); err == nil {
			out := make([]string, 0, len(arr))
			seen := map[string]bool{}
			for _, v := range arr {
				name := s.forumImageFileName(v)
				if name == "" || seen[name] {
					continue
				}
				seen[name] = true
				out = append(out, name)
			}
			return out
		}
	}
	// 舊制單一值。
	if name := s.forumImageFileName(value); name != "" {
		return []string{name}
	}
	return nil
}

// forumImageFileNamesToJSON 把檔名切片序列化為資料庫儲存的 JSON 陣列字串。
func forumImageFileNamesToJSON(names []string) string {
	if names == nil {
		names = []string{}
	}
	// 去重、過濾空值。
	seen := map[string]bool{}
	out := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func (s *Server) forumImageURL(imageURL, token string) string {
	name := s.forumImageFileName(imageURL)
	if name == "" {
		return ""
	}
	publicBase, err := url.Parse(strings.TrimRight(s.cfg.FilesServerPublicURL, "/"))
	if err != nil || publicBase.Scheme == "" || publicBase.Host == "" {
		return ""
	}
	// 以 Path 而非字串拼接：String() 會自行做路徑編碼，檔名含空白或非 ASCII
	// 字元時不必另外呼叫 url.PathEscape。設定若帶了子路徑（例如反向代理到
	// /media），該前綴會被保留。
	publicBase.Path = strings.TrimRight(publicBase.Path, "/") + "/files/" + name
	if token != "" {
		query := publicBase.Query()
		query.Set("token", token)
		publicBase.RawQuery = query.Encode()
	}
	return publicBase.String()
}

// forumParentDepthAllowsReply 回覆一則第 parentDepth 層的留言時，新的回覆會不會
// 還在層級上限內。
//
// 抽成函式而不是 inline 在 handler 裡：這是整個層級功能唯一不能出錯的判斷，而它
// 壞掉的症狀不是錯誤 —— 討論串只是安靜地長到沒有人規定過的第 4 層，而前端那時
// 已經不再渲染回覆鈕（它只看 depth），於是那一則沒有任何辦法被再回覆，也沒有
// 任何訊息解釋為什麼。一條有名字、有測試的規則比一個寫在 if 裡的常數更容易在
// 層級上限改動時被想起來。
func forumParentDepthAllowsReply(parentDepth int) bool {
	return parentDepth < forumCommentMaxDepth
}

// forumParentCommentInfo 回傳「某一篇貼文下某一則留言的層級與作者」。
//
// 只有在「要回覆它」的時候才需要這兩個值（見 handleForumComments 的 POST 分支：
// 新留言的 depth = 父留言的 depth + 1，而父留言已經在最深層時不能再回；
// 作者則是回覆通知的收件者）。
//
// 兩個值用同一句查詢取回而不是分兩次：兩者都掛在同一列上，而那個函式已經
// 因為層級上限的存在而必須被呼叫一次。
//
// post_id 放進條件而不是只查 id：留言的層級只在同一篇貼文內有意義，而少了這個
// 條件，任何人只要知道別篇的任何留言 id 就能把自己的回覆掛到那則留言底下 ——
// 那一列接著從自己的貼文頁面上消失，而被掛鈎的那則留言在別篇裡多出一個回覆。
// 少了這一條的症狀不是錯誤，是「回覆了卻看不到」。
//
// 回傳 sql.ErrNoRows 代表「這篇貼文下沒有這則留言」（不存在、或屬於別篇），
// 由呼叫端決定那是 404。其他錯誤原樣回傳。
//
// 不需要軟刪除檢查：forum_post_comments 沒有 deleted_at（刪除是真刪除，見
// handleForumCommentDelete），因此「存在」就只是「那一列在」。
func (s *Server) forumParentCommentInfo(ctx context.Context, postID, parentID int64) (int, string, error) {
	var depth int
	var author string
	err := s.db.QueryRowContext(ctx,
		`SELECT depth, author_email FROM forum_post_comments WHERE id = ? AND post_id = ?`,
		parentID, postID).Scan(&depth, &author)
	return depth, author, err
}

// forumPostAuthorEmail 回傳某一篇「還活著」的貼文作者 email。
//
// 用途是「有人對這篇貼文留言時，通知應該寄給誰」。條件帶上 deleted_at IS NULL
// 與 forumPostVisibleByID 一致：對一篇已刪除的貼文留言本來就會被前一關擋成 404，
// 這裡多帶一次只是讓「收件者是誰」與「這篇可不可見」用同一個判斷。
//
// 回傳 sql.ErrNoRows 代表這篇不存在或已刪除。
func (s *Server) forumPostAuthorEmail(ctx context.Context, postID int64) (string, error) {
	var author string
	err := s.db.QueryRowContext(ctx,
		`SELECT author_email FROM forum_posts WHERE id = ? AND deleted_at IS NULL`,
		postID).Scan(&author)
	return author, err
}

// handleForumComments 同時處理留言列表（GET）與新增留言（POST）。
//
// 兩者合併在同一個 handler 的原因：它們共用同一段路徑解析（取出 post_id），
// 而新增留言必須先確認這篇文章存在，兩者對 post_id 的語意要求完全一致。
func (s *Server) handleForumComments(w http.ResponseWriter, r *http.Request) {
	// 先剝掉 /comments 後綴再交給 forumPostIDFromPath；如此一來同一支解析函式
	// 可以同時服務 /posts/{id}、/posts/{id}/like、/posts/{id}/report。
	postID, err := forumPostIDFromPath(strings.TrimSuffix(r.URL.Path, "/comments"))
	if err != nil {
		badRequest(w, "invalid post id")
		return
	}
	if r.Method == http.MethodGet {
		// 母文章必須「還活著」才看得見它的留言，理由見 forumPostVisibleByID。
		//
		// 少了這一道檢查，症狀是：貼文詳情頁對一篇已刪除的貼文回 404、動態與搜尋
		// 都再也找不到它，而 GET /comments 仍會把整串留言（作者化名、內容、頭像、
		// 時間）原封不動奉上。刪除於是只做到「從頁面藏起來」，沒有做到「消失」——
		// 而那正是軟刪除要消除的那種無聲失敗：沒有任何錯誤，只是一個再也沒有人
		// 會去的端點還在吐資料。
		//
		// 與 POST 分支同一個檢查、同一個措辭（"post not found"）：同一支 handler
		// 的兩半對「貼文不存在」不該有兩種答案。
		visible, err := s.forumPostVisibleByID(r.Context(), postID)
		if err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 檢查文章失敗 post_id=%d: %v", postID, err)
			internalError(w, "unable to load forum post")
			return
		}
		if !visible {
			writeError(w, http.StatusNotFound, "post not found")
			return
		}
		// 預設只給 8 則，因為多數留言不會被展開；前端「看更多」才以 limit 放大。
		// 上限壓在 12 是為了防止有人直接請求 limit=100000 拖垮 DB 與回應體積。
		const initialCommentPageSize = 8
		const commentPageSize = 12
		limit := initialCommentPageSize
		offset := 0
		if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			// 上限同時擋掉「合法但過大」的值，僅檢查 >0 會讓一筆查詢掃過整張留言表。
			if err != nil || parsed <= 0 || parsed > commentPageSize {
				badRequest(w, "invalid comment limit")
				return
			}
			limit = parsed
		}
		if rawOffset := r.URL.Query().Get("offset"); rawOffset != "" {
			parsed, err := strconv.Atoi(rawOffset)
			if err != nil || parsed < 0 {
				badRequest(w, "invalid comment offset")
				return
			}
			offset = parsed
		}
		// 留言遞增排序（舊的在上），與文章的遞減排序相反：討論串的閱讀順序
		// 是由上而下。idx_forum_post_comments_post_id 讓 WHERE + ORDER BY 走索引。
		// id 作為次要排序鍵是必要的：created_at 是 DATETIME（秒級精度），
		// 同秒寫入的多筆留言若沒有 id 打破平手，分頁結果會不穩定而漏讀或重複。
		//
		// parent_id 與 depth 一起取回：層級由前端組樹（同一篇的留言一次全部載入，
		// 子留言的 created_at 必定晚於父留言，因此組樹時父留言一定在陣列裡），
		// 這裡刻意不組裝樹狀結構 —— 「一次取回整篇」與「組樹」是兩件事，而分頁
		// 語意（limit/offset/hasMore）在第一種下才是單純的一串列。
		rows, err := s.db.QueryContext(r.Context(), `
			SELECT fc.id, fc.author_email, pr.avatar_url AS author_avatar, fc.content, fc.created_at, fc.updated_at,
			       fc.parent_id, fc.depth
			FROM forum_post_comments fc
			LEFT JOIN forum_profiles pr ON pr.author_email = fc.author_email
			WHERE fc.post_id = ?
			ORDER BY fc.created_at ASC, fc.id ASC
			LIMIT ? OFFSET ?`, postID, limit, offset)
		if err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 載入留言失敗 post_id=%d: %v", postID, err)
			internalError(w, "unable to load comments")
			return
		}
		defer rows.Close()

		/*
		 * 整頁共用一把 media token，與貼文列表同一個判斷：同一位作者的頭像在
		 * 一頁留言裡會重複出現，一頁一把讓前端離開時只需刪一個 Redis key。
		 * 延遲到「這一頁真的有人有頭像」才簽發 —— 沒有人有頭像的討論串完全
		 * 不碰 Redis。
		 *
		 * LEFT JOIN 的理由見 forumPostFrom：一位從未建過個人資料的作者仍然有
		 * 留言，INNER JOIN 會讓那些留言整筆消失。
		 *
		 * 簽發失敗刻意是 best-effort：退回「這一頁全部沒有頭像」，而不是讓整支
		 * 端點回 502。Redis 故障時留言仍然讀得到，而頭像只是辨識度下降 ——
		 * 與 listForumFollows、handleForumPublicProfile、handleForumProfile
		 * 對同一件事的處理一致（也與 forumAuthor 對 DB 錯誤退化成匿名代號同源）。
		 // 一次失敗等於整頁都沒有頭像，也比「前三則有、後五則沒有」一致。
		*/
		mediaToken := ""
		avatarTokenFailed := false
		comments := make([]forumComment, 0)
		for rows.Next() {
			var comment forumComment
			// updated_at 可為 NULL（「從未編輯」，見 MigrateMySQL 第 28 步），
			// 與貼文投影的理由相同：直接掃進 time.Time 會讓整頁留言回 500。
			var updatedAt sql.NullTime
			// author_avatar 的 NULL 來自 LEFT JOIN（這位作者沒有個人資料列）。
			var authorAvatar sql.NullString
			if err := rows.Scan(&comment.ID, &comment.Author, &authorAvatar, &comment.Content, &comment.CreatedAt, &updatedAt,
				&comment.ParentID, &comment.Depth); err != nil {
				logger.ErrorfContext(r.Context(), "[FORUM] 讀取留言失敗 post_id=%d: %v", postID, err)
				internalError(w, "unable to read comments")
				return
			}
			comment.Edited = updatedAt.Valid
			comment.AuthorAvatar = authorAvatar.String
			// 與文章列表相同：Author 欄位暫存 email，轉成顯示名稱後再補上雜湊識別碼。
			// 每筆留言各查一次暱稱，屬 N+1，但單次請求上限 12 筆故最壞情況可控。
			authorEmail := comment.Author
			comment.Author = s.forumAuthor(r, authorEmail)
			comment.AuthorKey = s.forumAuthorKey(authorEmail)
			// 頭像走的是與貼文附圖同一個函式與同一把 token：呼叫端因此不必分辨
			// 「這張圖是頭像還是附圖」，釋放時也只需交出那一把 token。
			avatarName := s.forumImageFileName(comment.AuthorAvatar)
			if avatarName != "" && mediaToken == "" && !avatarTokenFailed {
				token, tokenErr := s.createMediaToken(r.Context())
				if tokenErr != nil {
					avatarTokenFailed = true
					logger.WarnfContext(r.Context(), "[FORUM] 建立留言頭像 token 失敗: %v", tokenErr)
				} else {
					mediaToken = token
				}
			}
			// 拿不到 token 的網址在瀏覽器裡是一張破圖，而「不顯示頭像」比破圖好。
			// 因此簽發失敗時把 avatarName 一併清掉，其餘欄位不受影響。
			if avatarName != "" && mediaToken == "" {
				avatarName = ""
			}
			comment.AuthorAvatar = s.forumImageURL(avatarName, mediaToken)
			comments = append(comments, comment)
		}
		if err := rows.Err(); err != nil {
			internalError(w, "unable to read comments")
			return
		}
		// hasMore 與文章列表同法：湊滿一頁就推測還有下一頁。
		// 此處 limit 由呼叫端決定，因此邊界 false positive 的機率略高於固定 pageSize。
		writeOK(w, map[string]interface{}{"items": comments, "hasMore": len(comments) == limit})
		return
	}

	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	// 只在寫入分支檢查 Origin：GET 是純讀取，且中介層 requireLoginForWrite
	// 對 GET 允許未登入者通過，此時加 origin 檢查只會擋掉正常的公開瀏覽。
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}

	var req createForumCommentRequest
	// 16 KB：2000 rune × 最多 4 bytes + JSON 冗餘的上界。沒有這個上限時，
	// 「2000 字」只是在**讀完整個 body 之後**才執行的檢查（見 decodeLimitedJSON
	// 的說明）—— 一個數百 MB 的本文會先完整進到記憶體裡。
	if err := decodeLimitedJSON(w, r, &req, 16<<10); err != nil {
		badRequest(w, "invalid request")
		return
	}
	// 先 TrimSpace 再驗證，順序有意義：若先驗長度再修剪，一個前後塞滿空白的
	// 剛好超限的留言會被拒；修剪後再驗，空白就不計入字數，
	// 而純空白內容也會被下面的空值檢查擋掉。
	req.Content = strings.TrimSpace(req.Content)
	if req.Content == "" {
		badRequest(w, "留言內容不可為空")
		return
	}
	// 用 rune 數而非 len(string)：len() 數的是位元組，一則 2000 字的中文留言
	// 會是 6000 個位元組而遭誤拒。rune 數才等於使用者看到的字數，
	// 也與 TEXT 欄位在 utf8mb4 下的實際容量一致。
	if len([]rune(req.Content)) > 2000 {
		badRequest(w, "留言最多 2000 字")
		return
	}
	// parentId 的形狀檢查排在所有資料庫查詢之前：它不需要任何庫存狀態，而
	// 「-1 是一個看起來像 id 的整數」正是它會被打進 SQL 的原因。放進去的話
	// 只會找不到父留言，然後使用者看到一句與他做的事無關的 404。
	if req.ParentID < 0 {
		badRequest(w, "invalid parent comment")
		return
	}

	// Schema 沒有外鍵，因此「文章是否存在」必須自行檢查，否則會留下孤兒留言。
	// deleted_at IS NULL 讓「對一篇已刪除的貼文留言」得到 404：它與貼文不
	// 存在對使用者是同一件事，而留言留在表裡只會是沒人看得見的孤兒。
	// （檢查本身見 forumPostVisibleByID。）
	visible, err := s.forumPostVisibleByID(r.Context(), postID)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 檢查文章失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to load forum post")
		return
	}
	// 回 404 而非 500：使用者操作沒有錯，是目標不存在，語意要對。
	if !visible {
		writeError(w, http.StatusNotFound, "post not found")
		return
	}

	/*
	 * 回覆的父留言：存在、屬於同一篇、且還沒到層級上限。
	 *
	 * 兩個資料庫檢查分開回應而不是合成一個 400，因為它們對使用者的意義不同：
	 *   - 父留言不存在（或屬於別篇）→ 404。使用者點到的是一個過期的介面狀態
	 *     （例如在兩個分頁之間那則被刪了），重新載入就好。
	 *   - 父留言已經在第三層 → 400 並附上理由。這是產品規則，重試也不會成功。
	 *
	 * depth 由這裡讀出來、加一再寫入，而不是讓資料庫自己算：層級上限是業務規則
	 * （forumCommentMaxDepth），而它需要在「擋下」與「寫入」之間被讀一次。
	 *
	 * 檢查與寫入之間沒有交易，父留言可能在此時被刪掉而留下一個看不到的回覆 ——
	 * 與管理後台新增留言的孤兒窗口是同一個判斷（見 forum_admin_handlers.go 的
	 * POST 分支）：窗口是微秒級、後果是「一則不出現在任何樹裡的回覆」，而包成
	 * 交易要付出的是每次留言都多兩次往返。
	 */
	parentDepth := 0
	// parentAuthor 只在「這是一則回覆」時有意義：它是回覆通知的收件者。
	// 空字串代表「沒有父留言」，也就是這是一則頂層留言。
	parentAuthor := ""
	if req.ParentID > 0 {
		parentDepth, parentAuthor, err = s.forumParentCommentInfo(r.Context(), postID, req.ParentID)
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "parent comment not found")
			return
		}
		if err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 讀取父留言失敗 post_id=%d parent_id=%d: %v", postID, req.ParentID, err)
			internalError(w, "unable to load parent comment")
			return
		}
		if !forumParentDepthAllowsReply(parentDepth) {
			badRequest(w, "回覆已達最深層級")
			return
		}
	}
	depth := parentDepth + 1

	// 時間只取一次，插入與回應共用同一值，確保前端拿到的 createdAt
	// 與資料庫中的值完全一致（否則兩次 time.Now() 可能跨越一秒而對不上）。
	createdAt := time.Now()
	// id 由應用層在寫入前產生（資料庫的 id 不是 AUTO_INCREMENT）。
	// 這也讓「先組好物件、再落庫」成為可能：通知與回應都需要 id，
	// 而它不再依賴 INSERT 之後的回讀。
	id := idgen.Next()
	// 單一 INSERT 本身即具原子性，不需要交易：包起來只會多出 BEGIN/COMMIT 兩次往返。
	if _, err := s.db.ExecContext(r.Context(),
		`INSERT INTO forum_post_comments (id, post_id, parent_id, depth, author_email, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		// 再取一次 session 中繼資料作為作者；POST 已通過中介層的登入與停權檢查，
		// 因此不會是空字串。
		id, postID, req.ParentID, depth, s.sessions.ResolveUser(r), req.Content, createdAt); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 新增留言失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to create comment")
		return
	}
	// 這裡再呼叫一次 ResolveUser 會多一次 Redis 往返；因為上一次的值不在作用域內，
	// 沿用現狀以免改動行為。兩次呼叫讀的是同一個 session cookie，結果必然一致。
	author := s.sessions.ResolveUser(r)
	// 通知：頂層留言通知貼文作者，回覆則通知父留言作者（見
	// notifyForumCommentCreated）。刻意放在寫入成功之後、回應之前，且是
	// best-effort —— 通知失敗不會讓這則已經寫進資料庫的留言變成 500。
	s.notifyForumCommentCreated(r, postID, id, author, parentAuthor)
	// 作者頭像也帶上：這一則會被前端插進留言列表頭端，少了它會出現「剛po的
	// 那則沒有頭像、重新載入後就有了」（與 createForumPost 的同一個理由）。
	authorAvatarURL, _, err := s.forumAuthorAvatarURL(r.Context(), author, "")
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 讀取新留言作者頭像失敗: %v", err)
		internalError(w, "unable to read forum profile")
		return
	}
	// 直接回傳建立好的物件，前端可插入列表頭端而不必重新載入整頁。
	// ParentID 與 Depth 一起回：前端要把這一則掛進它回覆的那個位置，而「它是
	// 第幾層」決定了它下面還能不能再展開回覆框。
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"ok": true,
		"item": forumComment{
			ID: id, Author: s.forumAuthor(r, author), AuthorKey: s.forumAuthorKey(author),
			AuthorAvatar: authorAvatarURL,
			Content:      req.Content, CreatedAt: createdAt,
			ParentID: req.ParentID, Depth: depth,
		},
	})
}

// handleForumPostAction 是 /api/forum/posts/ 子樹的單一分派點。
//
// 為什麼用字串後綴判斷而不是在 ServeMux 註冊多條路由：net/http 的
// "/api/forum/posts/" 樣式會匹配整個子樹，無法在其中再區分 comments / like / report。
// 若要註冊 "/api/forum/posts/{id}/like" 這類樣式就得升級到 Go 1.22 的 method-pattern，
// 而目前這個檔案同時服務未登入的讀取與多種寫入，維持單一分派點較易審查。
//
// 判斷順序不可調換，這是本函式最容易出錯的地方：
//
//	/posts/1                              → GET 單篇／PUT 編輯／DELETE 軟刪除本人貼文
//	/posts/1/comments/2/report            → comment 檢舉
//	/posts/1/comments/2                   → PUT 編輯／DELETE 刪除本人留言
//	/posts/1/comments                     → 留言
//	/posts/1/like                         → 按讚
//	/posts/1/report                       → post 檢舉
//
// 三組順序各自有理由：
//   - 「留言檢舉」必須排在「留言列表」之前，因為兩者都以 /comments 開頭；
//     也必須排在「留言本體」之前，因為它同樣以 /comments 結尾而多一段。
//   - 「留言本體」必須排在「post 檢舉」之前：/posts/1/comments/2 結尾是數字
//     而非 /report，因此只要把後者的比對寫成「結尾是 /report」就不會誤觸，
//     這個順序是為了讓「哪一條規則吃掉這個路徑」在閱讀時不必反覆推算。
//   - 反過來，任何無法對應到上述子資源的子路徑（例如 /posts/1/abc）落到 404。
func (s *Server) handleForumPostAction(w http.ResponseWriter, r *http.Request) {
	trimmedPath := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/forum/posts/"), "/")
	if trimmedPath != "" && !strings.Contains(trimmedPath, "/") {
		if id, err := strconv.ParseInt(trimmedPath, 10, 64); err == nil && id > 0 {
			// 單篇資源有三種方法，各自是不同語意的三件事，因此分派在這裡做，
			// 而不是讓同一個 handler 裡用 switch 切換（那會讓「GET 與 DELETE
			// 的授權檢查順序」變成一段需要通讀才知道的程式碼）。
			switch r.Method {
			case http.MethodGet:
				s.handleForumPostDetail(w, r)
			case http.MethodPut:
				s.handleForumPostUpdate(w, r)
			case http.MethodDelete:
				s.handleForumPostDelete(w, r)
			default:
				methodNotAllowed(w)
			}
			return
		}
	}
	// 同時檢查後綴是 /report 且路徑中含 /comments/，兩個條件缺一不可：
	// 只看後綴會把 /posts/1/report 誤判為留言檢舉。
	if strings.HasSuffix(r.URL.Path, "/report") && strings.Contains(strings.TrimSuffix(r.URL.Path, "/report"), "/comments/") {
		s.handleForumReport(w, r, "comment")
		return
	}
	// 留言本體（/posts/1/comments/2）。刻意比對「/comments/ 之後剩下的整段
	// 是不是數字」，而不是只看有沒有 /comments/：那會讓 /posts/1/comments/abc
	// 掉進這個分支並在裡面才回 400，而它其實是個不存在的資源，404 才是對的
	// 語意（分支內的 400 只會讓呼叫端分不清「網址打錯」與「參數不合法」）。
	if commentID, ok := forumCommentIDFromPath(r.URL.Path); ok {
		switch r.Method {
		case http.MethodPut:
			s.handleForumCommentUpdate(w, r, commentID)
		case http.MethodDelete:
			s.handleForumCommentDelete(w, r, commentID)
		default:
			methodNotAllowed(w)
		}
		return
	}
	if strings.HasSuffix(r.URL.Path, "/comments") {
		s.handleForumComments(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/like") {
		s.handleForumPostLike(w, r)
		return
	}
	// 收藏與按讚是同一層級的切換（都是「我對這篇的狀態」），因此用同樣的
	// 尾綴分派形狀。兩個尾綴互不包含，先後順序不影響判定。
	if strings.HasSuffix(r.URL.Path, "/bookmark") {
		s.handleForumPostBookmark(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/repost") {
		s.handleForumPostRepost(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/report") {
		s.handleForumReport(w, r, "post")
		return
	}
	// 明示 404 而非讓子樹樣式一路比對到這裡才由預設 mux 處理，
	// 確保 /api/forum/posts/ 底下不認識的路徑不會誤落到其他 handler。
	http.NotFound(w, r)
}

// handleForumPostDetail 回傳單一篇文章，供永久連結頁（/forum/post/{id}）使用。
//
// 刻意走 loadForumPosts 而不是自己寫一支「SELECT 單列」：那一支函式承擔了
// 去識別化（Author 顯示名、AuthorKey 雜湊）、標籤、按讚與留言數、圖片 token
// 這些逐列處理，而「這三種來源必須回同一種欄位」正是它存在的理由（見
// forumPostProjection）。自己寫一份的症狀不是編譯錯誤，而是同一篇文章在首頁
// 與在永久連結頁長得不一样 —— 例如少了 AuthorTags 或圖片 token。
//
// 條件是主鍵等值，pageSize 給 1：hasMore 在這個呼叫端沒有讀取意義，因此回應
// 刻意只帶 item、不帶 hasMore（避免前端以為還有下一頁）。
//
// 公開讀取且不需登入：貼文本來就是公開內容，而永久連結是給「收到連結的人」
// 用的 —— 要求對方先登入等於讓這條連結對匿名訪客完全失效。
func (s *Server) handleForumPostDetail(w http.ResponseWriter, r *http.Request) {
	postID, err := forumPostIDFromPath(r.URL.Path)
	if err != nil {
		badRequest(w, "invalid post id")
		return
	}
	posts, err := s.loadForumPosts(r, `fp.id = ?`, []interface{}{postID}, 1, 0)
	if err != nil {
		s.writeForumPostLoadError(w, err, "unable to load forum post")
		return
	}
	// 404 而非 200 + 空物件：永久連結頁的呼叫端要能區分「這篇被刪了」
	// 與「這篇還在」，而前者正是使用者會遇到的狀態（連結是舊的）。
	if len(posts) == 0 {
		writeError(w, http.StatusNotFound, "post not found")
		return
	}
	writeOK(w, map[string]interface{}{"item": posts[0]})
}

// handleForumPostUpdate 讓作者修改自己的貼文本文，並可一併換圖或移除附圖。
//
// 授權與刪除完全相同：把 author_email 放進 UPDATE 的 WHERE 條件，而不是
// 「先 SELECT 查作者、再 UPDATE」—— 後者兩步之間有窗口，攻擊者可以在那個
// 窗口裡替換目標 id，而症狀是他剛好改到別人的文章。
//
// 附圖的處理違反上面那條「單一 UPDATE」的直覺，但有不一樣的理由：換圖需要
// 先讀出「目前的檔名」才能 (1) 在「保持不變」時寫回原值、(2) 在更新成功後
// 回收舊檔。那一讀（SELECT ... WHERE id AND author_email AND deleted_at）與
// 隨後的 UPDATE 帶**同一組**授權條件，因此讀與寫之間縱使有窗口，看到的仍是
// 「自己、而且存在」的那一列；UPDATE 的 0 列回 404 仍是權威判定。
//
// 刻意不記稽核（理由與 handleForumPostDelete 的同一處）：稽核紀錄的 actor 是
// 管理員，而這是使用者改自己的東西。稽核要能回答「誰動了這篇文章」，而答案
// 此刻就是 author_email —— 它被寫在那一列裡。真的需要追「這篇的原文」時，
// 稽核表本來就答不出來（見 docs/KNOWN_ISSUES.md 的已知問題：只存截斷後的值）。
//
// 回應刻意只回 ok：前端已經拿得到自己剛才送出的內容與圖片網址（換圖時那張
// 圖是它自己上傳的），而回一份 forumPost 會讓呼叫端多處理一種「單篇形狀」
// （圖片 token 是新簽的、AuthorTags 要再查一次）。
func (s *Server) handleForumPostUpdate(w http.ResponseWriter, r *http.Request) {
	author := s.sessions.ResolveUser(r)
	// 縱深防禦：中介層 requireLoginForWrite 已對 PUT 做過登入與停權檢查。
	if author == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}
	postID, err := forumPostIDFromPath(r.URL.Path)
	if err != nil {
		badRequest(w, "invalid post id")
		return
	}
	var req updateForumPostRequest
	// 64 KB：內容上限 10000 rune（× 4 bytes 最壞 40 KB）加 JSON 冗餘。
	if err := decodeLimitedJSON(w, r, &req, 64<<10); err != nil {
		badRequest(w, "invalid request")
		return
	}
	// 驗證規則與 createForumPost 逐字相同（先 TrimSpace 再量字數）。刻意寫兩份
	// 而不抽成共用函式：它們是兩條授權不同的路徑，而共用函式會讓「其中一條
	// 改了上限、另一條沒改」變成一個看不見的差異 —— 兩份各自只有三行。
	req.Content = strings.TrimSpace(req.Content)
	if req.Content == "" {
		badRequest(w, "內容不可為空")
		return
	}
	if len([]rune(req.Content)) > 10000 {
		badRequest(w, "內容最多 10000 字")
		return
	}
	// 附圖：先讀出目前的庫值。這個讀取與 UPDATE 帶同一組授權條件（見函式說明），
	// 而 0 列（不存在／不是你的／已軟刪除）與 UPDATE 的 0 列共用同一個 404。
	var currentImageRaw string
	err = s.db.QueryRowContext(r.Context(),
		`SELECT image_url FROM forum_posts WHERE id = ? AND author_email = ? AND deleted_at IS NULL`,
		postID, author).Scan(&currentImageRaw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		logger.ErrorfContext(r.Context(), "[FORUM] 讀取貼文附圖失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to load forum post")
		return
	}
	currentNames := s.forumImageFileNames(currentImageRaw)
	nextNames := append([]string{}, currentNames...)
	releasedNames := make([]string, 0)
	if req.ImageURLs != nil {
		// 全量替換。
		nextNames = make([]string, 0, len(*req.ImageURLs))
		for _, u := range *req.ImageURLs {
			if strings.TrimSpace(u) == "" {
				continue
			}
			name := s.forumImageFileName(u)
			if name == "" {
				badRequest(w, "附圖必須是上傳到本站的圖片")
				return
			}
			nextNames = append(nextNames, name)
		}
		// 去重
		{
			seen := map[string]bool{}
			dedup := nextNames[:0]
			for _, n := range nextNames {
				if seen[n] {
					continue
				}
				seen[n] = true
				dedup = append(dedup, n)
			}
			nextNames = dedup
		}
		// 所有權檢查
		for _, name := range nextNames {
			if containsString(currentNames, name) {
				continue
			}
			attachable, err := s.forumFileAttachable(r.Context(), name, author)
			if err != nil {
				logger.ErrorfContext(r.Context(), "[FORUM] 檢查換圖所有權失敗 filename=%s: %v", name, err)
				internalError(w, "unable to verify image ownership")
				return
			}
			if !attachable {
				badRequest(w, "附圖必須是自己上傳的圖片")
				return
			}
		}
		// 回收被移除的
		for _, old := range currentNames {
			if !containsString(nextNames, old) {
				releasedNames = append(releasedNames, old)
			}
		}
	} else if req.ImageURL != nil {
		value := strings.TrimSpace(*req.ImageURL)
		if value == "" {
			// 移除所有附圖
			releasedNames = append(releasedNames, currentNames...)
			nextNames = nil
		} else {
			name := s.forumImageFileName(value)
			if name == "" {
				badRequest(w, "附圖必須是上傳到本站的圖片")
				return
			}
			if !containsString(currentNames, name) {
				attachable, err := s.forumFileAttachable(r.Context(), name, author)
				if err != nil {
					logger.ErrorfContext(r.Context(), "[FORUM] 檢查換圖所有權失敗 filename=%s: %v", name, err)
					internalError(w, "unable to verify image ownership")
					return
				}
				if !attachable {
					badRequest(w, "附圖必須是自己上傳的圖片")
					return
				}
			}
			// 單圖模式：替換成單一張
			for _, old := range currentNames {
				if old != name {
					releasedNames = append(releasedNames, old)
				}
			}
			nextNames = []string{name}
		}
	}
	nextImageJSON := forumImageFileNamesToJSON(nextNames)
	/*
	 * 分類的更新是「有送才改」。
	 *
	 * 與附圖不同的一點：附圖的三態裡有「移除」（空字串），而分類的對應值是 0，
	 * 也就是 category_id 的預設值 —— 兩者都是合法值，因此必須用指標判斷
	 * 「使用者到底有沒有碰這個欄位」。用 `if req.CategoryID != 0` 會讓
	 * 「把貼文移回未分類」永遠做不到（帶 0 等於沒送），而那正是這個欄位最常見
	 * 的操作之一（分類選錯了要改）。
	 *
	 * 兩個分支而不是在 SQL 裡用 COALESCE：category_id 是 NOT NULL 且 0 有意義，
	 * 而 COALESCE(?, category_id) 在「送到 0」時會存 0（看起來正確），但它把
	 * 「沒送」與「送到 0」的判斷交給 SQL 的 NULL 語意 —— 那是這個欄位唯一
	 * 容易寫錯的地方，而錯了之後症狀是「分類改了但貼文沒動」或反之。
	 */
	var result sql.Result
	if req.CategoryID != nil {
		if *req.CategoryID != 0 {
			exists, err := s.forumCategoryByID(r.Context(), *req.CategoryID)
			if err != nil {
				logger.ErrorfContext(r.Context(), "[FORUM] 檢查分類失敗 category_id=%d: %v", *req.CategoryID, err)
				internalError(w, "unable to load forum category")
				return
			}
			if exists == nil {
				badRequest(w, "invalid category")
				return
			}
		}
		result, err = s.db.ExecContext(r.Context(),
			`UPDATE forum_posts SET content = ?, image_url = ?, category_id = ?, updated_at = ? WHERE id = ? AND author_email = ? AND deleted_at IS NULL`,
			req.Content, nextImageJSON, *req.CategoryID, time.Now(), postID, author)
	} else {
		result, err = s.db.ExecContext(r.Context(),
			`UPDATE forum_posts SET content = ?, image_url = ?, updated_at = ? WHERE id = ? AND author_email = ? AND deleted_at IS NULL`,
			req.Content, nextImageJSON, time.Now(), postID, author)
	}
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 編輯本人貼文失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to update forum post")
		return
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		http.NotFound(w, r)
		return
	}
	for _, released := range releasedNames {
		s.releaseForumImage(r.Context(), released, author)
	}
	// 索引必須跟著更新，否則搜尋結果會是舊內容 —— 而「改了字、搜尋還是舊字」
	// 是使用者最難自己察覺的一種錯誤。刻意 best-effort：索引失敗只記日誌，
	// 理由與 createForumPost 的同一處（使用者路徑的索引失敗不記稽核）。
	if err := s.reindexForumPostByID(r.Context(), postID); err != nil {
		logger.WarnfContext(r.Context(), "[FORUM] 重建編輯後的搜尋索引失敗 post_id=%d: %v", postID, err)
	}
	writeOK(w, map[string]bool{"ok": true})
}

// handleForumCommentUpdate 讓作者修改自己的留言。
//
// 授權條件刻意是三個欄位而不是一個：id + author_email（是這則留言嗎、是你的嗎）
// 加上 post_id（它掛在那篇文章底下嗎）。少了 post_id 那一項，使用者就能拿
// 「A 文章的留言 id」對「B 文章的留言 id 路由」送出 PUT —— 授權仍然成立
// （他確實是那則留言的作者），但呼叫端以為自己改的是另一篇文章的留言。
// 那不會造成越權，卻會讓「我在 B 篇底下編輯留言」的結果在 A 篇生效。
//
// 第四個條件是母文章必須還活著（EXISTS ... deleted_at IS NULL）：一篇已被軟刪除的
// 貼文（MigrateMySQL 第 30 步）在任何頁面都不存在，改它底下的留言只會產生一筆
// 沒有人看得見的改動。把條件放進 UPDATE 本身而不是先查再改，是為了讓「貼文在兩
// 次查詢之間被刪掉」這個競態沒有落點 —— 與 handleForumPostDelete 把作者條件放進
// DELETE 本身是同一個理由。影響 0 列時回 404，與「留言不存在」同一種回應。
func (s *Server) handleForumCommentUpdate(w http.ResponseWriter, r *http.Request, commentID int64) {
	author := s.sessions.ResolveUser(r)
	if author == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}
	postID, err := forumPostIDFromPath(r.URL.Path)
	if err != nil {
		badRequest(w, "invalid post id")
		return
	}
	var req updateForumCommentRequest
	// 16 KB：留言上限 2000 rune，理由見 createForumCommentRequest 那一處。
	if err := decodeLimitedJSON(w, r, &req, 16<<10); err != nil {
		badRequest(w, "invalid request")
		return
	}
	// 與 handleForumComments 的新增分支相同：先修剪再驗證，2000 字上限與
	// forum_post_comments.content 的業務上限一致。
	req.Content = strings.TrimSpace(req.Content)
	if req.Content == "" {
		badRequest(w, "留言內容不可為空")
		return
	}
	if len([]rune(req.Content)) > 2000 {
		badRequest(w, "留言最多 2000 字")
		return
	}
	result, err := s.db.ExecContext(r.Context(),
		`UPDATE forum_post_comments SET content = ?, updated_at = ?
		 WHERE id = ? AND author_email = ? AND post_id = ?
		   AND EXISTS (SELECT 1 FROM forum_posts p
		               WHERE p.id = forum_post_comments.post_id AND p.deleted_at IS NULL)`,
		req.Content, time.Now(), commentID, author, postID)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 編輯本人留言失敗 post_id=%d comment_id=%d: %v", postID, commentID, err)
		internalError(w, "unable to update comment")
		return
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		// 與貼文編輯同一個理由：不區分「不存在」與「不是你的」。
		http.NotFound(w, r)
		return
	}
	writeOK(w, map[string]bool{"ok": true})
}

// forumCommentSubtreeJoin 與 forumCommentSubtreeCondition 是「這一則留言及其所有
// 回覆」的 SQL 骨幹，兩個常數必須成對使用。
//
// 為什麼刪除要是整個子樹而不是只有那一列：留言有了層級之後，「父留言消失、回覆
// 留在原地」會出現兩種壞結果 —— 回覆變成沒有人掛鈎的孤兒（前端組樹時只能放回
// 最上層，於是一句「我同意三樓」漂在第一層），以及它繼承的 depth 讓它看起來還
// 嵌在一個不存在的地方。連子樹一起刪讓「每一則可見的回覆都看得見它的父留言」
// 這個不變式成立，而前端組樹正是靠它。
//
// 為什麼用多表 DELETE 的自我 JOIN 而不是子查詢：MySQL 不允許在 DELETE 的目標表
// 上掛子查詢（ERROR 1093），而繞過它的兩種已知辦法都不理想 —— 包一層衍生表只在
// 最佳化器選擇「具現化」時合法（見 MySQL 8 手冊對 Restrictions on Subqueries 的
// 例外條款），遞迴 CTE 則不能用在 DELETE 上。JOIN 沒有這條限制，也剛好是
// 「沿著 parent_id 往上走兩層」最自然的寫法。
//
// 三路徑對應三層上限：c 自己（被刪的那一則）、parent1（回覆它的）、parent2（回覆
// 它的回覆的）。層級上限是 forumCommentMaxDepth = 3，因此子孫最多兩層；上限若
// 提高，這裡要一起加一路徑 —— 那是刻意換來的單純，而這一處會是最明顯的需要跟著
// 改的地方（見 forumCommentMaxDepth 的說明）。
//
// JOIN 全部走主鍵（parent1.id / parent2.id 是 forum_post_comments 的主鍵），
// 因此成本是「這篇貼文的留言數 × 幾次主鍵查找」，而不是全表掃描。
//
// 授權語意刻意不在這兩個常數裡：呼叫端用自己的 JOIN 補上「那一則是誰的、母文章
// 還活著嗎」，而這裡只負責找出子樹。少了作者條件的那一版（後台）因此必須自己補。
const forumCommentSubtreeJoin = `FROM forum_post_comments c
	LEFT JOIN forum_post_comments parent1 ON parent1.id = c.parent_id
	LEFT JOIN forum_post_comments parent2 ON parent2.id = parent1.parent_id`

// forumCommentSubtreeCondition 是 forumCommentSubtreeJoin 的配對 WHERE。
//
// 佔位符依序是 post_id、留言 id、留言 id、留言 id（後三個是同一則：自己、父、
// 祖父）。呼叫端必須把自己的授權 JOIN 插在 JOIN 子句裡，並把這個條件放在 WHERE。
const forumCommentSubtreeCondition = `c.post_id = ? AND (c.id = ? OR parent1.id = ? OR parent2.id = ?)`

// forumCommentSubtreeDelete 執行「某一篇貼文下某一則留言及其所有回覆」的刪除，
// 回傳真正刪掉的列數。
//
// 抽成函式而不是讓兩個呼叫端各寫一次那句 SQL：這句話的有效性（四張自我 JOIN 的
// 語法、佔位符順序、授權 JOIN 的位置）沒有任何單元測試盯得住，而兩份各寫一次的
// 遲早會有一份忘記跟著 forumCommentMaxDepth 改。單一來源也讓它變成**可執行測試**
// 的對象 —— 形狀斷言只釘得住字串，釘不住「MySQL 收不收這句 DELETE」。
//
// scopeJoin 是呼叫端的授權 JOIN（哪一篇貼文還活著、那一則是誰寫的），它的佔位符
// 排在 WHERE 之前，因此呼叫端的 args 也要排在最前。子樹條件本身不帶任何授權：
// 少了作者條件的那一版（後台）因此必須自己補，而補了的那一版（使用者）也只檢查
// 被指定的那一列 —— 子孫可能不是同一個人寫的。
//
// 回傳 0 代表 scopeJoin 沒有匹配到任何列（留言不存在、屬於別篇、不是你的、母文章
// 已軟刪除），呼叫端自行決定那是 404 還是靜默結束。
func forumCommentSubtreeDelete(ctx context.Context, db forumCommentExecer,
	postID, commentID int64, scopeJoin string, scopeArgs ...any) (int64, error) {
	conditionArgs := make([]any, 0, 4+len(scopeArgs))
	conditionArgs = append(conditionArgs, scopeArgs...)
	conditionArgs = append(conditionArgs, postID, commentID, commentID, commentID)
	result, err := db.ExecContext(ctx,
		`DELETE c `+forumCommentSubtreeJoin+"\n\t\t"+scopeJoin+"\n\t\t WHERE "+forumCommentSubtreeCondition,
		conditionArgs...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// forumCommentExecer 是 *sql.DB 與 *sql.Tx 的共同部分：使用者端的刪除直接打資料庫，
// 後台端的刪除在交易裡（稽核與刪除必須同一筆交易）。只宣告用到的那個方法，
// 因此測試可以用任何實作替身，而兩個呼叫端都不必包一層。
type forumCommentExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// handleForumCommentDelete 讓作者刪除自己的留言。
//
// 為什麼這一條是必要的（而貼文早就能刪）：一則被人檢舉或回應得不舒服的留言，
// 使用者原本完全無法自己移除 —— 只能等管理員。而貼文的同一個動作早就存在，
// 兩者不一致本身就是一個會被使用者當成 bug 回報的落差。
//
// 附帶的行為：留言消失後該貼文的 comment_count 會跟著少，但那是另一支查詢的
// 衍生子查詢（forumPostProjection 裡的 COUNT），下一次讀取自然就正確了，
// 因此這裡刻意不做「順便把計數欄位減一」—— 這個專案沒有計數快取欄位可減。
// 連帶刪除之後少的筆數等於子樹大小，而不是固定 1（見以下的子樹條件）。
func (s *Server) handleForumCommentDelete(w http.ResponseWriter, r *http.Request, commentID int64) {
	author := s.sessions.ResolveUser(r)
	if author == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}
	postID, err := forumPostIDFromPath(r.URL.Path)
	if err != nil {
		badRequest(w, "invalid post id")
		return
	}
	// 作者條件與母文章的可見性條件（forum_posts.deleted_at IS NULL）都寫進同一個
	// 原子操作裡：先查再刪會留下一個縫隙（貼文在兩次查詢之間被刪），而那個縫隙
	// 在這裡的症狀是 200 OK —— 沒有人會發現。因此「對一篇已軟刪除的貼文底下的留言
	// 按刪除」得到 404（與 API.md 的軟刪除表格同一種說法）。
	//
	// 子樹條件（forumCommentSubtreeJoin / …Condition）讓「刪除一則留言」連同它底下
	// 的回覆一起消失。授權走 root 這個 JOIN 而不是 WHERE：被刪的是整棵子樹，而子孫
	// 可能不是留言者本人寫的（別人回覆了你）—— 把 author_email 放進 WHERE 會把那些
	// 回覆留下，於是樹又出現孤兒。放進「那一則是誰的」JOIN 則只檢查被指定的那一列，
	// 不是每一列。確認框（posts.deleteCommentMessage）說的就是這件事。
	//
	// 兩者都是 INNER JOIN：root 或母文章不符合條件時整個 JOIN 沒有列，RowsAffected
	// 為 0，呼叫端因此回 404 —— 與舊的單列 DELETE 用 EXISTS 表達的是同一件事。
	//
	// RowsAffected 因此可能大於 1，而它正是回應給前端的 removed：畫面上要少幾則、
	// 貼文的留言數要減幾，都由這個數字回答，而不是前端自己推（前端只數得到已載入的
	// 那幾筆，未載入的子孫會讓留言數虛高到下次重載）。貼文的 comment_count 本身是
	// 衍生子查詢，重新載入自然正確。
	affected, err := forumCommentSubtreeDelete(r.Context(), s.db, postID, commentID,
		`JOIN forum_post_comments root
		      ON root.id = ? AND root.post_id = ? AND root.author_email = ?
		 JOIN forum_posts p ON p.id = ? AND p.deleted_at IS NULL`,
		commentID, postID, author, postID)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 刪除本人留言失敗 post_id=%d comment_id=%d: %v", postID, commentID, err)
		internalError(w, "unable to delete forum comment")
		return
	}
	// 0 列同時代表「留言不存在」「屬於別篇」「不是你的」「母文章已軟刪除」，
	// 不區分以免藉回應差異探測（與 handleForumCommentUpdate 同一個理由）。
	if affected == 0 {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "removed": affected})
}

// forumCommentIDFromPath 嘗試從 /api/forum/posts/{postID}/comments/{commentID}
// 取出留言 id；路徑不是這個形狀時回傳 false。
//
// 與 forumReportTargetID 分成兩支而不是合併：檢舉端點的路徑還多一段 /report，
// 而它需要的「取留言 id」動作與這一支逐字相同。把兩者合併會得到一個帶
// 「要不要剝掉 /report」參數的函式，而那個參數只對其中一個呼叫端有意義 ——
// 另一個傳錯值時症狀是靜默地把 "2/report" 當 id 去比對。
func forumCommentIDFromPath(path string) (int64, bool) {
	const marker = "/comments/"
	start := strings.Index(path, marker)
	if start < 0 {
		return 0, false
	}
	value := strings.Trim(strings.TrimPrefix(path[start+len(marker):], "/"), "/")
	// 多餘的路段（例如 /comments/2/abc）不算這個形狀：讓它落到 404 而不是
	// 試著解析。
	if strings.Contains(value, "/") {
		return 0, false
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// handleForumPostDelete 軟刪除登入者自己的貼文。
//
// 軟刪而非 DELETE FROM：刪除在本站的語意是「不再對外顯示」，不是「從資料庫
// 抹除」。實際效果是 UPDATE deleted_at，因此貼文、它的留言、按讚與檢舉紀錄
// 都還在，只是任何讀取路徑都看不到它（見 MigrateMySQL 第 30 步）。選擇軟刪
// 的兩個具體理由：使用者按下去的那一下沒有第二道確認以外的緩衝；以及檢舉
// 工單（forum_reports）指向的貼文不該在被處理後就再也無從對帳。
//
// 副作用是「什麼時候真的消失」不再是這個 handler 能回答的問題，因此清理
// 機制必須另外設計（目前刻意沒有，見 docs/KNOWN_ISSUES.md）。
func (s *Server) handleForumPostDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w)
		return
	}
	// 縱深防禦：中介層 requireLoginForWrite 已對 DELETE 做過登入與停權檢查。
	// 這一行的存在理由不是「沒有它會刪掉別人的文章」（WHERE 裡的 author_email
	// 本來就擋得住空字串），而是讓本檔檔頭宣告的那條規則成真：每一個會改動
	// 資料的 handler 都自己確認一次身分。一致性的理由是具體的 —— 這個函式
	// 旁邊就是同樣只改本人貼文的 handleForumPostUpdate，而那支有做檢查；
	// 沒有檢查的話，兩支的差異只能靠「其中一支剛好不需要」來解釋。
	author := s.sessions.ResolveUser(r)
	if author == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}
	postID, err := forumPostIDFromPath(r.URL.Path)
	if err != nil {
		badRequest(w, "invalid post id")
		return
	}
	// 將作者條件放進 UPDATE 本身，避免「先查作者、再刪除」之間的權限競態。
	// deleted_at IS NULL 讓重複刪除同一篇回 404（語意是「它已經不在了」），
	// 而不是假裝又成功了一次 —— 也順便避免把刪除時間覆寫成第二次的時間。
	result, err := s.db.ExecContext(r.Context(),
		`UPDATE forum_posts SET deleted_at = ? WHERE id = ? AND author_email = ? AND deleted_at IS NULL`,
		time.Now(), postID, author)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 刪除本人貼文失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to delete forum post")
		return
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		// 不區分貼文不存在、屬於他人或已被刪除，避免藉回應差異探測作者權限。
		http.NotFound(w, r)
		return
	}
	// 索引同步刻意不記稽核：這是使用者刪**自己**的貼文，不是後臺操作，而稽核紀錄
	// 的 actor 欄位記的是管理員。寫一筆 actor 是使用者的「post.index_failed」
	// 只會讓稽核紀錄多一個讀不出意義的動作；使用者路徑的索引失敗只留日誌，
	// 後臺路徑才補稽核（見 recordPostIndexFailure）。
	//
	// 軟刪除一樣要移除索引：索引的用途是讓公開搜尋找得到內容，而軟刪的貼文
	// 在公開頁已經不存在。留著它只會製造「搜尋得到、點進去 404」的幽靈貼文。
	if err := s.unindexForumPost(r.Context(), postID); err != nil {
		logger.WarnfContext(r.Context(), "[FORUM] 移除本人貼文的搜尋索引失敗 post_id=%d: %v", postID, err)
	}
	writeOK(w, map[string]bool{"ok": true})
}

// handleForumReport 處理文章與留言的檢舉，targetType 為 "post" 或 "comment"。
//
// targetType 只由 handleForumPostAction 以字面值傳入，永遠不是使用者可控的輸入，
// 這是下方能安全地把 table 名稱拼進 SQL 的前提。
func (s *Server) handleForumReport(w http.ResponseWriter, r *http.Request, targetType string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}
	var req forumReportRequest
	// 8KB 遠大於 500 字的中文內容，卻能擋下夾帶大量資料的請求。
	// 檢舉原因在此加上下限，因為它是管理員審查時唯一線索。
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		badRequest(w, "invalid request")
		return
	}
	// 同樣先修剪再驗證：純空白的檢舉理由不應算作有效理由。
	req.Reason = strings.TrimSpace(req.Reason)
	// 500 的上限與 forum_reports.reason VARCHAR(500) 對齊。VARCHAR 在 utf8mb4 下
	// 以字元計數，因此必須用 rune 數檢查，len(string) 會誤拒合法內容。
	if req.Reason == "" || len([]rune(req.Reason)) > 500 {
		badRequest(w, "檢舉原因需為 1 至 500 字")
		return
	}
	// 目標 id 的取法因 post 與 comment 而異，因此抽成獨立純函式。
	targetID, err := forumReportTargetID(r.URL.Path, targetType)
	if err != nil {
		badRequest(w, "invalid report target")
		return
	}
	var count int
	// table 名稱以字串拼接而非字串格式化佔位符（MySQL 不支援），安全性仰賴
	// 上述 targetType 非使用者可控這項前提。
	//
	// 條件與 table 分開寫，因為兩者都依目標類型而異，而這正是它必須分開的原因：
	// 留言是一次 DELETE（forum_post_comments 沒有軟刪除），貼文卻必須是「還活著
	// 的」。對一篇已經被軟刪除的貼文（MigrateMySQL 第 30 步）開出的檢舉，會產生
	// 一張指向沒有人打得開的內容的工單 —— 覆核者在佇列裡看到的是一篇本來就該
	// 消失的貼文，而它還躺在 pending 清單裡等著人處理。
	//
	// 留言刻意不連帶檢查母文章：留言本身沒有刪除狀態，而檢舉佇列存在的理由就是
	// 讓覆核者看見「當時被檢舉的是什麼」（見 forum_admin_handlers.go 對報告
	// 目標查找不過濾軟刪除的說明）。
	table := "forum_posts"
	condition := "id = ? AND deleted_at IS NULL"
	if targetType == "comment" {
		table = "forum_post_comments"
		condition = "id = ?"
	}
	// 檢查目標存在，否則會產生指向不存在內容的檢舉紀錄，讓管理介面出現幽靈資料。
	if err := s.db.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM "+table+" WHERE "+condition, targetID).Scan(&count); err != nil {
		internalError(w, "unable to load report target")
		return
	}
	if count == 0 {
		writeError(w, http.StatusNotFound, "content not found")
		return
	}
	// status 明確寫成 'PENDING' 而非依賴欄位預設值，讓審查佇列的查詢條件
	// 與實際寫入值在同一處可見。
	// 檢舉 id 由應用層產生。公開端刻意不回傳它，但它仍然是主鍵，
	// 因此必須在 INSERT 之前就有值。
	_, err = s.db.ExecContext(r.Context(), `
		INSERT INTO forum_reports (id, target_type, target_id, reporter_email, reason, status, created_at)
		VALUES (?, ?, ?, ?, ?, 'PENDING', ?)`, idgen.Next(), targetType, targetID, s.sessions.ResolveUser(r), req.Reason, time.Now())
	if err != nil {
		// 1062 = ER_DUP_ENTRY。forum_reports 上的
		// UNIQUE KEY uq_forum_reports_reporter_target (reporter_email, target_type, target_id)
		// 是「同一人不能重複檢舉同一內容」的真正防線，而且它同時擋下
		// 使用者送出兩次與兩個分頁同時送出兩次的競態——不需要額外的應用層鎖。
		// 這裡用型別斷言而非 errors.As：go-sql-driver 直接回傳 *mysql.MySQLError，
		// 中間沒有包裝層，斷言足夠；handleForumProfile 用 errors.As 是較保守的寫法。
		if mysqlErr, ok := err.(*mysql.MySQLError); ok && mysqlErr.Number == 1062 {
			// 409 Conflict 而非 400：請求語意正確，是資源狀態衝突。
			writeError(w, http.StatusConflict, "你已檢舉過此內容")
			return
		}
		logger.ErrorfContext(r.Context(), "[FORUM] 建立檢舉失敗 type=%s target_id=%d: %v", targetType, targetID, err)
		internalError(w, "unable to create report")
		return
	}
	// 只回 ok，不回傳檢舉紀錄 id：公開端沒有任何用途需要它，
	// 少回一個欄位就少洩漏一點內部結構。
	writeJSON(w, http.StatusCreated, map[string]bool{"ok": true})
}

// forumReportTargetID 從請求路徑取出被檢舉對象的 id。
// 純函式：不碰資料庫，也不依賴 Server，便于測試與推導。
func forumReportTargetID(path, targetType string) (int64, error) {
	if targetType == "comment" {
		// 留言 id 埋在 /posts/{postID}/comments/{commentID}/report 中段，
		// 無法用前綴去除法解析，因此先定位 /comments/ 再切前後綴。
		marker := "/comments/"
		start := strings.Index(path, marker)
		if start < 0 {
			return 0, fmt.Errorf("missing comment id")
		}
		value := strings.TrimSuffix(strings.TrimPrefix(path[start+len(marker):], "/"), "/report")
		id, err := strconv.ParseInt(value, 10, 64)
		// <= 0 一併拒絕：資料庫的 id 皆為正數（雪花演算法產生的值），0 與負值只可能
		// 來自惡意或異常輸入，放行等於讓無意義的查詢打到 DB。
		if err != nil || id <= 0 {
			return 0, fmt.Errorf("invalid comment id")
		}
		return id, nil
	}
	// post 與 like 兩條路徑共用同一種「取第一段數字」的形式。
	return forumPostIDFromPath(path)
}

// forumPostIDFromPath 從 /api/forum/posts/{id}[/子資源...] 中取出文章 id。
//
// 前綴 /api/forum/posts/ 與 server.go 的路由註冊是硬耦合的：一旦路由前綴改動，
// 這裡就會對所有帶子資源的路徑解析失敗，因此兩處必須同步修改。
func forumPostIDFromPath(path string) (int64, error) {
	trimmed := strings.TrimPrefix(path, "/api/forum/posts/")
	// 容忍結尾斜線：/api/forum/posts/1/ 與 /api/forum/posts/1 應視為同一篇。
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		return 0, fmt.Errorf("missing post id")
	}
	// 在第一個斜線切斷，剩下的就是 /like、/report、/comments 等子資源。
	// 用 Index 而非 LastIndex：子資源之後若還有多餘段（如 /comments/2/report）
	// 也只取文章 id，後續交給各自的解析函式處理。
	if idx := strings.Index(trimmed, "/"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	postID, err := strconv.ParseInt(trimmed, 10, 64)
	// 轉型錯誤與非正值都視為無效，讓呼叫端回 400 而不是把奇怪的值送進 SQL。
	if err != nil || postID <= 0 {
		return 0, fmt.Errorf("invalid post id")
	}
	return postID, nil
}

// handleForumPostLike 切換按讚狀態：已讚則取消，未讚則新增。
//
// 刻意只有一個端點而沒有獨立的 DELETE：讚數是單純的計數開關，前端按鈕
// 永遠只需要「切到相反狀態」，這種語意用單一 POST 表達最不容易出錯。
func (s *Server) handleForumPostLike(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}

	// 縱深防禦：中介層 requireLoginForWrite 對 POST 已做過登入與停權檢查。
	// 這裡再確認一次，讓 handler 被單獨重用或日後改動路由時仍然安全。
	author := s.sessions.ResolveUser(r)
	if author == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}
	// 檢查順序刻意是「身分 → Origin → 路徑」：Origin 驗證成本最低且擋掉
	// 跨站偽造，放在碰資料庫之前可避免無謂的交易開銷。
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}

	postID, err := forumPostIDFromPath(r.URL.Path)
	if err != nil {
		badRequest(w, "invalid post id")
		return
	}

	// 交易邊界涵蓋「讀取目前狀態 → 寫入 → 重算數量 → 送出」。
	// 沒有交易時，「先 SELECT 再 INSERT」這兩步之間有窗口，兩個並發請求
	// 可能都讀到未讚而都送出 INSERT。
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 開始按讚交易失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to begin like transaction")
		return
	}
	// 安全網：本函式所有提早 return 的分支都會走到這裡。
	// Commit 成功之後再次呼叫 Rollback 會回 sql.ErrTxDone，屬預期且被忽略，
	// 因此「無論成功失敗都寫 defer」是安全且必要的。
	defer tx.Rollback()

	// 交易內確認文章存在：schema 沒有外鍵，否則會出現指向不存在文章的讚。
	// deleted_at IS NULL 與留言的存在性檢查同一個理由：對一篇已經刪掉的貼文
	// 按讚，只會在表裡留下一筆沒有人能再看到的讚。
	var postCount int
	if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM forum_posts WHERE id = ? AND deleted_at IS NULL`, postID).Scan(&postCount); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 檢查文章失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to load forum post")
		return
	}
	if postCount == 0 {
		writeError(w, http.StatusNotFound, "post not found")
		return
	}

	// 讀取自己對這篇文章的讚；主鍵是 (post_id, author_email)，
	// 因此這筆查詢是唯一的（最多一列），結果只可能是 0 或 1。
	var likeCount int
	if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM forum_post_likes WHERE post_id = ? AND author_email = ?`, postID, author).Scan(&likeCount); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 檢查按讚狀態失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to check like status")
		return
	}
	liked := likeCount > 0
	if liked {
		// DELETE 而非 UPDATE 設成某個停用旗標：讚沒有「歷史」語意，
		// 讓資料列完全消失可以讓唯一的索引同時是複合主鍵，保持結構簡單。
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM forum_post_likes WHERE post_id = ? AND author_email = ?`, postID, author); err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 取消按讚失敗 post_id=%d: %v", postID, err)
			internalError(w, "unable to remove like")
			return
		}
	} else {
		// 就算兩個請求都通過了上面的檢查而同時 INSERT，複合主鍵仍會讓
		// 其中一個收到 1062 而失敗——資料庫層是最終仲裁者。
		// 這一點與 handleForumReport 的 1062 處理不同：本函式沒有為 1062 特別分流，
		// 極端併發下該請求會以 500 結束。之所以可接受，是讚只是計數開關，
		// 使用者再按一次即可，不涉及金流或權限。
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO forum_post_likes (post_id, author_email, created_at) VALUES (?, ?, ?)`, postID, author, time.Now()); err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 新增按讚失敗 post_id=%d: %v", postID, err)
			internalError(w, "unable to add like")
			return
		}
	}

	// 在交易內重算總數：這次讀取會看到自己尚未 commit 的寫入，
	// 因此回傳的數字已包含本次切換，前端可直接採用而不用再請求一次列表。
	// 刻意不加 FOR UPDATE 鎖 forum_posts：那會讓同一篇熱門文章的所有按讚
	// 序列化執行，收益只為了一個計數欄位。
	var totalLikeCount int
	if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM forum_post_likes WHERE post_id = ?`, postID).Scan(&totalLikeCount); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 統計按讚數失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to count likes")
		return
	}

	if err := tx.Commit(); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 儲存按讚失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to save like")
		return
	}

	writeOK(w, map[string]interface{}{
		// 回傳切換後的新狀態而非原狀態，前端才能直接把 heart 圖示與數字換掉。
		"liked": !liked,
		"count": totalLikeCount,
	})
}

// handleForumPublicProfile 讓任何人依 publicKey 取得某位使用者的公開資料。
//
// 這是論壇中唯一不需要登入就能查詢特定使用者的端點，因此它只接受雜湊後的
// publicKey 而不接受 email——呼叫端手上永遠拿不到原始地址可查。
//
// 回應多帶一個 avatarUrl（這位使用者的頭像，沒有時為空字串）：公開頁的標題列
// 因此不必為了顯示一顆頭像再打一次請求。另帶一個 following（我是否追蹤了這個
// 人）：未登入時為 false。
// 它只反映「請求者」的狀態，不是這位使用者的追蹤者數 —— 追蹤關係刻意完全
// 私有（見 forum_follow_handlers.go 的檔頭），因此這裡沒有任何聚合值。
func (s *Server) handleForumPublicProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	// 長度檢查只為擋掉明顯無效的輸入；真正的比對靠 SQL 的等值條件，
	// 而兩把識別碼的欄位都有索引（public_key 是 MigrateMySQL 第 20 步、
	// public_key_hmac 是第 39 步），不會因此變成全表掃描。
	if len(key) != 64 {
		badRequest(w, "invalid profile key")
		return
	}

	// email 只在這裡用於查追蹤狀態與現算 publicKey，不會出現在回應中。
	me := s.sessions.ResolveUser(r)

	var email, nickname, bio, avatar string
	// 依兩把公開識別碼查詢，而不是 author_email：
	//   public_key_hmac  ── 目前形態（HMAC，MigrateMySQL 第 39 步加的欄位）
	//   public_key       ── 舊形態（SHA-256，第 16 步以 SHA2(author_email, 256) 回填，
	//                        與 publicForumKey 的演算法一致，兩邊必須對齊）
	// 兩個條件都留著是因為舊連結（書籤、外部貼文）用的還是舊值；只查新欄位會讓
	// 那些連結變成「使用者存在但頁面查不到」。MySQL 對兩個索引欄位的 OR 走 index
	// merge，不會退化成全表掃描。
	err := s.db.QueryRowContext(r.Context(),
		`SELECT author_email, nickname, bio, avatar_url FROM forum_profiles WHERE public_key_hmac = ? OR public_key = ? LIMIT 1`,
		key, key).Scan(&email, &nickname, &bio, &avatar)
	if err == sql.ErrNoRows {
		// 找不到時回 200 加預設值而非 404：前端（/forum/others-profile）
		// 因此不必處理錯誤分支，也不會因為狀態碼差異而洩漏
		// 「這個 key 對應的 email 存在過但從未建檔」這類資訊。
		//
		// 刻意不放 following 鍵：沒有對應的 profile 就不存在「可追蹤的對象」
		// （對方可能從未建檔），前端以「無此鍵」判斷不渲染追蹤鈕。
		writeOK(w, map[string]interface{}{
			"nickname": "匿名使用者",
			"bio":      "這位使用者尚未設定公開資料。",
		})
		return
	}
	// 必須把 ErrNoRows 與其他錯誤分開：前者是正常情況，後者要回 500。
	if err != nil {
		internalError(w, "unable to load public profile")
		return
	}

	// 頭像的完整網址在這裡現組（庫中只存檔名，與貼文附圖同一個契約），因此
	// 需要一把 media token。延遲簽發：沒有頭像的公開頁不碰 Redis。
	avatarURL := ""
	if name := s.forumImageFileName(avatar); name != "" {
		token, tokenErr := s.createMediaToken(r.Context())
		if tokenErr != nil {
			// 頭像載入失敗不該讓整份公開資料開天窗：回空字串，前端因此退回
			// 顯示暱稱首字，而暱稱與簡介仍然看得到（與下面追蹤狀態對 DB 錯誤
			// 退化成 false 是同一個取捨）。
			logger.WarnfContext(r.Context(), "[FORUM] 建立公開頭像 token 失敗: %v", tokenErr)
		} else {
			avatarURL = s.forumImageURL(name, token)
		}
	}

	payload := map[string]interface{}{"nickname": nickname, "bio": bio, "avatarUrl": avatarURL}
	// 自我追蹤被後端拒絕，因此自己的頁面顯示「追蹤中」是錯的，必須讓前端
	// 知道要把按鈕藏起來。
	if me != "" && me != email {
		var count int
		if err := s.db.QueryRowContext(r.Context(),
			`SELECT COUNT(*) FROM forum_follows WHERE follower_email = ? AND target_email = ?`,
			me, email).Scan(&count); err != nil {
			// 追蹤狀態查不到不應該讓整份公開資料開天窗：寧可回 false
			// （按鈕顯示成「追蹤」，使用者按下去就是切換，不會出錯），
			// 也不要把一份讀得到的暱稱與簡介一起拖掉。
			logger.WarnfContext(r.Context(), "[FORUM] 讀取追蹤狀態失敗: %v", err)
		}
		payload["following"] = count > 0
	}
	writeOK(w, payload)
}

// handleForumProfile 讀取（GET）與更新（PUT）自己的暱稱、簡介與頭像。
//
// 為什麼不用 publicKey 查詢自己的資料：server.go 的 requireLogin 已保證
// 身分，這裡直接用 session 中的 email 當主鍵查詢，語意最單純，
// 也不必處理「手上的 publicKey 過期」的情況。
//
// 頭像為什麼是這裡的一個欄位而不是獨立的 /api/forum/avatar 端點：forum_profiles
// 的 nickname 是 NOT NULL 且帶唯一索引（uq_forum_profiles_nickname），一條
// 「只改頭像」的路徑必須處理「這位使用者還沒有資料列」的情況，而那需要一個
// 合法的 nickname 才能 INSERT —— 於是又要決定「用哪個昵稱」，而任何決定都比
// 「讓頭像跟著資料表一起存」更糟。頭像與暱稱、簡介本來就是同一份公開資料的
// 三個欄位，讓它們共用同一次寫入也讓三者在交易上不可能不一致。
func (s *Server) handleForumProfile(w http.ResponseWriter, r *http.Request) {
	email := s.sessions.ResolveUser(r)
	// 路由已用 requireLogin 包住（含停權檢查），此處重複確認是縱深防禦。
	if email == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}

	switch r.Method {
	case http.MethodGet:
		var nickname, bio, avatar string
		err := s.db.QueryRowContext(r.Context(),
			`SELECT nickname, bio, avatar_url FROM forum_profiles WHERE author_email = ?`, email).Scan(&nickname, &bio, &avatar)
		if err == sql.ErrNoRows {
			// 尚未建立資料檔時回空字串（而非預設暱稱），
			// 讓前端可以顯示「尚未設定」並把欄位留空供使用者填寫。
			nickname, bio, avatar = "", "", ""
		} else if err != nil {
			internalError(w, "unable to load profile")
			return
		}
		avatarURL := ""
		// 頭像的完整網址在這裡現組（資料庫只存檔名，見 MigrateMySQL 第 29 步），
		// 因此與貼文附圖一樣需要一把 media token。延遲到「真的有頭像」才簽發：
		// 沒有頭像的這一頁不碰 Redis。
		//
		// 簽發失敗刻意只記日誌：暱稱與簡介仍然要能顯示，讓「看不到自己的資料」
		// 只因為 Redis 故障是不對的取捨。頭像退回首字，與 handleForumPublicProfile
		// 與 listForumFollows 對同一件事的處理一致。
		if name := s.forumImageFileName(avatar); name != "" {
			if token, tokenErr := s.createMediaToken(r.Context()); tokenErr != nil {
				logger.WarnfContext(r.Context(), "[FORUM] 建立個人頭像 token 失敗: %v", tokenErr)
			} else {
				avatarURL = s.forumImageURL(name, token)
			}
		}
		writeOK(w, map[string]string{"nickname": nickname, "bio": bio, "avatarUrl": avatarURL})
	case http.MethodPut:
		if !s.isTrustedOrigin(r) {
			writeError(w, http.StatusForbidden, "invalid origin")
			return
		}
		var req forumProfileRequest
		// 4 KB：暱稱 30 rune + 簡介 500 rune + 頭像網址（純檔名，上限 128
		// 字元）。三者都遠遠低於這個上限，因此它不是業務校驗而是灌水防線。
		if err := decodeLimitedJSON(w, r, &req, 4<<10); err != nil {
			badRequest(w, "invalid request")
			return
		}
		// 兩欄都先修剪。暱稱若保留前後空白，可能與另一個使用者「看起來相同、
		// 實際卻繞過唯一索引」；簡介則會在前端顯示時產生多餘空行。
		req.Nickname = strings.TrimSpace(req.Nickname)
		req.Bio = strings.TrimSpace(req.Bio)
		if req.Nickname == "" {
			badRequest(w, "暱稱不可為空")
			return
		}
		// 30 的上限與 forum_profiles.nickname VARCHAR(30) 對齊；
		// VARCHAR 以字元計，故以 rune 檢查而非 len(string)。
		if len([]rune(req.Nickname)) > 30 {
			badRequest(w, "暱稱最多 30 字")
			return
		}
		// 簡介可以為空（新增個人簡介時先留白是常見動線），但不得超過 500 字。
		if len([]rune(req.Bio)) > 500 {
			badRequest(w, "個人簡介最多 500 字")
			return
		}
		// 頭像與貼文附圖走同一條驗證：只接受 /api/forum/images 回傳的網址，
		// 並由 forumImageFileName 收斂成純檔名（不接受第三方網址、內部位址
		// 或路徑穿越，副檔名白名單也一樣）。空字串代表「移除頭像」，與 Bio
		// 可為空是同一個語意。
		avatarName := s.forumImageFileName(req.AvatarURL)
		if avatarName == "" && strings.TrimSpace(req.AvatarURL) != "" {
			badRequest(w, "頭像必須是上傳到本站的圖片")
			return
		}
		// 目前庫中的頭像（收斂成純檔名）：換頭像或移除頭像之後要回收舊檔，
		// 因此必須在 upsert 蓋掉它之前先讀出來。查不到（首次建立）＝沒有舊檔。
		var currentAvatarRaw string
		if err := s.db.QueryRowContext(r.Context(),
			`SELECT avatar_url FROM forum_profiles WHERE author_email = ?`, email).Scan(&currentAvatarRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
			logger.ErrorfContext(r.Context(), "[FORUM] 讀取目前頭像失敗: %v", err)
			internalError(w, "unable to load profile")
			return
		}
		currentAvatar := s.forumImageFileName(currentAvatarRaw)
		// 所有權檢查，理由與 createForumPost 的附圖相同：沒有這一關就能把別人
		// 的圖片設成自己的頭像，而之後的換圖回收（只看引用計數）會把它從檔案
		// 伺服器上刪掉。同一個檔名（原樣重送）跳過：它已經在自己的資料列上。
		if avatarName != "" && avatarName != currentAvatar {
			attachable, err := s.forumFileAttachable(r.Context(), avatarName, email)
			if err != nil {
				logger.ErrorfContext(r.Context(), "[FORUM] 檢查頭像所有權失敗 filename=%s: %v", avatarName, err)
				internalError(w, "unable to verify image ownership")
				return
			}
			if !attachable {
				badRequest(w, "頭像必須是自己上傳的圖片")
				return
			}
		}
		// 以單一 upsert 語句同時處理「首次建立」與「更新」，省掉一次
		// 先 SELECT 判斷再分支寫入的往返。author_email 是主鍵，故
		// ON DUPLICATE KEY 只會在「自己的資料已存在」時觸發。
		//
		// 順帶每次都寫入兩把公開識別碼（舊的 SHA-256 與目前的 HMAC），讓早期在
		// 該欄位存在前建立的資料自動補齊。兩個欄位都在 UPDATE 裡出現，是因為
		// 部署可能中途才加上 AUTHOR_KEY_SECRET：只寫 INSERT 的話，既有資料列的
		// HMAC 欄位會永遠空著，公開個人頁就查不到那個人（見 data.BackfillProfileAuthorKeys
		// —— 它在啟動時回填一次，這裡則是在使用者存資料時自動補上）。
		_, err := s.db.ExecContext(r.Context(), `
			INSERT INTO forum_profiles (author_email, public_key, public_key_hmac, nickname, bio, avatar_url, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE nickname = VALUES(nickname), bio = VALUES(bio), avatar_url = VALUES(avatar_url),
				public_key = VALUES(public_key), public_key_hmac = VALUES(public_key_hmac), updated_at = VALUES(updated_at)`,
			email, publicForumKey(email), s.forumAuthorKey(email), req.Nickname, req.Bio, avatarName, time.Now())
		if err != nil {
			// 用 errors.As 而非型別斷言：driver 回傳的錯誤未來若被包裝
			// （例如加上連線重試或額外註解），errors.As 仍能穿透包裝找出
			// *mysql.MySQLError，型別斷言則會失效。1062 = ER_DUP_ENTRY，
			// 在這句 upsert 上唯一可能撞到的是 uq_forum_profiles_nickname
			// （author_email 正是本列自己的鍵，不會衝突）。
			var mysqlErr *mysql.MySQLError
			if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
				// 409：暱稱是公開身分的識別方式，撞名會讓他人資料頁產生歧義，
				// 因此在資料庫層禁止重複而非僅靠前端提示。
				writeError(w, http.StatusConflict, "暱稱已被使用")
				return
			}
			internalError(w, "unable to update profile")
			return
		}
		// 更新成功之後才回收舊檔：順序反過來（先刪檔、upsert 失敗）會留下一份
		// 指著不存在檔案的個人資料。best-effort，失敗只記日誌（見 releaseForumImage）。
		if currentAvatar != "" && currentAvatar != avatarName {
			s.releaseForumImage(r.Context(), currentAvatar, email)
		}
		// 直接回傳修剪後的實際值，前端無需再清理一次空白。
		//
		// 刻意不回傳 avatarUrl：那一欄要回就得現組一把新的 media token，而前端
		// 手上已經有剛才上傳時拿到的網址（它就是送進來的值），多回一份只會讓
		// 「回應裡的頭像」與「自己送出的頭像」有兩個可能不同的來源。真的需要
		// 重讀時前端會重跑 GET（ProfilePage 的 load）。
		writeOK(w, map[string]string{"nickname": req.Nickname, "bio": req.Bio})
	default:
		// POST／DELETE 一律不支援：語意已由 GET 與 PUT 完整覆蓋，
		// 開一個 POST 別名只會讓呼叫端有兩條路徑通往同一個狀態變更。
		methodNotAllowed(w)
	}
}

// forumAuthorTags 查出某位使用者被指派的標籤名稱，依名稱遞增排序。
//
// 標籤由管理員在 /api/admin/tags 指派，使用者無法自行修改，因此這裡是唯讀查詢。
// 標籤表無關聯到論壇內容，但文章列表會回傳它，讓前端可以在作者名旁顯示身份標示。
//
// 這是「組單一貼文物件」用的 per-row 版本（目前只有 createForumPost 新建
// 貼文後的那一份物件走它）；整頁列表請用 forumAuthorTagsBatch，
// 以一個 IN 查詢取代逐篇的 N+1。
func (s *Server) forumAuthorTags(ctx context.Context, email string) ([]string, error) {
	// JOIN forum_user_tags 取名稱；關聯表的主鍵是 (user_email, tag_id) 且另有
	// idx_..._tag_id，兩個方向的存取都不需要額外索引。
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.name
		FROM forum_user_tag_assignments a
		JOIN forum_user_tags t ON t.id = a.tag_id
		WHERE a.user_email = ?
		ORDER BY t.name ASC`, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// 回傳非 nil 的空切片：即使欄位帶 omitempty，nil 與空切片在 JSON 上仍不同，
	// 用 make 初始化可讓「沒有標籤」在所有呼叫端表現一致。
	tags := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tags = append(tags, name)
	}
	// 迭代中途出錯也必須回報，否則呼叫端會把「讀了一半」當成「就這些」。
	return tags, rows.Err()
}

// forumAuthorTagsBatch 以**一個 IN 查詢**取回整頁所有作者的標籤，回傳
// email → 標籤清單的對照表，供貼文列表批次回填（取代 forumAuthorTags 的 N+1）。
//
// 與 forumAuthorTags 的兩點差異：
//   - IN 清單去重：同一位作者可能發了多篇貼文，重複的 email 只需要查一次。
//   - 每個有出現在輸入裡的 email 都 guarantee 一組值：沒有標籤的作者對應
//     到**非 nil 的空切片**，維持與逐篇版本「空切片非 nil」的既有回應形狀
//     （omitempty 下的 JSON 表現因此一致）。
//
// 空清單不查 DB：一頁沒有任何貼文時，一個 IN () 是無意義的 SQL。
// 排序：SQL 仍是 ORDER BY t.name ASC，同一作者的標籤維持名稱遞增。
//
// 代價取捨：IN 清單最長是單頁筆數（pageSize 封頂），而 JOIN 的存取路徑與
// 逐篇版本完全相同（都是 user_email 等值比對走複合主鍵）—— 省下的是
// 「每篇一次往返」，不是每次查詢的成本。
func (s *Server) forumAuthorTagsBatch(ctx context.Context, emails []string) (map[string][]string, error) {
	// 先初始化對照表並去重：沒有標籤的作者之後靠「key 存在但值是空切片」
	// 與「逐篇版本回傳空切片」保持一致。
	tagsByEmail := make(map[string][]string, len(emails))
	unique := make([]string, 0, len(emails))
	for _, email := range emails {
		if _, ok := tagsByEmail[email]; ok {
			continue
		}
		tagsByEmail[email] = make([]string, 0)
		unique = append(unique, email)
	}
	if len(unique) == 0 {
		// 空清單（或全部重複）不需要查 DB。
		return tagsByEmail, nil
	}

	placeholders := make([]string, 0, len(unique))
	args := make([]interface{}, 0, len(unique))
	for _, email := range unique {
		placeholders = append(placeholders, "?")
		args = append(args, email)
	}
	// JOIN 與 ORDER BY 與 forumAuthorTags 完全相同；差異只在 WHERE 從單一等值
	// 變成 IN。三個欄位讓結果能分組回各作者。
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.user_email, t.name
		FROM forum_user_tag_assignments a
		JOIN forum_user_tags t ON t.id = a.tag_id
		WHERE a.user_email IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY t.name ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var email, name string
		if err := rows.Scan(&email, &name); err != nil {
			return nil, err
		}
		// key 一定存在：SQL 只回 IN 清單裡的人，而清單已先填進對照表。
		// 依 SQL 的 ASC 順序 append，組出來的清單即為名稱遞增。
		tagsByEmail[email] = append(tagsByEmail[email], name)
	}
	// 迭代中途出錯也必須回報，否則呼叫端會把「讀了一半」當成「就這些」。
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tagsByEmail, nil
}

// forumAuthorAvatarURL 組成某位使用者頭像的公開網址，沒有頭像時回傳空字串。
//
// 與 forumAuthorTags 同一個形狀：一支給「組單一貼文物件」用的 per-row 查詢，
// 因為那些呼叫端不走 loadForumPosts 的逐列流程（目前只有 createForumPost 新建
// 貼文後的那一份物件）。少了它的症狀不會是錯誤，而是「剛發完的那一篇在列表裡
// 沒有頭像，重新整理後就有了」。
//
// 回傳值是 (網址, 用的那把 token, 錯誤)：token 一起回傳是為了讓呼叫端沿用
// 已經為附圖簽發的那一把，省掉一次 Redis 往返 —— 一張新貼文的附圖與作者頭像
// 共用同一把 token，與 loadForumPosts 的判斷一致。
func (s *Server) forumAuthorAvatarURL(ctx context.Context, email, token string) (string, string, error) {
	var avatar string
	err := s.db.QueryRowContext(ctx, `SELECT avatar_url FROM forum_profiles WHERE author_email = ?`, email).Scan(&avatar)
	// 從未建過個人資料的作者沒有頭像，這不是錯誤。
	if errors.Is(err, sql.ErrNoRows) {
		return "", token, nil
	}
	if err != nil {
		return "", token, err
	}
	name := s.forumImageFileName(avatar)
	// 空字串與無法辨識的舊值都當成沒有頭像：不為它簽發一把沒人用得到的 token。
	if name == "" {
		return "", token, nil
	}
	if token == "" {
		if token, err = s.createMediaToken(ctx); err != nil {
			return "", "", err
		}
	}
	return s.forumImageURL(name, token), token, nil
}

// forumAuthor 決定對外顯示的作者名稱：優先用暱稱，否則給一個匿名代號。
//
// 接受 *http.Request 而非 context.Context，除了能取到 r.Context() 綁住
// 查詢生命週期，也保留了日後「登入者看自己的文章時顯示較多資訊」這類
// 個人化分支的空間；目前刻意不區分，理由見下。
func (s *Server) forumAuthor(r *http.Request, email string) string {
	var nickname string
	err := s.db.QueryRowContext(r.Context(),
		`SELECT nickname FROM forum_profiles WHERE author_email = ?`, email).Scan(&nickname)
	// err == nil 還不夠：暱稱欄位 NOT NULL 但可能是空字串（早期資料或只填了 bio），
	// 空白名稱在畫面上等同沒設定，所以再檢查一次 TrimSpace 後是否為空。
	if err == nil && strings.TrimSpace(nickname) != "" {
		return nickname
	}
	// ErrNoRows 與其他 DB 錯誤都走到同一個分支：任何查詢失敗都退化成顯示匿名代號。
	// 這樣的取捨是刻意的——寧可名字退化成匿名，也不能因為一次 DB 錯誤而
	// 整頁列表失敗（500）或把 email 洩漏出去。
	return publicForumAuthor(email)
}

// publicForumKey 以 email 的 SHA-256 雜湊作為公開識別碼 —— 這是「沒有部署秘密」
// 時的形態，也是資料庫 forum_profiles.public_key 欄位裡存的舊值。
//
// 為什麼要雜湊：公開 API 必須能把「同一個人」穩定地辨識出來（給前端當 key、
// 供 /api/forum/public-profile 查詢），但不能直接回傳 email——
// email 等同個人資料，散落在每則貼文的 JSON 裡等同公開名錄。
// SHA-256 不可逆，因此雜湊值本身不會洩漏原字串。
//
// 誠實的界限：雜湊是確定性的，而 email 的取值空間很小，攻擊者仍可枚舉
// 常見信箱與雜湊比對還原。它的作用是「不直接外洩原始位址」，
// 不是讓這個身分無法被推知。真正讓它無法被反推的是 DeriveAuthorKey 的
// HMAC 秘密 —— 本函式只保留舊形態與舊連結的解析。
func publicForumKey(email string) string {
	hash := sha256.Sum256([]byte(email))
	// %x 產生 64 個小寫十六進位字元，長度與 handleForumPublicProfile 的檢查一致。
	return fmt.Sprintf("%x", hash[:])
}

// DeriveAuthorKey 是「對外看到的作者識別碼」唯一的產生點。
//
// 兩種形態：
//
//	有秘密：HMAC-SHA256(secret, email) 的小寫十六進位。反推需要那把秘密，
//	因此持有候選信箱的人無法離線比對還原身分（這是 F-03 的修法）。
//	無秘密：publicForumKey(email)，也就是舊形態。留空是合法的（開發環境
//	與尚未導入秘密的部署），代價是仍可離線枚舉，`-check` 會提出警告。
//
// 兩種形態都是 64 個小寫十六進位字元，前端與長度檢查不需要分辨它們。
// email 以原始位元組計算，不做正規化：同一個信箱在資料庫裡就是同一個字串，
// 正規化只會讓「應用層算出的 key」與「資料庫回填的值」出現兩種可能。
func DeriveAuthorKey(secret, email string) string {
	if secret == "" {
		return publicForumKey(email)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(email))
	return fmt.Sprintf("%x", mac.Sum(nil))
}

// forumAuthorKey 用本站目前的秘密派生作者識別碼。呼叫端一律走這一支，
// 而不是直接呼叫 DeriveAuthorKey 或 publicForumKey —— 這樣「用的是哪種形態」
// 只取決於 s.cfg.AuthorKeySecret 一個來源，不會出現「貼文用 HMAC、
// 追蹤清單用 SHA」這種兩個端點漂移的情況。
func (s *Server) forumAuthorKey(email string) string {
	return DeriveAuthorKey(s.cfg.AuthorKeySecret, email)
}

// createForumPost 建立一篇文章，並直接回傳組好的物件供前端插入列表。
func (s *Server) createForumPost(w http.ResponseWriter, r *http.Request) {
	// 中介層 requireLoginForWrite 已做登入與停權檢查；此處確認 email 非空
	// 以確保 author_email 欄位 NOT NULL 不會被寫入空值。
	author := s.sessions.ResolveUser(r)
	if author == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}
	// 發文是匿名可做的事，必須驗 Origin。
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}

	var req createForumPostRequest
	// 64 KB：內容上限 10000 rune（× 4 bytes 最壞 40 KB）+ 圖片網址 + JSON 冗餘。
	if err := decodeLimitedJSON(w, r, &req, 64<<10); err != nil {
		badRequest(w, "invalid request")
		return
	}
	// 先 TrimSpace 再檢查長度，理由與留言相同：純空白貼文不該被接受，
	// 而修剪後才量字數才符合使用者看到的內容。
	req.Content = strings.TrimSpace(req.Content)
	if req.Content == "" {
		badRequest(w, "內容不可為空")
		return
	}
	// 10000 字上限對應 content TEXT 欄位；用 rune 數而非位元組數，
	// 否則全中文貼文會在約三分之一長度就被誤判超限。
	if len([]rune(req.Content)) > 10000 {
		badRequest(w, "內容最多 10000 字")
		return
	}
	// imageUrl 只接受「/api/forum/images 回傳的網址」：由 forumImageFileName
	// 收斂成純檔名後才寫入資料庫，因此庫中不會出現內部位址，也不會出現
	// 使用者自帶的第三方網址。第三方網址在舊版是允許的，但它與 CSP 的
	// img-src 白名單互相矛盾（本來就載不出來），現在於寫入時直接回 400，
	// 讓「貼不上去」變成明確可見的回應，而不是一張永遠破掉的圖。
	imageNames := make([]string, 0)
	if strings.TrimSpace(req.ImageURL) != "" {
		name := s.forumImageFileName(req.ImageURL)
		if name == "" {
			badRequest(w, "附圖必須是上傳到本站的圖片")
			return
		}
		imageNames = append(imageNames, name)
	}
	for _, u := range req.ImageURLs {
		if strings.TrimSpace(u) == "" {
			continue
		}
		name := s.forumImageFileName(u)
		if name == "" {
			badRequest(w, "附圖必須是上傳到本站的圖片")
			return
		}
		imageNames = append(imageNames, name)
	}
	// 去重
	{
		seen := map[string]bool{}
		dedup := imageNames[:0]
		for _, n := range imageNames {
			if seen[n] {
				continue
			}
			seen[n] = true
			dedup = append(dedup, n)
		}
		imageNames = dedup
	}
	var mediaToken string
	for _, imageName := range imageNames {
		attachable, err := s.forumFileAttachable(r.Context(), imageName, author)
		if err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 檢查附圖所有權失敗 filename=%s: %v", imageName, err)
			internalError(w, "unable to verify image ownership")
			return
		}
		if !attachable {
			badRequest(w, "附圖必須是自己上傳的圖片")
			return
		}
	}
	if len(imageNames) > 0 {
		token, err := s.createMediaToken(r.Context())
		if err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 建立圖片 token 失敗: %v", err)
			writeError(w, http.StatusBadGateway, "unable to create media token")
			return
		}
		mediaToken = token
	}
	imageJSON := forumImageFileNamesToJSON(imageNames)

	// 分類：0 = 未分類。非 0 時必須存在 —— 這個檢查放在所有其他驗證之後、
	// INSERT 之前，因為它是唯一需要多一次查詢的：明顯不合法的值（例如負數）
	// 可以在不查庫的情況下擋掉，而「這個 id 存在嗎」只有資料庫答得出來。
	//
	// 同一筆查詢的結果也用在回應上（回傳的貼文要帶著分類，否則前端插進列表的
	// 那一筆會少一顆膠囊，而重新整理後才出現）—— 這是不另開一次查詢的理由，
	// 不是為了省那一個往返，而是為了讓「驗證用的資料」與「回應用的資料」只有
	// 一個來源。
	var category *forumPostCategory
	categoryID := req.CategoryID
	if categoryID != 0 {
		found, err := s.forumCategoryByID(r.Context(), categoryID)
		if err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 檢查分類失敗 category_id=%d: %v", categoryID, err)
			internalError(w, "unable to load forum category")
			return
		}
		if found == nil {
			// 400 而不是 404：這個端點的資源是「貼文」，分類是請求本文裡的一個
			// 欄位。欄位的值不合法就是 400，而 404 會被讀成「這篇貼文不存在」。
			badRequest(w, "invalid category")
			return
		}
		category = &forumPostCategory{ID: found.ID, Slug: found.Slug, Name: found.Name}
	}

	// 引用貼文：0 代表一般貼文，負數直接視為不合法。非 0 時必須指向一篇
	// 還活著的貼文 —— 引用已刪除的內容等於把作者刪掉的文字重新帶回公開頁，
	// 因此在寫入當下就擋掉，而不是存進去後讓讀取端靜默省略。
	var quotedPost *forumQuotedPost
	quotedPostID := req.QuotedPostID
	if quotedPostID < 0 {
		badRequest(w, "invalid quoted post id")
		return
	}
	if quotedPostID > 0 {
		rowsByID, err := s.loadForumQuotedPostRows(r.Context(), []int64{quotedPostID})
		if err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 檢查引用貼文失敗 quoted_post_id=%d: %v", quotedPostID, err)
			internalError(w, "unable to load quoted post")
			return
		}
		row, ok := rowsByID[quotedPostID]
		if !ok {
			badRequest(w, "quoted post not found")
			return
		}
		quotedImageNames := s.forumImageFileNames(row.ImageURL)
		quotedAvatarName := s.forumImageFileName(row.AuthorAvatar.String)
		if (len(quotedImageNames) > 0 || quotedAvatarName != "") && mediaToken == "" {
			token, err := s.createMediaToken(r.Context())
			if err != nil {
				logger.ErrorfContext(r.Context(), "[FORUM] 建立圖片 token 失敗: %v", err)
				writeError(w, http.StatusBadGateway, "unable to create media token")
				return
			}
			mediaToken = token
		}
		quotedAuthor := strings.TrimSpace(row.AuthorName.String)
		if quotedAuthor == "" {
			quotedAuthor = publicForumAuthor(row.AuthorEmail)
		}
		quotedPost = &forumQuotedPost{
			ID:        row.ID,
			Author:    quotedAuthor,
			AuthorKey: s.forumAuthorKey(row.AuthorEmail),
			Content:   row.Content,
			CreatedAt: row.CreatedAt,
		}
		if quotedAvatarName != "" {
			quotedPost.AuthorAvatar = s.forumImageURL(quotedAvatarName, mediaToken)
		}
		if len(quotedImageNames) > 0 {
			quotedPost.ImageURL = s.forumImageURL(quotedImageNames[0], mediaToken)
		}
	}

	// 單一 INSERT 具原子性，不需要交易。寫入的是檔名，不是網址。
	createdAt := time.Now()
	// id 由應用層在寫入前產生：搜尋索引與回應都需要它，而資料庫的 id
	// 已經不是 AUTO_INCREMENT，回讀 LastInsertId 也沒有意義。
	id := idgen.Next()
	if _, err := s.db.ExecContext(r.Context(),
		`INSERT INTO forum_posts (id, author_email, content, image_url, category_id, quoted_post_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, author, req.Content, imageJSON, categoryID, quotedPostID, createdAt); err != nil {
		internalError(w, "unable to create forum post")
		return
	}
	// 寫入 ES 索引（best-effort，失敗只記日誌；理由見 indexForumPost）。
	// 刻意放在 MySQL 寫入成功之後：順序反過來會讓索引裡出現一篇
	// 資料庫裡不存在的貼文，那種幽靈結果比「搜尋慢一步才出現」更難察覺。
	//
	// 失敗在這裡只記日誌而不記稽核：這是使用者自己的發文路徑，稽核紀錄的 actor
	// 記的是管理員（見 forum_handlers 刪除本人貼文的同一處說明）。
	if err := s.indexForumPost(r.Context(), id, req.Content, author, createdAt); err != nil {
		logger.WarnfContext(r.Context(), "[FORUM] 索引新貼文失敗 post_id=%d: %v", id, err)
	}
	// 回讀自己的標籤：作者欄位要與列表中的其他貼文保持一致的呈現方式。
	// 這一次額外查詢取代了「發文後重新載入整頁列表」的往返。
	authorTags, err := s.forumAuthorTags(r.Context(), author)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 讀取新文章作者標籤失敗: %v", err)
		internalError(w, "unable to read forum user tags")
		return
	}
	// 作者頭像走同一支 per-row 查詢：這一份物件會被前端插進列表頭端，少了它
	// 會出現「剛發完的那一篇沒有頭像、重新整理後就有了」。
	authorAvatarURL, mediaToken, err := s.forumAuthorAvatarURL(r.Context(), author, mediaToken)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 讀取新文章作者頭像失敗: %v", err)
		internalError(w, "unable to read forum profile")
		return
	}
	// 回傳的物件其 LikeCount 與 CommentCount 為零值（新貼文必然為零），
	// ImageURL 則是「檔名 + 剛才那支 token」組出的網址，與列表中的其他貼文
	// 格式一致，前端不必再自己拼一次。
	// CreatedAt 沿用實際寫入資料庫的那個時間值（createdAt），而不是另取一次
	// time.Now()：兩者可能相差不到一秒，而列表與首頁插入的項目必須顯示同一個時間。
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"ok": true,
		"item": forumPost{ID: id, Author: s.forumAuthor(r, author), AuthorKey: s.forumAuthorKey(author), AuthorTags: authorTags, AuthorAvatar: authorAvatarURL, Content: req.Content, ImageURL: func() string {
			if len(imageNames) == 0 {
				return ""
			}
			return s.forumImageURL(imageNames[0], mediaToken)
		}(), ImageURLs: func() []string {
			out := make([]string, 0, len(imageNames))
			for _, n := range imageNames {
				out = append(out, s.forumImageURL(n, mediaToken))
			}
			return out
		}(), CreatedAt: createdAt, Category: category, QuotedPost: quotedPost},
	})
}

// publicForumAuthor 產生形如「匿名123456」的隨機代號。
//
// 注意它每次呼叫都會得到不同結果，因此不是穩定的化名：同一個未設暱稱的
// 使用者在兩次請求中會顯示不同的代號。跨請求的身分一致性由 publicForumKey
// 負責，前端應以 AuthorKey（而非 Author）作為識別與比對的依據。
func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func publicForumAuthor(_ string) string {
	// 參數刻意以底線命名：這函式不需要也不該取得 email——一旦有人誤以為
	// 可以在這裡塞入 email 的衍生資訊（例如雜湊前綴），就會開啟一個
	// 可被還原的識別路徑。需要的雜湊請直接呼叫 publicForumKey。
	number, err := cryptorand.Int(cryptorand.Reader, big.NewInt(1000000))
	if err != nil {
		// 亂數來源失效是極端情況，此時退回固定字串：寧可所有人同名，
		// 也不能讓整個列表因一列而失敗。
		return "匿名000000"
	}
	// %06d 補零到六位，讓前端版面不會因為位數不同而抖動。
	return fmt.Sprintf("匿名%06d", number.Int64())
}

// handleForumPublicPosts 回傳某一位使用者的貼文分頁，供 /forum/others-profile
// 的「貼文」區塊使用。
//
// 與 public-profile 成對：兩者都以 publicKey 當參數、都不需登入、都是「某個人的
// 公開頁面」而不是「我自己的資料」。刻意不做成 /api/forum/posts 的可選參數 ——
// 那支端點是首頁動態，它的分頁語意（回應的 items 形狀、hasMore 推測）被
// useFeed 與搜尋結果共用，混入一個「依某人過濾」的分支會讓那個共用流程多一種
// 形狀，而這裡的形狀其實完全相同（見 loadForumPosts）。
//
// key → email 的解析沿用 forumEmailByPublicKey（定義在 forum_follow_handlers.go）：
// 兩處都需要「先查 forum_profiles、查不到再退回掃曾經發文的作者」這兩段式。
func (s *Server) handleForumPublicPosts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	key := strings.TrimSpace(r.URL.Query().Get("user"))
	// 長度檢查與 handleForumPublicProfile 相同：擋掉明顯無效的輸入，真正的
	// 比對靠索引。
	if len(key) != 64 {
		badRequest(w, "invalid profile key")
		return
	}

	author, err := s.forumEmailByPublicKey(r.Context(), key)
	if errors.Is(err, sql.ErrNoRows) {
		// 與 public-profile 同一個理由回 404 而不是 500：金鑰不存在是使用者
		// 看得到的情況（自己打錯連結），而前端對這一頁的處理是「顯示貼文區塊
		// 為空」，因此狀態碼的差別只在診斷上。
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	if err != nil {
		internalError(w, "unable to resolve forum user")
		return
	}

	// 單頁筆數與兩個既有列表一致（見 listForumPosts 的說明）。
	const pageSize = 25

	offset, ok := forumOffsetParam(w, r)
	if !ok {
		return
	}

	// author_email 有索引（遷移第 21 步），因此這是「索引等值過濾 + 依
	// idx_forum_posts_created_at 排序」。刻意不過濾停權：listForumPosts 不過濾，
	// 這裡額外過濾會讓同一篇貼文在首頁可見、在個人頁消失。
	posts, err := s.loadForumPosts(r, `fp.author_email = ?`, []interface{}{author}, pageSize, offset)
	if err != nil {
		s.writeForumPostLoadError(w, err, "unable to load public posts")
		return
	}

	writeOK(w, map[string]interface{}{
		"items":   posts,
		"hasMore": len(posts) == pageSize,
	})
}

// handleForumMyPosts 回傳「我自己」的貼文分頁，供 /forum/profile 的「我的貼文」
// 區塊使用。
//
// 為什麼不讓前端改用 public-posts?user=<自己的金鑰>
// ---------------------------------------------------
// 那條路徑需要前端先知道自己的 publicKey，而目前唯一會回傳 selfKey 的端點是
// GET /api/forum/follows（見 forum_follow_handlers.go 的 listForumFollows）——
// 為了列自己的貼文先下載一份追蹤清單，是把不相干的成本塞進最常走的路徑。
//
// 而更關鍵的是錯誤語意：從未發過文的帳號在 forum_profiles 與 forum_posts 都
// 沒有任何一列，forumEmailByPublicKey 對它回 sql.ErrNoRows，public-posts 因此回
// 404。前端的 useFeed 分不出 404 與網路錯誤，兩者都會變成「貼文載入失敗」——
// 於是「還沒發過文」會被顯示成一個錯誤狀態。這裡直接回空陣列，讓同一個畫面能
// 如實顯示「你還沒有發表貼文」。
//
// 與 handleForumPublicPosts 的差別只有 WHERE 子句，其餘（欄位、計數、去識別化、
// 圖片 token、分頁推測）全部走同一支 loadForumPosts —— 因此「自己的貼文」與
// 「自己貼文在首頁的樣子」不可能漂移（例如按讚數、置頂順序不一致）。
//
// 刻意不過濾停權：listForumPosts 不過濾，這裡額外過濾會讓同一篇貼文在首頁可見、
// 在自己的個人頁消失 —— 而這正是使用者最需要把它找出來刪掉的情形。
//
// 但軟刪除的貼文**不過濾不行**：它走的是與首頁同一支 loadForumPosts，而那裡
// 的可見性條件是 forumPostVisible。這代表「刪掉之後在自己的頁面也看不到」，
// 也就是軟刪除目前沒有救回的入口 —— 那個入口（已刪貼文列表＋恢復）不存在
// 時，這是刻意的取捨：寧可讓它消失，也不要讓每個人都在自己的頁上看見一篇
// 已經按過刪除的貼文。真的需要救回時要從資料庫著手（見 docs/KNOWN_ISSUES.md）。
func (s *Server) handleForumMyPosts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	email := s.sessions.ResolveUser(r)
	// 路由已用 requireLogin 包住（含停權檢查），此處重複確認是縱深防禦。
	if email == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}

	// 單頁筆數與另外三個貼文列表一致（見 listForumPosts 的說明）。
	const pageSize = 25

	offset, ok := forumOffsetParam(w, r)
	if !ok {
		return
	}

	// author_email 有索引（遷移第 21 步），因此這是「索引等值過濾 + 依
	// idx_forum_posts_feed 排序」，不會退化成掃描。
	posts, err := s.loadForumPosts(r, `fp.author_email = ?`, []interface{}{email}, pageSize, offset)
	if err != nil {
		s.writeForumPostLoadError(w, err, "unable to load own posts")
		return
	}

	writeOK(w, map[string]interface{}{
		"items":   posts,
		"hasMore": len(posts) == pageSize,
	})
}

// handleForumLoginPage 產生登入頁的 handler，回傳前端單一 HTML 殼。
//
// frontendDir 在啟動時解析一次（見 server.go 的 frontendRoot），
// 因此此處不必在每個請求中重新搜尋檔案系統。
func (s *Server) handleForumLoginPage(frontendDir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// server.go 對 /forum/login 與 /forum/login/ 各註冊一次；此處再確認一次
		// 是為了防止日後有人改成子樹樣式後，這個 handler 變成整個 /forum/login/*
		// 的守門人——那會讓 /forum/login/abc 也吐出登入頁。
		if r.URL.Path != "/forum/login" && r.URL.Path != "/forum/login/" {
			http.NotFound(w, r)
			return
		}
		// no-store：內容與 session 狀態相關（登入後同一個網址的行為不同），
		// 進了瀏覽器或中介快取會造成已登出者仍看到登入後畫面。
		w.Header().Set("Cache-Control", "no-store")
		// 檔名來自固定字串，不含使用者輸入，因此沒有路徑穿越風險。
		// 走 serveHTMLFile 而非 http.ServeFile：站名佔位符要在送出前換成
		// 設定值（見 site.go），而 Cache-Control 上面已設定過，這裡不會被蓋掉。
		s.serveHTMLFile(w, r, filepath.Join(frontendDir, "forum-login.html"))
	}
}

// handleForumPage 產生論壇前端各頁的 handler。
//
// 這些頁面其實都是同一支 SPA，只是入口檔不同，送出的 HTML
// 會再由前端 router 依當前路徑決定渲染哪個畫面。
func (s *Server) handleForumPage(frontendDir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 以 switch 逐一列出合法路徑，而不是「預設給 forum.html」：
		// /forum/ 是子樹樣式，未列出的子路徑必須明確 404，否則任何
		// /forum/xxx 都會拿到論壇首頁，路由的意圖會變得不可辨識。
		page := "forum.html"
		switch r.URL.Path {
		case "/forum", "/forum/":
		case "/forum/new", "/forum/new/":
			page = "forum-new.html"
		case "/forum/profile", "/forum/profile/":
			page = "forum-profile.html"
		case "/forum/settings", "/forum/settings/":
			// 設定頁落在 /forum/ 子樹（掛 requireLogin），因此未登入者會先被
			// 303 導去登入頁，與追蹤、通知、收藏三頁相同。
			page = "forum-settings.html"
		case "/forum/search", "/forum/search/":
			// 搜尋頁是公開唯讀頁（與 /api/forum/search 同一個權限等級），在
			// server.go 另外註冊在 requireLogin 子樹之前；未登入者也能開啟
			// 分享出去的搜尋連結，只有寫入動作才會被導去登入。
			page = "forum-search.html"
		case "/forum/others-profile", "/forum/others-profile/":
			page = "forum-others-profile.html"
		case "/forum/following", "/forum/following/":
			// 追蹤頁由 /forum/ 子樹路由接住（該路由掛 requireLogin），
			// 因此未登入者會先被 303 導去登入頁而不是拿到這份 HTML。
			// 刻意不在 server.go 另註冊一條：ServeMux 取最具體的樣式，
			// 另註一條只會多一份要同步的路由規則。
			page = "forum-following.html"
		case "/forum/notifications", "/forum/notifications/":
			// 通知頁同樣落在 /forum/ 子樹（掛 requireLogin），理由與追蹤頁
			// 完全相同。
			page = "forum-notifications.html"
		case "/forum/bookmarks", "/forum/bookmarks/":
			// 收藏頁同樣落在 /forum/ 子樹（掛 requireLogin）。它與追蹤頁
			// 唯一的差別是資料來源（/api/forum/bookmarks 而不是
			// /api/forum/following/posts），而「未登入沒有收藏」是同一個
			// 道理的兩次套用。
			page = "forum-bookmarks.html"
		default:
			/*
			 * 永久連結頁是唯一一個「id 在路徑裡」的公開頁，因此不能用上面的
			 * switch 逐一比對：/forum/post/ 後面是文章編號，數量等同文章數。
			 *
			 * 驗證 id 是必要的，而且必須在送出 HTML **之前**：否則
			 * /forum/post/abc 與 /forum/post/ 會拿到同一份殼，前端再自己
			 * 顯示「找不到」。讓錯誤網址得到一個明確的 404，與這一頁其餘
			 * 未列出的子路徑（/forum/xxx）行為一致。
			 *
			 * 容忍結尾斜線的理由與其他頁面相同（/forum/post/1/ 等同 /forum/post/1）。
			 */
			if _, ok := forumPostPageID(r.URL.Path); ok {
				page = "forum-post.html"
				break
			}
			http.NotFound(w, r)
			return
		}
		// 與登入頁相同理由：不可被快取，避免登入／登出後看到過期畫面。
		// 也讓 Service Worker 更新後拿到的是新檔案。
		w.Header().Set("Cache-Control", "no-store")
		s.serveHTMLFile(w, r, filepath.Join(frontendDir, page))
	}
}

// forumPostPageID 解析 /forum/post/{id} 的 id；路徑不是這個形狀時回傳 false。
//
// 純函式（不碰檔案系統、不碰資料庫），因此它的行為可以在測試裡直接驗證 ——
// 而這正是「未列出的子路徑必須 404」這條規則唯一可能被改壞的地方。
func forumPostPageID(path string) (int64, bool) {
	const prefix = "/forum/post/"
	if !strings.HasPrefix(path, prefix) {
		return 0, false
	}
	value := strings.Trim(strings.TrimPrefix(path, prefix), "/")
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}
