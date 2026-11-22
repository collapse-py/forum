/*
推播套件的單元測試（backend/forum/push/push_test.go）。

這裡驗的是「FCM HTTP v1 的請求形狀」與「錯誤的分類」兩件事：
  - 請求主體必須同時帶 top-level notification（背景顯示）與 android.notification
    的 channel／icon／priority，否則推播在背景狀態下不會顯示，或不會走我們的
    notification channel。
  - 400／404 代表 token 已失效（要刪），其餘非 2xx 代表暫時性錯誤（保留）。
    這條界線是 httpapi 決定「要不要刪資料庫那一列」的唯一依據（見
    push.Error.TokenInvalid 的說明），因此必須被釘住。

FCM 端點以 httptest 替身，Sender 直接以 struct literal 組出（白盒測試，
與 push.go 同一個套件），因此不需求真的 Google 憑證。
*/

package push

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

// newTestSender 起一個假的 FCM 端點，並回傳指向它的 Sender。
func newTestSender(t *testing.T, handler http.HandlerFunc) *Sender {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &Sender{
		projectID:   "test-project",
		tokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}),
		client:      server.Client(),
		endpoint:    server.URL,
	}
}

// TestSendRequestShape 釘死送出的請求：授權標頭、token、通知本文，以及 Android
// 推播必需的 channel／icon／priority／default_sound。
func TestSendRequestShape(t *testing.T) {
	var (
		gotAuth  string
		gotBody  []byte
		gotCT    string
		gotCalls int
	)
	sender := newTestSender(t, func(w http.ResponseWriter, r *http.Request) {
		gotCalls++
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"messages/1"}`))
	})

	err := sender.Send(context.Background(), Message{
		Token: "device-token",
		Title: "小明",
		Body:  "在你的貼文留言",
		Data:  map[string]string{"url": "/forum/notifications", "kind": "comment"},
	})
	if err != nil {
		t.Fatalf("Send 回錯誤: %v", err)
	}
	if gotCalls != 1 {
		t.Fatalf("FCM 被呼叫 %d 次, want 1", gotCalls)
	}
	if gotAuth != "Bearer test-token" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer test-token")
	}
	if gotCT != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotCT)
	}

	var req sendRequest
	if err := json.Unmarshal(gotBody, &req); err != nil {
		t.Fatalf("解析請求本文失敗: %v（body = %s）", err, gotBody)
	}
	if req.Message.Token != "device-token" {
		t.Errorf("token = %q, want device-token", req.Message.Token)
	}
	if req.Message.Notification == nil || req.Message.Notification.Title != "小明" || req.Message.Notification.Body != "在你的貼文留言" {
		t.Errorf("notification 不正確: %+v", req.Message.Notification)
	}
	if req.Message.Data["url"] != "/forum/notifications" {
		t.Errorf("data.url = %q", req.Message.Data["url"])
	}
	if req.Message.Android == nil || req.Message.Android.Priority != "HIGH" {
		t.Fatalf("android.priority 必須是 HIGH: %+v", req.Message.Android)
	}
	if req.Message.Android.Notification == nil {
		t.Fatalf("缺少 android.notification")
	}
	if req.Message.Android.Notification.ChannelID != "forum_notifications" {
		t.Errorf("channel_id = %q, want forum_notifications", req.Message.Android.Notification.ChannelID)
	}
	if req.Message.Android.Notification.Icon != "ic_stat_notification" {
		t.Errorf("icon = %q, want ic_stat_notification", req.Message.Android.Notification.Icon)
	}
	if !req.Message.Android.Notification.DefaultSound {
		t.Errorf("default_sound 必須為 true")
	}
}

// TestSendClassifiesErrors 驗 400／404／403 SENDER_ID_MISMATCH 是「token 失效」，
// 其餘（500、503、其他 403）是暫時性錯誤。
func TestSendClassifiesErrors(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantInvalid bool
	}{
		{"400 視為 token 失效", http.StatusBadRequest, `{"error":{"code":400,"message":"bad","status":"INVALID_ARGUMENT"}}`, true},
		{"404 視為 token 失效", http.StatusNotFound, `{"error":{"code":404,"message":"gone","status":"UNREGISTERED"}}`, true},
		// 403 SENDER_ID_MISMATCH 代表 token 屬於另一個 Firebase 專案，是永久狀態。
		{"403 SENDER_ID_MISMATCH 視為 token 失效", http.StatusForbidden, `{"error":{"code":403,"message":"mismatch","status":"SENDER_ID_MISMATCH"}}`, true},
		// 其他 403 是憑證／權限問題，刪 token 不會有幫助。
		{"403 PERMISSION_DENIED 保留 token", http.StatusForbidden, `{"error":{"code":403,"message":"denied","status":"PERMISSION_DENIED"}}`, false},
		{"500 保留 token", http.StatusInternalServerError, `{"error":{"code":500,"message":"boom","status":"INTERNAL"}}`, false},
		{"503 保留 token", http.StatusServiceUnavailable, `{"error":{"code":503,"message":"busy","status":"UNAVAILABLE"}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := newTestSender(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			err := sender.Send(context.Background(), Message{Token: "t"})
			if err == nil {
				t.Fatalf("非 2xx 應回錯誤")
			}
			var pushErr *Error
			if !errors.As(err, &pushErr) {
				t.Fatalf("錯誤型別 = %T, want *push.Error（err = %v）", err, err)
			}
			if pushErr.StatusCode != tc.status {
				t.Errorf("StatusCode = %d, want %d", pushErr.StatusCode, tc.status)
			}
			if pushErr.TokenInvalid() != tc.wantInvalid {
				t.Errorf("TokenInvalid() = %v, want %v", pushErr.TokenInvalid(), tc.wantInvalid)
			}
		})
	}
}

// TestSendRejectsEmptyToken 驗空 token 在打 FCM 之前就被擋下。
func TestSendRejectsEmptyToken(t *testing.T) {
	called := false
	sender := newTestSender(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})
	err := sender.Send(context.Background(), Message{Token: "   "})
	if err == nil {
		t.Fatalf("空 token 應回錯誤")
	}
	if called {
		t.Errorf("空 token 不該打 FCM")
	}
}

// TestTokenContextHasTimeoutClient 釘住「換 token 不能沒有逾時」。
//
// 這條看起來像測試實作細節，但它擋的是一個真實的故障模式：oauth2 在 context
// 沒有 oauth2.HTTPClient 時會退回 http.DefaultClient（沒有逾時），換 token 的
// 連線卡住會讓 Send 無限期等待，而且 ReuseTokenSource 的鎖會讓同一個 Sender 的
// 其他推播一起卡住。
func TestTokenContextHasTimeoutClient(t *testing.T) {
	ctx := newTokenContext()
	client, ok := ctx.Value(oauth2.HTTPClient).(*http.Client)
	if !ok || client == nil {
		t.Fatalf("換 token 的 context 沒有帶 oauth2.HTTPClient（會退回沒有逾時的 http.DefaultClient）")
	}
	if client.Timeout != requestTimeout {
		t.Errorf("換 token 的 client 逾時 = %v, want %v", client.Timeout, requestTimeout)
	}
}

// TestNewFromServiceAccountFileEmpty 驗「未設定路徑」回 (nil, nil)，讓呼叫端得以
// 把推播停用而不是啟動失敗。
func TestNewFromServiceAccountFileEmpty(t *testing.T) {
	for _, path := range []string{"", "   "} {
		sender, err := NewFromServiceAccountFile(path)
		if err != nil {
			t.Errorf("path=%q 應回 nil error，得到 %v", path, err)
		}
		if sender != nil {
			t.Errorf("path=%q 應回 nil sender", path)
		}
	}
}

// TestNewFromServiceAccountFileMissing 驗「設定了路徑卻讀不到」回錯誤。
func TestNewFromServiceAccountFileMissing(t *testing.T) {
	if _, err := NewFromServiceAccountFile("/nonexistent/service-account.json"); err == nil {
		t.Fatalf("讀不到的路徑應回錯誤")
	}
}

// TestNewFromServiceAccountJSON 驗 service account JSON 的解析：可用者取到
// project_id，空內容與缺 project_id 都必須報錯。
func TestNewFromServiceAccountJSON(t *testing.T) {
	if _, err := NewFromServiceAccountJSON(nil); err == nil {
		t.Fatalf("空內容應回錯誤")
	}
	if _, err := NewFromServiceAccountJSON([]byte("{not json")); err == nil {
		t.Fatalf("無效 JSON 應回錯誤")
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("產生測試金鑰失敗: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	build := func(projectID string) []byte {
		sa := map[string]string{
			"type":           "service_account",
			"private_key_id": "key-id",
			"private_key":    string(keyPEM),
			"client_email":   "svc@test-project.iam.gserviceaccount.com",
			"client_id":      "1234567890",
			"token_uri":      "https://oauth2.googleapis.com/token",
		}
		if projectID != "" {
			sa["project_id"] = projectID
		}
		data, _ := json.Marshal(sa)
		return data
	}

	sender, err := NewFromServiceAccountJSON(build("test-project"))
	if err != nil {
		t.Fatalf("可解析的 service account 應成功: %v", err)
	}
	if sender == nil || sender.projectID != "test-project" {
		t.Fatalf("projectID = %+v, want test-project", sender)
	}
	if sender.endpoint == "" {
		t.Errorf("endpoint 應被組出（含 project_id）")
	}

	if _, err := NewFromServiceAccountJSON(build("")); err == nil {
		t.Fatalf("缺少 project_id 應回錯誤")
	}

	// 檔案路徑版本要真的讀得到同一份 JSON：這是部署時唯一會走的路徑，
	// 上面只測了 JSON 版本與「讀不到」，沒測「讀得到」（曾因此讓覆蓋率
	// 卡在地板下，而那是 CI 唯一會自動發現的訊號）。
	path := filepath.Join(t.TempDir(), "sa.json")
	if err := os.WriteFile(path, build("file-project"), 0o600); err != nil {
		t.Fatalf("寫測試檔失敗: %v", err)
	}
	fromFile, err := NewFromServiceAccountFile(path)
	if err != nil {
		t.Fatalf("可讀的 service account 檔應成功: %v", err)
	}
	if fromFile == nil || fromFile.projectID != "file-project" {
		t.Fatalf("檔案版 projectID = %+v, want file-project", fromFile)
	}
}

// TestErrorMessageString 釘住 *.Error() 的文字：它會被寫進啟動日誌與每則
// 推播失敗的 log，而 nil receiver 是 Send 在 client 建不起來時的可能路徑。
func TestErrorMessageString(t *testing.T) {
	var nilErr *Error
	if got := nilErr.Error(); got != "push: <nil>" {
		t.Errorf("nil Error() = %q", got)
	}
	withStatus := &Error{StatusCode: http.StatusForbidden, FCMStatus: "SENDER_ID_MISMATCH", Message: "mismatch"}
	if got := withStatus.Error(); !strings.Contains(got, "403") || !strings.Contains(got, "SENDER_ID_MISMATCH") || !strings.Contains(got, "mismatch") {
		t.Errorf("Error() 缺少狀態資訊: %q", got)
	}
	withoutStatus := &Error{StatusCode: http.StatusInternalServerError, Message: "boom"}
	if got := withoutStatus.Error(); strings.Contains(got, "SENDER_ID_MISMATCH") || !strings.Contains(got, "500") {
		t.Errorf("無 FCMStatus 時不該硬塞 FCM 狀態: %q", got)
	}
}

// TestParseErrorFallback 驗 FCM 回應不是 JSON 時的降級：反代理回 HTML 錯誤頁
// 時，狀態碼與內文仍要進 *Error，而不是被 json.Unmarshal 的失敗蓋掉。
// 同時釘住單行化與長度上限 —— 訊息會進 log，HTML 錯誤頁可能是很長的單行。
func TestParseErrorFallback(t *testing.T) {
	got := parseError(http.StatusBadGateway, []byte("<html>bad   gateway</html>"))
	if got.StatusCode != http.StatusBadGateway {
		t.Errorf("StatusCode = %d", got.StatusCode)
	}
	if got.Message != "<html>bad gateway</html>" {
		t.Errorf("非 JSON 應保留內文並摺疊空白, got %q", got.Message)
	}
	if got.FCMStatus != "" {
		t.Errorf("非 JSON 不該有 FCMStatus, got %q", got.FCMStatus)
	}

	empty := parseError(http.StatusTeapot, nil)
	if empty.Message != http.StatusText(http.StatusTeapot) {
		t.Errorf("空內容應退回 HTTP 狀態文字, got %q", empty.Message)
	}

	long := parseError(http.StatusBadGateway, []byte(strings.Repeat("x", maxErrorMessage+50)))
	// 省略號是 3-byte UTF-8，len() 算的是 byte：截斷後是 512 個 x + 3 bytes。
	if len(long.Message) != maxErrorMessage+3 || !strings.HasSuffix(long.Message, "…") {
		t.Errorf("過長訊息應截斷到 %d bytes + 省略號, got len %d", maxErrorMessage+3, len(long.Message))
	}
}
