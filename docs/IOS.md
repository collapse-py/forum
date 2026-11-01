# iOS App

iOS 版和 Android 版一樣是 **遠端網頁殼**：原生層只負責載入
`https://forum.isme.ccwu.cc`、處理 Google OAuth 回呼與 APNs，論壇本身仍然是同一份
Vite + React 前端。這樣兩邊的資料、樣式與功能不會分叉。

- Bundle ID：`com.forum.app`
- 顯示名稱：`Forum`
- 最低版本：iOS 15.0
- 專案：`frontend/ios/App/App.xcodeproj`（Capacitor 8 + SPM，不用 CocoaPods）
- 原生程式：`frontend/ios/App/App/`

## 前置需求

- macOS 13 以上
- Xcode 15 以上（含 Command Line Tools）
- 實機或 App Store 需要 Apple Developer Program 帳號
- Node.js 20 以上

Windows 可以執行 `npx cap sync ios` 更新設定與網頁資產，但**不能編譯、簽章或
上傳 App Store**。

## 建置

```bash
cd frontend
npm install
bash build-ios.sh              # Debug，模擬器
bash build-ios.sh release      # Release，模擬器（不簽章）
bash build-ios.sh debug device # Debug，實機
```

`build-ios.sh` 會依序執行：

1. `npm run build:ios`：建置前端，並把 `dist/forum.html` 複製成 `dist/index.html`
   （Capacitor 的本機入口慣例；遠端 `server.url` 模式下不影響實際載入的頁面）。
2. `npx cap sync ios`：把 `capacitor.config.ts` 與 `dist/` 同步到 iOS 專案。
3. `xcodebuild`：編譯 `App` target。

預設站台是 `https://forum.isme.ccwu.cc`，可用環境變數覆寫：

```bash
CAPACITOR_SERVER_URL=https://staging.example.com bash build-ios.sh
```

### 用 Xcode 開發

```bash
cd frontend
npm run build:ios
npx cap sync ios
open ios/App/App.xcodeproj
```

在 Xcode 的 **Signing & Capabilities** 選擇 Team，確認 bundle ID 沒有衝突，然後
選模擬器或實機執行。若要用命令列指定 Team：

```bash
IOS_TEAM_ID=ABCDE12345 bash build-ios.sh debug device
```

## Google 登入

iOS 不使用 Android 的 `Browser.open` + `appUrlOpen` 流程：`SFSafariViewController`
無法把 `com.forum.app://` 回呼交還給 app。iOS 版新增了一個 app 內建的 Capacitor
外掛 `NativeAuth`（`NativeAuthPlugin.swift`），以 `ASWebAuthenticationSession`
開啟登入頁，並把 callback URL 直接回傳給 JS。

流程：

1. `startNativeGoogleLogin()` 開啟
   `/auth/google?return=<path>&native=1`。
2. 後端完成 Google OAuth 後，將 session 換成一次性 handoff code，並以 303 導向
   `com.forum.app://auth/callback?code=...`。
3. `ASWebAuthenticationSession` 攔截這個 scheme，把 URL 交回 JS。
4. JS 以 `POST /auth/handoff { code }` 讓 WebView 取得 session cookie，再導回
   `return` 指定的站內路徑。

注意事項：

- `Info.plist` 的 `CFBundleURLTypes` 必須保留 `com.forum.app` scheme；後端
  `backend/forum/httpapi/auth_handlers.go` 的 redirect 字串也要一致。
- `prefersEphemeralWebBrowserSession` 必須是 `false`。後端把 OAuth state nonce
  綁在 `FORUM_oauth_state` cookie 上（Path=/auth、SameSite=Lax），臨時工作階段
  會讓 state 驗證失敗。
- 若日後改用 Universal Links，後端與 `apple-app-site-association` 都要另外設定；
  目前的 custom scheme 流程不需要 Associated Domains。

## 推播

iOS 端已接好：

- `AppDelegate.swift` 把 APNs 的 token／錯誤轉發給
  `@capacitor/push-notifications`。
- `App.entitlements` 有 `aps-environment`，Xcode 專案已開啟 Push capability。
- `Info.plist` 有 `UIBackgroundModes = remote-notification`。
- `src/native/push.ts` 以 `Capacitor.getPlatform()` 回報 `ios` / `android`。

**但目前後端還沒有 `/api/forum/push/register`，也沒有 APNs 發送邏輯**，所以
`push.ts` 的註冊請求會得到 404，推播不會端到端運作。要完成 iOS 推播，後端至少需要：

1. 建立 push token 資料表（token、platform、email、更新时间）。
2. 實作 `POST /api/forum/push/register` 與對應的刪除／失效處理。
3. 在 Apple Developer 建立 APNs Key，設定 `TEAM_ID`、`KEY_ID`、`.p8` 私鑰與
   bundle ID。
4. 發送時走 APNs HTTP/2（`/3/device/<token>`），處理 410 BadDeviceToken 等失效回應。

在後端完成前，請不要對外宣稱 iOS 推播可用。

## App Store 注意事項

這個 app 本質上是既有網站的殼，送審前要先處理以下風險：

- **Guideline 4.2（Minimum Functionality）**：純遠端網頁殼可能被認為功能不足。
  建議至少保留原生登入、推播、離線錯誤頁等原生價值，並在審查備註說明網站
  內容與帳號系統。若被拒，可能需要加入更多原生功能或改用其他發佈方式。
- **帳號刪除**：App Store 要求支援帳號建立的 app 提供 app 內刪除帳號。目前
  網站只有登出；送審前應補上刪除帳號流程（後端與前端都要）。
- **UGC 檢舉與封鎖**：論壇已有檢舉與封鎖功能，送審時可在備註說明。
- **隱私政策**：需要可公開存取的隱私政策 URL，說明 Google 登入取得的 email、
  session cookie、推播 token 的用途。
- **ATS**：正式站台必須是 HTTPS；目前 `capacitor.config.ts` 會依 URL 設定
  `cleartext`，但 App Store 不應使用 HTTP。
- **加密出口聲明**：`ITSAppUsesNonExemptEncryption = false`，因為只使用系統
  HTTPS，沒有自製加密。

## 圖示與啟動畫面

`frontend/ios/generate-assets.py` 會從 `frontend/asset/logo.png` 重新產生：

- `AppIcon.appiconset/AppIcon-512@2x.png`（1024×1024、無 alpha）
- `Splash.imageset/splash-2732x2732*.png`（透明背景，由 LaunchScreen 的
  systemBackgroundColor 透出）

```bash
pip install pillow
python frontend/ios/generate-assets.py
```

## 已知限制

- 無法在 Windows 上編譯或簽章 iOS；請在 macOS 上完成。
- 推播後端尚未實作（見上）。
- 目前沒有 Universal Links、App Clips、Widget 或原生分享擴充。
- 網站是遠端載入，沒有離線快取；斷網時只會看到 WebView 的錯誤頁。
