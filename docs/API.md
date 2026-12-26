# API 參考

回應格式一律 JSON，錯誤以非 2xx 狀態碼回傳。各端點的語意細節與取捨見 [`ARCHITECTURE.md`](ARCHITECTURE.md)。

- [基礎](#基礎)
- [API 應用層加密](#api-應用層加密)
- [論壇](#論壇)
- [收藏](#收藏)
- [貼文附圖與頭像的替換](#貼文附圖與頭像的替換)
- [圖片的所有權與刪除](#圖片的所有權與刪除)
- [RSS](#rss)
- [管理](#管理)

---

## 基礎

| Method | Path | 說明 |
| --- | --- | --- |
| GET | `/healthz` | ping MySQL / Redis / ES，全通 200 否則 503 |
| GET | `/api/check` | 永遠 200；回 `{ ok, isAdmin }` |
| GET | `/auth/google` | 307 導向 Google（**限流，所有 method**） |
| GET | `/auth/callback` | OAuth 交換 token 並種 session |
| POST | `/api/logout` | 需要可信 Origin |

---

## API 應用層加密

在 TLS 之外再疊一層應用層加密（ECDH P-256 + HKDF-SHA256 + AES-256-GCM）。
後端由 `API_ENCRYPTION_MODE` 控制：

| 模式 | 行為 |
| --- | --- |
| `optional`（預設） | 同時接受明文與加密請求；帶加密標頭的請求回加密 JSON |
| `required` | `/api/*`（豁免路徑除外）未帶加密標頭回 **426** `API encryption required` |
| `off` | 停用中介層，握手端點回 404 |

多實例／負載平衡部署必須在所有後端設定同一把 `API_ENCRYPTION_SECRET`
（base64url 編碼的 32 bytes P-256 私鑰，可用 `openssl ecparam -name prime256v1 -genkey -noout | openssl pkey -outform DER | tail -c 32 | base64url` 產生）。
留空時每個行程會各自隨機產生一把，握手與後續請求被分到不同實例時會回
**409** `X-Forum-Crypto-Error: unknown-key`。這把私鑰是高敏感憑證，
不要提交進版控；輪替時所有實例需一起更新並重啟。

豁免路徑（不加密）：`/api/crypto/handshake`、`/api/forum/image-tokens/release`、
`/api/forum/notifications/ws`、`/api/admin/export/*`。multipart 上傳
（`POST /api/forum/images`）只加密標頭與回應，請求 body 維持明文。

### 握手

`GET /api/crypto/handshake` 回：

```json
{"protocol":"v1","algorithm":"ECDH-P256+HKDF-SHA256+AES-256-GCM","keyId":"…","publicKey":"<base64url 65 bytes>"}
```

### 請求標頭

| 標頭 | 值 |
| --- | --- |
| `X-Forum-Encrypted` | `v1` |
| `X-Forum-Key-Id` | 握手回傳的 `keyId`；金鑰輪替後舊值回 **409** `X-Forum-Crypto-Error: unknown-key` |
| `X-Forum-Client-Key` | 每次請求臨時產生的 ECDH P-256 公鑰（base64url，65 bytes） |
| `X-Forum-Nonce` | 12 bytes 隨機 client nonce（base64url）；重播回 **409** `replay` |
| `X-Forum-Encrypted-Body` | body 為 AES-256-GCM 密文時設 `1` |

金鑰派生：`salt = SHA-256(clientPub || serverPub)`、`info = "forum-api-v1"`、
HKDF 輸出 64 bytes，前 32 bytes 為 client→server、後 32 bytes 為 server→client。
請求 AAD：
`forum-api-v1|req|METHOD|path?query|keyId|clientKeyB64|clientNonceB64`。

### 回應

加密回應帶 `X-Forum-Encrypted: v1`、`X-Forum-Nonce`（server nonce），
`Content-Type: application/octet-stream`。回應 AAD：
`forum-api-v1|resp|METHOD|path?query|keyId|clientNonceB64|serverNonceB64|status`。
前端 `frontend/src/api/crypto.ts` 的 `encryptedFetch` 已封裝握手快取、
nonce、AAD、金鑰輪替重試與明文退回（非 HTTPS 環境沒有 `crypto.subtle` 時）。

---

## 論壇

讀取匿名可達；寫入需要登入並受限流。分頁型 GET 另受**讀取額度**（預設 60 次／分鐘，
`RATE_LIMIT_READ_*`）約束 —— 它專門擋掉爬蟲、自動翻頁腳本與失控的連鎖載入，被拒時回
429 帶 `Retry-After`。刻意不吃那份額度的端點：`/api/forum/public-profile`（設計給匿名
訪客）、`/api/forum/notifications/unread-count`（每個頁面載入都打一次）、
`/api/forum/notifications/ws`（長連線）、`/feed.xml`，以及全部後台路由。

| Method | Path | 說明 |
| --- | --- | --- |
| GET | `/api/forum/posts?offset=&limit=` | 貼文列表（吃讀取額度）；可加 `&category=<slug>` 只看某一區（未知 slug 回 404） |
| GET | `/api/forum/categories` | 分類清單（含每一區的貼文數；吃讀取額度；公開） |
| POST | `/api/forum/posts` | 建立貼文；body 可帶 `categoryId`（0 或省略＝未分類，非 0 時該分類必須存在，否則 400）與 `quotedPostId`（引用貼文；被引用者必須存在且未刪除，否則 400） |
| GET | `/api/forum/posts/{id}` | 單篇貼文（永久連結頁；匿名可讀，找不到回 404） |
| PUT | `/api/forum/posts/{id}` | 編輯自己的貼文：`content` 必填，`categoryId` 見[分類](#分類)，`imageUrl` 選填（省略／`null`＝不動、`""`＝移除、有值＝換圖，見 [附圖的替換](#貼文附圖與頭像的替換)） |
| DELETE | `/api/forum/posts/{id}` | 軟刪除自己的貼文（`deleted_at` 寫入時間，資料保留） |
| GET | `/api/forum/posts/{id}/comments` | 留言列表（公開；含回覆，最多三層；吃讀取額度） |
| POST | `/api/forum/posts/{id}/comments` | 建立留言；body 可帶 `parentId` 回覆某一則留言 |
| PUT / DELETE | `/api/forum/posts/{id}/comments/{cid}` | 編輯／刪除自己的留言（刪除連同它的回覆子樹；回應帶 `removed`） |
| POST | `/api/forum/posts/{id}/like` | 按讚 |
| POST | `/api/forum/posts/{id}/repost` | 切換轉發；回 `{reposted, count}` |
| POST | `/api/forum/posts/{id}/bookmark` | 切換收藏（見 [收藏](#收藏)） |
| GET | `/api/forum/trending` | 最近 7 天熱門 hashtag 前 10 名（60 秒記憶體快取；吃讀取額度） |
| GET | `/api/forum/bookmarks` | 我收藏的貼文（需登入；吃讀取額度；單頁 25 筆，與動態相同） |
| POST | `/api/forum/posts/{id}/report` | 檢舉貼文 |
| POST | `/api/forum/posts/{id}/comments/{cid}/report` | 檢舉留言 |
| POST | `/api/forum/images` | 上傳圖片，轉送 files_server |
| POST | `/api/forum/images/delete` | 刪除自己上傳且未被引用的圖片（body `{url}`，見 [附圖的替換](#貼文附圖與頭像的替換)） |
| POST | `/api/forum/image-tokens/release` | 釋放媒體存取權杖 |
| GET / PUT | `/api/forum/profile` | 自己的資料（暱稱、簡介、頭像；PUT 為整份覆寫） |
| GET | `/api/forum/profile/stats` | 自己的彙總統計（貼文、獲讚、轉發、追蹤、收藏、未讀通知；需登入；吃讀取額度） |
| GET / POST | `/api/forum/follows` | 追蹤名單 / 切換追蹤（名單是分頁的，GET 吃讀取額度） |
| GET | `/api/forum/following/posts` | 私密動態牆（需登入；吃讀取額度） |
| GET | `/api/forum/my-posts` | 自己的貼文（需登入；吃讀取額度；未發過文回空清單而非 404） |
| GET / POST | `/api/forum/notifications` | 我的通知 / 標記已讀（GET 吃讀取額度；POST 只是一次索引更新，不限流。POST 帶 `{id}` 標一則，`id` 為 0 或缺省標全部） |
| GET | `/api/forum/notifications/unread-count` | 未讀通知數（導覽列鈴鐺用；需登入；**刻意不限流** —— 每個頁面載入都打一次，而它只取一個整數） |
| GET | `/api/forum/notifications/ws` | 即時通知的 WebSocket（需登入；**刻意不限流** —— 它是升級成長連線，連線數上限在 handler 內；訊息格式見下） |
| POST | `/api/forum/push/register` | 註冊／更新 Android 推播 token（需登入；吃寫入額度；body `{token, platform}`，收件者一律取自 session） |
| POST | `/api/forum/push/unregister` | 註銷 Android 推播 token（需登入；吃寫入額度；body `{token}`；未登入時由 `requireLogin` 回 303 導向登入頁，不是 401） |
| GET | `/api/forum/public-profile?key=` | 以 `public_key` 查公開資料（無需登入；**刻意不限流** —— 設計給匿名訪客，且不是分頁端點） |
| GET | `/api/forum/public-posts?user=` | 以 `public_key` 查貼文（無需登入；吃讀取額度） |
| GET | `/api/forum/search?q=&offset=&limit=` | 全文搜尋；ES 不可用時退回 `LIKE`（吃讀取額度） |

> 兩個 `public-*` 端點的參數名**不一致**（`key` vs `user`），這是現況不是筆誤。

貼文回應新增 `repostCount`、`reposted` 與 `quotedPost`（被引用貼文摘要：
`id` / `author` / `authorKey` / `authorAvatar` / `content` / `createdAt` /
`imageUrl`，不含 email 與巢狀引用）。`GET /api/forum/trending` 回
`{"items":[{"tag":"…","count":3}]}`。

### 分類

貼文可以屬於零個或一個分類（`forum_posts.category_id`；`0` ＝ 未分類）。分類是
**單一維度**：一張貼文只有一個所屬分類，因為分類要回答的問題是「這一區裡有哪些
貼文」，而這個問題需要單一答案。需要多維度標記的是標籤 —— 本站目前沒有貼文標籤，
`forum_user_tags` 是管理員貼在**使用者**身上的。

| 方法 | 路徑 | 說明 |
| --- | --- | --- |
| GET | `/api/forum/categories` | 分類清單，依 `sortOrder, id` 排序。每一項帶 `postCount`（這一區「還活著的」貼文數，已軟刪除的不算）。公開、吃讀取額度 |
| GET | `/api/forum/posts?category=<slug>` | 只列這一區的貼文。`slug` 不存在回 **404** `category not found`，而不是回一份空清單 |

`categoryId` 的**值域**（建立與編輯共用）：

| 值 | 意義 |
| --- | --- |
| 省略、`null` | **不動**（只有 PUT 有這個意義；POST 的省略等同 `0`） |
| `0` | 未分類 |
| 其他 | 該分類的 `id`；不存在時回 **400 `invalid category`**，而且**不會**寫入任何東西 |

- `slug` 的格式是 `[a-z0-9-]`、1..64 字元，一律以**小寫**存放（大寫在建立時
  被轉成小寫，而不是被拒絕：使用者把「Tech」貼進欄位時要的是 tech）。slug 出現在
  網址上，因此同一個分類只有一個可達的網址。
- 貼文回應裡的分類是 `{id, slug, name}`；**未分類時整個 `category` 欄位省略**
  （不是 `{id: 0}`），理由同 `pinned`／`edited`：未分類是這個欄位在沒有分類
  功能之前的全部內容，也是目前多數貼文的狀態。
- 分類名稱**不翻譯**（同站內公告）：介面文字（「分類」「未分類」）有多語系，而
  分類本身的名字由站方決定。

### 即時通知（WebSocket）

`GET /api/forum/notifications/ws` 在同源且已登入的頁面上建立一條長連線，把「剛產生的通知」
推給瀏覽器，前端因此不必等下一次頁面載入。訊息全部是 JSON，也全部由伺服器送出：

| 訊息 | 內容 |
| --- | --- |
| `ready` | `{"type":"ready","unreadCount":3}` —— 連線建立時送一次 |
| `notification` | `{"type":"notification","unreadCount":4,"item":{…}}` —— 有新的通知時送 |

- `item` 的欄位與 `GET /api/forum/notifications` 的單一項目**完全相同**（後端共用同一份組裝
  程式碼），因此前端可以直接把它插進清單最前面。
- 只推**連線期間**產生的通知；斷線期間的不補送 —— 重新連上時前端會重新載入清單（`ready`
  送過第二次即代表這是重新連線）。
- 瀏覽器不需要送任何訊息，送來的內容一律忽略（但仍會持續讀取，pong 是對方還活著的證據）。
- 上限：同一使用者 8 條連線（超過時關掉**最舊**的一條，不是拒絕新的）、全站 1000 條（滿了
  直接拒絕新連線）。兩者被關掉時都會收到一個帶原因的 close frame。單一連線的傳送佇列滿了
  （對方讀得比我們寫得慢）也是關掉那條連線，而不是讓它拖住其他推播。
- close frame 的應用層 code 是**契約的一部分**（前端靠它決定要不要重連）：

  | code | 意思 | 前端 |
  | --- | --- | --- |
  | 4000 | 被同一使用者的較新連線取代 | **不重連**（重連只會讓兩條連線互相汰換） |
  | 4001 | 全站連線數已達上限 | 照退避重連 |
  | 4002 | 讀得比伺服器寫得慢，被關掉 | 照退避重連 |
  | 4003 | session 失效或帳號被停權 | 照退避重連 |
- 身分每分鐘重新確認一次：session 被撤銷或被停權就關閉連線。
- 跨站來源回 403（與其他寫入端點共用 `TRUSTED_ORIGINS`）。
- 反向代理必須放行 `Upgrade`／`Connection` 標頭，見[部署](DEPLOYMENT.md#部署前檢查表)。

### Android 推播（FCM）

論壇的三種站內通知（`comment` / `reply` / `follow`）除了寫進 `forum_notifications` 與
即時推播，也會送到使用者的 Android 手機（FCM HTTP v1）。**只有 Android**：iOS 的 APNs
刻意不實作，`src/native/push.ts` 對 iOS 與瀏覽器一律 no-op。

端點：

| 方法 | 路徑 | 說明 |
| --- | --- | --- |
| POST | `/api/forum/push/register` | 註冊／更新裝置 token。body `{ "token": "...", "platform": "android" }`。收件者**一律取自 session**，不採用請求本文 —— 否則任何人都能把 token 綁到別人身上。同一支裝置重複註冊是 upsert（以 token 為主鍵）。驗證與上限見下。 |
| POST | `/api/forum/push/unregister` | 註銷裝置 token。body `{ "token": "..." }`。只刪自己的 token（`WHERE token = ? AND recipient_email = ?`）。同一套 token 驗證。 |

推播的 `data` 帶 `url`（固定 `/forum/notifications`）、`kind`、`notificationId`；
`postId`、`commentId` 是**選填** —— 該事件沒有對應目標時（例如 `follow`）不會出現，
前端要容忍缺欄位，不能直接 `parseInt`。

`register` 的驗證與配額（`unregister` 共用 token 驗證）：

| 項目 | 規則 | 為什麼 |
| --- | --- | --- |
| `token` | 20–512 bytes，字元集 `[A-Za-z0-9._:=-]`（trim 後判定）；不符回 400 `invalid token` | token 是不透明字串，真正的有效性由 FCM 決定；這裡只擋「明顯不可能有效」的輸入，避免單一使用者用大量垃圾 token 灌滿資料表 |
| `platform` | 僅 `android`，大小寫不敏感；缺省／空字串視為 `android`；其他值回 400 `unsupported platform` | 目前只有 Android。接受未知值等於讓資料表累積永遠不會被讀到的列（例如有人手工送 `ios`） |
| 每收件者 token 數 | 上限 **20**；upsert 後若超出，刪掉**最舊**的（`ORDER BY updated_at ASC`） | 沒有上限時，單一使用者就能讓每則通知放大成 N 次 FCM 請求，足以燒掉整個專案的配額；推播未設定的部署更慘 —— 那裡沒有「FCM 回 400 → 刪列」這條煞車，存量只增不減 |

- 修剪是 **best-effort**：`COUNT` 或 `DELETE` 失敗只記一筆警告，註冊照樣回 200（上限是防濫用，
  不是資料正確性的一部分，不該讓註冊因此失敗）。修剪刻意排在 upsert **之後**，剛註冊的那列是
  「最近更新」的一列，不會被自己的修剪刪掉。
- 上限與修剪的實作在 `pruneForumPushTokens`（`forum_push_handlers.go`）；`DELETE ... ORDER BY ...
  LIMIT` 是 MySQL 單表刪除的合法寫法，不能改寫成「先 SELECT 再 `IN (...)`」—— MySQL 不允許
  在 `DELETE` 的子查詢裡選同一張表（Error 1093）。
- 前端只在 Android 原生平台啟用：登入後註冊 token、登出前註銷。因為每頁都是獨立文件，前端會在
  `localStorage` 記「這個 token 最近已註冊」（24 小時）以避免每頁重送 —— 後端的 20 個上限是
  那個機制之外的**第二道**防線，兩者都要在（見 [`ANDROID_PUSH.md`](ANDROID_PUSH.md#每頁重送與-24-小時-dedupe)）。
- **送出的時間預算**：整批 30 秒、單一裝置 10 秒（逐台獨立）、刪除失效 token 5 秒（用
  `context.WithoutCancel`，不受整批預算影響）。整批用盡時記「已送 X/Y 支裝置」並回傳。

- 這兩條端點在**推播停用時仍然存在**（前端呼叫不會 404）：推播是否啟用取決於後端有沒有
  設定 FCM service account（見 [CONFIGURATION](CONFIGURATION.md) 的
  `PUSH_FCM_SERVICE_ACCOUNT_FILE`），而不是端點是否存在。
- **未登入時的行為**：兩條都掛在 `requireLogin` 之後，因此沒有 session 時回的是
  **303 See Other** + `Location: /forum/login?return=...`（不是 401、也不是 JSON）。
  `fetch` 會自動跟隨成 GET 登入頁並看到 200 的 HTML —— 所以「重複登出不會卡住」
  是靠 redirect 的副作用成立，而不是端點本身回 200。用 curl／Postman 驗收時要記得
  關掉 redirect（`curl -i` 會看到 303；加 `-L` 才會看到登入頁）。
- 推播是 **best-effort**：送出失敗不影響留言、回覆或追蹤。FCM 回 400／404／
  403 `SENDER_ID_MISMATCH` 視為 token 已失效並刪除該列（刪除帶 `recipient_email` 條件，避免把別人
  剛綁定的同一個 token 刪掉），其餘錯誤保留 token 下次再試。

### 頭像

上傳沒有獨立端點：頭像沿用 `/api/forum/images`，寫入走 `PUT /api/forum/profile`。

| 用途 | 怎麼做 |
| --- | --- |
| 換頭像 | `POST /api/forum/images` 上傳取得網址 → `PUT /api/forum/profile` 帶 `{nickname, bio, avatarUrl}` |
| 移除頭像 | `PUT /api/forum/profile` 帶 `avatarUrl: ""` |

- `avatarUrl` 與 `bio` 同一個語意：**整份覆寫**。省略等同送空字串，因此呼叫端每次都要把自己現在的值一起送回來。
- 回應欄位：`GET /api/forum/profile`、`GET /api/forum/public-profile` 回 `avatarUrl`（已附加 media token）；貼文與留言多帶 `authorAvatar`；追蹤清單的每一項多帶 `avatarUrl`。三處都省略空值。
- 讀取端點一共有四個讀者：`/forum/profile`（編輯自己的頭像）、`/forum/others-profile`（看別人的）、`/forum/following`（追蹤清單），以及 `/forum/new` 的 composer 那一顆「我」。因此 `GET /api/forum/profile` 在已登入的頁面上會被重複呼叫 —— 這是有意的：四個頁面各只需要自己那一份，而共用一個快取會讓「剛改了頭像」在某一頁還是舊的。
 - `PUT /api/forum/profile` **不回** `avatarUrl` —— 呼叫端送進去的值就是寫入的值，多回一份只會讓它有第二個來源。
- 被替換或移除的舊檔，會在**不再被任何貼文或頭像引用**時一併刪除（見 [附圖的替換](#貼文附圖與頭像的替換)）。

### 個人統計

`GET /api/forum/profile/stats` 只回目前登入者自己的彙總數字，供 `/forum/profile` 的
Hero 統計列、完整度側欄與分頁計數使用。它與 `/api/forum/profile` 分開：統計要掃多張表，
分開後統計失敗不會讓暱稱、簡介與頭像一起消失，呼叫端也能單獨重試。

```json
{
  "authorKey": "目前的公開識別碼（HMAC 或未設秘密時的 SHA-256）",
  "joinedAt": "2026-01-02T03:04:05Z",
  "postsCount": 4,
  "likesReceived": 10,
  "repostsReceived": 2,
  "followingCount": 3,
  "followersCount": 5,
  "bookmarksCount": 7,
  "unreadNotifications": 1
}
```

- 所有計數都只算**還活著**的貼文（`deleted_at IS NULL`）；`likesReceived` 與
  `repostsReceived` 是自己貼文收到的按讚／轉發總數，`bookmarksCount` 是自己收藏的貼文數。
- `followersCount` 只在這個「自己的」端點出現；公開個人頁仍不提供追蹤關係數字。
- `joinedAt` 來自 `forum_users.created_at`，沒有對應帳號列時省略。
- 這條端點掛在 `requireLogin` 之後，未登入時與其他私有端點一樣會被導向登入頁；
  回應不含任何其他人的 email。

## 收藏

收藏是**私人**的備忘，不是公開的按讚：沒有任何回應會說一則貼文被幾個人收藏。

| Method | Path | 說明 |
| --- | --- | --- |
| POST | `/api/forum/posts/{id}/bookmark` | 切換收藏（已收藏→取消、未收藏→新增）；回 `{"bookmarked":…}` |
| GET | `/api/forum/bookmarks?offset=` | 我收藏過的貼文（需登入、吃讀取額度；單頁 25 筆） |

- 回應只有 `bookmarked`（切換**後**的狀態）：連點兩下的合併結果只有後端的交易知道，前端不猜。
- 清單只列**還活著**的貼文 —— 一則被作者刪除的貼文不再出現，即使有人收藏過它（與所有公開列表同一條規則）。還原之後它會回到清單裡。
- 排序與全站動態相同（置頂優先、再依發表時間），不是依收藏時間：置頂的貼文在每個列表都看得到。
- 對已刪除或不存在的貼文收藏回 404；收藏自己的貼文是允許的。取消收藏是真的 `DELETE`（沒有歷史語意，與按讚、追蹤相同）。

## 貼文附圖與頭像的替換

兩者共用同一個流程：**先上傳、再寫入**（`POST /api/forum/images`，然後各自的 `PUT`），差別只在欄位名。

| 動作 | 貼文附圖（`PUT /api/forum/posts/{id}`） | 頭像（`PUT /api/forum/profile`） |
| --- | --- | --- |
| 不動 | 欄位**省略**（或 `null`） | 沒有這個選項 —— 頭像每次都是整份覆寫 |
| 換成新圖 | `imageUrl` 帶新的網址 | `avatarUrl` 帶新的網址 |
| 移除 | `imageUrl: ""` | `avatarUrl: ""` |

- 貼文附圖是三態（`省略／null`／`""`／有值），`content` 仍為必填。刻意不用 `null` 表示「移除」：JSON 的 `null` 與「欄位不存在」解碼後都是 `nil`，無法區分。
- **換圖會回收舊檔**：更新成功之後，舊檔名若不再被任何貼文或頭像引用，就從檔案伺服器刪除。回收是 best-effort（失敗只留日誌），因此它不會把一次成功的編輯變成失敗。
- **軟刪除的貼文仍然算引用**：被刪除的貼文還原之後必須還看得到它的圖，所以「刪文」不會把圖刪掉。
- 寫入時只取網址裡的**檔名**（資料庫只存檔名的既有契約），且該檔名必須是本站的檔案、**上傳者是自己**（見下）。

## 圖片的所有權與刪除

「這個檔名是誰上傳的」記在 `forum_media`，上傳成功時寫入。它回答兩個問題：這張圖能不能掛到我的內容上、以及能不能被我刪掉。

| Method | Path | 說明 |
| --- | --- | --- |
| POST | `/api/forum/images/delete` | 刪除自己上傳、且沒有被任何貼文或頭像引用的圖片（body `{url}`） |

| 情況 | 結果 |
| --- | --- |
| 是我上傳的，且沒有任何引用 | 200 `{"ok":true}`，檔案刪除 |
| 檔名無效（第三方網址、路徑穿越、不在副檔名白名單裡） | 400 `{"error":"invalid image url"}` |
| 不是我上傳的，或**沒有上傳紀錄**（舊檔案，含從未上傳過的檔名） | 404 —— 與「這個檔名不存在」共用同一個回應，因此無法用它探測別人上傳過什麼 |
| 仍被某一篇貼文或某個頭像引用 | 409（呼叫端要先把引用改掉） |
| 檔案伺服器說檔案已經不在 | 視為成功（重試安全） |

- 這條端點是給「上傳了但沒用到」的情況（選錯圖、發文失敗後重試）；正常換圖／移除由上面的 `PUT` 自動回收。
- 上傳時若寫不進所有權紀錄，該次上傳回 500 並把剛上傳的檔案刪掉：寧可失敗重傳，也不要留下一個沒有人能刪的檔。
- 舊檔案（`forum_media` 存在之前上傳的）沒有紀錄，因此**不能被刪除**；它們唯一還能做的是被掛回**自己既有的**內容上（例如個人資料頁把目前的舊頭像原樣送回來）。見 [`KNOWN_ISSUES.md`](KNOWN_ISSUES.md#這次改動之前留下的孤兒檔無法清除)。

### 檔案層對上傳內容的規則（`POST /api/forum/images`）

圖片的型別、尺寸與中繼資料是在 **files_server** 決定的，不是在後端（實作在
`files_server/imagepolicy.go`，政策值來自 `files_server/config.conf` 的 `[upload]`，
見 [設定](CONFIGURATION.md#files_serverconfigconf)）。對呼叫端而言這改變了三件事：

| 條件 | 結果 |
| --- | --- |
| 副檔名在 `[upload].allowed_files` 裡，但**位元組不是那四種圖片之一**（HTML／腳本／ZIP／音訊被改名成 `photo.jpg`） | files_server 回 400 → 後端轉 502 `{"error":"file server rejected image"}`。副檔名不是事實，位元組才是 |
| 內容與副檔名不一致（叫 `a.png` 的 JPEG） | 存下來，但落地檔名與回應網址的副檔名**由內容決定**（`.jpg`）—— 這樣 `Content-Type` 才不會與實際內容矛盾 |
| JPEG／PNG 超過 `max_width`／`max_height` | 存下來，**等比縮小**（不放大）。長寬比保持 |
| GIF／WebP 超過 `max_width`／`max_height` | 400 → 後端 502。這兩種格式不被縮小（標準庫沒有 WebP 解碼器，`image/gif` 只解第一影格） |
| 來源解析度超過 `max_source_pixels`（寬×高） | 400 → 後端 502。這一道在任何解碼**之前**檢查，因此一個幾 KB 的「解壓炸彈」不會吃掉記憶體 |
| 簽章對但內容壞了（標頭缺 SOF、位元流被截斷、半張 GIF） | 400 → 後端 502。被拒的上傳**不留檔案** |

中繼資料的代價要寫清楚：**存下來的是重新編碼過的檔案**，因此原檔不再可取回，雜湊與檔大小
也與上傳者手上的那份不同（讀取端只讀這份存下來的檔案，對論壇而言「原檔」沒有必要）。
EXIF 含 GPS、相機型號、拍攝時間與軟體名稱，這些不會進儲存 —— 那是這個站匿名性立論的一部分
（見 [安全](SECURITY.md#檔案上傳)）。`[upload].reencode = false` 會把它們留下來，
而行程啟動時會印一行 `WARNING` 說這件事。

後端把 files_server 的任何非 2xx 統一成 **502**，因此「被縮小」與「被拒」在回應形狀上無法
區分（前者不會發生 —— 縮小是 200）。日誌裡的區别在 files_server 那一邊，後端不帶原因。

---

## RSS

| Method | Path | 說明 |
| --- | --- | --- |
| GET / HEAD | `/feed.xml` | 全站貼文的 RSS 2.0 摘要（公開、不限流） |

- 掛在**網站的根目錄**而不是 `/forum/` 之下：那棵子樹有登入閘門，而訂閱來源必須匿名可達。公開頁的 `<head>` 都帶 `<link rel="alternate" type="application/rss+xml">`，閱讀器在任何一頁都能發現它。
- 最新 50 則，**依發表時間新到舊**（與動態的「置頂優先」不同：摘要要回答的是「最近發生什麼」）。
- 每一則有標題、連結（即永久連結）、全文、發佈時間與 GUID。**不含作者、不含圖片**：作者 email 不離開後端，而附圖需要分鐘級的 media token —— RSS 是存起來慢慢讀的格式，簽一個很快失效的網址只會得到破圖。
- 標題由內文衍生：折疊空白後取開頭 60 個字（更長時補 `…`）。**沒有貼文時仍是一份合法的空 feed**，不是 404。
- 回應帶 `ETag`（整份文件的 SHA-256）與 `Cache-Control: public, max-age=300`；內容沒變時回 304，因此閱讀器的輪詢幾乎不傳輸內容。`lastBuildDate` 由**最新一則貼文的時間**推導而非產生回應的時刻 —— 文件裡只要有一個會自己走動的欄位，雜湊就會每秒不同，304 永遠不會發生（而那個失效沒有任何錯誤訊息）。沒有貼文時整份 feed 省略 `lastBuildDate`。
- 只列未刪除的貼文（與所有公開端點同一條規則）；還原之後它會回到摘要裡。

---

## 管理

每個 handler 內部自行呼叫 `requireAdminForum`（**在 method 分派之前**，由 `adminauth` analyzer 強制），**刻意沒有限流**。

| Method | Path |
| --- | --- |
| GET / POST | `/api/admin/forum/posts` （GET 可帶 `deleted=1`：只列已刪除，依刪除時間新到舊） |
| GET / PUT / DELETE | `/api/admin/forum/posts/{id}` （DELETE 為軟刪除） |
| POST | `/api/admin/forum/posts/{id}/pin` （body `{"pinned":true\|false}`） |
| POST | `/api/admin/forum/posts/{id}/restore` （還原軟刪除；冪等，回 `{"ok":true,"restored":…}`） |
| GET / POST | `/api/admin/forum/comments` |
| GET / PUT / DELETE | `/api/admin/forum/comments/{id}` |
| GET / POST | `/api/admin/forum/reports?status=PENDING\|RESOLVED\|REJECTED` |
| GET / PUT / PATCH / DELETE | `/api/admin/forum/reports/{id}` |
| GET | `/api/admin/forum/search?page=` （含作者 email，僅管理員可見） |
| GET | `/api/admin/users` |
| PATCH | `/api/admin/users/{email}` （body `{"status":"ACTIVE"\|"SUSPENDED"}`） |
| GET | `/api/admin/users/{email}/content` |
| GET / PUT | `/api/admin/users/{email}/tags` |
| POST | `/api/admin/users/{email}/posts` **（以該使用者身分發文）** |
| POST | `/api/admin/users/{email}/comments` **（同上）** |
| GET / POST | `/api/admin/tags` |
| PATCH / DELETE | `/api/admin/tags/{id}` |
| GET | `/api/admin/monitor` |
| GET | `/api/admin/log?actor=&action=&targetType=&targetId=&from=&to=&offset=` |
| GET | `/api/admin/stats?days=` （預設 30 天，上限 90 天） |
| GET | `/api/admin/export/users.csv` · `posts.csv` · `reports.csv` |
| POST | `/api/admin/batch/tags` （body `{"emails":[…],"tagIds":[…]}`） |
| POST | `/api/admin/batch/status` （body `{"emails":[…],"status":"SUSPENDED"\|"ACTIVE"}`） |
| GET | `/api/admin/sessions?email=&limit=` |
| POST | `/api/admin/sessions/revoke` （body `{"email":…}`） |
| GET / POST | `/api/admin/blocks` （body `{"ip":…,"minutes":1440,"reason":"…"}`；`minutes <= 0` 代表解除） |
| GET | `/api/forum/announcement` （公開；沒有生效中的公告時回 `announcement: null`） |
| GET / POST | `/api/admin/announcements` |
| PATCH | `/api/admin/announcements/{id}` （body `{"body":…,"active":…,"hoursUntilExpiry":…}`） |

---

## 貼文的軟刪除（soft delete）

貼文刪除（使用者的 `DELETE /api/forum/posts/{id}` 與後臺的 `DELETE /api/admin/forum/posts/{id}`）不會把資料列從 `forum_posts` 移除，而是把 `deleted_at` 寫上當下時間。

| 問題 | 答案 |
| --- | --- |
| 刪掉之後還看得到嗎？ | 看不到。所有公開的讀取路徑（動態、追蹤動態、收藏、個人頁、永久連結、**留言列表**、搜尋、RSS、後臺列表、統計、CSV 匯出）都帶 `deleted_at IS NULL`。唯一的例外是後臺的 `?deleted=1` 清單，它要的正是那一批。 |
| 重複刪除同一篇？ | 回 404（與「這篇不存在」同一種回應，不區分以避免探測作者權限）。 |
| 留言、按讚、檢舉呢？ | 資料都還在表裡，但**讀不到也不能再互動**：`GET /comments` 回 404，編輯／刪除自己的留言、按讚、收藏、留言、檢舉、置頂同樣一律 404。 |
| 對一篇已刪除的貼文還能做什麼？ | 只有管理員能在後臺還原它（`POST /api/admin/forum/posts/{id}/restore`）。除此之外什麼都不能：它對外等同不存在，因此所有子資源端點都以母文章的可見性把關，而不是只看子資源自己還在不在。 |
| 搜尋引擎呢？ | 刪除時移除 ES 文件（`unindexForumPost`）；全量重建也跳過已刪除的貼文。若移除失敗而留下幽靈文件，搜尋端會再用 MySQL 的可見性把它從結果與筆數中挑掉（必要時向後補齊該頁），因此回應宣稱的筆數不會多於畫面上看得到的。刪除是 best-effort，還原則會重新索引。 |
| 可以救回來嗎？ | 可以。後臺的「只顯示已刪除」清單（`?deleted=1`）上有「還原」：`POST /api/admin/forum/posts/{id}/restore` 把 `deleted_at` 設回 `NULL` 並補一筆 `post.restore` 稽核。已經不是刪除狀態時回 200 但 `restored:false`（冪等，不記稽核）。剩下的限制見 [`KNOWN_ISSUES.md`](KNOWN_ISSUES.md#軟刪除的貼文會在保留期後被清理)。 |
| 資料什麼時候真正消失？ | 超過 `POST_RETENTION_DAYS`（預設 90 天）之後會被**硬刪**：貼文本身，加上它的留言、按讚、收藏與指向它的檢舉工單，在同一個交易裡一起消失（`backend/forum/purge`，每小時跑一次、每個 tick 最多清 2,000 列）。那篇貼文的附圖在「不再被任何貼文或頭像引用」時會被回收。**保留期是硬期限**：到期後就不可逆了，`/restore` 對已硬刪的列回 404。詳見 [`KNOWN_ISSUES.md`](KNOWN_ISSUES.md#軟刪除的貼文會在保留期後被清理)。 |

---

## 留言的層級（回覆）

留言可以是另一則留言的回覆，**最多三層**：貼文 → 留言（第 1 層）→ 回覆（第 2 層）→ 回覆的回覆（第 3 層）。第 3 層不能再被回覆，後端回 400（`回覆已達最深層級`）。

| 問題 | 答案 |
| --- | --- |
| 怎麼發出一則回覆？ | `POST /api/forum/posts/{id}/comments` 的 body 帶 `parentId`（所回覆的留言 id）。省略或 `0` 代表第一層留言。 |
| 回覆的對象有條件嗎？ | 必須是**同一篇貼文下**的留言，否則 404（`parent comment not found`）。這讓「回覆了卻在自己的貼文頁面上看不到」不可能發生。 |
| 列表端有什麼不同？ | `GET /api/forum/posts/{id}/comments` 仍然回**扁平**的一串（沿用 `items`／`hasMore` 分頁），每則多帶 `parentId`（第一層省略）與 `depth`（1..3，一定存在）。組樹由前端負責。 |
| 刪除一則留言會怎樣？ | 連同它底下的所有回覆一起刪除（使用者與後台的路徑相同）。確認框說的就是這件事。回應帶 `removed`（實際刪掉的筆數），前端的留言數減的是它而不是 1。 |
| 為什麼刪除要連坐？ | 父留言消失而回覆留下，會出現沒有父留言的孤兒 —— 它會在樹裡漂到第一層，看起來像一句沒有上下文的話。 |
| 後臺能指定 `parentId` 嗎？ | 不能。後台新增的留言一律是第一層（`POST /api/admin/forum/comments`），但刪除同樣連坐，列表也回 `parentId`／`depth`。 |
| 留言數怎麼算？ | 回覆計入貼文的 `commentCount`（它是 `forum_post_comments` 的 COUNT，沒有區分層級）。 |
