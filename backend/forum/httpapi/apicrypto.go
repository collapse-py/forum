/*
API 應用層加密（backend/forum/httpapi/apicrypto.go）。

目的
  - 在 TLS 之外再疊一層應用層機密性：即使反向代理、CDN 或中間裝置能看到
    明文 HTTP body，API 的 JSON 內容仍是密文。
  - 完全不改變既有 API 契約：未帶加密標頭的請求照常運作（optional 模式），
    帶了標頭的請求則回傳加密後的 JSON。

協定（v1）
 1. 前端 GET /api/crypto/handshake 取得伺服器臨時 ECDH P-256 公鑰與 keyId。
 2. 每個請求前端產生一組臨時 ECDH P-256 金鑰，與伺服器公鑰做 ECDH，再以
    HKDF-SHA256 派生兩把 AES-256-GCM 金鑰（client→server、server→client）。
    salt = SHA-256(clientPub || serverPub)，info = "forum-api-v1"。
 3. 請求標頭：
    X-Forum-Encrypted: v1
    X-Forum-Key-Id: <keyId>
    X-Forum-Client-Key: <base64url(clientPub)>
    X-Forum-Nonce: <base64url(12-byte client nonce)>
    X-Forum-Encrypted-Body: 1（body 為 AES-256-GCM 密文時）
    請求 AAD 綁定 method、path?query、keyId、clientKey、clientNonce。
 4. 回應：
    X-Forum-Encrypted: v1
    X-Forum-Nonce: <base64url(12-byte server nonce)>
    Content-Type: application/octet-stream
    回應 AAD 額外綁定 serverNonce 與 HTTP status。

模式（API_ENCRYPTION_MODE）
  - optional（預設）：同時接受明文與加密請求；帶加密標頭的請求會收到密文回應。
  - required：/api/*（除握手、multipart 上傳、sendBeacon、WebSocket、CSV 匯出）
    必須帶加密標頭，否則回 426。
  - off：整個中介層停用。

例外：multipart 上傳（/api/forum/images）與 sendBeacon（image-tokens/release）
的請求 body 維持明文，但回應仍可加密；WebSocket 與 CSV 下載不加密（由 TLS
保護），詳見 docs/API.md 的「API 加密」一節。
*/
package httpapi

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"forum/forum/logger"
)

const (
	apiCryptoProtocol = "v1"
	apiCryptoInfo     = "forum-api-v1"
	apiCryptoAlg      = "ECDH-P256+HKDF-SHA256+AES-256-GCM"

	headerAPIEncrypted     = "X-Forum-Encrypted"
	headerAPIKeyID         = "X-Forum-Key-Id"
	headerAPIClientKey     = "X-Forum-Client-Key"
	headerAPINonce         = "X-Forum-Nonce"
	headerAPIEncryptedBody = "X-Forum-Encrypted-Body"
	headerAPICryptoError   = "X-Forum-Crypto-Error"

	// 單一加密請求 body 上限 16 MB（遠高於一般 JSON API 的 64 KB，但仍避免
	// 惡意內容把記憶體吃光）。
	maxAPICryptoBody = 16 << 20
	// 加密回應在記憶體中緩衝的上限；超過時退回明文（由 TLS 保護），避免
	// 大型後台搜尋結果造成額外記憶體壓力。
	maxAPICryptoResponse = 16 << 20
	// client nonce 的重播快取：2 分鐘、最多 131072 筆。
	apiReplayTTL     = 2 * time.Minute
	apiReplayMaxSize = 131072
)

// apiCrypto 是伺服器端加密狀態。金鑰於行程啟動時產生（或第一次使用時延遲
// 產生），之後唯讀；只有 replays 需要鎖。
type apiCrypto struct {
	keyID       string
	private     *ecdh.PrivateKey
	publicBytes []byte
	replays     *apiReplayCache
}

// apiReplayCache 記錄近期已使用的 client nonce，阻止同一份密文被重播。
// 僅在單一行程內有效；多實例部署時各實例各自維護，屬可接受的取捨（重播
// 仍受 TLS、CSRF Origin 與 session 限制）。
type apiReplayCache struct {
	mu   sync.Mutex
	seen map[string]int64
}

func newAPIReplayCache() *apiReplayCache {
	return &apiReplayCache{seen: make(map[string]int64)}
}

// checkAndAdd 回傳 true 代表這個 nonce 是新鮮的（已記錄）；false 代表重播。
func (c *apiReplayCache) checkAndAdd(nonce string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	expiry := now.Add(apiReplayTTL).UnixNano()
	if exp, ok := c.seen[nonce]; ok && exp > now.UnixNano() {
		return false
	}
	if len(c.seen) >= apiReplayMaxSize {
		nowNano := now.UnixNano()
		for key, exp := range c.seen {
			if exp <= nowNano {
				delete(c.seen, key)
			}
		}
		for len(c.seen) >= apiReplayMaxSize {
			for key := range c.seen {
				delete(c.seen, key)
				break
			}
		}
	}
	c.seen[nonce] = expiry
	return true
}

func apiCryptoFromPrivate(private *ecdh.PrivateKey) *apiCrypto {
	publicBytes := private.PublicKey().Bytes()
	sum := sha256.Sum256(publicBytes)
	return &apiCrypto{
		keyID:       hex.EncodeToString(sum[:16]),
		private:     private,
		publicBytes: publicBytes,
		replays:     newAPIReplayCache(),
	}
}

func newAPICrypto(secret string) (*apiCrypto, error) {
	if strings.TrimSpace(secret) != "" {
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(secret))
		if err == nil && len(raw) == 32 {
			private, err := ecdh.P256().NewPrivateKey(raw)
			if err == nil {
				return apiCryptoFromPrivate(private), nil
			}
		}
		logger.Warnf("[CRYPTO] API_ENCRYPTION_SECRET 不是有效的 base64url P-256 私鑰（需 32 bytes）；改為每個行程隨機產生")
	}
	private, err := ecdh.P256().GenerateKey(cryptorand.Reader)
	if err != nil {
		return nil, err
	}
	return apiCryptoFromPrivate(private), nil
}

// ensureAPICrypto 以 sync.Once 延遲初始化。Handler() 可能在以 struct literal
// 構造的測試 Server 上被呼叫，因此不能假設 NewServer 一定跑過。
func (s *Server) ensureAPICrypto() *apiCrypto {
	s.apiCryptoOnce.Do(func() {
		state, err := newAPICrypto(s.cfg.ApiEncryptionSecret)
		if err != nil {
			logger.Errorf("[CRYPTO] 產生 API 加密金鑰失敗：%v", err)
			return
		}
		s.apiCrypto = state
	})
	return s.apiCrypto
}

// apiEncryptionMode 回傳正規化後模式：off / optional / required。
// 未知或空值一律視為 optional（向後相容且預設啟用加密能力）。
func (s *Server) apiEncryptionMode() string {
	switch strings.ToLower(strings.TrimSpace(s.cfg.ApiEncryptionMode)) {
	case "off":
		return "off"
	case "required":
		return "required"
	default:
		return "optional"
	}
}

func apiCryptoExemptPath(path string) bool {
	switch {
	case path == "/api/crypto/handshake":
		return true
	case path == "/api/forum/image-tokens/release":
		return true
	case path == "/api/forum/notifications/ws":
		return true
	case strings.HasPrefix(path, "/api/admin/export/"):
		return true
	default:
		return false
	}
}

func apiRequestAAD(method, target, keyID, clientKeyB64, clientNonceB64 string) []byte {
	return []byte("forum-api-v1|req|" + method + "|" + target + "|" + keyID + "|" + clientKeyB64 + "|" + clientNonceB64)
}

func apiResponseAAD(method, target, keyID, clientNonceB64, serverNonceB64 string, status int) []byte {
	return []byte("forum-api-v1|resp|" + method + "|" + target + "|" + keyID + "|" + clientNonceB64 + "|" + serverNonceB64 + "|" + strconv.Itoa(status))
}

// deriveAPIKeys 以 ECDH 共享秘密派生雙向金鑰。伺服器與前端必須用完全
// 相同的 salt 與 info，因此這兩個值在兩邊各寫一份並由測試釘住。
// salt = SHA-256(clientPub || serverPub)，順序固定為 client 在前。
func deriveAPIKeys(private *ecdh.PrivateKey, clientPub, serverPub []byte) (c2sKey, s2cKey []byte, err error) {
	peerKey, err := ecdh.P256().NewPublicKey(clientPub)
	if err != nil {
		return nil, nil, err
	}
	shared, err := private.ECDH(peerKey)
	if err != nil {
		return nil, nil, err
	}
	saltInput := make([]byte, 0, len(clientPub)+len(serverPub))
	saltInput = append(saltInput, clientPub...)
	saltInput = append(saltInput, serverPub...)
	salt := sha256.Sum256(saltInput)
	okm, err := hkdf.Key(sha256.New, shared, salt[:], apiCryptoInfo, 64)
	if err != nil {
		return nil, nil, err
	}
	return okm[:32], okm[32:], nil
}

// handleCryptoHandshake 回傳伺服器公鑰與 keyId。公開端點，由 TLS 保護其
// 真實性（沒有 TLS 時，中間人仍可替換公鑰；這層加密是縱深防禦而非取代 TLS）。
func (s *Server) handleCryptoHandshake(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if s.apiEncryptionMode() == "off" {
		http.NotFound(w, r)
		return
	}
	state := s.ensureAPICrypto()
	if state == nil {
		internalError(w, "unable to initialize api encryption")
		return
	}
	writeOK(w, map[string]interface{}{
		"protocol":  apiCryptoProtocol,
		"algorithm": apiCryptoAlg,
		"keyId":     state.keyID,
		"publicKey": base64.RawURLEncoding.EncodeToString(state.publicBytes),
	})
}

// apiCryptoResponseWriter 緩衝 JSON 回應，等 handler 完成後再加密輸出。
// 它直接使用底層 ResponseWriter 的 Header map，因此 handler 設定的標頭
// 在加密階段仍可調整（移除 Content-Length、改 Content-Type）。
type apiCryptoResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	body        bytes.Buffer
	tooLarge    bool
}

func (w *apiCryptoResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
}

func (w *apiCryptoResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.tooLarge || w.body.Len()+len(p) > maxAPICryptoResponse {
		w.tooLarge = true
		return len(p), nil
	}
	return w.body.Write(p)
}

func (w *apiCryptoResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// apiCryptoMiddleware 是 API 加密中介層。它只處理 /api/*，且對未帶加密標頭
// 的請求保持完全透明（required 模式除外）。
func (s *Server) apiCryptoMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") ||
			apiCryptoExemptPath(r.URL.Path) ||
			r.Header.Get("Upgrade") != "" {
			next.ServeHTTP(w, r)
			return
		}
		mode := s.apiEncryptionMode()
		if mode == "off" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get(headerAPIEncrypted) != apiCryptoProtocol {
			if mode == "required" {
				w.Header().Set(headerAPICryptoError, "encryption-required")
				writeError(w, http.StatusUpgradeRequired, "API encryption required")
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		state := s.ensureAPICrypto()
		if state == nil {
			internalError(w, "unable to initialize api encryption")
			return
		}
		keyID := r.Header.Get(headerAPIKeyID)
		if keyID != state.keyID {
			w.Header().Set(headerAPICryptoError, "unknown-key")
			writeError(w, http.StatusConflict, "encryption key rotated")
			return
		}
		clientKeyB64 := r.Header.Get(headerAPIClientKey)
		clientNonceB64 := r.Header.Get(headerAPINonce)
		clientPub, err := base64.RawURLEncoding.DecodeString(clientKeyB64)
		if err != nil || len(clientPub) != 65 {
			w.Header().Set(headerAPICryptoError, "invalid-client-key")
			writeError(w, http.StatusBadRequest, "invalid client key")
			return
		}
		clientNonce, err := base64.RawURLEncoding.DecodeString(clientNonceB64)
		if err != nil || len(clientNonce) != 12 {
			w.Header().Set(headerAPICryptoError, "invalid-nonce")
			writeError(w, http.StatusBadRequest, "invalid nonce")
			return
		}
		c2sKey, s2cKey, err := deriveAPIKeys(state.private, clientPub, state.publicBytes)
		if err != nil {
			w.Header().Set(headerAPICryptoError, "key-agreement-failed")
			writeError(w, http.StatusBadRequest, "key agreement failed")
			return
		}

		target := r.URL.RequestURI()
		reqAAD := apiRequestAAD(r.Method, target, keyID, clientKeyB64, clientNonceB64)
		if r.Header.Get(headerAPIEncryptedBody) == "1" {
			raw, err := io.ReadAll(io.LimitReader(r.Body, maxAPICryptoBody+1))
			if err != nil {
				w.Header().Set(headerAPICryptoError, "body-read-failed")
				writeError(w, http.StatusBadRequest, "unable to read request body")
				return
			}
			if len(raw) > maxAPICryptoBody {
				w.Header().Set(headerAPICryptoError, "body-too-large")
				writeError(w, http.StatusRequestEntityTooLarge, "encrypted body too large")
				return
			}
			block, err := aes.NewCipher(c2sKey)
			if err != nil {
				internalError(w, "unable to initialize api encryption")
				return
			}
			gcm, err := cipher.NewGCM(block)
			if err != nil {
				internalError(w, "unable to initialize api encryption")
				return
			}
			plaintext, err := gcm.Open(nil, clientNonce, raw, reqAAD)
			if err != nil {
				w.Header().Set(headerAPICryptoError, "decrypt-failed")
				writeError(w, http.StatusBadRequest, "unable to decrypt request body")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(plaintext))
			r.ContentLength = int64(len(plaintext))
		}

		// 重播檢查放在 body 解密成功之後：無效密文不佔用 nonce 快取。
		if !state.replays.checkAndAdd(clientNonceB64, time.Now()) {
			w.Header().Set(headerAPICryptoError, "replay")
			writeError(w, http.StatusConflict, "replayed request")
			return
		}

		recorder := &apiCryptoResponseWriter{ResponseWriter: w}
		next.ServeHTTP(recorder, r)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		// 非 JSON（CSV、空回應、204/304、WebSocket 101）不加密，直接透傳。
		contentType := w.Header().Get("Content-Type")
		isJSON := strings.Contains(contentType, "application/json")
		if recorder.tooLarge || recorder.body.Len() == 0 ||
			status == http.StatusNoContent || status == http.StatusNotModified ||
			status == http.StatusSwitchingProtocols || !isJSON {
			if recorder.tooLarge {
				w.Header().Set(headerAPICryptoError, "response-too-large")
			}
			w.WriteHeader(status)
			if recorder.body.Len() > 0 {
				_, _ = w.Write(recorder.body.Bytes())
			}
			return
		}
		serverNonce := make([]byte, 12)
		if _, err := io.ReadFull(cryptorand.Reader, serverNonce); err != nil {
			logger.Errorf("[CRYPTO] 產生回應 nonce 失敗：%v", err)
			// 無法產生 nonce 時退回明文（不讓請求失敗），但移除加密標頭。
			w.WriteHeader(status)
			_, _ = w.Write(recorder.body.Bytes())
			return
		}
		serverNonceB64 := base64.RawURLEncoding.EncodeToString(serverNonce)
		respAAD := apiResponseAAD(r.Method, target, keyID, clientNonceB64, serverNonceB64, status)
		block, err := aes.NewCipher(s2cKey)
		if err != nil {
			internalError(w, "unable to initialize api encryption")
			return
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			internalError(w, "unable to initialize api encryption")
			return
		}
		ciphertext := gcm.Seal(nil, serverNonce, recorder.body.Bytes(), respAAD)
		h := w.Header()
		h.Set(headerAPIEncrypted, apiCryptoProtocol)
		h.Set(headerAPINonce, serverNonceB64)
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Cache-Control", "no-store")
		h.Del("Content-Length")
		h.Set("Content-Length", strconv.Itoa(len(ciphertext)))
		w.WriteHeader(status)
		_, _ = w.Write(ciphertext)
	})
}
