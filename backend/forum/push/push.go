/*
推播（backend/forum/push）

一、這個套件負責什麼

	把「一則站內通知」送到使用者的 Android 手機。目前只有 Android 的 FCM
	（Firebase Cloud Messaging）HTTP v1 一條路徑；iOS 的 APNs 刻意不實作，
	因此這個套件不認識 APNs token，也不會對外宣稱 iOS 推播可用。

二、為什麼是 FCM HTTP v1，而不是舊的 legacy API

	Google 已停止舊版 `/fcm/send`（server key）API。HTTP v1 以 OAuth 2.0
	服務帳號換取 access token，再對

		POST https://fcm.googleapis.com/v1/projects/{project_id}/messages:send

	送出 JSON。服務帳號的 JWT 簽章與 token 快取由 golang.org/x/oauth2/google
	負責（它是既有相依，不新增套件）。

三、憑證

	PUSH_FCM_SERVICE_ACCOUNT_FILE 指向 Firebase console 產生的 service account
	JSON。留空、讀不到、或格式不正確時，httpapi.NewServer 會讓 sender 保持
	nil，推播功能整個停用；其他功能不受影響。

	憑證以明文讀取，不寫入日誌，也不回傳給任何 API。

四、失敗的分類

	推播是 best-effort：送出失敗不該讓留言、回覆或追蹤失敗。但「token 已失效」
	與「暫時性錯誤」的處理方式不同：前者應該刪掉資料庫裡那一列，否則每一則通知
	都會再失敗一次。Error.TokenInvalid 就是這條界線，見 Send 的說明。

五、併發

	Sender 沒有自己的鎖：oauth2 的 TokenSource 以 ReuseTokenSource 快取 token，
	http.Client 本身是併發安全的，因此同一個 Sender 可以被多個 goroutine 共用。
*/
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	// fcmScope 是 FCM HTTP v1 需要的 OAuth scope。少了它，換到的 token 會在
	// 送出訊息時被拒（403），而錯誤訊息不會直接說「scope 不對」。
	fcmScope = "https://www.googleapis.com/auth/firebase.messaging"

	// defaultEndpoint 是 FCM HTTP v1 的訊息端點；%s 是 project_id。
	defaultEndpoint = "https://fcm.googleapis.com/v1/projects/%s/messages:send"

	// requestTimeout 是「換 token」與「送一則訊息」各自的 HTTP 逾時（兩者分屬
	// 不同請求，不是共用一個總預算）。推播跑在通知建立之後的背景 goroutine，
	// 逾時只會讓那一則晚到或不到，不該拖住請求。
	requestTimeout = 10 * time.Second

	// responseLimit 是 FCM 回應的讀取上限。正常回應只有幾百 bytes；限制是為了
	// 不把一個異常回應整份留在記憶體裡，也不讓反向代理或中間設備回的大段內容
	// 被原封不動寫進 log。
	responseLimit = 64 << 10

	// maxErrorMessage 是寫進 log 的單行訊息上限。parseError 在回應不是 JSON 時
	// 會把整段 body 當訊息，沒有上限的話一個異常端點就能用單則推播塞爆 log。
	maxErrorMessage = 512
)

// Message 是一則要送出的推播。
//
// Token 是裝置的 FCM registration token；Title / Body 是使用者看到的通知文字；
// Data 是附帶的鍵值（FCM 會原樣交給 app），供前端決定點擊後要導向哪裡。
type Message struct {
	Token string
	Title string
	Body  string
	Data  map[string]string
}

// Error 是 FCM 回傳的非 2xx 錯誤。
//
// StatusCode 是 HTTP 狀態碼，FCMStatus 是回應 JSON 裡的 `error.status`
// （例如 INVALID_ARGUMENT、UNREGISTERED），Message 是 `error.message`。
type Error struct {
	StatusCode int
	FCMStatus  string
	Message    string
}

// Error 讓 *Error 滿足 error。
func (e *Error) Error() string {
	if e == nil {
		return "push: <nil>"
	}
	if e.FCMStatus != "" {
		return fmt.Sprintf("push: FCM 回應 %d %s: %s", e.StatusCode, e.FCMStatus, e.Message)
	}
	return fmt.Sprintf("push: FCM 回應 %d: %s", e.StatusCode, e.Message)
}

// TokenInvalid 判斷這個錯誤是否代表「這個 token 已經不能用」。
//
// 判斷依據是 HTTP 狀態碼，而不是回應文字：
//
//	404 UNREGISTERED        token 已註銷、app 已解除安裝、或 token 過期
//	400 INVALID_ARGUMENT    token 格式不合法（FCM 對不存在的 token 也會回 400）
//	403 SENDER_ID_MISMATCH  token 屬於另一個 Firebase 專案的 sender
//
// 400  theoretically 也可能是訊息本身不合法，但這個套件送出的訊息形狀是固定的，
// 而固定形狀不會因為使用者而變得不合法；因此 400 在這裡幾乎必然來自 token。
// 把有效 token 誤刪的代價很低（下次啟動會重新註冊），而把失效 token 留在
// 資料庫的代價是「每一則通知都失敗一次」，因此寧可偏向刪除。
//
// 403 只認 SENDER_ID_MISMATCH，不認其他 403：前者是「這個 token 在本專案下已
// 永久失效」（手機換 App、後台重新產生 google-services.json、換 Firebase 專案），
// 留著只會每則通知都再失敗一次；而 PERMISSION_DENIED 之類是憑證／權限問題，
// 刪 token 不會有幫助，只會讓使用者白白失去註冊。
func (e *Error) TokenInvalid() bool {
	if e == nil {
		return false
	}
	if e.StatusCode == http.StatusBadRequest || e.StatusCode == http.StatusNotFound {
		return true
	}
	return e.StatusCode == http.StatusForbidden && strings.EqualFold(e.FCMStatus, "SENDER_ID_MISMATCH")
}

// Sender 以服務帳號對 FCM HTTP v1 送出推播。
//
// 零值不可用；請用 NewFromServiceAccountFile 或 NewFromServiceAccountJSON。
type Sender struct {
	projectID   string
	tokenSource oauth2.TokenSource
	client      *http.Client
	endpoint    string
}

// NewFromServiceAccountFile 讀取 service account JSON 並建立 Sender。
//
// path 為空時回 (nil, nil)：那代表「部署者沒有設定推播」，不是錯誤。呼叫端
// （httpapi.NewServer）據此讓功能停用，而不需要為「沒設定」寫一條錯誤路徑。
//
// 檔案讀不到或 JSON 不正確時回錯誤：那是部署者明確設定了路徑卻指向錯的地方，
// 必須在啟動時就看得到（啟動日誌會記一筆警告）。
func NewFromServiceAccountFile(path string) (*Sender, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("push: 讀取 service account 失敗: %w", err)
	}
	return NewFromServiceAccountJSON(data)
}

// NewFromServiceAccountJSON 以 JSON 內容建立 Sender。
//
// 使用 google.CredentialsFromJSON：它會解析 service account 的 private key、
// 建立 JWT token source，並從 JSON 取出 project_id。token source 內部已用
// ReuseTokenSource 快取，因此同一個 Sender 不會每次送訊息都換一次 token。
func NewFromServiceAccountJSON(data []byte) (*Sender, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("push: service account 內容為空")
	}
	// CredentialsFromJSON 需要一個 context 供 token source 使用；這裡只是建立
	// token source，不會真的發 HTTP 請求，因此 Background 是安全的。
	//
	// 但這個 context 會被 token source 長期持有（實際換 token 時才用它發請求），
	// 所以必須在這裡就注入帶逾時的 HTTP client —— 見 newTokenContext。
	creds, err := google.CredentialsFromJSON(newTokenContext(), data, fcmScope)
	if err != nil {
		return nil, fmt.Errorf("push: 解析 service account 失敗: %w", err)
	}
	if creds.ProjectID == "" {
		return nil, errors.New("push: service account 缺少 project_id")
	}
	return &Sender{
		projectID:   creds.ProjectID,
		tokenSource: creds.TokenSource,
		client:      &http.Client{Timeout: requestTimeout},
		endpoint:    fmt.Sprintf(defaultEndpoint, creds.ProjectID),
	}, nil
}

// newTokenContext 回傳給 oauth2 換 token 用的 context。
//
// 為什麼需要它：oauth2 在 context 沒有帶 oauth2.HTTPClient 時會退回
// http.DefaultClient —— 那是一個**沒有逾時**的 client。換 token 的連線若卡住
// （被防火牆丟棄、DNS 卡住、代理 hang），Send 會無限期等在那裡；更糟的是
// oauth2 的 ReuseTokenSource 有自己的鎖，第一個卡住的呼叫會讓同一個 Sender 的
// 其他所有推播一起卡住。逾時放在這裡是「每次換 token」的預算，不是整個 Sender
// 的一生（token 會被快取，正常情況只有第一次真的換）。
func newTokenContext() context.Context {
	return context.WithValue(context.Background(), oauth2.HTTPClient,
		&http.Client{Timeout: requestTimeout})
}

// sendRequest 是 FCM HTTP v1 的請求主體。
//
// 同時帶 top-level notification 與 android.notification：
//   - top-level notification：app 在背景／結束時由系統直接顯示，這是推播的
//     主要用途。只帶 data 的話，背景狀態下使用者看不到任何東西。
//   - android.notification：指定 channel 與 priority，讓通知走我們建立的
//     "forum_notifications" channel，而不是系統預設的那一個。
type sendRequest struct {
	Message sendMessage `json:"message"`
}

type sendMessage struct {
	Token        string            `json:"token"`
	Notification *sendNotification `json:"notification,omitempty"`
	Data         map[string]string `json:"data,omitempty"`
	Android      *sendAndroid      `json:"android,omitempty"`
}

type sendNotification struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

type sendAndroid struct {
	Priority     string                   `json:"priority,omitempty"`
	Notification *sendAndroidNotification `json:"notification,omitempty"`
}

type sendAndroidNotification struct {
	ChannelID    string `json:"channel_id,omitempty"`
	Icon         string `json:"icon,omitempty"`
	DefaultSound bool   `json:"default_sound,omitempty"`
}

// Send 送出一則訊息。
//
// 回傳 nil 代表 FCM 已接受（2xx）；其餘情況回 *Error，呼叫端可用
// errors.As 取出並以 TokenInvalid 判斷要不要刪掉這個 token。
//
// 不做重試：FCM 的暫時性錯誤（500、503）重試一次的效益很低，而推播是
// best-effort，下一則通知自然會再試一次。
func (s *Sender) Send(ctx context.Context, msg Message) error {
	if s == nil {
		return errors.New("push: sender 未初始化")
	}
	if s.tokenSource == nil || s.client == nil {
		return errors.New("push: sender 未完整初始化")
	}
	token := strings.TrimSpace(msg.Token)
	if token == "" {
		return errors.New("push: token 為空")
	}

	body, err := json.Marshal(sendRequest{Message: sendMessage{
		Token: token,
		Notification: &sendNotification{
			Title: msg.Title,
			Body:  msg.Body,
		},
		Data: msg.Data,
		Android: &sendAndroid{
			Priority: "HIGH",
			Notification: &sendAndroidNotification{
				ChannelID:    "forum_notifications",
				Icon:         "ic_stat_notification",
				DefaultSound: true,
			},
		},
	}})
	if err != nil {
		// 這個結構只有字串與 map[string]string，序列化不可能失敗；留一條
		// 防禦性錯誤，避免未來加欄位時靜默送出空訊息。
		return fmt.Errorf("push: 序列化訊息失敗: %w", err)
	}

	accessToken, err := s.tokenSource.Token()
	if err != nil {
		return fmt.Errorf("push: 取得 FCM access token 失敗: %w", err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("push: 建立 FCM 請求失敗: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+accessToken.AccessToken)

	response, err := s.client.Do(request)
	if err != nil {
		return fmt.Errorf("push: 送出 FCM 請求失敗: %w", err)
	}
	defer response.Body.Close()

	payload, _ := io.ReadAll(io.LimitReader(response.Body, responseLimit))
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	return parseError(response.StatusCode, payload)
}

// parseError 把 FCM 的非 2xx 回應翻成 *Error。
//
// 回應不是 JSON（例如反向代理回 HTML 錯誤頁）時仍然回 *Error：狀態碼本身就是
// 有用的分類依據，而「回應不是 JSON」不該讓呼叫端只看到一個 unrelated 的
// json 錯誤。
func parseError(status int, payload []byte) *Error {
	var parsed struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	_ = json.Unmarshal(payload, &parsed)
	message := strings.TrimSpace(parsed.Error.Message)
	if message == "" {
		message = strings.TrimSpace(string(payload))
	}
	if message == "" {
		message = http.StatusText(status)
	}
	// 訊息會進 log，因此限制長度：responseLimit 已經把 body 限住，但單行仍然
	// 可能是一整段換行少的內容（例如 HTML 錯誤頁）。
	message = strings.Join(strings.Fields(message), " ")
	if len(message) > maxErrorMessage {
		message = message[:maxErrorMessage] + "…"
	}
	return &Error{
		StatusCode: status,
		FCMStatus:  parsed.Error.Status,
		Message:    message,
	}
}
