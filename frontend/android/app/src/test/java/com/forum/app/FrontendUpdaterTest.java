package com.forum.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

public class FrontendUpdaterTest {
    @Test
    public void extractVersionHandlesFrontendTagFormats() {
        assertEquals("1.2.0", FrontendUpdater.extractVersion("frontend-v1.2.0"));
        assertEquals("1.2.0", FrontendUpdater.extractVersion("v1.2.0"));
        assertEquals("2.0", FrontendUpdater.extractVersion("release-2.0"));
        assertNull(FrontendUpdater.extractVersion("latest"));
        assertNull(FrontendUpdater.extractVersion(null));
    }

    @Test
    public void compareVersionsComparesEachNumericPart() {
        assertTrue(FrontendUpdater.compareVersions("1.2.0", "1.1.9") > 0);
        assertTrue(FrontendUpdater.compareVersions("1.10.0", "1.9.9") > 0);
        assertEquals(0, FrontendUpdater.compareVersions("1.2", "1.2.0"));
        assertTrue(FrontendUpdater.compareVersions("1.1.0", "1.2.0") < 0);
    }

    @Test
    public void downloadUrlMustPointToRepositoryReleaseZip() {
        assertTrue(FrontendUpdater.isTrustedDownloadUrl(
            "https://github.com/collapse-py/forum/releases/download/frontend-v1.2.0/frontend-dist.zip"
        ));
        assertFalse(FrontendUpdater.isTrustedDownloadUrl(
            "https://github.com/collapse-py/forum/releases/download/frontend-v1.2.0/forum.apk"
        ));
        assertFalse(FrontendUpdater.isTrustedDownloadUrl(
            "https://example.com/collapse-py/forum/releases/download/frontend-v1.2.0/frontend-dist.zip"
        ));
        assertFalse(FrontendUpdater.isTrustedDownloadUrl(
            "http://github.com/collapse-py/forum/releases/download/frontend-v1.2.0/frontend-dist.zip"
        ));
        assertFalse(FrontendUpdater.isTrustedDownloadUrl(null));
    }
}
