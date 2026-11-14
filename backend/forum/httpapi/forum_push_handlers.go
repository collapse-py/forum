/*
Android 推播的 HTTP 端點與資料存取（backend/forum/httpapi/forum_push_handlers.go）

一、HTTP 路由對照（註冊於 server.go 的 Handler()）

	POST /api/forum/push/register   -> handleForumPushRegister   註冊／更新裝置 token（需登入）
	POST /api/forum/push/unregister -> handleForumPushUnregister 註銷裝置 token（需登入）

	前端只在 Android 原生平台呼叫這兩條（見 frontend/src/native/push.ts）：
	登入後把 FCM registration token 送進來，登出前把它註銷。

二、資料表

	forum_push_tokens（見 data/mysql.go 第 40 步）以 token 為主鍵，一列是
	「某支裝置的 token 屬於哪個使用者」。註冊是 upsert（同一支裝置重複註冊只是
	更新收件者與時間），註銷是 DELETE。送推播時以 recipient_email 找出這個人的
	所有裝置（idx_forum_push_tokens_recipient）。

三、為什麼「註冊」要帶 recipient_email 而不是用 session 推斷

	recipient_email 一律由伺服器端 session 決定（s.sessions.ResolveUser），
	**不採用**前端傳來的收件者 —— 否則任何人都能把 token 綁到別人身上、
	讓別人收到自己觸發的通知。請求主體只有 token 與 platform。

四、與「送出推播」的分工

	這裡負責「token 怎麼進來、怎麼出去」與「失效時怎麼刪」。真正把一則通知
	送出去的邏輯在 forum_notification_stream.go 的 sendForumPushToDevices
	（它需要通知內容來組出標題與本文）。兩邊都對 s.pushSender == nil 的部署
	安全：推播未設定時這些端點仍然存在（前端呼叫不會 404），只是沒有任何 token
	會被送出去 —— 註冊仍會寫入資料庫，讓「之後設定了憑證」的部署能直接生效。
*/

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"forum/forum/logger"
	"forum/forum/push"
)

const (
	// pushTokenMaxBytes 是 token 的長度上限（位元組）。FCM registration token
	// 實務上約 150+ 字元；512 是資料表欄位寬度，超出者直接視為不合法。
	pushTokenMaxBytes = 512
	// pushTokenMinBytes 是 token 的長度下限。
	//
	// 下限的用途不是「精確描述 FCM 的格式」，而是擋掉「随便打幾個字」的垃圾輸入：
	// 沒有下限時，任何登入者都能用大量短字串灌滿資料表，而 ON DUPLICATE KEY
	// UPDATE 只擋得住重複的同一個 token。20 遠短於任何真實 token（150+），
	// 因此不會誤擋現有的裝置。
	pushTokenMinBytes = 20
	// pushPlatformAndroid 是 platform 的目前唯一合法值。iOS 不實作，因此
	// 保留欄位但不會有 "ios" 寫進來。
	pushPlatformAndroid = "android"
	// pushRequestLimit 是請求本文的讀取上限。主體只有兩個短字串。
	pushRequestLimit = 4096
	// pushMaxTokensPerRecipient 是單一收件者能持有的 token 數上限。
	//
	// 為什麼需要：註冊端點只要登入就能寫入一列，而沒有上限時，單一使用者可以
	// 送 N 個不同的 token，讓後續每一則通知放大成 N 次 FCM 請求 —— 足以燒掉整個
	// 專案的 FCM 配額。推播未設定的部署更慘：那裡不會有「FCM 回 400 → 刪列」這條
	// 既有的煞車，存量只增不減。
	//
	// 20 是「同一個人同時持有的裝置數」的合理上限（手機、平板、車機、測試機），
	// 真正的使用者不會碰到；超過時由 pruneForumPushTokens 刪掉最舊的。
	pushMaxTokensPerRecipient = 20
)

// pushTokenPattern 是 token 允許的字元集。
//
// FCM 的 registration token 是 base64url 風格的不透明字串（新版形如
// `[A-Za-z0-9_-]+:[A-Za-z0-9_-]+`，舊版沒有冒號），落在這個集合裡。
// 刻意不含空白與其他符號：token 沒有任何合法理由含空白，而允許空白等於允許
// 使用者把任意字元塞進資料表。`.` 是為了容納未來格式，`=` 是 base64 補位。
var pushTokenPattern = regexp.MustCompile(`^[A-Za-z0-9._:=-]+$`)

// forumPushRegisterRequest 是 POST /api/forum/push/register 的請求主體。
//
// Token 是 FCM 給的 registration token；Platform 目前固定 "android"（前端會送，
// 但這裡不強制 —— 缺省視為 android，讓舊版前端或不帶此欄位的客戶端也能註冊）。
type forumPushRegisterRequest struct {
	Token    string `json:"token"`
	Platform string `json:"platform"`
}

// forumPushUnregisterRequest 是 POST /api/forum/push/unregister 的請求主體。
type forumPushUnregisterRequest struct {
	Token string `json:"token"`
}

// handleForumPushRegister 處理 POST /api/forum/push/register。
//
// 路由已掛 requireLogin，這裡再確認一次身分（縱深防禦，與其他端點一致）；
// 收件者一律取自 session，不採用請求本文。
func (s *Server) handleForumPushRegister(w http.ResponseWriter, r *http.Request) {
	email := s.sessions.ResolveUser(r)
	if email == "" {
		unauthorized(w, "請先使用 Google 登入")
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	// 寫入端點的跨站防護（與其他 POST 相同）。
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}

	var req forumPushRegisterRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, pushRequestLimit)).Decode(&req); err != nil {
		badRequest(w, "invalid request")
		return
	}
	token := strings.TrimSpace(req.Token)
	if !validPushToken(token) {
		badRequest(w, "invalid token")
		return
	}
	platform, ok := normalizePushPlatform(req.Platform)
	if !ok {
		// 目前只有 android。不支援的平台（例如 iOS 或未來才要實作的）直接拒絕，
		// 而不是存成一個永遠不會被讀到的列。
		badRequest(w, "unsupported platform")
		return
	}

	// upsert：同一支裝置重複註冊只是更新收件者與時間。recipient_email 放進
	// ON DUPLICATE KEY UPDATE，讓「同一支裝置換了登入帳號」時 token 跟著搬家，
	// 而不是留下兩筆指向不同人的資料。
	now := time.Now()
	if _, err := s.db.ExecContext(r.Context(), `
		INSERT INTO forum_push_tokens (token, recipient_email, platform, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE recipient_email = VALUES(recipient_email),
		                          platform = VALUES(platform),
		                          updated_at = VALUES(updated_at)`,
		token, email, platform, now, now); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 註冊推播 token 失敗: %v", err)
		internalError(w, "unable to register push token")
		return
	}
	// 修剪刻意放在 upsert 之後：剛註冊的 token 此時是「最近更新」的那一列，
	// 不可能被自己的修剪刪掉（即使時鐘有偏差，被刪的也是最舊的那幾列）。
	s.pruneForumPushTokens(r.Context(), email)
	writeOK(w, map[string]interface{}{"ok": true})
}

// validPushToken 判斷 token 的形狀是否可接受。
//
// 只看長度與字元集：token 對伺服器來說是不透明字串，真正的有效性由 FCM 決定
// （送出時回 400/404 才代表失效）。這裡擋的是「明顯不可能有效」的輸入，
// 讓濫用不會變成資料表膨脹。
func validPushToken(token string) bool {
	if len(token) < pushTokenMinBytes || len(token) > pushTokenMaxBytes {
		return false
	}
	return pushTokenPattern.MatchString(token)
}

// pruneForumPushTokens 把某收件者的 token 數壓回上限以內。
//
// 保留最近註冊的、刪掉最舊的：使用者真的換手機時，舊 token 通常已經不能用，
// 而新裝置的註冊發生在最後，不會被自己的修剪刪掉。
//
// 刻意 best-effort：修剪失敗只記一筆警告。上限是為了避免濫用與配額放大，
// 不是資料正確性的一部分，不該讓使用者的註冊因此失敗。
func (s *Server) pruneForumPushTokens(ctx context.Context, recipient string) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM forum_push_tokens WHERE recipient_email = ?`, recipient).Scan(&count); err != nil {
		logger.WarnfContext(ctx, "[FORUM] 檢查推播 token 數量失敗（略過修剪）: %v", err)
		return
	}
	excess := count - pushMaxTokensPerRecipient
	if excess <= 0 {
		return
	}
	// DELETE ... ORDER BY ... LIMIT 是 MySQL 單表刪除的合法寫法。這裡不能改用
	// 「先 SELECT 再 DELETE ... IN (...)」：MySQL 不允許在 DELETE 的子查詢裡
	// 選同一張表（Error 1093）。
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM forum_push_tokens
		WHERE recipient_email = ?
		ORDER BY updated_at ASC
		LIMIT ?`, recipient, excess); err != nil {
		logger.WarnfContext(ctx, "[FORUM] 修剪推播 token 失敗（略過）: %v", err)
	}
}

// handleForumPushUnregister 處理 POST /api/forum/push/unregister。
//
// 登出前呼叫。WHERE 帶 recipient_email：只刪自己的 token，避免任何一支
// 裝置被用來刪掉別人的註冊（即使 token 猜得到）。
func (s *Server) handleForumPushUnregister(w http.ResponseWriter, r *http.Request) {
	email := s.sessions.ResolveUser(r)
	if email == "" {
		// 已經沒有 session 代表沒有要註銷的東西；回 200 讓前端不因「重複登出」
		// 而卡住。這不是 401：登出流程本身不該因為 cookie 已失效而失敗。
		writeOK(w, map[string]interface{}{"ok": true})
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if !s.isTrustedOrigin(r) {
		writeError(w, http.StatusForbidden, "invalid origin")
		return
	}

	var req forumPushUnregisterRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, pushRequestLimit)).Decode(&req); err != nil {
		badRequest(w, "invalid request")
		return
	}
	token := strings.TrimSpace(req.Token)
	if !validPushToken(token) {
		badRequest(w, "invalid token")
		return
	}

	if _, err := s.db.ExecContext(r.Context(),
		`DELETE FROM forum_push_tokens WHERE token = ? AND recipient_email = ?`,
		token, email); err != nil {
		logger.ErrorfContext(r.Context(), "[FORUM] 註銷推播 token 失敗: %v", err)
		internalError(w, "unable to unregister push token")
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

// normalizePushPlatform 驗證並正規化 platform。
//
// 空字串視為 android（缺省），大小寫不敏感。其餘一律回 ok=false：目前只有
// android 一個合法值，而接受未知值等於讓資料表累積永遠不會被讀到的列
// （例如有人手工送 "ios"，而那個平台並沒有實作）。日後要加平台時，這裡會是
// 第一個需要改的地方 —— 這正是白名單的目的。
func normalizePushPlatform(platform string) (string, bool) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform == "" || platform == pushPlatformAndroid {
		return pushPlatformAndroid, true
	}
	return "", false
}

/* ==========================================================================
   token 的資料存取（供推播送出與失效刪除使用）
   ========================================================================== */

// forumPushTokens 讀出某收件者的所有裝置 token。
//
// 使用者可能同時登入多支 Android 裝置，每一支都會收到同一則通知。
// 回傳空切片（非 nil）代表「這個人有註冊但沒有任何 token」，與「查詢失敗」
// 以 error 區分。
func (s *Server) forumPushTokens(ctx context.Context, recipient string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT token FROM forum_push_tokens WHERE recipient_email = ?`, recipient)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tokens := make([]string, 0)
	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			return nil, err
		}
		if token != "" {
			tokens = append(tokens, token)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tokens, nil
}

// deleteForumPushToken 刪除單一失效的 token。
//
// FCM 回報 token 已失效（400/404/403 SENDER_ID_MISMATCH，見
// push.Error.TokenInvalid）時呼叫。
//
// 條件帶 recipient_email：註冊是 ON DUPLICATE KEY UPDATE recipient_email，
// 因此同一個 token 可能剛被另一個使用者搶去綁定。只以 token 為條件會把
// 「別人剛綁好」的那一列刪掉；帶上預期的收件者，最壞情況只是這一輪刪不掉，
// 下一則通知再試（而那時 token 已經是別人的，本來就不該由這個人刪）。
//
// 刻意 best-effort：刪不掉只記一筆警告。下一則通知會再失敗一次並再刪一次，
// 不會造成資料不一致。
func (s *Server) deleteForumPushToken(ctx context.Context, token, recipient string) {
	// 不沿用呼叫端的 context：那是「整批推播」的預算，可能已經在其他裝置上耗盡，
	// 也可能下一個瞬间就到期。刪除是收尾動作，必須能獨立完成 —— 否則會變成
	// 「判定要刪、這次卻刪不掉」，而下一則通知又再試一次。
	//
	// WithoutCancel 保留 ctx 裡的值（例如 log 用的 request id），只丟掉取消與
	// 期限；逾時由下面的 WithTimeout 重新給。
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushDeleteTimeout)
	defer cancel()
	if _, err := s.db.ExecContext(deleteCtx,
		`DELETE FROM forum_push_tokens WHERE token = ? AND recipient_email = ?`,
		token, recipient); err != nil {
		logger.WarnfContext(deleteCtx, "[FORUM] 刪除失效推播 token 失敗（下一則通知會再試）: %v", err)
	}
}

// pushTokenInvalid 判斷一個送出錯誤是否代表「這個 token 已不能用」。
//
// 用 errors.As 取出 *push.Error，再問 TokenInvalid：推播是 best-effort，
// 送出失敗的原因可能是 token 失效（要刪）、暫時性錯誤（保留），兩者處理不同。
func pushTokenInvalid(err error) bool {
	var pushErr *push.Error
	if errors.As(err, &pushErr) {
		return pushErr.TokenInvalid()
	}
	return false
}

/* ==========================================================================
   送出推播
   ========================================================================== */

const (
	// pushSendTimeout 是「讀取 token 清單 + 對所有裝置送完」的整批預算。
	//
	// 它刻意比 notificationStreamQueryTimeout（5 秒，給 DB 查詢用）長：FCM 的
	// 每一支裝置都是一次實體 HTTP 往返，幾支裝置就可能超過 5 秒，而被 5 秒砍掉
	// 的結果是「後面的裝置永遠收不到」。推播跑在自己的 goroutine 裡，逾時只是
	// 這一則晚到或不到，不該拖住任何請求。
	pushSendTimeout = 30 * time.Second

	// pushDeviceTimeout 是「對單一裝置送一則訊息」的預算。
	//
	// 為什麼要獨立於整批預算：共用一個 context 時，前面每一支裝置都吃同一個
	// 剩餘時間 —— 第一支卡住 20 秒，後面所有人就只剩 0 秒可用，而 log 只會說
	// 「某人沒收到」，不會說「因為別人的裝置卡住」。逐台獨立逾時讓「一支壞掉」
	// 不等於「全部都壞掉」。上限仍然受整批預算約束（withTimeout 取兩者較早）。
	pushDeviceTimeout = 10 * time.Second

	// pushDeleteTimeout 是刪除失效 token 的預算（見 deleteForumPushToken）。
	pushDeleteTimeout = 5 * time.Second
)

// forumPushContent 依通知的 kind 組出推播的標題、本文與 data。
//
// 標題一律是觸發者的顯示名稱（與站內通知、貼文卡一致）；本文依 kind 給一句
// 固定文案 —— 推播的本文不跟著前端語言走（後端不知道收件者的語言偏好），
// 這是被接受的取捨：推播只是「有件事發生了」的提示，打開 App 後看到的站內
// 通知才是跟著語言走的那一份。
//
// data 帶 url 供前端決定點擊後導向哪裡（固定 /forum/notifications），以及
// kind 與各 id 供未來擴充（例如直接跳到那則留言）。
func forumPushContent(row forumNotificationRow) (title, body string, data map[string]string) {
	actor := row.Nickname
	if strings.TrimSpace(actor) == "" {
		actor = publicForumAuthor(row.ActorMail)
	}
	title = actor
	switch row.Kind {
	case forumNotificationComment:
		body = "在你的貼文留言"
	case forumNotificationReply:
		body = "回覆了你的留言"
	case forumNotificationFollow:
		body = "追蹤了你"
	default:
		body = "你有一則新通知"
	}
	data = map[string]string{
		"url":            "/forum/notifications",
		"kind":           row.Kind,
		"notificationId": strconv.FormatInt(row.ID, 10),
	}
	if row.PostID > 0 {
		data["postId"] = strconv.FormatInt(row.PostID, 10)
	}
	if row.CommentID > 0 {
		data["commentId"] = strconv.FormatInt(row.CommentID, 10)
	}
	return title, body, data
}

// sendForumPushToDevices 把一則通知送給收件者的所有已註冊裝置。
//
// 推播是 best-effort：任何一步失敗都只記日誌，不影響已寫入的通知，也不影響
// 呼叫端的流程（留言／追蹤已經成功）。s.pushSender == nil（部署者未設定憑證）
// 時直接返回 —— 這條路徑在推播停用時等同不存在。
//
// 自己開一個 context（pushSendTimeout）而不沿用呼叫端傳來的：呼叫端
// （pushForumNotification）的 context 是給 DB 查詢用的 5 秒預算，而對多支
// 裝置送訊息需要更長，且推播跑在獨立 goroutine，不該受請求 context 影響。
//
// 對每支裝置逐一送（不併發）：使用者的裝置數是個位數，逐一送的總時間可控，
// 而併發會讓「同一則通知」在 log 裡交錯成難讀的序列，也得自己處理 pprof 之外的
// 併發寫入。若未來單一使用者裝置數變多，再改併發。
//
// 每一支裝置各有自己的逾時（pushDeviceTimeout），整批另有一個總預算
// （pushSendTimeout）：一支裝置卡住不該讓排在後面的裝置跟著收不到。
func (s *Server) sendForumPushToDevices(recipient string, row forumNotificationRow) {
	if s.pushSender == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pushSendTimeout)
	defer cancel()

	tokens, err := s.forumPushTokens(ctx, recipient)
	if err != nil {
		logger.WarnfContext(ctx, "[FORUM] 讀取推播 token 失敗 notification_id=%d: %v", row.ID, err)
		return
	}
	if len(tokens) == 0 {
		return
	}

	title, body, data := forumPushContent(row)
	for index, token := range tokens {
		if ctx.Err() != nil {
			// 整批預算用盡：後面的裝置這則收不到（下一則通知會重新開始）。
			logger.WarnfContext(ctx, "[FORUM] 推播預算用盡，只送了 %d/%d 支裝置 notification_id=%d: %v",
				index, len(tokens), row.ID, ctx.Err())
			return
		}
		// 每一台一個獨立的 context：Send 用它當 HTTP 請求的 deadline，
		// 因此一台卡住只會吃掉自己那一份預算。
		deviceCtx, cancelDevice := context.WithTimeout(ctx, pushDeviceTimeout)
		err := s.pushSender.Send(deviceCtx, push.Message{Token: token, Title: title, Body: body, Data: data})
		cancelDevice()
		if err != nil {
			if pushTokenInvalid(err) {
				// token 已不能用：刪掉它，否則每一則通知都會再失敗一次。
				// 刪除自己開 context（見 deleteForumPushToken），不受這裡的
				// 預算影響。
				s.deleteForumPushToken(ctx, token, recipient)
				continue
			}
			// 暫時性錯誤（或伺服器端問題）：保留 token，下一則通知再試。
			logger.WarnfContext(ctx, "[FORUM] 送出推播失敗 notification_id=%d: %v", row.ID, err)
		}
	}
}
