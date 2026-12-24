package com.forum.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

public class FrontendAssetStoreTest {
    @Test
    public void documentPagesMapToBundledHtml() {
        assertEquals("forum.html", FrontendAssetStore.mapDocumentPage("/"));
        assertEquals("forum.html", FrontendAssetStore.mapDocumentPage("/index.html"));
        assertEquals("forum.html", FrontendAssetStore.mapDocumentPage("/forum"));
        assertEquals("forum.html", FrontendAssetStore.mapDocumentPage("/forum/"));
        assertEquals("forum-login.html", FrontendAssetStore.mapDocumentPage("/forum/login"));
        assertEquals("forum-new.html", FrontendAssetStore.mapDocumentPage("/forum/new"));
        assertEquals("forum-profile.html", FrontendAssetStore.mapDocumentPage("/forum/profile"));
        assertEquals("forum-settings.html", FrontendAssetStore.mapDocumentPage("/forum/settings"));
        assertEquals("forum-search.html", FrontendAssetStore.mapDocumentPage("/forum/search"));
        assertEquals(
            "forum-others-profile.html",
            FrontendAssetStore.mapDocumentPage("/forum/others-profile")
        );
        assertEquals(
            "forum-following.html",
            FrontendAssetStore.mapDocumentPage("/forum/following")
        );
        assertEquals(
            "forum-notifications.html",
            FrontendAssetStore.mapDocumentPage("/forum/notifications")
        );
        assertEquals(
            "forum-bookmarks.html",
            FrontendAssetStore.mapDocumentPage("/forum/bookmarks")
        );
    }

    @Test
    public void postPagesMapOnlyForPositiveNumericIds() {
        assertEquals("forum-post.html", FrontendAssetStore.mapDocumentPage("/forum/post/1"));
        assertEquals(
            "forum-post.html",
            FrontendAssetStore.mapDocumentPage("/forum/post/9876543210/")
        );
        assertNull(FrontendAssetStore.mapDocumentPage("/forum/post/"));
        assertNull(FrontendAssetStore.mapDocumentPage("/forum/post/0"));
        assertNull(FrontendAssetStore.mapDocumentPage("/forum/post/abc"));
        assertNull(FrontendAssetStore.mapDocumentPage("/forum/post/12/edit"));
    }

    @Test
    public void adminPagesMapToBundledHtml() {
        assertEquals("admin.html", FrontendAssetStore.mapDocumentPage("/admin"));
        assertEquals("forum-admin.html", FrontendAssetStore.mapDocumentPage("/admin/forum"));
        assertEquals(
            "forum-report.html",
            FrontendAssetStore.mapDocumentPage("/admin/forum-report")
        );
        assertEquals(
            "forum-monitor.html",
            FrontendAssetStore.mapDocumentPage("/admin/monitor")
        );
        assertEquals("audit-log.html", FrontendAssetStore.mapDocumentPage("/admin/log"));
    }

    @Test
    public void unknownPathsAreNotServedFromBundle() {
        assertNull(FrontendAssetStore.mapDocumentPage("/unknown"));
        assertNull(FrontendAssetStore.mapDocumentPage("/forum/unknown"));
        assertNull(FrontendAssetStore.mapDocumentPage("/assets/forum-abc.js"));
    }

    @Test
    public void backendPathsAreNeverIntercepted() {
        assertTrue(FrontendAssetStore.isBackendPath("/api/forum/posts"));
        assertTrue(FrontendAssetStore.isBackendPath("/auth/google"));
        assertTrue(FrontendAssetStore.isBackendPath("/files/abc.png"));
        assertTrue(FrontendAssetStore.isBackendPath("/healthz"));
        assertTrue(FrontendAssetStore.isBackendPath("/feed.xml"));
        assertTrue(FrontendAssetStore.isBackendPath("/robots.txt"));
        assertTrue(FrontendAssetStore.isBackendPath("/sitemap.xml"));
        assertFalse(FrontendAssetStore.isBackendPath("/forum"));
        assertFalse(FrontendAssetStore.isBackendPath("/assets/forum-abc.js"));
        assertFalse(FrontendAssetStore.isBackendPath("/style.css"));
        assertFalse(FrontendAssetStore.isBackendPath("/forum-manifest.json"));
    }
}
