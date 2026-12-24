/*
個人統計（backend/forum/httpapi/forum_profile_stats.go）。

GET /api/forum/profile/stats 只回「目前登入者」的彙總數字。這些數字刻意不放進
GET /api/forum/profile：

  - 個人資料本身是三個欄位（暱稱、簡介、頭像），而統計需要掃多張表；
    把兩者綁在同一條查詢會讓單純改暱稱的請求也付出聚合成本。
  - 統計允許失敗而不拖垮個人資料。ProfilePage 因此可以在統計暫時失敗時仍顯示
    暱稱與頭像，並單獨提供重試。

所有子查詢都以目前登入者的 email 收斂，回應不含任何其他人的 email。追蹤者數
只在「自己的」統計端點出現；公開個人頁仍維持既有隱私契約（不顯示追蹤關係）。
*/
package httpapi

import (
	"database/sql"
	"net/http"
	"time"

	"forum/forum/logger"
)

type forumProfileStatsResponse struct {
	AuthorKey           string `json:"authorKey"`
	JoinedAt            string `json:"joinedAt,omitempty"`
	PostsCount          int64  `json:"postsCount"`
	LikesReceived       int64  `json:"likesReceived"`
	RepostsReceived     int64  `json:"repostsReceived"`
	FollowingCount      int64  `json:"followingCount"`
	FollowersCount      int64  `json:"followersCount"`
	BookmarksCount      int64  `json:"bookmarksCount"`
	UnreadNotifications int64  `json:"unreadNotifications"`
}

func (s *Server) handleForumProfileStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}

	email := s.sessions.ResolveUser(r)
	if email == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}

	// 一條查詢取回所有數字：個人頁是低頻路徑，但每次載入仍不該為了七個整數
	// 開七次資料庫往返。每個子查詢都走既有的等值索引（作者、追蹤者、收藏者、
	// 未讀通知），不會因為合併成一句而退化成全表掃描。
	var joinedAt sql.NullTime
	var posts, likes, reposts, following, followers, bookmarks, unread int64
	err := s.db.QueryRowContext(r.Context(), `
		SELECT
			(SELECT created_at FROM forum_users WHERE email = ?),
			(SELECT COUNT(*) FROM forum_posts WHERE author_email = ? AND deleted_at IS NULL),
			(SELECT COUNT(*)
			   FROM forum_post_likes l
			   JOIN forum_posts p ON p.id = l.post_id
			  WHERE p.author_email = ? AND p.deleted_at IS NULL),
			(SELECT COUNT(*)
			   FROM forum_post_reposts r
			   JOIN forum_posts p ON p.id = r.post_id
			  WHERE p.author_email = ? AND p.deleted_at IS NULL),
			(SELECT COUNT(*) FROM forum_follows WHERE follower_email = ?),
			(SELECT COUNT(*) FROM forum_follows WHERE target_email = ?),
			(SELECT COUNT(*)
			   FROM forum_post_bookmarks b
			   JOIN forum_posts p ON p.id = b.post_id
			  WHERE b.author_email = ? AND p.deleted_at IS NULL),
			(SELECT COUNT(*) FROM forum_notifications WHERE recipient_email = ? AND read_at IS NULL)`,
		email, email, email, email, email, email, email, email,
	).Scan(&joinedAt, &posts, &likes, &reposts, &following, &followers, &bookmarks, &unread)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 讀取個人統計失敗: %v", err)
		internalError(w, "unable to load profile stats")
		return
	}

	payload := forumProfileStatsResponse{
		AuthorKey:           s.forumAuthorKey(email),
		PostsCount:          posts,
		LikesReceived:       likes,
		RepostsReceived:     reposts,
		FollowingCount:      following,
		FollowersCount:      followers,
		BookmarksCount:      bookmarks,
		UnreadNotifications: unread,
	}
	if joinedAt.Valid {
		payload.JoinedAt = joinedAt.Time.Format(time.RFC3339)
	}
	writeOK(w, payload)
}
