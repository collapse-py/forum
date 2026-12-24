package com.forum.app;

import android.content.Context;
import android.content.SharedPreferences;
import android.os.Handler;
import android.os.Looper;
import android.os.Build;
import android.util.Log;
import android.webkit.ServiceWorkerController;
import android.webkit.WebSettings;
import android.webkit.WebStorage;
import android.webkit.WebView;
import android.webkit.WebViewDatabase;
import android.widget.Toast;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.BufferedInputStream;
import java.io.BufferedOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.HttpURLConnection;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.util.Locale;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import java.util.zip.ZipEntry;
import java.util.zip.ZipInputStream;

/**
 * 前台檔案 OTA 更新器。
 *
 * 每次 App 程序啟動只檢查一次 GitHub Releases：
 *   GET https://api.github.com/repos/collapse-py/forum/releases?per_page=20
 *
 * 找到含 frontend-dist.zip 的最新 Release，且 tag 版本大於目前使用的前台版本
 * 時，才下載壓縮檔、解壓到 filesDir/frontend/v<版本>/，並在下次啟動時生效。
 * 沒有新版本時只用本機快取，不會重新下載任何前台檔案。
 *
 * 這裡只更新 HTML/JS/CSS，不更新 APK、不需要安裝權限，也不會重啟 Activity。
 */
public final class FrontendUpdater {
    private static final String TAG = "ForumFrontend";

    private static final String GITHUB_OWNER = "collapse-py";
    private static final String GITHUB_REPO = "forum";
    private static final String RELEASES_API =
        "https://api.github.com/repos/" + GITHUB_OWNER + "/" + GITHUB_REPO + "/releases?per_page=20";
    private static final String DOWNLOAD_URL_PREFIX =
        "https://github.com/" + GITHUB_OWNER + "/" + GITHUB_REPO + "/releases/download/";
    private static final String ASSET_NAME = "frontend-dist.zip";
    private static final String KEY_ETAG = "etag";
    private static final String KEY_CACHED_RELEASES = "cached_releases";
    private static final long MAX_ZIP_BYTES = 50L * 1024L * 1024L;
    private static final long MAX_UNZIPPED_BYTES = 150L * 1024L * 1024L;
    private static final Pattern VERSION_PATTERN = Pattern.compile("(\\d+(?:\\.\\d+){0,2})");

    private final Context context;
    private final SharedPreferences prefs;
    private final FrontendAssetStore store;
    private final Handler mainHandler = new Handler(Looper.getMainLooper());
    private final ExecutorService executor = Executors.newSingleThreadExecutor();
    // 以整個 App 程序為單位：Activity 因旋轉等原因重建時不重打 GitHub。
    private static final AtomicBoolean checked = new AtomicBoolean(false);

    public FrontendUpdater(Context context, FrontendAssetStore store) {
        this.context = context.getApplicationContext();
        this.prefs = this.context.getSharedPreferences(FrontendAssetStore.PREFS_NAME, Context.MODE_PRIVATE);
        this.store = store;
    }

    /**
     * 同一個 App 程序只檢查一次；重複呼叫（例如 Activity 重建）不會再打 GitHub。
     */
    public void checkOnce() {
        if (!checked.compareAndSet(false, true)) return;
        executor.execute(new Runnable() {
            @Override
            public void run() {
                checkAndDownload();
            }
        });
    }

    public void destroy() {
        // 用 shutdown 而不是 shutdownNow：下載到一半若剛好轉螢幕，讓它跑完並在
        // 下次啟動生效，而不是中斷後頂多下次程序才重試。
        executor.shutdown();
        mainHandler.removeCallbacksAndMessages(null);
    }

    private void checkAndDownload() {
        try {
            String currentVersion = store.currentVersion();
            ReleaseInfo release = fetchLatestFrontendRelease();
            if (release == null) return;
            if (compareVersions(release.version, currentVersion) <= 0) return;

            if (downloadAndActivate(release)) {
                mainHandler.post(new Runnable() {
                    @Override
                    public void run() {
                        Toast.makeText(
                            context,
                            context.getString(R.string.frontend_update_ready, release.version),
                            Toast.LENGTH_SHORT
                        ).show();
                    }
                });
            }
        } catch (Exception e) {
            Log.w(TAG, "檢查前台更新失敗", e);
        }
    }

    private ReleaseInfo fetchLatestFrontendRelease() {
        HttpURLConnection connection = null;
        try {
            URL url = new URL(RELEASES_API);
            connection = (HttpURLConnection) url.openConnection();
            connection.setConnectTimeout(10000);
            connection.setReadTimeout(10000);
            connection.setRequestMethod("GET");
            connection.setRequestProperty("Accept", "application/vnd.github+json");
            connection.setRequestProperty("User-Agent", "ForumAndroid");
            connection.setRequestProperty("X-GitHub-Api-Version", "2022-11-28");

            String etag = prefs.getString(KEY_ETAG, null);
            if (etag != null && !etag.isEmpty()) {
                connection.setRequestProperty("If-None-Match", etag);
            }

            int status = connection.getResponseCode();
            String body;
            if (status == HttpURLConnection.HTTP_NOT_MODIFIED) {
                body = prefs.getString(KEY_CACHED_RELEASES, null);
            } else if (status == HttpURLConnection.HTTP_OK) {
                body = readUtf8(connection.getInputStream());
                String newEtag = connection.getHeaderField("ETag");
                SharedPreferences.Editor editor = prefs.edit();
                if (newEtag != null && !newEtag.isEmpty()) {
                    editor.putString(KEY_ETAG, newEtag);
                } else {
                    editor.remove(KEY_ETAG);
                }
                editor.putString(KEY_CACHED_RELEASES, body);
                editor.apply();
            } else {
                Log.d(TAG, "GitHub Releases 回應 HTTP " + status);
                return null;
            }

            if (body == null || body.isEmpty()) return null;
            return parseLatestRelease(body);
        } catch (Exception e) {
            Log.w(TAG, "查詢 GitHub Releases 失敗", e);
            return null;
        } finally {
            if (connection != null) connection.disconnect();
        }
    }

    private static ReleaseInfo parseLatestRelease(String body) throws Exception {
        JSONArray releases = new JSONArray(body);
        for (int i = 0; i < releases.length(); i++) {
            JSONObject release = releases.optJSONObject(i);
            if (release == null) continue;
            if (release.optBoolean("draft", false) || release.optBoolean("prerelease", false)) {
                continue;
            }
            String version = extractVersion(release.optString("tag_name", ""));
            if (version == null) continue;

            JSONArray assets = release.optJSONArray("assets");
            if (assets == null) continue;
            String downloadUrl = null;
            long size = 0L;
            int bestScore = -1;
            for (int j = 0; j < assets.length(); j++) {
                JSONObject asset = assets.optJSONObject(j);
                if (asset == null) continue;
                String name = asset.optString("name", "");
                String lower = name.toLowerCase(Locale.ROOT);
                if (!lower.endsWith(".zip")) continue;
                int score = lower.equals(ASSET_NAME) ? 3 : (lower.contains("frontend") ? 1 : 0);
                if (score == 0) continue;
                String candidate = asset.optString("browser_download_url", "");
                if (!isTrustedDownloadUrl(candidate)) continue;
                if (score > bestScore) {
                    bestScore = score;
                    downloadUrl = candidate;
                    size = asset.optLong("size", 0L);
                }
            }
            if (downloadUrl != null) {
                return new ReleaseInfo(version, downloadUrl, size);
            }
        }
        return null;
    }

    private boolean downloadAndActivate(ReleaseInfo release) {
        File root = new File(context.getFilesDir(), "frontend");
        if (!root.exists() && !root.mkdirs()) {
            Log.w(TAG, "無法建立前台快取目錄");
            return false;
        }
        File tempDir = new File(root, "tmp-" + System.currentTimeMillis());
        File zipFile = new File(context.getCacheDir(), "frontend-update.zip");
        cleanupStaleTemp(root);
        deleteRecursively(tempDir);
        //noinspection ResultOfMethodCallIgnored
        zipFile.delete();

        try {
            downloadToFile(release.downloadUrl, zipFile);
            unzip(zipFile, tempDir);

            String extractedVersion = FrontendAssetStore.readVersionFile(
                new File(tempDir, "frontend-version.json")
            );
            if (extractedVersion == null || !extractedVersion.equals(release.version)) {
                throw new IOException("前台版本不符：" + extractedVersion + " != " + release.version);
            }

            File finalDir = new File(root, "v" + sanitizeVersion(release.version));
            deleteRecursively(finalDir);
            if (!tempDir.renameTo(finalDir)) {
                throw new IOException("無法啟用前台更新目錄");
            }

            prefs.edit()
                .putString(FrontendAssetStore.KEY_ACTIVE_DIR, finalDir.getAbsolutePath())
                .putString(FrontendAssetStore.KEY_ACTIVE_VERSION, release.version)
                .apply();
            clearWebViewCaches();
            cleanupOldBundles(root, finalDir);
            return true;
        } catch (Exception e) {
            Log.w(TAG, "下載或解壓前台更新失敗", e);
            deleteRecursively(tempDir);
            return false;
        } finally {
            //noinspection ResultOfMethodCallIgnored
            zipFile.delete();
        }
    }

    private void clearWebViewCaches() {
        try {
            WebStorage.getInstance().deleteAllData();
            WebViewDatabase.getInstance(context).clearHttpAuthUsernamePassword();
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
                ServiceWorkerController.getInstance().getServiceWorkerWebSettings()
                    .setCacheMode(WebSettings.LOAD_NO_CACHE);
            }
            // 清掉 Service Worker／HTTP cache，但保留 cookie，避免 OTA 後順便登出。
            // 必須在 WebView 程序尚未啟動時刪；若 OTA 背景檢查時 WebView 已跑著，
            // 下一次啟動再補清一次（見 MainActivity）。
            deleteRecursively(new File(context.getApplicationInfo().dataDir, "app_webview/Default/Service Worker"));
            deleteRecursively(new File(context.getApplicationInfo().dataDir, "app_webview/Default/Cache"));
            deleteRecursively(new File(context.getCacheDir(), "WebView"));
        } catch (Exception e) {
            Log.w(TAG, "清除 WebView 快取失敗", e);
        }
    }

    static void clearWebViewCachesOnLaunch(Context context) {
        try {
            deleteRecursively(new File(context.getApplicationInfo().dataDir, "app_webview/Default/Service Worker"));
            deleteRecursively(new File(context.getApplicationInfo().dataDir, "app_webview/Default/Cache"));
            deleteRecursively(new File(context.getCacheDir(), "WebView"));
        } catch (Exception e) {
            Log.w(TAG, "啟動時清除 WebView 快取失敗", e);
        }
    }

    private static void downloadToFile(String urlString, File destination) throws IOException {
        HttpURLConnection connection = null;
        try {
            URL url = new URL(urlString);
            connection = (HttpURLConnection) url.openConnection();
            connection.setConnectTimeout(15000);
            connection.setReadTimeout(30000);
            connection.setRequestProperty("User-Agent", "ForumAndroid");
            connection.setInstanceFollowRedirects(true);
            int status = connection.getResponseCode();
            if (status != HttpURLConnection.HTTP_OK) {
                throw new IOException("下載前台檔案 HTTP " + status);
            }

            long total = 0L;
            byte[] buffer = new byte[16384];
            try (InputStream input = new BufferedInputStream(connection.getInputStream());
                 OutputStream output = new BufferedOutputStream(new FileOutputStream(destination))) {
                int read;
                while ((read = input.read(buffer)) != -1) {
                    total += read;
                    if (total > MAX_ZIP_BYTES) {
                        throw new IOException("前台壓縮檔過大");
                    }
                    output.write(buffer, 0, read);
                }
            }
        } finally {
            if (connection != null) connection.disconnect();
        }
    }

    private static void unzip(File zipFile, File targetDir) throws IOException {
        if (!targetDir.exists() && !targetDir.mkdirs()) {
            throw new IOException("無法建立解壓目錄");
        }
        String base = targetDir.getCanonicalPath();
        long total = 0L;
        byte[] buffer = new byte[16384];
        try (ZipInputStream input = new ZipInputStream(
            new BufferedInputStream(new FileInputStream(zipFile)))) {
            ZipEntry entry;
            while ((entry = input.getNextEntry()) != null) {
                String name = entry.getName();
                File destination = new File(targetDir, name);
                String path = destination.getCanonicalPath();
                if (!path.startsWith(base + File.separator)) {
                    throw new IOException("壓縮檔路徑不合法：" + name);
                }
                if (entry.isDirectory()) {
                    if (!destination.exists() && !destination.mkdirs()) {
                        throw new IOException("無法建立目錄：" + name);
                    }
                    continue;
                }
                File parent = destination.getParentFile();
                if (parent != null && !parent.exists() && !parent.mkdirs()) {
                    throw new IOException("無法建立目錄：" + name);
                }
                try (OutputStream output = new BufferedOutputStream(new FileOutputStream(destination))) {
                    int read;
                    while ((read = input.read(buffer)) != -1) {
                        total += read;
                        if (total > MAX_UNZIPPED_BYTES) {
                            throw new IOException("解壓後檔案過大");
                        }
                        output.write(buffer, 0, read);
                    }
                }
                input.closeEntry();
            }
        }
    }

    private static void cleanupOldBundles(File root, File keep) {
        File[] files = root.listFiles();
        if (files == null) return;
        for (File file : files) {
            if (file.equals(keep)) continue;
            deleteRecursively(file);
        }
    }

    private static void cleanupStaleTemp(File root) {
        File[] files = root.listFiles();
        if (files == null) return;
        for (File file : files) {
            if (file.getName().startsWith("tmp-")) {
                deleteRecursively(file);
            }
        }
    }

    private static void deleteRecursively(File file) {
        if (file == null || !file.exists()) return;
        if (file.isDirectory()) {
            File[] children = file.listFiles();
            if (children != null) {
                for (File child : children) {
                    deleteRecursively(child);
                }
            }
        }
        //noinspection ResultOfMethodCallIgnored
        file.delete();
    }

    private static String sanitizeVersion(String version) {
        return version.replaceAll("[^0-9A-Za-z._-]", "_");
    }

    private static String readUtf8(InputStream input) throws IOException {
        try (InputStream in = input) {
            java.io.ByteArrayOutputStream output = new java.io.ByteArrayOutputStream();
            byte[] buffer = new byte[8192];
            int read;
            while ((read = in.read(buffer)) != -1) {
                output.write(buffer, 0, read);
            }
            return output.toString(StandardCharsets.UTF_8.name());
        }
    }

    static String extractVersion(String tag) {
        if (tag == null) return null;
        Matcher matcher = VERSION_PATTERN.matcher(tag);
        return matcher.find() ? matcher.group(1) : null;
    }

    static int compareVersions(String left, String right) {
        int[] a = parseVersion(left);
        int[] b = parseVersion(right);
        for (int i = 0; i < 3; i++) {
            if (a[i] != b[i]) return a[i] < b[i] ? -1 : 1;
        }
        return 0;
    }

    private static int[] parseVersion(String value) {
        int[] parts = new int[] {0, 0, 0};
        if (value == null) return parts;
        Matcher matcher = VERSION_PATTERN.matcher(value);
        if (!matcher.find()) return parts;
        String[] tokens = matcher.group(1).split("\\.");
        for (int i = 0; i < tokens.length && i < 3; i++) {
            try {
                parts[i] = Integer.parseInt(tokens[i]);
            } catch (NumberFormatException ignored) {
                parts[i] = 0;
            }
        }
        return parts;
    }

    static boolean isTrustedDownloadUrl(String url) {
        if (url == null) return false;
        return url.startsWith(DOWNLOAD_URL_PREFIX)
            && url.toLowerCase(Locale.ROOT).endsWith(".zip");
    }

    private static final class ReleaseInfo {
        final String version;
        final String downloadUrl;
        final long size;

        ReleaseInfo(String version, String downloadUrl, long size) {
            this.version = version;
            this.downloadUrl = downloadUrl;
            this.size = size;
        }
    }
}
