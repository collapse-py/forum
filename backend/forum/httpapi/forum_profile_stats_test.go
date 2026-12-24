package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

const profileStatsQuery = "SELECT created_at FROM forum_users WHERE email = ?"

func TestForumProfileStatsValidation(t *testing.T) {
	t.Run("方法不支援", func(t *testing.T) {
		h := newCovHarness(t)
		recorder := h.do(h.srv.handleForumProfileStats, http.MethodPost, "/api/forum/profile/stats", "", covProfileEmail, false)
		covWantStatus(t, recorder, http.StatusMethodNotAllowed)
	})

	t.Run("未登入", func(t *testing.T) {
		h := newCovHarness(t)
		recorder := h.do(h.srv.handleForumProfileStats, http.MethodGet, "/api/forum/profile/stats", "", "", false)
		covWantStatus(t, recorder, http.StatusUnauthorized)
	})

	t.Run("資料庫錯誤", func(t *testing.T) {
		h := newCovHarness(t)
		h.queryError("FROM forum_notifications WHERE recipient_email = ?", errors.New("db down"))
		recorder := h.do(h.srv.handleForumProfileStats, http.MethodGet, "/api/forum/profile/stats", "", covProfileEmail, false)
		covWantStatus(t, recorder, http.StatusInternalServerError)
	})
}

func TestForumProfileStatsSuccess(t *testing.T) {
	h := newCovHarness(t)
	joined := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h.rows(profileStatsQuery,
		[]string{"joined_at", "posts", "likes", "reposts", "following", "followers", "bookmarks", "unread"},
		[]driverValue{joined, int64(4), int64(10), int64(2), int64(3), int64(5), int64(7), int64(1)},
	)

	recorder := h.do(h.srv.handleForumProfileStats, http.MethodGet, "/api/forum/profile/stats", "", covProfileEmail, false)
	covWantStatus(t, recorder, http.StatusOK)
	payload := covProfileJSONMap(t, recorder)

	if payload["authorKey"] != h.srv.forumAuthorKey(covProfileEmail) {
		t.Errorf("authorKey = %v，want 目前派生值", payload["authorKey"])
	}
	if payload["joinedAt"] != "2026-01-02T03:04:05Z" {
		t.Errorf("joinedAt = %v", payload["joinedAt"])
	}
	wantCounts := map[string]float64{
		"postsCount":          4,
		"likesReceived":       10,
		"repostsReceived":     2,
		"followingCount":      3,
		"followersCount":      5,
		"bookmarksCount":      7,
		"unreadNotifications": 1,
	}
	for key, want := range wantCounts {
		if payload[key] != want {
			t.Errorf("%s = %v，want %v", key, payload[key], want)
		}
	}

	args := h.argsFor("SELECT created_at FROM forum_users WHERE email = ?")
	if len(args) != 8 {
		t.Fatalf("查詢參數數 = %d，want 8（%v）", len(args), args)
	}
	for index, arg := range args {
		if arg != covProfileEmail {
			t.Errorf("參數[%d] = %v，want %q", index, arg, covProfileEmail)
		}
	}

	for _, fragment := range []string{
		"FROM forum_posts WHERE author_email = ? AND deleted_at IS NULL",
		"FROM forum_post_likes",
		"FROM forum_post_reposts",
		"FROM forum_follows WHERE follower_email = ?",
		"FROM forum_follows WHERE target_email = ?",
		"FROM forum_post_bookmarks",
		"FROM forum_notifications WHERE recipient_email = ? AND read_at IS NULL",
	} {
		if !h.sawQuery(fragment) {
			t.Errorf("統計查詢缺少片段 %q", fragment)
		}
	}
}

func TestForumProfileStatsWithoutAccountRow(t *testing.T) {
	h := newCovHarness(t)
	h.rows(profileStatsQuery,
		[]string{"joined_at", "posts", "likes", "reposts", "following", "followers", "bookmarks", "unread"},
		[]driverValue{nil, int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0)},
	)

	recorder := h.do(h.srv.handleForumProfileStats, http.MethodGet, "/api/forum/profile/stats", "", covProfileEmail, false)
	covWantStatus(t, recorder, http.StatusOK)
	payload := covProfileJSONMap(t, recorder)
	if _, exists := payload["joinedAt"]; exists {
		t.Errorf("joinedAt 應在沒有帳號列時省略，實際 = %v", payload["joinedAt"])
	}
	if strings.TrimSpace(payload["authorKey"].(string)) == "" {
		t.Error("authorKey 不應為空")
	}
}
