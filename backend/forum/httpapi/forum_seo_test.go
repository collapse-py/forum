package httpapi

import (
	"errors"
	"forum/forum/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestForumRobots(t *testing.T) {
	server := newSiteTestServer("測試論壇", "測試", "")
	recorder := httptest.NewRecorder()
	server.handleForumRobots(recorder, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	body := recorder.Body.String()
	for _, want := range []string{
		"User-agent: *",
		"Allow: /",
		"Disallow: /admin",
		"Disallow: /forum/profile",
		"Sitemap: https://forum.example.com/sitemap.xml",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("robots.txt missing %q\n%s", want, body)
		}
	}
	// 首頁與個人頁靠前端抓 /api/forum/* 才能渲染，封鎖它會讓 Googlebot 看到空白頁。
	if strings.Contains(body, "Disallow: /api/") {
		t.Errorf("robots.txt must not block /api/:\n%s", body)
	}

	head := httptest.NewRecorder()
	server.handleForumRobots(head, httptest.NewRequest(http.MethodHead, "/robots.txt", nil))
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Errorf("HEAD status=%d bodyLen=%d, want 200 and empty body", head.Code, head.Body.Len())
	}
}

func TestForumSitemapIncludesPostsAndProfiles(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	updated := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	profileKey := strings.Repeat("a", 64)
	mock.ExpectQuery(`SELECT id, COALESCE\(updated_at, created_at\) FROM forum_posts`).
		WithArgs(sitemapMaxPosts).
		WillReturnRows(sqlmock.NewRows([]string{"id", "updated"}).AddRow(int64(42), updated))
	mock.ExpectQuery(`SELECT CASE WHEN public_key_hmac`).
		WithArgs(sitemapMaxProfiles).
		WillReturnRows(sqlmock.NewRows([]string{"key", "updated"}).AddRow(profileKey, updated))

	server := &Server{cfg: config.Config{PublicBaseURL: "https://forum.example.com"}, db: db}
	recorder := httptest.NewRecorder()
	server.handleForumSitemap(recorder, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Type"); got != "application/xml; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	body := recorder.Body.String()
	for _, want := range []string{
		"https://forum.example.com/forum</loc>",
		"https://forum.example.com/forum/post/42</loc>",
		"https://forum.example.com/forum/others-profile?user=" + profileKey + "</loc>",
		"<lastmod>2026-12-24T10:00:00Z</lastmod>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("sitemap missing %q\n%s", want, body)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet SQL expectations: %v", err)
	}

	// 第二次呼叫必須命中五分鐘快取，不再查資料庫。
	first := server.cachedSitemap(httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	second := server.cachedSitemap(httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if string(first) != string(second) {
		t.Error("cached sitemap changed between calls")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("sitemap cache missed: %v", err)
	}
}

func TestForumSitemapSurvivesDatabaseFailure(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`SELECT id, COALESCE\(updated_at, created_at\) FROM forum_posts`).
		WithArgs(sitemapMaxPosts).
		WillReturnError(errors.New("database unavailable"))
	mock.ExpectQuery(`SELECT CASE WHEN public_key_hmac`).
		WithArgs(sitemapMaxProfiles).
		WillReturnError(errors.New("database unavailable"))

	server := &Server{cfg: config.Config{PublicBaseURL: "https://forum.example.com"}, db: db}
	recorder := httptest.NewRecorder()
	server.handleForumSitemap(recorder, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "https://forum.example.com/forum</loc>") {
		t.Errorf("sitemap should still contain the home page: %s", recorder.Body.String())
	}
}
