package com.forum.app;

import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.os.Build;
import android.os.Bundle;
import android.webkit.WebView;
import android.webkit.WebSettings;
import android.webkit.ServiceWorkerClient;
import android.webkit.ServiceWorkerController;
import android.webkit.WebResourceRequest;
import android.webkit.WebResourceResponse;

import com.getcapacitor.BridgeActivity;

public class MainActivity extends BridgeActivity {
    private FrontendAssetStore frontendStore;
    private FrontendUpdater frontendUpdater;

    // Capacitor 在 super.load() 內建立 Bridge 並立刻 loadUrl；這裡緊接著換上
    // 會先讀本機前台快取的 WebViewClient，再重新載入一次，確保第一個文件
    // 請求就走本機快取，而不是先向伺服器抓一份舊／新混合的 HTML。
    @Override
    protected void load() {
        super.load();
        if (bridge == null) return;
        frontendStore = new FrontendAssetStore(this);
        bridge.setWebViewClient(new FrontendWebViewClient(bridge, frontendStore));
        WebView webView = bridge.getWebView();
        if (webView != null && bridge.getAppUrl() != null) {
            // 前台 OTA 直接由 FrontendAssetStore 提供本機 HTML/JS/CSS；網站的
            // Service Worker 會把舊版頁面與資源快在 WebView 裡，讓更新後仍載入
            // 舊版殼（甚至 CSP 與新版 shell 不一致）。交集所有請求，一律不讓 SW 接管。
            ServiceWorkerController controller = ServiceWorkerController.getInstance();
            controller.setServiceWorkerClient(new ServiceWorkerClient() {
                @Override
                public WebResourceResponse shouldInterceptRequest(WebResourceRequest request) {
                    return null;
                }
            });
            WebSettings settings = webView.getSettings();
            settings.setCacheMode(WebSettings.LOAD_NO_CACHE);
            webView.stopLoading();
            webView.loadUrl(bridge.getAppUrl());
        }
    }

    @Override
    public void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        // 推播要在背景／結束狀態下顯示，Android 8 以上必須先有 notification
        // channel。這個 channel 的 id 必須與 AndroidManifest 的
        // default_notification_channel_id、以及後端 forum/push/push.go 送出的
        // "forum_notifications" 一致，否則推播會掉進系統預設 channel 而無法調整。
        createNotificationChannel();
        if (frontendStore == null) {
            frontendStore = new FrontendAssetStore(this);
        }
        // OTA 更新可能是背景檢查時寫入 prefs 的；那時 WebView 已在跑，刪不掉
        // Service Worker 快取。冷啟動時 WebView 尚未初始化，補清一次最可靠。
        FrontendUpdater.clearWebViewCachesOnLaunch(this);
        frontendUpdater = new FrontendUpdater(this, frontendStore);
        frontendUpdater.checkOnce();
    }

    // WebView 的 cookie 預設只留在記憶體；程序被系統回收後，session cookie
    // 有沒有寫進磁碟決定「重開 App 還是登入狀態」。少了這兩個 flush，症狀是
    // 使用者重開 App 後看到登入頁 —— 而伺服器端一切正常（session 仍在 Redis），
    // 只是 WebView 的 cookie jar 沒了。
    //
    // CookieManager 刻意寫全名而不 import：java.net.CookieManager 與
    // android.webkit.CookieManager 同名，import 其中一個會讓另一個變成伏筆。
    @Override
    public void onPause() {
        super.onPause();
        // 進背景是「隨時可能被回收」的第一個訊號：使用者按 home、切到別的 App、
        // 或從 recents 回來時都會經過這裡。
        android.webkit.CookieManager.getInstance().flush();
    }

    @Override
    public void onDestroy() {
        if (frontendUpdater != null) {
            frontendUpdater.destroy();
        }
        if (frontendStore != null) {
            frontendStore.destroy();
        }
        // Activity 結束（從 recents 划掉、或系統回收）是寫入磁碟的最後機會。
        // 這裡只 flush、「不」清任何 cookie：清 cookie 是登出的職責（後端
        // /api/logout 已撤銷 Redis session），在銷毀時清掉會讓「系統關掉 App」
        // 等同一次登出。
        android.webkit.CookieManager.getInstance().flush();
        super.onDestroy();
    }

    // IMPORTANCE_HIGH 讓通知以 heads-up 形式彈出（與後端 priority: HIGH 對齊）。
    // 使用者仍可進入系統設定調整這個 channel，因此這裡只是預設值。
    private void createNotificationChannel() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            String channelId = getString(R.string.forum_notification_channel_id);
            String channelName = getString(R.string.forum_notification_channel_name);
            NotificationChannel channel = new NotificationChannel(
                channelId, channelName, NotificationManager.IMPORTANCE_HIGH);
            channel.setDescription(getString(R.string.forum_notification_channel_description));
            NotificationManager manager = getSystemService(NotificationManager.class);
            if (manager != null) {
                manager.createNotificationChannel(channel);
            }
        }
    }
}
