package com.forum.app;

import android.webkit.WebResourceRequest;
import android.webkit.WebResourceResponse;
import android.webkit.WebView;

import com.getcapacitor.Bridge;
import com.getcapacitor.BridgeWebViewClient;

/**
 * 在 Capacitor 原本的 WebViewClient 之前，先嘗試由本機前台快取回應。
 * 找不到本機檔案時交回 BridgeWebViewClient，維持 Capacitor 外掛與網路行為。
 */
public final class FrontendWebViewClient extends BridgeWebViewClient {
    private final FrontendAssetStore store;

    public FrontendWebViewClient(Bridge bridge, FrontendAssetStore store) {
        super(bridge);
        this.store = store;
    }

    @Override
    public WebResourceResponse shouldInterceptRequest(WebView view, WebResourceRequest request) {
        WebResourceResponse local = store.intercept(request);
        if (local != null) return local;
        return super.shouldInterceptRequest(view, request);
    }
}
