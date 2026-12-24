/*
熱門標籤（backend/forum/httpapi/forum_trending.go）。

	GET /api/forum/trending  -> handleForumTrending

從最近七天、最多 1000 篇公開貼文解析 hashtag，回傳前 10 名與出現次數。
結果在記憶體快取 60 秒：這個端點掛在首頁旁欄，重新整理時不該每次都掃
1000 列內容；快取也讓「同一時間大量訪客載入首頁」只付出一次查詢成本。
*/
package httpapi

import (
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"forum/forum/logger"
)

const (
	trendingWindow    = 7 * 24 * time.Hour
	trendingScanLimit = 1000
	trendingMaxItems  = 10
	trendingCacheTTL  = 60 * time.Second
)

// forumTrendingTag 是 GET /api/forum/trending 的單一項目。
type forumTrendingTag struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// forumHashtagPattern 只接受字母、數字與底線組成的標籤（支援中文等 Unicode
// 字母），且要求前面不是字母數字底線，避免把電子郵件或網址片段誤認成標籤。
var forumHashtagPattern = regexp.MustCompile(`(?:^|[^\p{L}\p{N}_])#([\p{L}\p{N}_]{1,50})`)

// handleForumTrending 回傳最近熱門的 hashtag 清單。
func (s *Server) handleForumTrending(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}

	now := time.Now()
	s.trendingMu.Lock()
	if !s.trendingAt.IsZero() && now.Sub(s.trendingAt) < trendingCacheTTL {
		items := append([]forumTrendingTag(nil), s.trendingCache...)
		s.trendingMu.Unlock()
		if items == nil {
			items = []forumTrendingTag{}
		}
		writeOK(w, map[string]interface{}{"items": items})
		return
	}
	s.trendingMu.Unlock()

	cutoff := now.Add(-trendingWindow)
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT content FROM forum_posts
		 WHERE deleted_at IS NULL AND created_at >= ?
		 ORDER BY created_at DESC, id DESC LIMIT ?`,
		cutoff, trendingScanLimit)
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 載入熱門標籤失敗: %v", err)
		internalError(w, "unable to load trending tags")
		return
	}
	defer rows.Close()

	type tagCounter struct {
		display string
		count   int
	}
	counts := make(map[string]*tagCounter)
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			logger.ErrorfContext(r.Context(), "[FORUM] 讀取熱門標籤失敗: %v", err)
			internalError(w, "unable to load trending tags")
			return
		}
		for _, match := range forumHashtagPattern.FindAllStringSubmatch(content, -1) {
			if len(match) < 2 {
				continue
			}
			tag := strings.ToLower(match[1])
			entry := counts[tag]
			if entry == nil {
				entry = &tagCounter{display: match[1]}
				counts[tag] = entry
			}
			entry.count++
		}
	}
	if err := rows.Err(); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 讀取熱門標籤串流失敗: %v", err)
		internalError(w, "unable to load trending tags")
		return
	}

	items := make([]forumTrendingTag, 0, len(counts))
	for key, entry := range counts {
		items = append(items, forumTrendingTag{Tag: "#" + entry.display, Count: entry.count})
		_ = key
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Count != items[j].Count {
			return items[i].Count > items[j].Count
		}
		return items[i].Tag < items[j].Tag
	})
	if len(items) > trendingMaxItems {
		items = items[:trendingMaxItems]
	}

	s.trendingMu.Lock()
	s.trendingCache = append([]forumTrendingTag(nil), items...)
	s.trendingAt = now
	s.trendingMu.Unlock()

	writeOK(w, map[string]interface{}{"items": items})
}
