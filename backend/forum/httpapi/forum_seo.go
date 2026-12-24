/*
 * SEO 端點（httpapi/forum_seo.go）
 *
 * GET /robots.txt  —— 公開爬蟲規則與 sitemap 位置
 * GET /sitemap.xml —— 首頁、最新公開貼文與公開個人頁
 *
 * sitemap 以五分鐘快取降低資料庫負擔；快取失效時才查詢 MySQL，查詢失敗
 * 仍會送回至少含首頁的 sitemap，不讓爬蟲端看到 500。
 */

package httpapi

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"forum/forum/logger"
)

const (
	sitemapCacheTTL     = 5 * time.Minute
	sitemapQueryTimeout = 2 * time.Second
	sitemapMaxPosts     = 500
	sitemapMaxProfiles  = 500
)

type sitemapURL struct {
	Loc        string `xml:"loc"`
	LastMod    string `xml:"lastmod,omitempty"`
	ChangeFreq string `xml:"changefreq,omitempty"`
	Priority   string `xml:"priority,omitempty"`
}

type sitemapURLSet struct {
	XMLName xml.Name     `xml:"urlset"`
	Xmlns   string       `xml:"xmlns,attr"`
	URLs    []sitemapURL `xml:"url"`
}

// handleForumRobots 送出 robots.txt。刻意不封鎖 /api/：首頁與個人頁是前端
// 渲染，Googlebot 需要抓取 /api/forum/* 才能取得貼文內容。
func (s *Server) handleForumRobots(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}

	var body strings.Builder
	body.WriteString("User-agent: *\n")
	body.WriteString("Allow: /\n")
	for _, path := range []string{
		"/admin",
		"/forum/login",
		"/forum/new",
		"/forum/profile",
		"/forum/settings",
		"/forum/following",
		"/forum/notifications",
		"/forum/bookmarks",
	} {
		body.WriteString("Disallow: " + path + "\n")
	}
	if base := s.baseURL(); base != "" {
		body.WriteString("\nSitemap: " + base + "/sitemap.xml\n")
	}

	content := body.String()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(content))
}

// handleForumSitemap 送出 XML sitemap。
func (s *Server) handleForumSitemap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}

	body := s.cachedSitemap(r)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

func (s *Server) cachedSitemap(r *http.Request) []byte {
	// 設定檔沒有 PUBLIC_BASE_URL 時不共用快取，避免不同 Host 的請求互相污染。
	if s.baseURL() == "" {
		return s.buildSitemap(r)
	}

	s.sitemapMu.Lock()
	defer s.sitemapMu.Unlock()
	if len(s.sitemapCache) > 0 && time.Since(s.sitemapAt) < sitemapCacheTTL {
		return s.sitemapCache
	}
	s.sitemapCache = s.buildSitemap(r)
	s.sitemapAt = time.Now()
	return s.sitemapCache
}

func (s *Server) buildSitemap(r *http.Request) []byte {
	base := s.baseURL()
	if base == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}

	set := sitemapURLSet{Xmlns: "http://www.sitemaps.org/schemas/sitemap/0.9"}
	set.URLs = append(set.URLs, sitemapURL{
		Loc:        base + "/forum",
		ChangeFreq: "daily",
		Priority:   "1.0",
	})

	if s.db != nil {
		ctx, cancel := context.WithTimeout(r.Context(), sitemapQueryTimeout)
		defer cancel()

		rows, err := s.db.QueryContext(
			ctx,
			`SELECT id, COALESCE(updated_at, created_at) FROM forum_posts `+
				`WHERE deleted_at IS NULL ORDER BY created_at DESC, id DESC LIMIT ?`,
			sitemapMaxPosts,
		)
		if err != nil {
			logger.WarnfContext(ctx, "[SEO] 建立 sitemap 時讀取貼文失敗: %v", err)
		} else {
			for rows.Next() {
				var id int64
				var updated time.Time
				if err := rows.Scan(&id, &updated); err != nil {
					logger.WarnfContext(ctx, "[SEO] 掃描 sitemap 貼文列失敗: %v", err)
					break
				}
				set.URLs = append(set.URLs, sitemapURL{
					Loc:        fmt.Sprintf("%s/forum/post/%d", base, id),
					LastMod:    updated.UTC().Format(time.RFC3339),
					ChangeFreq: "weekly",
					Priority:   "0.7",
				})
			}
			if err := rows.Err(); err != nil {
				logger.WarnfContext(ctx, "[SEO] 讀取 sitemap 貼文列失敗: %v", err)
			}
			_ = rows.Close()
		}

		rows, err = s.db.QueryContext(
			ctx,
			`SELECT CASE WHEN public_key_hmac <> '' THEN public_key_hmac ELSE public_key END, updated_at `+
				`FROM forum_profiles WHERE public_key_hmac <> '' OR public_key <> '' `+
				`ORDER BY updated_at DESC LIMIT ?`,
			sitemapMaxProfiles,
		)
		if err != nil {
			logger.WarnfContext(ctx, "[SEO] 建立 sitemap 時讀取個人頁失敗: %v", err)
		} else {
			for rows.Next() {
				var key string
				var updated time.Time
				if err := rows.Scan(&key, &updated); err != nil {
					logger.WarnfContext(ctx, "[SEO] 掃描 sitemap 個人頁列失敗: %v", err)
					break
				}
				set.URLs = append(set.URLs, sitemapURL{
					Loc:        base + "/forum/others-profile?user=" + url.QueryEscape(key),
					LastMod:    updated.UTC().Format(time.RFC3339),
					ChangeFreq: "weekly",
					Priority:   "0.5",
				})
			}
			if err := rows.Err(); err != nil {
				logger.WarnfContext(ctx, "[SEO] 讀取 sitemap 個人頁列失敗: %v", err)
			}
			_ = rows.Close()
		}
	}

	body, err := xml.MarshalIndent(set, "", "  ")
	if err != nil {
		logger.Warnf("[SEO] 序列化 sitemap 失敗: %v", err)
		return []byte(xml.Header + `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"></urlset>`)
	}
	return append([]byte(xml.Header), body...)
}
