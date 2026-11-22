/*
forum_category_handlers.go —— 貼文分類的公開讀取端點。

端點只有一個（GET /api/forum/categories）：回傳分類清單與每一分類的貼文數。
「某一分類底下有哪些貼文」不另外開端點 —— 它是 /api/forum/posts?category=<slug>，
也就是動態列表加上一個條件。理由與 forumPostFrom 相同：兩者回傳的貼文欄位必須
完全一致，否則同一張 PostCard 在兩種來源下會長得不一樣。

分類的**管理**（建立／改名／刪除）在 forum_admin_handlers.go：那是管理員的動作，
而這裡的每一支都必須是匿名可讀的。
*/

package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"forum/forum/logger"
)

// forumCategoryMaxNameRunes / forumCategoryMaxSlugRunes / forumCategoryMaxDescriptionRunes
// 是分類三個文字欄位的上限，與 forum_categories 的欄寬一致。
//
// 用 rune 數而不是位元組數，理由與貼文內文相同：全中文的分類名稱若按位元組計算，
// 會在三分之一長度就被誤判超限。
//
// 這三個上限同時是「沒有那個上限」的替代品：slug 有64、name 有64、description
// 有500，而行為必須在寫入時就擋掉超長值 —— 交給 MySQL 的話，嚴格模式下是一個
// 1406 錯誤（很難回推到使用者填的欄位），非嚴格模式下則是**靜默截斷**（那更糟：
// 分類名稱被切掉一半，而畫面上看不出任何異狀）。
const (
	forumCategoryMaxNameRunes        = 64
	forumCategoryMaxSlugRunes        = 64
	forumCategoryMaxDescriptionRunes = 500
)

// forumCategory 是分類的傳輸物件。
//
// ID 一定送出（沒有 omitempty）：它是建立貼文時要帶的值，也是後台每一列的鍵。
// 0 不會出現在這裡 —— 未分類不是一個分類列（見 forumPost.Category 的說明）。
//
// PostCount 是這一區「還活著的」貼文數（已軟刪除的不算）。它刻意一起回傳而不是
// 讓前端各分類再發一次請求：分類頁的每一顆膠囊都要顯示這個數字，而分開查詢會
// 讓一個「列出五個分類」的請求變成六個往返 —— 其中五次是為了同一件小事。
type forumCategory struct {
	ID          int64  `json:"id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	SortOrder   int    `json:"sortOrder"`
	PostCount   int    `json:"postCount"`
}

// forumCategorySelect 是分類查詢共用的欄位清單與 FROM 子句。
//
// 抽成常數的理由與 forumPostProjection 相同：公開端點（含貼文投影的 LEFT JOIN）
// 與後台列表讀的是同一張表，欄位集合若分成兩份，其中一處漏改不會有任何編譯錯誤。
const forumCategorySelect = `SELECT c.id, c.slug, c.name, c.description, c.sort_order,
		(SELECT COUNT(*) FROM forum_posts fp WHERE fp.category_id = c.id AND fp.deleted_at IS NULL)
	FROM forum_categories c`

// forumCategoryOrder 是分類的排序：sort_order 而後 id。
//
// 用 id 收尾而不是 name：名稱是站方可以改的，讓排序依賴它會讓「改名」順便改變
// 分類在導覽列上的位置，而那兩個動作在後台是分開的按鈕。
const forumCategoryOrder = ` ORDER BY c.sort_order, c.id`

// scanForumCategoryRow 依 forumCategorySelect 的欄位順序讀出一列。
func scanForumCategoryRow(row rowScanner) (forumCategory, error) {
	var category forumCategory
	if err := row.Scan(&category.ID, &category.Slug, &category.Name, &category.Description,
		&category.SortOrder, &category.PostCount); err != nil {
		return forumCategory{}, err
	}
	return category, nil
}

// loadForumCategories 讀出全部分類（含貼文數）。
//
// 沒有分頁：分類是「導覽用的維度」，數量由站方決定，實務上是個位數。若真的長到
// 幾百個，那不是這支查詢的問題，而是「分類」這個設計被用錯了（那時需要的是搜尋
// 或標籤）。
func (s *Server) loadForumCategories(ctx context.Context) ([]forumCategory, error) {
	rows, err := s.db.QueryContext(ctx, forumCategorySelect+forumCategoryOrder)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	categories := make([]forumCategory, 0)
	for rows.Next() {
		category, err := scanForumCategoryRow(rows)
		if err != nil {
			return nil, err
		}
		categories = append(categories, category)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return categories, nil
}

// handleForumCategories 回傳分類清單（GET /api/forum/categories）。
//
// 公開且匿名可讀：分類名稱會出現在首頁的膠囊列上，而首頁是匿名可讀的 —— 少了
// 這個端點，未登入者看到的會是一排沒有名字的膠囊。
//
// 吃讀取額度（rateLimitRead）：它是分頁型 GET 之外最容易被腳本反覆呼叫的公開
// 端點，而每次呼叫都會跑一條 COUNT(*) 子查詢。
func (s *Server) handleForumCategories(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	categories, err := s.loadForumCategories(r.Context())
	if err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 載入分類失敗: %v", err)
		internalError(w, "unable to load forum categories")
		return
	}
	// make(..., 0) 而不是 var：空清單要序列化成 [] 而不是 null，理由與
	// loadForumPosts 相同（前端直接 map，不必防禦 null）。
	writeOK(w, map[string]interface{}{"items": categories})
}

// forumCategoryIDBySlug 把 slug 換成 id，找不到時回 0 與 nil（不是錯誤）。
//
// 「找不到」刻意不是 error：呼叫端有兩種，而兩者要的分別不同 ——
//   - 列表端點要把它翻成 404（這一區不存在）；
//   - 建立貼文時要把它翻成 400（送了一個不存在的分類）。
//
// 讓這支回 (0, nil) 並由呼叫端決定狀態碼，比在這裡回一個 sentinel error 再讓
// 每個呼叫端 errors.Is 判斷，少一層只有這裡才用得上的約定。
func (s *Server) forumCategoryIDBySlug(ctx context.Context, slug string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM forum_categories WHERE slug = ?`, slug).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return id, nil
}

// forumCategoryByID 讀出一個分類，找不到時回 nil 與 nil（語意同
// forumCategoryIDBySlug）。
//
// 它服務的是後台的改名／刪除：那兩條路徑手上只有 id（來自網址），而名稱要
// 拿來寫進稽核紀錄 —— 稽核記的是「改名前的名字」，而不是一個事後已經變更的 id。
//
// 刻意不查貼文數：呼叫端要的是「這個分類 currently 長怎樣」，貼文數留給列表端點。
// 少了這一段的話，這裡得為了填滿 forumCategory 而多做一次 COUNT(*)，而那個數字在
// 刪除確認框裡不是決定性的資訊（刪除的真正後果是「這 N 篇貼文會變成未分類」，
// 那個數字由呼叫端另外問）。
func (s *Server) forumCategoryByID(ctx context.Context, id int64) (*forumCategory, error) {
	var category forumCategory
	err := s.db.QueryRowContext(ctx,
		`SELECT id, slug, name, description, sort_order FROM forum_categories WHERE id = ?`, id).
		Scan(&category.ID, &category.Slug, &category.Name, &category.Description, &category.SortOrder)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &category, nil
}

// forumCategorySlugParam 解析 ?category=，回傳 (slug, ok)。
//
// 空字串視為「沒有帶這個參數」：首頁的膠囊列在「全部分類」那一顆上會把參數
// 整個移除，但使用者手動把網址改成 `?category=` 時，那與首頁同義 —— 而回 400
// 只會讓那個網址變成一個錯誤頁。
//
// 帶了但格式不合（空白、過長）仍然回 400：那個值不可能是任何一個分類的 slug，
// 而靜靜地當成「全部分類」會讓「我明明選了分類卻看到全部」變成一個沒有訊息的
// 現象。
func forumCategorySlugParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	slug := strings.TrimSpace(r.URL.Query().Get("category"))
	if slug == "" {
		return "", true
	}
	if len([]rune(slug)) > forumCategoryMaxSlugRunes {
		badRequest(w, "invalid category")
		return "", false
	}
	return slug, true
}

// ---------------------------------------------------------------------------
// slug 正規化與排序
// ---------------------------------------------------------------------------

// forumCategorySlugValid 判定一個 slug 是否符合格式：`[a-z0-9-]`、1..64 字元。
//
// 為什麼只收小寫：slug 會出現在網址（?category=tech）與前端組出的連結上。
// 允許大寫會讓同一個分類有兩個可達的網址，而它們指向同一區 —— 快取、分享連結
// 與「你現在在哪一區」的判斷都會因此分岔。大寫在寫入時直接轉小寫（見
// normalizeForumCategorySlug），而不是回 400：使用者把「Tech」貼進欄位時，
// 他要的是 tech，不是一個錯誤。
func forumCategorySlugValid(slug string) bool {
	if slug == "" || len([]rune(slug)) > forumCategoryMaxSlugRunes {
		return false
	}
	for _, r := range slug {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-':
		default:
			return false
		}
	}
	return true
}

// normalizeForumCategorySlug 把輸入收斂成合法 slug：TrimSpace → 小寫。
//
// 空白一律 trim（前後空白是輸入時最常見的意外），但中間的空白不處理 —— 那個
// 值會在 forumCategorySlugValid 被擋下，而「tech talk」被靜靜改成「techtalk」
// 會讓站方他以為自己建立的是 A，實際上建立的是 B。
func normalizeForumCategorySlug(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// nextForumCategorySortOrder 回傳下一個 sort_order（目前最大值 + 1）。
//
// 用「最大值 + 1」而不是讓管理員在建立時填數字：表單上多一個排序欄位，就多一個
// 會被填錯的值（例如兩個分類都填 0），而那個錯誤在畫面上只會表現為「順序不是我
// 我以為的那樣」。排序因此是「建立的先後」，而後台要改的是既有的 sort_order。
//
// 併發：兩個管理員同時建立時會拿到同一個值，而排序的次順序是 id —— 那時兩者
// 的相對順序是任意的，不是錯誤（沒有任何查詢依賴 sort_order 唯一）。
func (s *Server) nextForumCategorySortOrder(ctx context.Context) (int, error) {
	var maxOrder sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT MAX(sort_order) FROM forum_categories`).Scan(&maxOrder); err != nil {
		return 0, err
	}
	if !maxOrder.Valid {
		return 0, nil
	}
	return int(maxOrder.Int64) + 1, nil
}