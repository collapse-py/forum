package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestForumPostRepostDispatchAndAuth(t *testing.T) {
	server := newAnnouncementTestServer(t)
	rec := httptest.NewRecorder()
	server.handleForumPostAction(rec, httptest.NewRequest(http.MethodGet, "/api/forum/posts/1/repost", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /repost status = %d, want 405", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	server.handleForumPostRepost(rec2, httptest.NewRequest(http.MethodPost, "/api/forum/posts/1/repost", nil))
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("未登入 /repost status = %d, want 401", rec2.Code)
	}
}

func TestForumPostRepostToggle(t *testing.T) {
	h := newCovHarness(t)
	covCommentsPostVisible(h)
	h.rows("FROM forum_post_reposts WHERE post_id = ? AND author_email = ?",
		[]string{"count"}, []driverValue{int64(0)})
	h.rows("SELECT COUNT(*) FROM forum_post_reposts WHERE post_id = ?",
		[]string{"count"}, []driverValue{int64(1)})
	rec := h.do(h.srv.handleForumPostRepost, http.MethodPost, "/api/forum/posts/7/repost", "", "me@example.com", false)
	covWantStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `"reposted":true`) || !strings.Contains(rec.Body.String(), `"count":1`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if !h.sawQuery("INSERT INTO forum_post_reposts") {
		t.Error("沒有執行 INSERT forum_post_reposts")
	}

	h2 := newCovHarness(t)
	covCommentsPostVisible(h2)
	h2.rows("FROM forum_post_reposts WHERE post_id = ? AND author_email = ?",
		[]string{"count"}, []driverValue{int64(1)})
	h2.rows("SELECT COUNT(*) FROM forum_post_reposts WHERE post_id = ?",
		[]string{"count"}, []driverValue{int64(0)})
	rec2 := h2.do(h2.srv.handleForumPostRepost, http.MethodPost, "/api/forum/posts/7/repost", "", "me@example.com", false)
	covWantStatus(t, rec2, http.StatusOK)
	if !strings.Contains(rec2.Body.String(), `"reposted":false`) || !strings.Contains(rec2.Body.String(), `"count":0`) {
		t.Fatalf("body = %s", rec2.Body.String())
	}
	if !h2.sawQuery("DELETE FROM forum_post_reposts") {
		t.Error("沒有執行 DELETE forum_post_reposts")
	}
}

func TestForumPostQuoteCreate(t *testing.T) {
	h := newCovHarness(t)
	h.rows("fp.deleted_at IS NULL AND fp.id IN (",
		[]string{"id", "author_email", "avatar_url", "nickname", "content", "created_at", "image_url"},
		[]driverValue{int64(42), "orig@example.com", nil, "原作者", "被引用的內容", time.Now(), "[]"})
	rec := h.do(h.srv.handleForumPosts, http.MethodPost, "/api/forum/posts",
		`{"content":"引用這篇","quotedPostId":42}`, "me@example.com", false)
	covWantStatus(t, rec, http.StatusCreated)
	body := rec.Body.String()
	if !strings.Contains(body, `"quotedPost":{"id":42`) || !strings.Contains(body, `"content":"被引用的內容"`) {
		t.Fatalf("回應缺少 quotedPost: %s", body)
	}
	if strings.Contains(body, "orig@example.com") {
		t.Fatalf("回應洩漏被引用者的 email: %s", body)
	}
	args := h.argsFor("INSERT INTO forum_posts")
	if len(args) < 6 || args[5] != int64(42) {
		t.Fatalf("INSERT 參數 = %v, quoted_post_id 應為第 6 個參數 42", args)
	}
}

func TestForumPostQuoteMissingIsBadRequest(t *testing.T) {
	h := newCovHarness(t)
	rec := h.do(h.srv.handleForumPosts, http.MethodPost, "/api/forum/posts",
		`{"content":"引用不存在的文章","quotedPostId":999}`, "me@example.com", false)
	covWantStatus(t, rec, http.StatusBadRequest)
	if h.sawQuery("INSERT INTO forum_posts") {
		t.Error("引用不存在時仍執行了 INSERT")
	}
}

func TestForumTrending(t *testing.T) {
	h := newCovHarness(t)
	h.rows("SELECT content FROM forum_posts", []string{"content"},
		[]driverValue{"#Go 語言 #go 讚"}, []driverValue{"#Tech #tech"}, []driverValue{"沒有標籤"})
	rec := h.do(h.srv.handleForumTrending, http.MethodGet, "/api/forum/trending", "", "", false)
	covWantStatus(t, rec, http.StatusOK)
	var payload struct {
		Items []forumTrendingTag `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析 trending 失敗: %v", err)
	}
	if len(payload.Items) != 2 {
		t.Fatalf("items = %+v, want 2 筆", payload.Items)
	}
	if payload.Items[0].Count != 2 || payload.Items[1].Count != 2 {
		t.Fatalf("計數不正確: %+v", payload.Items)
	}
	rec2 := h.do(h.srv.handleForumTrending, http.MethodPost, "/api/forum/trending", "", "", false)
	covWantStatus(t, rec2, http.StatusMethodNotAllowed)
}
