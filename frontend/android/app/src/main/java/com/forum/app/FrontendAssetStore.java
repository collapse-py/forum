package com.forum.app;

import android.content.Context;
import android.content.SharedPreferences;
import android.content.res.AssetManager;
import android.net.Uri;
import android.webkit.MimeTypeMap;
import android.webkit.WebResourceRequest;
import android.webkit.WebResourceResponse;

import org.json.JSONObject;

import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.net.HttpURLConnection;
import java.net.URL;
import java.net.URLEncoder;
import java.nio.charset.StandardCharsets;
import java.util.HashMap;
import java.util.Locale;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;

/**
 * Android WebView 的本機前台檔案來源。
 *
 * App 仍然是遠端網頁殼（server.url = 論壇網址），因此 API、登入、cookie 與
 * 原本的 same-origin 行為都不變。差別只在「前台檔案」：HTML 殼、Vite 的
 * /assets/*、/style.css 與 forum-manifest.json 由這裡從本機快取回應，而不是
 * 每次啟動都重新向伺服器下載。
 *
 * 檔案來源有兩層：
 *   1. 下載並驗證過的 GitHub Release 前台包（filesDir/frontend/v<版本>/）。
 *   2. APK 內建的 assets/public（Capacitor 的 dist 複本），作為首次啟動與
 *      下載包損毀時的退路。
 *
 * 只有 HTML 殼需要後端執行期取代的站名佔位符。這裡用 /forum-manifest.json
 * 的公開站名設定（快取 24 小時）在本機做同樣的取代，避免把 {{FORUM_NAME}}
 * 原樣送進畫面。API 與 /auth 路徑完全不攔截，交給 WebView 連到後端。
 */
public final class FrontendAssetStore {
    static final String PREFS_NAME = "forum_frontend";
    static final String KEY_ACTIVE_DIR = "active_dir";
    static final String KEY_ACTIVE_VERSION = "active_version";

    private static final String KEY_SITE_NAME = "site_name";
    private static final String KEY_SITE_SHORT_NAME = "site_short_name";
    private static final String KEY_SITE_DESCRIPTION = "site_description";
    private static final String KEY_SITE_FETCHED_AT = "site_fetched_at";

    private static final String VERSION_FILE = "frontend-version.json";
    private static final String ASSET_PREFIX = "public/";
    private static final String DEFAULT_ORIGIN = "https://forum.isme.ccwu.cc";
    private static final String DEFAULT_NAME = "SB 論壇";
    private static final String DEFAULT_SHORT_NAME = "SB";
    private static final String DEFAULT_DESCRIPTION = "SB 匿名論壇，分享校園生活與想法。";
    private static final String CANONICAL_PLACEHOLDER_LINK =
        "https://example.invalid/__FORUM_CANONICAL__";
    private static final long SITE_INFO_TTL_MS = 24L * 60L * 60L * 1000L;

    private final Context context;
    private final SharedPreferences prefs;
    private final AssetManager assets;
    private final String origin;
    private final String host;
    // 前台目錄在建立 store 時就固定下來。FrontendUpdater 在背景下載完成後只會
    // 改寫 prefs，不會動到這個欄位，因此更新一定是「下次啟動」才生效 ——
    // 避免本次載入到一半時 HTML 來自舊包、後續資產請求卻指向新包而對不上。
    private final File activeDir;
    private final ExecutorService executor = Executors.newSingleThreadExecutor();
    private final CountDownLatch initialSiteInfo = new CountDownLatch(1);

    private volatile String siteName;
    private volatile String siteShortName;
    private volatile String siteDescription;
    private volatile boolean siteInfoReady;

    public FrontendAssetStore(Context context) {
        this.context = context.getApplicationContext();
        this.prefs = this.context.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE);
        this.assets = this.context.getAssets();
        String configuredOrigin = readConfiguredOrigin();
        this.origin = configuredOrigin;
        this.host = Uri.parse(configuredOrigin).getHost();
        this.activeDir = resolveActiveBundleDir();

        this.siteName = prefs.getString(KEY_SITE_NAME, DEFAULT_NAME);
        this.siteShortName = prefs.getString(KEY_SITE_SHORT_NAME, DEFAULT_SHORT_NAME);
        this.siteDescription = prefs.getString(KEY_SITE_DESCRIPTION, DEFAULT_DESCRIPTION);
        if (prefs.contains(KEY_SITE_NAME)) {
            siteInfoReady = true;
            initialSiteInfo.countDown();
        }
        executor.execute(new Runnable() {
            @Override
            public void run() {
                refreshSiteInfoIfNeeded();
            }
        });
    }

    public void destroy() {
        executor.shutdownNow();
    }

    /**
     * 目前實際使用的前台版本：已下載版本優先，沒有時讀 APK 內建版本。
     */
    public String currentVersion() {
        if (activeDir != null) {
            String version = readVersionFile(new File(activeDir, VERSION_FILE));
            if (version != null) return version;
        }
        String bundled = readBundledVersion();
        return bundled == null ? "0.0.0" : bundled;
    }

    /**
     * 回傳本機可處理的回應；回傳 null 代表這個請求要交回 Capacitor／網路。
     */
    public WebResourceResponse intercept(WebResourceRequest request) {
        if (request == null || request.getUrl() == null) return null;
        if (!"GET".equalsIgnoreCase(request.getMethod())) return null;

        Uri uri = request.getUrl();
        if (!"https".equalsIgnoreCase(uri.getScheme())) return null;
        if (host == null || !host.equalsIgnoreCase(uri.getHost())) return null;

        String path = uri.getPath();
        if (path == null || path.isEmpty()) path = "/";
        if (isBackendPath(path)) return null;

        if ("/forum-manifest.json".equals(path)) {
            return serveManifest();
        }
        if (path.startsWith("/assets/")) {
            return serveStatic(path.substring(1), true);
        }
        if ("/style.css".equals(path)) {
            return serveStatic("style.css", false);
        }

        String page = mapDocumentPage(path);
        if (page != null && (request.isForMainFrame() || acceptsHtml(request))) {
            return serveHtml(page, uri);
        }
        return null;
    }

    static boolean isBackendPath(String path) {
        return path.startsWith("/api/")
            || path.startsWith("/auth/")
            || path.startsWith("/files/")
            || path.startsWith("/healthz")
            || "/feed.xml".equals(path)
            || "/robots.txt".equals(path)
            || "/sitemap.xml".equals(path);
    }

    private static boolean acceptsHtml(WebResourceRequest request) {
        Map<String, String> headers = request.getRequestHeaders();
        if (headers == null) return false;
        for (Map.Entry<String, String> entry : headers.entrySet()) {
            if ("Accept".equalsIgnoreCase(entry.getKey())
                && entry.getValue() != null
                && entry.getValue().toLowerCase(Locale.ROOT).contains("text/html")) {
                return true;
            }
        }
        return false;
    }

    static String mapDocumentPage(String rawPath) {
        String path = rawPath;
        if (path.length() > 1 && path.endsWith("/")) {
            path = path.substring(0, path.length() - 1);
        }
        switch (path) {
            case "/":
            case "/index.html":
            case "/forum":
                return "forum.html";
            case "/forum/login":
                return "forum-login.html";
            case "/forum/new":
                return "forum-new.html";
            case "/forum/profile":
                return "forum-profile.html";
            case "/forum/settings":
                return "forum-settings.html";
            case "/forum/search":
                return "forum-search.html";
            case "/forum/others-profile":
                return "forum-others-profile.html";
            case "/forum/following":
                return "forum-following.html";
            case "/forum/notifications":
                return "forum-notifications.html";
            case "/forum/bookmarks":
                return "forum-bookmarks.html";
            case "/admin":
                return "admin.html";
            case "/admin/forum":
                return "forum-admin.html";
            case "/admin/forum-report":
                return "forum-report.html";
            case "/admin/monitor":
                return "forum-monitor.html";
            case "/admin/log":
                return "audit-log.html";
            case "/admin/stats":
                return "forum-stats.html";
            case "/admin/export":
                return "export.html";
            case "/admin/sessions":
                return "sessions.html";
            case "/admin/blocks":
                return "blocks.html";
            case "/admin/announcements":
                return "announcements.html";
            default:
                return isPostPath(path) ? "forum-post.html" : null;
        }
    }

    private static boolean isPostPath(String path) {
        String prefix = "/forum/post/";
        if (!path.startsWith(prefix)) return false;
        String id = path.substring(prefix.length());
        if (id.isEmpty()) return false;
        for (int i = 0; i < id.length(); i++) {
            if (!Character.isDigit(id.charAt(i))) return false;
        }
        try {
            return Long.parseLong(id) > 0L;
        } catch (NumberFormatException e) {
            return false;
        }
    }

    private WebResourceResponse serveHtml(String page, Uri uri) {
        byte[] raw = readBundleBytes(page);
        if (raw == null) return null;

        SiteInfo site = getSiteInfo();
        String canonical = canonicalUrl(uri);
        String html = renderHtml(new String(raw, StandardCharsets.UTF_8), site, canonical);
        byte[] body = html.getBytes(StandardCharsets.UTF_8);

        Map<String, String> headers = new HashMap<>();
        headers.put("Content-Type", "text/html; charset=utf-8");
        headers.put("Cache-Control", "no-store");
        return new WebResourceResponse(
            "text/html",
            "utf-8",
            200,
            "OK",
            headers,
            new ByteArrayInputStream(body)
        );
    }

    private WebResourceResponse serveManifest() {
        byte[] raw = readBundleBytes("forum-manifest.json");
        if (raw == null) return null;
        SiteInfo site = getSiteInfo();
        String manifest = new String(raw, StandardCharsets.UTF_8)
            .replace("{{FORUM_NAME}}", jsonString(site.name))
            .replace("{{FORUM_SHORT_NAME}}", jsonString(site.shortName))
            .replace("{{FORUM_DESCRIPTION}}", jsonString(site.description));
        byte[] body = manifest.getBytes(StandardCharsets.UTF_8);

        Map<String, String> headers = new HashMap<>();
        headers.put("Content-Type", "application/manifest+json; charset=utf-8");
        headers.put("Cache-Control", "no-cache");
        return new WebResourceResponse(
            "application/manifest+json",
            "utf-8",
            200,
            "OK",
            headers,
            new ByteArrayInputStream(body)
        );
    }

    private WebResourceResponse serveStatic(String relativePath, boolean immutable) {
        if (relativePath.isEmpty() || relativePath.startsWith("/") || relativePath.contains("..")) {
            return null;
        }
        byte[] body = readBundleBytes(relativePath);
        if (body == null) return null;

        String mime = mimeType(relativePath);
        boolean textual = mime.startsWith("text/")
            || mime.contains("javascript")
            || mime.contains("json")
            || mime.contains("xml")
            || mime.contains("svg");
        Map<String, String> headers = new HashMap<>();
        headers.put(
            "Cache-Control",
            immutable ? "public, max-age=31536000, immutable" : "no-cache"
        );
        return new WebResourceResponse(
            mime,
            textual ? "utf-8" : null,
            200,
            "OK",
            headers,
            new ByteArrayInputStream(body)
        );
    }

    private byte[] readBundleBytes(String relativePath) {
        InputStream stream = openBundleFile(relativePath);
        if (stream == null) return null;
        try (InputStream input = stream) {
            ByteArrayOutputStream output = new ByteArrayOutputStream();
            byte[] buffer = new byte[8192];
            int read;
            while ((read = input.read(buffer)) != -1) {
                output.write(buffer, 0, read);
            }
            return output.toByteArray();
        } catch (IOException e) {
            return null;
        }
    }

    private InputStream openBundleFile(String relativePath) {
        if (activeDir != null) {
            File file = new File(activeDir, relativePath);
            try {
                String base = activeDir.getCanonicalPath();
                String target = file.getCanonicalPath();
                if (!target.startsWith(base + File.separator)) return null;
                if (file.isFile()) return new FileInputStream(file);
            } catch (IOException ignored) {
                return null;
            }
        }
        // 已下載的包缺少某個檔案時退回 APK 內建版本，避免單一缺檔就讓頁面壞掉。
        try {
            return assets.open(ASSET_PREFIX + relativePath);
        } catch (IOException e) {
            return null;
        }
    }

    private File resolveActiveBundleDir() {
        String path = prefs.getString(KEY_ACTIVE_DIR, null);
        if (path == null || path.isEmpty()) return null;
        File dir = new File(path);
        if (!dir.isDirectory() || !new File(dir, VERSION_FILE).isFile()) {
            prefs.edit().remove(KEY_ACTIVE_DIR).remove(KEY_ACTIVE_VERSION).apply();
            return null;
        }
        return dir;
    }

    private String readBundledVersion() {
        try (InputStream input = assets.open(ASSET_PREFIX + VERSION_FILE)) {
            return readVersion(input);
        } catch (IOException e) {
            return null;
        }
    }

    static String readVersionFile(File file) {
        try (InputStream input = new FileInputStream(file)) {
            return readVersion(input);
        } catch (IOException e) {
            return null;
        }
    }

    private static String readVersion(InputStream input) {
        try {
            String json = readUtf8(input);
            String version = new JSONObject(json).optString("version", "").trim();
            return version.isEmpty() ? null : version;
        } catch (Exception e) {
            return null;
        }
    }

    private SiteInfo getSiteInfo() {
        if (!siteInfoReady) {
            try {
                // 只有「首次安裝且尚未快取站名」才會走到這裡；預設值與正式站相同，
                // 所以最多等一下子，慢網時寧可先用預設值畫出畫面也不要在空白頁卡住。
                initialSiteInfo.await(1500L, TimeUnit.MILLISECONDS);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
        }
        return new SiteInfo(siteName, siteShortName, siteDescription);
    }

    private void refreshSiteInfoIfNeeded() {
        long fetchedAt = prefs.getLong(KEY_SITE_FETCHED_AT, 0L);
        if (siteInfoReady && System.currentTimeMillis() - fetchedAt < SITE_INFO_TTL_MS) {
            initialSiteInfo.countDown();
            return;
        }

        HttpURLConnection connection = null;
        try {
            URL url = new URL(origin + "/forum-manifest.json");
            connection = (HttpURLConnection) url.openConnection();
            connection.setConnectTimeout(3000);
            connection.setReadTimeout(3000);
            connection.setRequestProperty("Accept", "application/manifest+json");
            connection.setRequestProperty("User-Agent", "ForumAndroid");
            if (connection.getResponseCode() != HttpURLConnection.HTTP_OK) return;

            String body = readUtf8(connection.getInputStream());
            JSONObject json = new JSONObject(body);
            String name = json.optString("name", "").trim();
            String shortName = json.optString("short_name", "").trim();
            String description = json.optString("description", "").trim();
            if (name.isEmpty()) return;
            if (shortName.isEmpty()) shortName = name;
            if (description.isEmpty()) description = siteDescription;

            siteName = name;
            siteShortName = shortName;
            siteDescription = description;
            siteInfoReady = true;
            prefs.edit()
                .putString(KEY_SITE_NAME, name)
                .putString(KEY_SITE_SHORT_NAME, shortName)
                .putString(KEY_SITE_DESCRIPTION, description)
                .putLong(KEY_SITE_FETCHED_AT, System.currentTimeMillis())
                .apply();
        } catch (Exception ignored) {
            // 離線或 manifest 暫時失敗時保留快取／預設值，不影響本機前台載入。
        } finally {
            if (connection != null) connection.disconnect();
            initialSiteInfo.countDown();
        }
    }

    private String readConfiguredOrigin() {
        try (InputStream input = assets.open("capacitor.config.json")) {
            JSONObject root = new JSONObject(readUtf8(input));
            JSONObject server = root.optJSONObject("server");
            if (server != null) {
                String url = server.optString("url", "").trim();
                if (url.startsWith("https://") || url.startsWith("http://")) {
                    return trimTrailingSlash(url);
                }
            }
        } catch (Exception ignored) {
            // 設定檔缺失或格式錯誤時退回正式站台。
        }
        return DEFAULT_ORIGIN;
    }

    private String canonicalUrl(Uri uri) {
        String path = uri.getPath();
        if (path == null || path.isEmpty()) path = "/";
        if (path.length() > 1) {
            path = trimTrailingSlash(path);
        }
        String canonical = origin + path;
        if ("/forum/others-profile".equals(path)) {
            String user = uri.getQueryParameter("user");
            if (user != null && user.length() == 64) {
                try {
                    canonical += "?user=" + URLEncoder.encode(user, "UTF-8");
                } catch (Exception ignored) {
                    // UTF-8 一定存在；保留不含 query 的 canonical 即可。
                }
            }
        }
        return canonical;
    }

    private String renderHtml(String html, SiteInfo site, String canonical) {
        String name = htmlEscape(site.name);
        String shortName = htmlEscape(site.shortName);
        String description = htmlEscape(site.description);
        String base = htmlEscape(origin);
        String canonicalEscaped = htmlEscape(canonical);
        return html
            .replace("{{FORUM_NAME_JSON}}", jsonString(site.name))
            .replace("{{FORUM_DESCRIPTION_JSON}}", jsonString(site.description))
            .replace("{{FORUM_URL_JSON}}", jsonString(origin))
            .replace("{{CANONICAL_URL_JSON}}", jsonString(canonical))
            .replace("{{FORUM_NAME}}", name)
            .replace("{{FORUM_SHORT_NAME}}", shortName)
            .replace("{{FORUM_DESCRIPTION}}", description)
            .replace("{{FORUM_URL}}", base)
            .replace("{{CANONICAL_URL}}", canonicalEscaped)
            .replace(CANONICAL_PLACEHOLDER_LINK, canonicalEscaped);
    }

    private static String trimTrailingSlash(String value) {
        String result = value;
        while (result.endsWith("/")) {
            result = result.substring(0, result.length() - 1);
        }
        return result;
    }

    private static String htmlEscape(String value) {
        if (value == null) return "";
        StringBuilder builder = new StringBuilder(value.length() + 16);
        for (int i = 0; i < value.length(); i++) {
            char c = value.charAt(i);
            switch (c) {
                case '&':
                    builder.append("&amp;");
                    break;
                case '<':
                    builder.append("&lt;");
                    break;
                case '>':
                    builder.append("&gt;");
                    break;
                case '"':
                    builder.append("&#34;");
                    break;
                case '\'':
                    builder.append("&#39;");
                    break;
                default:
                    builder.append(c);
            }
        }
        return builder.toString();
    }

    private static String jsonString(String value) {
        if (value == null) return "";
        String quoted = JSONObject.quote(value);
        return quoted.length() >= 2 ? quoted.substring(1, quoted.length() - 1) : "";
    }

    private static String mimeType(String path) {
        int dot = path.lastIndexOf('.');
        String ext = dot >= 0 ? path.substring(dot + 1).toLowerCase(Locale.ROOT) : "";
        switch (ext) {
            case "js":
            case "mjs":
                return "application/javascript";
            case "css":
                return "text/css";
            case "html":
                return "text/html";
            case "json":
                return "application/json";
            case "svg":
                return "image/svg+xml";
            case "woff2":
                return "font/woff2";
            case "woff":
                return "font/woff";
            case "png":
                return "image/png";
            case "jpg":
            case "jpeg":
                return "image/jpeg";
            case "webp":
                return "image/webp";
            case "ico":
                return "image/x-icon";
            default:
                String detected = MimeTypeMap.getSingleton().getMimeTypeFromExtension(ext);
                return detected == null ? "application/octet-stream" : detected;
        }
    }

    private static String readUtf8(InputStream input) throws IOException {
        try (InputStream in = input) {
            ByteArrayOutputStream output = new ByteArrayOutputStream();
            byte[] buffer = new byte[8192];
            int read;
            while ((read = in.read(buffer)) != -1) {
                output.write(buffer, 0, read);
            }
            return output.toString(StandardCharsets.UTF_8.name());
        }
    }

    private static final class SiteInfo {
        final String name;
        final String shortName;
        final String description;

        SiteInfo(String name, String shortName, String description) {
            this.name = name;
            this.shortName = shortName;
            this.description = description;
        }
    }
}
