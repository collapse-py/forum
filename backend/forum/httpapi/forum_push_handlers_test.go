/*
推播端點的授權、輸入驗證與資料存取測試（backend/forum/httpapi/forum_push_handlers_test.go）。

這些測試驗「在碰到資料庫之前」就能決定的邊界（401／403／405／400）與
「寫進資料庫的是什麼」（token 與收件者）。後者靠 cov 替身記錄的**參數**觀察：
SQL 文字看不到 token 與 email，而收件者一律取自 session 是這個功能唯一的
授權保證（見 forum_push_handlers.go 檔頭第三點），必須被釘住。

另外釘住「上限與修剪」：沒有上限時，單一使用者就能讓每則通知放大成 N 次 FCM
請求（見 pushMaxTokensPerRecipient）。修剪刻意 best-effort，因此它失敗時
註冊仍必須成功 —— 那也是這裡要測的。

不測「FCM 真的送得出去」—— 那是 push 套件的責任（見 push_test.go），這裡的
s.pushSender 為 nil（推播停用），正好也證明端點在推播停用時仍然存在。
*/

package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// covString 把 driver.Value 轉成字串，讓 argsFor 的結果好讀。
func covString(v driverValue) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func TestHandleForumPushRegister(t *testing.T) {
	const path = "/api/forum/push/register"

	// 真實 FCM token 是 150+ 字元的 base64url 字串。測試用值刻意「像真的」
	// （長度與字元集都合法），否則會被 validPushToken 擋掉，測不到後面的邏輯。
	const tokenA = "device-token-1-aaaaaaaaaaaaaaaa"
	const tokenB = "device-token-2-bbbbbbbbbbbbbbbb"

	t.Run("未登入回 401", func(t *testing.T) {
		h := newCovHarness(t)
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path, `{"token":"tok"}`, "", false)
		covWantStatus(t, rec, http.StatusUnauthorized)
	})

	t.Run("非 POST 回 405", func(t *testing.T) {
		h := newCovHarness(t)
		rec := h.do(h.srv.handleForumPushRegister, http.MethodGet, path, "", "owner@example.com", false)
		covWantStatus(t, rec, http.StatusMethodNotAllowed)
	})

	t.Run("不可信來源回 403", func(t *testing.T) {
		h := newCovHarness(t)
		request := h.request(http.MethodPost, path, `{"token":"tok"}`, "owner@example.com", false)
		request.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		h.srv.handleForumPushRegister(rec, request)
		covWantStatus(t, rec, http.StatusForbidden)
	})

	t.Run("空 token 回 400", func(t *testing.T) {
		h := newCovHarness(t)
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path, `{"token":"   "}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusBadRequest)
	})

	// 格式驗證是「單一使用者灌入大量垃圾 token」的唯一煞車（推播未設定的部署
	// 連「FCM 回 400 → 刪列」那條都沒有），因此必須釘住。
	t.Run("格式不合法的 token 回 400", func(t *testing.T) {
		for _, body := range []string{
			`{"token":"short"}`,                         // 太短
			`{"token":"has space in this-token-value"}`, // 含空白
			`{"token":"semi;colon-token-value-here"}`,   // 含分號
			`{"token":"percent%20encoded-token-value"}`, // 含百分號
			`{"token":"emoji-💥-token-value-here"}`,      // 非 ASCII
		} {
			h := newCovHarness(t)
			rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path, body, "owner@example.com", false)
			covWantStatus(t, rec, http.StatusBadRequest)
		}
	})

	t.Run("本文不是 JSON 回 400", func(t *testing.T) {
		h := newCovHarness(t)
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path, `not json`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusBadRequest)
	})

	t.Run("不支援的 platform 回 400", func(t *testing.T) {
		h := newCovHarness(t)
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path,
			`{"token":"`+tokenA+`","platform":"windows"}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusBadRequest)
		if h.sawQuery("INSERT INTO forum_push_tokens") {
			t.Errorf("不支援的平台仍寫入資料表")
		}
	})

	t.Run("platform 大小寫不敏感且視為 android", func(t *testing.T) {
		h := newCovHarness(t)
		h.rows("COUNT(*) FROM forum_push_tokens", []string{"n"}, []driverValue{int64(1)})
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path,
			`{"token":"`+tokenA+`","platform":"Android"}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusOK)
		args := h.argsFor("INSERT INTO forum_push_tokens")
		if len(args) < 3 {
			t.Fatalf("upsert 參數只有 %d 個: %v", len(args), args)
		}
		if got := covString(args[2]); got != pushPlatformAndroid {
			t.Errorf("platform = %q, want %q", got, pushPlatformAndroid)
		}
	})

	t.Run("註冊寫入 token、收件者與 platform", func(t *testing.T) {
		h := newCovHarness(t)
		h.rows("COUNT(*) FROM forum_push_tokens", []string{"n"}, []driverValue{int64(1)})
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path,
			`{"token":"  `+tokenA+`  ","platform":"android"}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusOK)

		if !h.sawQuery("INSERT INTO forum_push_tokens") {
			t.Fatalf("未執行 upsert；看過的 SQL = %v", h.queriesSeen())
		}
		args := h.argsFor("INSERT INTO forum_push_tokens")
		if len(args) < 3 {
			t.Fatalf("upsert 參數只有 %d 個: %v", len(args), args)
		}
		if got := covString(args[0]); got != tokenA {
			t.Errorf("token = %q, want %q（應去除前後空白）", got, tokenA)
		}
		if got := covString(args[1]); got != "owner@example.com" {
			t.Errorf("recipient_email = %q, want owner@example.com（收件者一律取自 session）", got)
		}
		if got := covString(args[2]); got != "android" {
			t.Errorf("platform = %q, want android", got)
		}
	})

	t.Run("缺 platform 視為 android", func(t *testing.T) {
		h := newCovHarness(t)
		h.rows("COUNT(*) FROM forum_push_tokens", []string{"n"}, []driverValue{int64(1)})
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path,
			`{"token":"`+tokenB+`"}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusOK)
		args := h.argsFor("INSERT INTO forum_push_tokens")
		if len(args) < 3 {
			t.Fatalf("upsert 參數只有 %d 個: %v", len(args), args)
		}
		if got := covString(args[2]); got != pushPlatformAndroid {
			t.Errorf("platform = %q, want %q", got, pushPlatformAndroid)
		}
	})

	// 上限是「單一使用者能放大多少則 FCM 請求」的唯一煞車（見
	// pushMaxTokensPerRecipient 的說明）。
	t.Run("超過上限時修剪最舊的 token", func(t *testing.T) {
		h := newCovHarness(t)
		h.rows("COUNT(*) FROM forum_push_tokens", []string{"n"},
			[]driverValue{int64(pushMaxTokensPerRecipient + 5)})
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path,
			`{"token":"`+tokenB+`"}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusOK)

		if !h.sawQuery("ORDER BY updated_at ASC") {
			t.Fatalf("未執行修剪；看過的 SQL = %v", h.queriesSeen())
		}
		args := h.argsFor("ORDER BY updated_at ASC")
		if len(args) < 2 {
			t.Fatalf("修剪的參數只有 %d 個: %v", len(args), args)
		}
		if got := covString(args[0]); got != "owner@example.com" {
			t.Errorf("修剪的 recipient_email = %q, want owner@example.com", got)
		}
		// 資料庫回「這個收件者有 25 個 token」，上限是 20，因此要刪 5 個。
		if got := args[1]; got != int64(5) {
			t.Errorf("修剪的 LIMIT = %v, want 5", got)
		}
	})

	t.Run("未超過上限時不修剪", func(t *testing.T) {
		h := newCovHarness(t)
		h.rows("COUNT(*) FROM forum_push_tokens", []string{"n"},
			[]driverValue{int64(pushMaxTokensPerRecipient)})
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path,
			`{"token":"`+tokenB+`"}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusOK)
		if h.sawQuery("ORDER BY updated_at ASC") {
			t.Errorf("未超過上限卻執行修剪")
		}
	})

	// 修剪是附屬功能：它失敗不該讓使用者註冊不了（否則一次 DB 抖動就等於
	// 「這個帳號從此不能開推播」）。
	t.Run("修剪失敗仍完成註冊", func(t *testing.T) {
		h := newCovHarness(t)
		h.rows("COUNT(*) FROM forum_push_tokens", []string{"n"}, []driverValue{int64(99)})
		h.execError("ORDER BY updated_at ASC", errors.New("delete failed"))
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path,
			`{"token":"`+tokenB+`"}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusOK)
	})

	t.Run("檢查數量失敗仍完成註冊", func(t *testing.T) {
		h := newCovHarness(t)
		h.queryError("COUNT(*) FROM forum_push_tokens", errors.New("count failed"))
		rec := h.do(h.srv.handleForumPushRegister, http.MethodPost, path,
			`{"token":"`+tokenB+`"}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusOK)
	})
}

func TestHandleForumPushUnregister(t *testing.T) {
	const path = "/api/forum/push/unregister"

	t.Run("沒有 session 回 200（不卡住重複登出）", func(t *testing.T) {
		h := newCovHarness(t)
		rec := h.do(h.srv.handleForumPushUnregister, http.MethodPost, path, `{"token":"tok"}`, "", false)
		covWantStatus(t, rec, http.StatusOK)
	})

	t.Run("非 POST 回 405", func(t *testing.T) {
		h := newCovHarness(t)
		rec := h.do(h.srv.handleForumPushUnregister, http.MethodGet, path, "", "owner@example.com", false)
		covWantStatus(t, rec, http.StatusMethodNotAllowed)
	})

	t.Run("不可信來源回 403", func(t *testing.T) {
		h := newCovHarness(t)
		request := h.request(http.MethodPost, path, `{"token":"tok"}`, "owner@example.com", false)
		request.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		h.srv.handleForumPushUnregister(rec, request)
		covWantStatus(t, rec, http.StatusForbidden)
	})

	t.Run("空 token 回 400", func(t *testing.T) {
		h := newCovHarness(t)
		rec := h.do(h.srv.handleForumPushUnregister, http.MethodPost, path, `{"token":""}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusBadRequest)
	})

	t.Run("註銷只刪自己的 token", func(t *testing.T) {
		h := newCovHarness(t)
		const token = "device-token-1-aaaaaaaaaaaaaaaa"
		rec := h.do(h.srv.handleForumPushUnregister, http.MethodPost, path,
			`{"token":"`+token+`"}`, "owner@example.com", false)
		covWantStatus(t, rec, http.StatusOK)

		if !h.sawQuery("DELETE FROM forum_push_tokens") {
			t.Fatalf("未執行 DELETE；看過的 SQL = %v", h.queriesSeen())
		}
		args := h.argsFor("DELETE FROM forum_push_tokens")
		if len(args) < 2 {
			t.Fatalf("DELETE 參數只有 %d 個: %v", len(args), args)
		}
		if got := covString(args[0]); got != token {
			t.Errorf("token = %q, want %q", got, token)
		}
		if got := covString(args[1]); got != "owner@example.com" {
			t.Errorf("recipient_email = %q, want owner@example.com（只刪自己的 token）", got)
		}
	})
}

// TestForumPushContent 驗推播本文依 kind 分支，且 data 帶導向用的 url。
func TestForumPushContent(t *testing.T) {
	row := forumNotificationRow{ID: 42, Kind: forumNotificationComment, ActorMail: "actor@example.com", Nickname: "小明", PostID: 7, CommentID: 9}
	title, body, data := forumPushContent(row)
	if title != "小明" {
		t.Errorf("title = %q, want 小明（觸發者顯示名稱）", title)
	}
	if body == "" {
		t.Errorf("body 不該為空")
	}
	if data["url"] != "/forum/notifications" {
		t.Errorf("data.url = %q, want /forum/notifications", data["url"])
	}
	if data["notificationId"] != "42" {
		t.Errorf("data.notificationId = %q, want 42", data["notificationId"])
	}
	if data["postId"] != "7" || data["commentId"] != "9" {
		t.Errorf("data.postId/commentId = %q/%q, want 7/9", data["postId"], data["commentId"])
	}

	// 空暱稱退化成匿名代號（與站內通知、貼文卡一致）。
	anonTitle, _, _ := forumPushContent(forumNotificationRow{ID: 1, Kind: forumNotificationFollow, ActorMail: "actor@example.com"})
	if anonTitle == "" {
		t.Errorf("空暱稱時 title 仍應有匿名代號")
	}
}
