# Android 推播（FCM）

論壇的三種站內通知（`comment` / `reply` / `follow`）除了寫進 `forum_notifications`
與即時推播（WebSocket），也會送到使用者的 Android 手機。**只有 Android**：iOS 的
APNs 刻意不實作，`src/native/push.ts` 對 iOS 與瀏覽器一律 no-op（見
[`IOS.md`](IOS.md#推播)）。

- [架構](#架構)
- [一次性設定：Firebase 專案與憑證](#一次性設定firebase-專案與憑證)
- [後端設定](#後端設定)（含 Docker 部署）
- [Android 專案設定](#android-專案設定)
- [前端行為](#前端行為)（含 24 小時 dedupe、送出的時間預算）
- [建置與驗證](#建置與驗證)
- [疑難排解](#疑難排解)
- [資料表](#資料表)

---

## 架構

```
留言／回覆／追蹤
   └─ createForumNotification（只負責寫進 forum_notifications，回傳 id）
        └─ notifyForumNotificationCreated（由呼叫端在寫入成功後呼叫）
             ├─ 收件者有開著的頁面 → WebSocket 即時更新（forum_notification_stream.go）
             └─ pushSender 存在 → 查 forum_push_tokens → FCM HTTP v1 → 手機
```

- `createForumNotification` 只 insert，**不會**自己觸發推播。推播的入口是呼叫端在寫入
  成功後呼叫的 `notifyForumNotificationCreated`（`notifyForumCommentCreated` 與追蹤
  handler 各自呼叫）。日後新增通知類型時若忘了接上 `notifyForumNotificationCreated`，
  推播會**靜默消失** —— 站內通知一切正常，只有手機收不到。
- 兩條配送路徑**互相獨立**：收件者沒有開著頁面時仍送手機推播；推播停用時仍更新開著的
  頁面。兩者都是 best-effort，失敗不影響留言／追蹤本身。
- 推播是否啟用，取決於後端有沒有載入 FCM service account（`PUSH_FCM_SERVICE_ACCOUNT_FILE`），
  而不是端點是否存在。推播停用時 `/api/forum/push/*` 仍然存在（前端呼叫不會 404）。
- 推播使用 FCM **HTTP v1**（OAuth 2.0 服務帳號），不是已停用的 legacy server key API。

### 前景顯示（App 正在使用時）

FCM 的 `notification` payload 在 App **前景**時走 `onMessageReceived`，系統**不會**
代為顯示。要顯示必須由 `@capacitor/push-notifications` 自己發一則，而那取決於
`frontend/capacitor.config.ts`：

```ts
plugins: {
  PushNotifications: { presentationOptions: ['badge', 'sound', 'alert', 'list'] },
},
```

少了這段，前景收到推播會**完全沒有提示**（無 banner、無聲音、無通知中心條目），且不會
有任何錯誤訊息。背景與已結束兩種狀態不受影響（那些由系統代顯示）。

改過 `capacitor.config.ts` 之後要重跑 `npx cap sync android`（`build.ps1` 會做）並重新
建置 APK。

### 推播本文文案

| `kind` | 本文 |
| --- | --- |
| `comment` | 在你的貼文留言 |
| `reply` | 回覆了你的留言 |
| `follow` | 追蹤了你 |
| 其他 | 你有一則新通知 |

標題一律是觸發者的顯示名稱。**本文刻意固定中文、不跟隨收件者語言**：後端不知道收件者的
語言偏好，而推播只是「有件事發生了」的提示，打開 App 後看到的站內通知才是跟著語言走的
那份。看到中文推播不是 bug。

## 一次性設定：Firebase 專案與憑證

需要**兩個**檔案，各給不同的人用：

| 檔案 | 給誰 | 用途 |
| --- | --- | --- |
| `google-services.json` | Android App | FCM SDK 初始化（找出 Firebase 專案、Sender ID） |
| service account JSON | 後端伺服器 | 以 OAuth 換 access token 後送出訊息 |

### 1. 建立 Firebase 專案

1. 到 <https://console.firebase.google.com/> 登入，點「新增專案」。
2. 建立完成後進入專案。

### 2. 加入 Android 應用程式，取得 `google-services.json`

1. 專案首頁點 Android 圖示（「將應用程式新增至 Firebase」）。
2. **Android package name** 填 `com.forum.app`（必須與 `capacitor.config.ts` 的
   `appId`、`applicationId` 一致）。
3. 下載 `google-services.json`，放到：

   ```
   frontend/android/app/google-services.json
   ```

   這個檔案**已被 `.gitignore` 忽略**（含 Sender ID 等設定，不進版控）。放好後
   `frontend/android/app/build.gradle` 會自動套用 `com.google.gms.google-services`
   plugin（那段是條件式：找不到檔案就不套用，此時推播不會運作，但 App 仍可建置）。

### 3. 產生 service account JSON（給後端）

1. Firebase console 右上角齒輪 →「專案設定」→「**Service accounts**」分頁。
2. 點「產生新的私人金鑰」→「產生金鑰」，會下載一組 JSON。
3. 把這個 JSON 放到伺服器上，**不要進版控**（`.gitignore` 已排除
   `*service-account*.json`）。例如：

   ```
   backend/config/fcm-service-account.json
   ```

   這個檔案含**私鑰**，任何人拿到都能以本專案名義送出推播。請以檔案權限保護它
   （例如 `chmod 600`），且只放在伺服器上。

## 後端設定

在 `backend/config/config.conf` 填 service account JSON 的路徑：

```ini
PUSH_FCM_SERVICE_ACCOUNT_FILE=config/fcm-service-account.json
```

- **相對路徑以行程的工作目錄為基準**：本機是 `backend/`（因此 `config/...` 指到
  `backend/config/...`），容器內是 `/app`。從 repo 根目錄啟動會得到「設定了但讀不到」。
- 留空＝推播停用（預設），其他功能完全不受影響。
- 讀不到或格式錯誤時，啟動只記一筆警告並停用推播，服務照常啟動。
- 用 `forum -check` 可以在不連外的前提下確認推播的**設定狀態**。注意 `-check` 只做
  `os.Stat`，**只確認檔案存不存在，不驗證 JSON 內容**：格式錯誤時 `-check` 仍會印
  「已設定」，而啟動時才是「推播停用」。要確認實際啟用狀態，看啟動日誌的 `[PUSH]` 那行。

### Docker 部署（重要）

`docker-compose.yml` 的 backend **只 bind mount 了單一檔案**
`./backend/config/config.conf:/app/config/config.conf:ro`，整個 `backend/config/` 目錄
**沒有**掛進容器。因此容器內 `/app/config/fcm-service-account.json` 不存在，照上面填
設定值只會得到 `[PUSH] 推播停用：push: 讀取 service account 失敗...`。

用 Docker 部署時，必須另外把憑證掛進去。二選一：

```yaml
# 只掛憑證這一個檔案
- ./backend/config/fcm-service-account.json:/app/config/fcm-service-account.json:ro

# 或整個 config 目錄都掛進去
- ./backend/config:/app/config:ro
```

改完要 `docker compose up -d` 重建容器（只 restart 不會重讀 volume 設定）。

## Android 專案設定

下列多半在**本次變更之前就已就位**（gradle 與 `@capacitor/push-notifications` 相依在
HEAD 就存在；本次新增的是 manifest / MainActivity / strings / colors / drawable 與
`capacitor.config.ts` 的 `presentationOptions`）。列在這裡是為了讓「推播沒反應」時有處可查：

| 位置 | 內容 |
| --- | --- |
| `AndroidManifest.xml` | `POST_NOTIFICATIONS` 權限；FCM 預設 notification channel / icon / color 三個 `meta-data` |
| `MainActivity.java` | `onCreate` 建立 `forum_notifications` notification channel（`IMPORTANCE_HIGH`）；`onPause` / `onDestroy` 呼叫 `CookieManager.flush()`（登入態持久化，見下節） |
| `res/values/strings.xml` | `forum_notification_channel_id` = `forum_notifications`（三處必須一致） |
| `res/values/colors.xml` | `push_notification_color`（通知強調色） |
| `res/drawable/ic_stat_notification.xml` | 狀態列單色小圖示（只取 alpha 通道） |
| `build.gradle`（app） | 條件式套用 `com.google.gms.google-services`；Capacitor push plugin 內建 `firebase-messaging`（**本次未修改**） |
| `build.gradle`（root） | `com.google.gms:google-services` classpath（**本次未修改**） |
| `capacitor.config.ts` | `PushNotifications.presentationOptions`（前景顯示所需，**本次新增**） |

> `channel_id` 必須三處一致：後端 `push.Sender`（`forum_notifications`）、
> `AndroidManifest` 的 `default_notification_channel_id`、`MainActivity` 建立的 channel。
> 不一致時推播會掉進系統預設 channel（使用者無法調整，且後端指定的 channel 不生效）。

### Cookie 持久化（登入態）

App 是遠端網頁殼（`server.url` 指向正式站台），登入狀態完全靠 WebView cookie jar 裡
那把 `FORUM_forum` session cookie（後端 `session.Manager`，HttpOnly、`Expires` 為
`SESSION_EXPIRE_HOURS` 的滑動續期）。WebView 的 cookie 預設只在記憶體，Android 何時
把「帶 Expires 的 cookie」寫進磁碟由平台決定 —— 少了顯式 flush，「App 被系統回收後
重開」就可能拿到空的 cookie jar，而伺服器端的 session 還在 Redis（症狀是「重開 App
看到登入頁」，但後端沒有任何錯誤）。

因此 `MainActivity` 在 `onPause()`（進背景）與 `onDestroy()`（Activity 結束）各呼叫
一次 `android.webkit.CookieManager.getInstance().flush()`：

- 只 flush、**不**清任何 cookie。登出是 `/api/logout` 的職責（後端同時撤銷 Redis
  session），在銷毀時清掉會讓「系統關掉 App」等同一次登出。
- `CookieManager` 刻意寫全名而不 import：`java.net.CookieManager` 與
  `android.webkit.CookieManager` 同名。

iOS 不需要對應的設定：WKWebView 用 `WKWebViewConfiguration()` 的預設
`websiteDataStore`（即 `WKWebsiteDataStore.default()`，持久化），而
`CAPBridgeViewController` 已設 `HTTPCookieStorage.shared.cookieAcceptPolicy = .always`
並掛上 `CapacitorWKCookieObserver` 做雙向同步（見 `docs/IOS.md`）。

`CapacitorCookies` 外掛（`capacitor.config.ts` 的 `plugins.CapacitorCookies.enabled`）
刻意**不開**：它只影響 JS 可見的 `document.cookie`（本專案唯一一個是 `FORUM_lang`），
而登入 cookie 是 HttpOnly、由原生層保存，兩者無關。開啟反而會讓 `document.cookie`
的每次讀寫都跨原生橋（Android 是 `addJavascriptInterface`、iOS 是 `prompt()`），
而 `CapacitorCookies.load()` 的 `removeSessionCookies()` 只會清掉「沒有 Expires」的
session cookie，同樣碰不到登入 cookie —— 也就是說開它對本問題沒有幫助，只有成本。

> `CapacitorCookies` 在 `Bridge` 啟動時就會被 eager load（`registerPlugin` +
> `PluginHandle`），因此 `load()` 裡的 `removeSessionCookies()` 目前**已經**在每次
> App 啟動時跑一次。它不會影響登入態（登入 cookie 有 `Expires`），但這件事值得記在
> 這裡：若日後有人改用「沒有 Expires 的 session cookie」，那行程就會變成登出。

## 前端行為

`frontend/src/native/push.ts`（Android 專用）：

- **初始化**：`initNativePush()` 由 `useAuth`（`shell.tsx`）呼叫，向 FCM 註冊、取得
  token、掛上事件監聽。冪等，非 Android 平台 no-op。
- **登入後註冊**：`/api/check` 回來後 `setNativePushLoggedIn(true)` 把 token 送到
  `POST /api/forum/push/register`。
- **登出前註銷**：登出鈕先 `unregisterNativePush()`（`POST /api/forum/push/unregister`），
  再 `POST /api/logout`。順序不可顛倒 —— 註銷端點掛在 `requireLogin` 之後，登出後
  cookie 已失效。
- **點擊導向**：`pushNotificationActionPerformed` 讀 `action.notification.data.url`
  （固定 `/forum/notifications`），導向站內通知頁。導向一律經過 `safeInternalPath`，
  `//evil.com/x` 這類 protocol-relative URL 會被退回通知頁。
- **後臺登出也會註銷**：`src/admin/shell.tsx` 在 `POST /api/logout` 之前先呼叫
  `unregisterNativePush()`（獨立 try/catch，失敗不改變登出走勢、也不誤報成「登出失敗」）。
  後臺是另一份 HTML 文件、**不會**初始化推播，因此 `currentToken` 必為 null；token 是從
  localStorage 讀回來的（見下節）。少了這一步，從後臺登出後這支裝置仍綁在該帳號底下。
- 註冊／註銷都是 best-effort：離線或後端暫時不可用時靜默略過，下一次登入或重啟會再試。

## 每頁重送與 24 小時 dedupe

每一頁都是獨立文件，模組狀態會歸零 —— 使用者每翻一頁就會重新初始化推播。若每次都送
`register`，等於把「翻頁」變成免費的寫入請求，而 `register` 與發文、留言、按讚共用同一個寫入
額度（預設 10 次/分/IP）：行動網路下多人共用出口位址時，滑快一點就會讓真正的互動被 429。

因此 `push.ts` 在 `localStorage`（鍵 `forum.push.state`）記下 `{token, registeredAt}`：

- 只有 `register` **成功**才會寫 `registeredAt`，24 小時內同一個 token 不再重送（換 token
  立即重送）。
- 登出（論壇與後臺兩邊）會把 `registeredAt` 清成 0，因此下一個登入的使用者一定會重新註冊，
  不會繼承前一位使用者的推播。
- **代價**：伺服器那一列不見了（資料庫重設、手動清表）時，最壞要等 24 小時才會重新註冊。
  這是刻意的取捨：推播是可再生的，寫入額度不是。要立刻恢復就刪掉該鍵（DevTools →
  Application → Local Storage → `forum.push.state`）後重新整理。

## 送出的時間預算

推播跑在自己的 goroutine（`pushForumNotification`）裡，與請求無關。`sendForumPushToDevices`
有三層逾時：

| 範圍 | 值 | 說明 |
| --- | --- | --- |
| 整批（讀 token 清單 + 對所有裝置送完） | 30 秒 | 用盡時記一筆「已送 X/Y 支裝置」並回傳，後面的裝置這則收不到（下一則重新開始） |
| 單一裝置（一次 FCM 往返） | 10 秒 | 逐台獨立 context：一台卡住不等於全部都收不到 |
| 刪除失效 token | 5 秒 | 用 `context.WithoutCancel`，不受整批預算影響 |

刻意**不併發**：使用者的裝置數是個位數，逐一送的總時間可控；併發會讓 log 裡同一則通知交錯
成難讀的序列，也得自己處理資料庫連線的併發寫入。

## 建置與驗證

```bash
cd frontend
npm install
npm run build           # 建置前端
npx cap sync android    # 同步 Web 資產與外掛設定到 Android 專案
cd android
./gradlew assembleDebug # 建置 debug APK（Windows 用 gradlew.bat）
```

前置條件：JDK 17、Android SDK（`local.properties` 指到 SDK 路徑）、已放好
`frontend/android/app/google-services.json`。

驗證：

1. 後端啟動日誌出現 `[PUSH] Android 推播（FCM HTTP v1）已啟用`（未設定時是
   `未設定 PUSH_FCM_SERVICE_ACCOUNT_FILE，Android 推播停用`）。
2. 手機允許通知權限後，用另一個帳號留言／追蹤，手機應收到通知。
3. `adb logcat` 可看到 FCM 的訊息（搜尋 `FirebaseMessaging`）；推播 token 會出現在
   呼叫 `POST /api/forum/push/register` 的網路記錄裡。

## 疑難排解

| 症狀 | 可能原因 |
| --- | --- |
| 手機完全收不到推播 | 後端沒設定 `PUSH_FCM_SERVICE_ACCOUNT_FILE`；`google-services.json` 沒放；App 沒重新建置 |
| 推播顯示但沒有聲音／不彈出 | notification channel 的 importance 被使用者調低；`MainActivity` 沒建立 channel |
| 推播顯示的小圖示是一塊白方塊 | `ic_stat_notification` 不是單色剪影（系統只取 alpha） |
| 推播掉進「其他」通知分類 | 三處 `channel_id` 不一致（見上表） |
| App **正在使用**時完全沒有提示 | 少了 `capacitor.config.ts` 的 `PushNotifications.presentationOptions`。FCM 的 notification payload 在前景走 `onMessageReceived`，系統不會代顯示，必須由 plugin 自己發（見「前景顯示」） |
| 後端 log 出現 `push: FCM 回應 400/404/403 SENDER_ID_MISMATCH` | **不會出現。** 判定為 token 失效後程式直接刪列，不記任何 log（只有「刪除失敗」才會記）。要確認請直接查 `forum_push_tokens` 該 token 是否已消失 |
| iOS 收不到 | **刻意不支援**，iOS 未實作 APNs（見 [`IOS.md`](IOS.md#推播)） |

## 資料表

`forum_push_tokens`（見 [`DATABASE.md`](DATABASE.md)）：

- 主鍵是 token 本身（`VARCHAR(512)`），一列代表「某支裝置的 token 屬於哪個使用者」。
- `recipient_email` 有索引，供「這個人有哪幾支裝置」的查詢。
- 註冊是 upsert（同一支裝置重複註冊只更新收件者與時間），註銷是 DELETE。
- FCM 回 400／404／403 `SENDER_ID_MISMATCH` 時刪除失效 token（刪除條件帶
  `recipient_email`，避免把別人剛綁定的同一個 token 刪掉）；其餘錯誤保留，下次再試。
- `platform` 目前只有 `android`（iOS 不實作，不會有 `ios` 列）。