import type { CapacitorConfig } from '@capacitor/cli';

// 遠端站台。建置時可用 CAPACITOR_SERVER_URL 覆寫（見 build.ps1 / build-ios.sh）。
const serverUrl = process.env.CAPACITOR_SERVER_URL || 'https://forum.isme.ccwu.cc';

// Google 登入在 Android WebView 內會被判定為不支援的瀏覽器，因此 Android 仍偽裝成
// Chrome。iOS 的 WKWebView 不會被 Google 阻擋，而且登入走 ASWebAuthenticationSession，
// 不需要（也不應該）覆寫 UA —— 覆寫會讓 iOS 網站拿到 Android 的樣式與功能偵測結果。
const androidUserAgent =
  'Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36';

const config: CapacitorConfig = {
  appId: 'com.forum.app',
  appName: 'Forum',
  webDir: 'dist',
  android: {
    overrideUserAgent: androidUserAgent,
  },
  ...(serverUrl ? {
    server: {
      url: serverUrl,
      cleartext: serverUrl.startsWith('http://'),
    },
  } : {}),
};

export default config;
