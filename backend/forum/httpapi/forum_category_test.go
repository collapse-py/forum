/*
分類的行為測試（httpapi/forum_category_test.go）。

這一組測的是「分類」這個維度在四條路徑上的行為，每一條的失敗形狀都不會出現在
任何錯誤訊息裡：

  1. 公開分類清單（GET /api/forum/categories）—— 少了它，首頁的膠囊列會是一排
     沒有名字的空白，而後端一切正常。
  2. 以 ?category=<slug> 過濾動態 —— 錯的形狀是「/sql 收到 0 而不是分類 id」，
     症狀是分類頁顯示**全部**貼文（看起來像分類沒作用），或 500。
  3. 建立貼文時帶 categoryId —— 不存在的分類必須在寫入前被擋下（400），而不是
     存進一張指向不存在分類的貼文（那一篇會從分類頁消失，但仍在首頁）。
  4. 編輯貼文時改分類 —— 「沒送」與「送到 0」必須是兩個不同狀態：前者不動，
     後者移回未分類。少了這個區分，「分類選錯了要改」永遠做不到。

slug 的格式（小寫、只允許 [a-z0-9-]）另外單獨測：它決定網址能不能被分享，而
格式放寬的代價不是錯誤，是「同一個分類有兩個網址」。
*/

package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// covCategoryCols 是 forumCategorySelect 的欄位順序。
var covCategoryCols = []string{"id", "slug", "name", "description", "sort_order", "post_count"}

func covCategoryRow(id int64, slug, name string, sortOrder, postCount int64) []driverValue {
	return []driverValue{id, slug, name, "說明", sortOrder, postCount}
}

/* ==========================================================================
   公開分類清單
   ========================================================================== */

func TestCovForumCategoriesList(t *testing.T) {
	h := newCovHarness(t)
	h.rows("FROM forum_categories c", covCategoryCols,
		covCategoryRow(1, "general", "綜合", 0, 12),
		covCategoryRow(2, "tech", "技術", 1, 0),
	)

	recorder := h.do(h.srv.handleForumCategories, http.MethodGet, "/api/forum/categories", "", "", false)
	covWantStatus(t, recorder, http.StatusOK)

	body := recorder.Body.String()
	for _, want := range []string{`"slug":"tech"`, `"name":"技術"`, `"postCount":0`, `"postCount":12`} {
		if !strings.Contains(body, want) {
			t.Errorf("回應缺少 %s；body = %s", want, body)
		}
	}
}

// 非 GET 一律 405：這支端點沒有任何寫入語意，開放 POST 只會讓它變成一個
// 「看不出作用」的端點。
func TestCovForumCategoriesRejectsNonGet(t *testing.T) {
	h := newCovHarness(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		recorder := h.do(h.srv.handleForumCategories, method, "/api/forum/categories", "", "", false)
		covWantStatus(t, recorder, http.StatusMethodNotAllowed)
	}
}

// 查詢失敗 → 500，而不是回一份空清單。
//
// 空清單會讓站方以為「我建立的分類不見了」，而真正的訊號（資料庫暫時不可用）
// 會被吞掉。
func TestCovForumCategoriesLoadError(t *testing.T) {
	h := newCovHarness(t)
	h.queryError("FROM forum_categories c", errors.New("boom"))

	recorder := h.do(h.srv.handleForumCategories, http.MethodGet, "/api/forum/categories", "", "", false)
	covWantStatus(t, recorder, http.StatusInternalServerError)
}

/* ==========================================================================
   ?category=<slug> 過濾動態
   ========================================================================== */

// 帶 ?category=tech 時，SQL 必須收到**分類的 id**（而不是 slug 字串）。
//
// 這條斷言看的是參數而不是 SQL 文字：slug → id 的轉換發生在 handler 裡，而
// 「直接把 slug 塞進 category_id = ?」這種錯誤在 MySQL 會得到一筆空的結果集
// （字串 'tech' 轉成 0），看起來就像「這一區還沒有貼文」。
func TestCovForumPostsFilterByCategoryUsesID(t *testing.T) {
	h := newCovHarness(t)
	h.rows("FROM forum_categories WHERE slug", []string{"id"}, []driverValue{int64(7)})
	h.rows("FROM forum_posts fp", covPostsMainColumns)

	recorder := h.do(h.srv.handleForumPosts, http.MethodGet, "/api/forum/posts?category=tech", "", "", false)
	covWantStatus(t, recorder, http.StatusOK)

	args := h.argsFor("LIMIT ? OFFSET ?")
	if len(args) < 3 {
		t.Fatalf("列表查詢的參數 = %v，want 至少 3 個（viewer ×2 + 分類 id）", args)
	}
	if got := args[2]; got != int64(7) {
		t.Errorf("分類條件參數 = %v, want 7（分類的 id，而不是 slug）", got)
	}
}

// 不存在的 slug → 404，而不是一份空清單。
func TestCovForumPostsUnknownCategoryIs404(t *testing.T) {
	h := newCovHarness(t)
	// 不登記任何分類：slug 查不到 → id 0。

	recorder := h.do(h.srv.handleForumPosts, http.MethodGet, "/api/forum/posts?category=nope", "", "", false)
	covWantStatus(t, recorder, http.StatusNotFound)
}

// 空字串（?category=）等同沒帶：首頁的「全部」那一顆就是這個形狀。
func TestCovForumPostsEmptyCategoryMeansAll(t *testing.T) {
	h := newCovHarness(t)
	h.rows("FROM forum_posts fp", covPostsMainColumns)

	recorder := h.do(h.srv.handleForumPosts, http.MethodGet, "/api/forum/posts?category=", "", "", false)
	covWantStatus(t, recorder, http.StatusOK)
}

/* ==========================================================================
   建立／編輯時的 categoryId
   ========================================================================== */

func TestCovCreateForumPostWithCategory(t *testing.T) {
	h := newCovHarness(t)
	h.rows("FROM forum_categories WHERE id", []string{"id", "slug", "name", "description", "sort_order"},
		[]driverValue{int64(7), "tech", "技術", "說明", int64(1)})

	recorder := h.do(h.srv.handleForumPosts, http.MethodPost, "/api/forum/posts",
		`{"content":"有分類的貼文","categoryId":7}`, "me@example.com", false)
	covWantStatus(t, recorder, http.StatusCreated)

	args := h.argsFor("INSERT INTO forum_posts")
	if len(args) < 5 {
		t.Fatalf("INSERT 的參數 = %v，want 至少 5 個", args)
	}
	if got := args[4]; got != int64(7) {
		t.Errorf("INSERT 的 category_id = %v, want 7", got)
	}
	// 回應裡也要有分類，否則前端插進列表的那一筆會少一顆膠囊，重新整理後才出現。
	if !strings.Contains(recorder.Body.String(), `"category":{"id":7,"slug":"tech","name":"技術"}`) {
		t.Errorf("回應缺少分類；body = %s", recorder.Body.String())
	}
}

// 不存在的分類 → 400，而且**不得**執行 INSERT。
func TestCovCreateForumPostRejectsUnknownCategory(t *testing.T) {
	h := newCovHarness(t)
	// 分類查不到（不登記規則 → 空結果集 → nil, nil）。

	recorder := h.do(h.srv.handleForumPosts, http.MethodPost, "/api/forum/posts",
		`{"content":"指向不存在的分類","categoryId":99}`, "me@example.com", false)
	covWantStatus(t, recorder, http.StatusBadRequest)
	if h.sawQuery("INSERT INTO forum_posts") {
		t.Error("分類不存在時仍然執行了 INSERT")
	}
}

// 0 與省略都是未分類，兩者都不該多一次分類查詢。
func TestCovCreateForumPostWithoutCategory(t *testing.T) {
	for _, body := range []string{`{"content":"未分類"}`, `{"content":"未分類","categoryId":0}`} {
		h := newCovHarness(t)
		recorder := h.do(h.srv.handleForumPosts, http.MethodPost, "/api/forum/posts", body, "me@example.com", false)
		covWantStatus(t, recorder, http.StatusCreated)
		if h.sawQuery("FROM forum_categories") {
			t.Errorf("%s：不該查詢分類（0 就是未分類）", body)
		}
		if strings.Contains(recorder.Body.String(), `"category"`) {
			t.Errorf("%s：未分類的貼文不該帶 category 欄位；body = %s", body, recorder.Body.String())
		}
	}
}

// 編輯時的三態：nil = 不動、0 = 移回未分類、非 0 = 移過去。
//
// 「0 也要改」是這條測試的重點：若實作用 `if req.CategoryID != 0` 判斷，帶 0
// 的 PUT 會變成「什麼都沒改」，而使用者看到的是「我明明移到未分類了」。
func TestCovUpdateForumPostCategory(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		wantInQuery bool
		wantArg     driverValue
	}{
		{"省略時不動", `{"content":"新內容"}`, false, nil},
		{"送到 0 表示未分類", `{"content":"新內容","categoryId":0}`, true, int64(0)},
		{"送到 7 表示移過去", `{"content":"新內容","categoryId":7}`, true, int64(7)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newCovHarness(t)
			h.rows("SELECT image_url FROM forum_posts", []string{"image_url"}, []driverValue{""})
			if c.wantInQuery && c.wantArg != int64(0) {
				h.rows("FROM forum_categories WHERE id", []string{"id", "slug", "name", "description", "sort_order"},
					[]driverValue{int64(7), "tech", "技術", "說明", int64(1)})
			}

			recorder := h.do(h.srv.handleForumPostAction, http.MethodPut, "/api/forum/posts/3", c.body, "me@example.com", false)
			covWantStatus(t, recorder, http.StatusOK)

			var update string
			for _, query := range h.queriesSeen() {
				if strings.HasPrefix(strings.TrimSpace(query), "UPDATE forum_posts SET content") {
					update = query
					break
				}
			}
			if update == "" {
				t.Fatalf("沒有執行 UPDATE；queries = %v", h.queriesSeen())
			}
			hasCategory := strings.Contains(update, "category_id = ?")
			if hasCategory != c.wantInQuery {
				t.Fatalf("UPDATE 含 category_id = %v, want %v；query = %s", hasCategory, c.wantInQuery, update)
			}
			if c.wantInQuery {
				args := h.argsFor("UPDATE forum_posts SET content")
				// 參數順序：content, image_url, [category_id,] updated_at, post_id, author。
				if len(args) < 3 {
					t.Fatalf("UPDATE 的參數 = %v", args)
				}
				if got := args[2]; got != c.wantArg {
					t.Errorf("UPDATE 的 category_id = %v, want %v", got, c.wantArg)
				}
			}
		})
	}
}

/* ==========================================================================
   slug 的格式
   ========================================================================== */

func TestForumCategorySlugValid(t *testing.T) {
	cases := []struct {
		slug string
		want bool
	}{
		{"tech", true},
		{"tech-talk-2", true},
		{"a", true},
		{"", false},
		{"Tech", false},   // 大寫：寫入時會被轉小寫，但不接受直接寫入
		{"tech talk", false},
		{"tech_talk", false},
		{"tech/talk", false},
		{"-tech", true}, // 邊界的 - 不特別禁止：它仍然是一個合法且唯一的 slug
		{strings.Repeat("a", forumCategoryMaxSlugRunes), true},
		{strings.Repeat("a", forumCategoryMaxSlugRunes+1), false},
	}
	for _, c := range cases {
		if got := forumCategorySlugValid(c.slug); got != c.want {
			t.Errorf("forumCategorySlugValid(%q) = %v, want %v", c.slug, got, c.want)
		}
	}
}

func TestNormalizeForumCategorySlug(t *testing.T) {
	cases := []struct{ in, want string }{
		{"  Tech  ", "tech"},
		{"TECH", "tech"},
		{"tech talk", "tech talk"}, // 空白留著，由 forumCategorySlugValid 擋下
	}
	for _, c := range cases {
		if got := normalizeForumCategorySlug(c.in); got != c.want {
			t.Errorf("normalizeForumCategorySlug(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}