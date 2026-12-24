/*
轉發（backend/forum/httpapi/forum_repost_handlers.go）。

	POST /api/forum/posts/{id}/repost  -> handleForumPostRepost  切換某一篇的轉發

轉發與按讚、收藏同一種「切換」語意：已轉發則取消，未轉發則新增。回應同時帶
切換後的狀態與公開的轉發總數（與按讚相同，轉發數是公開計數，前端可直接
patch 卡片而不必重新載入列表）。

路由掛在 /api/forum/posts/ 子樹下，由 handleForumPostAction 依尾綴分派；
登入、停權與 Origin 檢查沿用該子樹既有的中介層與本檔的縱深防禦。
*/
package httpapi

import (
	"net/http"
	"time"

	"forum/forum/logger"

	"github.com/go-sql-driver/mysql"
)

// handleForumPostRepost 切換轉發狀態：已轉發則取消，未轉發則新增。
//
// 交易邊界涵蓋「確認貼文存在 → 讀取目前狀態 → 寫入 → 重算總數」，理由與
// handleForumPostLike 相同：沒有交易時兩個並發請求可能都讀到未轉發而都送出
// INSERT。複合主鍵 (post_id, author_email) 是最終仲裁者，1062 視為「已經是
// 轉發狀態」而不是錯誤 —— 連點兩下的合併結果只有後端知道。
func (s *Server) handleForumPostRepost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}

	// 縱深防禦：中介層 requireLoginForWrite 對 POST 已做過登入與停權檢查。
	author := s.sessions.ResolveUser(r)
	if author == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}

	postID, err := forumPostIDFromPath(r.URL.Path)
	if err != nil {
		badRequest(w, "invalid post id")
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 開始轉發交易失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to begin repost transaction")
		return
	}
	defer tx.Rollback()

	// 交易內確認文章存在且未被軟刪除：對已刪除的貼文轉發只會留下一筆沒有
	// 人看得到的紀錄。
	var postCount int
	if err := tx.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM forum_posts WHERE id = ? AND deleted_at IS NULL`, postID).Scan(&postCount); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 檢查文章失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to load forum post")
		return
	}
	if postCount == 0 {
		writeError(w, http.StatusNotFound, "post not found")
		return
	}

	var existing int
	if err := tx.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM forum_post_reposts WHERE post_id = ? AND author_email = ?`,
		postID, author).Scan(&existing); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 檢查轉發狀態失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to check repost status")
		return
	}

	wasReposted := existing > 0
	nowReposted := !wasReposted
	if wasReposted {
		if _, err := tx.ExecContext(r.Context(),
			`DELETE FROM forum_post_reposts WHERE post_id = ? AND author_email = ?`,
			postID, author); err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 取消轉發失敗 post_id=%d: %v", postID, err)
			internalError(w, "unable to remove repost")
			return
		}
	} else if _, err := tx.ExecContext(r.Context(),
		`INSERT INTO forum_post_reposts (post_id, author_email, created_at) VALUES (?, ?, ?)`,
		postID, author, time.Now()); err != nil {
		if mysqlErr, ok := err.(*mysql.MySQLError); ok && mysqlErr.Number == 1062 {
			nowReposted = true
		} else {
			logger.ErrorfContext(r.Context(), "[FORUM] 新增轉發失敗 post_id=%d: %v", postID, err)
			internalError(w, "unable to add repost")
			return
		}
	}

	var total int
	if err := tx.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM forum_post_reposts WHERE post_id = ?`, postID).Scan(&total); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 統計轉發數失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to count reposts")
		return
	}

	if err := tx.Commit(); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 儲存轉發失敗 post_id=%d: %v", postID, err)
		internalError(w, "unable to save repost")
		return
	}

	writeOK(w, map[string]interface{}{
		"reposted": nowReposted,
		"count":    total,
	})
}
