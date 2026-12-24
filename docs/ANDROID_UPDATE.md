# Android 前台檔案 OTA 更新

Android App 的原生殼只負責載入論壇網址與提供 WebView；HTML/JS/CSS 等前台檔案
由 App 本機快取提供。App 啟動時會向 GitHub Releases 查詢有沒有新的前台版本：

- **沒有新版本**：直接使用本機快取，不重新下載前台檔案。
- **有新版本**：背景下載 `frontend-dist.zip`、解壓並驗證版本，下次啟動時生效。

更新來源固定為 [`collapse-py/forum`](https://github.com/collapse-py/forum) 的
GitHub Releases，不需要更新 APK，也不需要 `REQUEST_INSTALL_PACKAGES` 權限。

## 流程

```
App 啟動
  ├─ FrontendAssetStore 載入本機前台
  │    ├─ filesDir/frontend/v<版本>/（已下載的 OTA 包）
  │    └─ 沒有時退回 APK 內建 assets/public
  │
  └─ FrontendUpdater 查 GitHub Releases（每個 App 程序一次，帶 ETag）
       ├─ 最新前台 Release 版本 <= 目前版本 → 不動作
       └─ 有新版本 → 下載 frontend-dist.zip
            └─ 解壓到 filesDir/frontend/v<版本>/
                 └─ 驗證 frontend-version.json 與 tag 版本一致
                      └─ 下次 App 啟動改讀新目錄
```

### 為什麼 API 與登入不受影響

App 仍保留 Capacitor 的遠端 `server.url`（`https://forum.isme.ccwu.cc`），
所以 WebView 的 origin、cookie、Google 登入與所有 `/api/*`、`/auth/*` 請求都
照舊走網路。`FrontendWebViewClient` 只攔截 GET 的前台檔案：

| 路徑 | 來源 |
| --- | --- |
| `/`、`/index.html`、`/forum`、`/forum/login`、`/forum/post/<id>` 等頁面殼 | 本機 `*.html` |
| `/assets/*` | 本機 Vite 資產（含 hash 的 JS/CSS） |
| `/style.css` | 本機檔案（若有） |
| `/forum-manifest.json` | 本機檔案，送出前取代站名佔位符 |
| `/api/*`、`/auth/*`、`/files/*`、`/feed.xml`、`/robots.txt`、`/sitemap.xml` | 不攔截，走後端 |

HTML 殼裡的 `{{FORUM_NAME}}` 等佔位符由 `FrontendAssetStore` 在本機取代；
站名、短名與描述取自 `/forum-manifest.json` 並快取 24 小時，離線時使用上次
快取或預設值。

## 發佈新的前台版本

### 用腳本（推薦）

```powershell
./script/release-frontend.ps1 -DryRun   # 先看版本會變成什麼，不改任何檔案
./script/release-frontend.ps1           # patch：1.1.0 -> 1.1.1，commit、建標籤、推送
./script/release-frontend.ps1 -Part minor
./script/release-frontend.ps1 -Part major
```

腳本會同步更新 `frontend/package.json` 與 `frontend/package-lock.json`、commit、
建立 annotated 標籤 `frontend-v<新版本>`，並推送目前分支與標籤以觸發 Release。
工作樹有其他未提交變更時會拒絕執行（Release 只會建置已提交的內容）；可用
`-NoPush` 只在本機 commit 與建標籤，或 `-AllowDirty` 明確略過檢查。

### 手動

1. 修改 `frontend/package.json` 的 `version`，例如 `1.2.0`（`frontend/package-lock.json`
   根層與 `packages[""]` 的版本要一起改，否則 `npm ci` 會不同步）。
2. 提交後推送對應標籤：

   ```bash
   git tag frontend-v1.2.0
   git push origin frontend-v1.2.0
   ```

3. GitHub Actions 的 `Frontend Release` 流程會：
   - 執行 `npm ci` 與 `npm run build`；
   - 確認 `package.json` 版本與標籤一致；
   - 把 `frontend/dist` 打包成 `frontend-dist.zip`；
   - 建立 GitHub Release 並上傳這個壓縮檔。

App 會挑選 Release 裡最新的 `frontend-dist.zip`（若名稱不同，則挑含
`frontend` 的 `.zip`），版本取自 tag 的數字部分，再與目前使用的
`frontend-version.json` 比較。`frontend-version.json` 由 `vite.config.ts`
在建置時自動產生，不需要手動維護。

## 本機建置與測試

```powershell
cd frontend
npm run build

cd android
.\gradlew.bat :app:testDebugUnitTest
.\gradlew.bat :app:assembleDebug
```

`npm run build` 後 `frontend/dist/frontend-version.json` 應包含目前的
`package.json` 版本；`npx cap sync android` 會把它一起複製到
`android/app/src/main/assets/public/`，作為首次啟動的內建前台。

## 首次升級

包含前台 OTA 載入器的原生殼是 `1.1.0`（`versionCode 2`）。已安裝舊版
`1.0` 的使用者需要先手動安裝一次 `1.1.0` APK；之後前台 HTML/JS/CSS 的更新
只要發佈 `frontend-v*` Release 即可，不需要再發 APK。
