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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"forum/forum/config"
)

type cryptoTestSession struct {
	priv *ecdh.PrivateKey
	pub  []byte
	c2s  []byte
	s2c  []byte
}

func newCryptoTestSession(t *testing.T, state *apiCrypto) *cryptoTestSession {
	t.Helper()
	clientPriv, err := ecdh.P256().GenerateKey(cryptorand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	clientPub := clientPriv.PublicKey().Bytes()
	serverPubKey, err := ecdh.P256().NewPublicKey(state.publicBytes)
	if err != nil {
		t.Fatalf("NewPublicKey: %v", err)
	}
	shared, err := clientPriv.ECDH(serverPubKey)
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}
	saltInput := append(append([]byte{}, clientPub...), state.publicBytes...)
	salt := sha256.Sum256(saltInput)
	okm, err := hkdf.Key(sha256.New, shared, salt[:], apiCryptoInfo, 64)
	if err != nil {
		t.Fatalf("hkdf.Key: %v", err)
	}
	return &cryptoTestSession{priv: clientPriv, pub: clientPub, c2s: okm[:32], s2c: okm[32:]}
}

func (s *cryptoTestSession) request(t *testing.T, state *apiCrypto, method, target string, plaintext, nonce []byte) *http.Request {
	t.Helper()
	clientKeyB64 := base64.RawURLEncoding.EncodeToString(s.pub)
	nonceB64 := base64.RawURLEncoding.EncodeToString(nonce)
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set(headerAPIEncrypted, apiCryptoProtocol)
	req.Header.Set(headerAPIKeyID, state.keyID)
	req.Header.Set(headerAPIClientKey, clientKeyB64)
	req.Header.Set(headerAPINonce, nonceB64)
	if plaintext != nil {
		block, err := aes.NewCipher(s.c2s)
		if err != nil {
			t.Fatalf("NewCipher: %v", err)
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			t.Fatalf("NewGCM: %v", err)
		}
		aad := apiRequestAAD(method, target, state.keyID, clientKeyB64, nonceB64)
		ciphertext := gcm.Seal(nil, nonce, plaintext, aad)
		req.Header.Set(headerAPIEncryptedBody, "1")
		req.Header.Set("Content-Type", "application/json")
		req.Body = io.NopCloser(bytes.NewReader(ciphertext))
		req.ContentLength = int64(len(ciphertext))
	}
	return req
}

func TestAPICryptoHandshake(t *testing.T) {
	srv := &Server{cfg: config.Config{ApiEncryptionMode: "optional"}}
	rec := httptest.NewRecorder()
	srv.handleCryptoHandshake(rec, httptest.NewRequest(http.MethodGet, "/api/crypto/handshake", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("handshake status = %d, want 200", rec.Code)
	}
	var payload struct {
		Protocol  string `json:"protocol"`
		Algorithm string `json:"algorithm"`
		KeyID     string `json:"keyId"`
		PublicKey string `json:"publicKey"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析 handshake 失敗: %v", err)
	}
	if payload.Protocol != "v1" || payload.KeyID == "" || payload.PublicKey == "" {
		t.Fatalf("handshake 欄位不完整: %+v", payload)
	}
	pub, err := base64.RawURLEncoding.DecodeString(payload.PublicKey)
	if err != nil || len(pub) != 65 {
		t.Fatalf("publicKey 解碼失敗: len=%d err=%v", len(pub), err)
	}
}

func TestAPICryptoSharedSecretAcrossInstances(t *testing.T) {
	secret := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
	first := &Server{cfg: config.Config{ApiEncryptionMode: "optional", ApiEncryptionSecret: secret}}
	second := &Server{cfg: config.Config{ApiEncryptionMode: "optional", ApiEncryptionSecret: secret}}
	stateOne := first.ensureAPICrypto()
	stateTwo := second.ensureAPICrypto()
	if stateOne == nil || stateTwo == nil {
		t.Fatal("ensureAPICrypto 回 nil")
	}
	if stateOne.keyID != stateTwo.keyID || !bytes.Equal(stateOne.publicBytes, stateTwo.publicBytes) {
		t.Fatalf("共用私鑰產生不同握手：%s vs %s", stateOne.keyID, stateTwo.keyID)
	}
	rec := httptest.NewRecorder()
	second.handleCryptoHandshake(rec, httptest.NewRequest(http.MethodGet, "/api/crypto/handshake", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), stateOne.keyID) {
		t.Fatalf("第二個實例握手不使用共用 keyId：%d %s", rec.Code, rec.Body.String())
	}
	session := newCryptoTestSession(t, stateOne)
	nonce := bytes.Repeat([]byte{9}, 12)
	plaintext := []byte(`{"hello":"多實例"}`)
	req := session.request(t, stateTwo, http.MethodPost, "/api/test", plaintext, nonce)
	var gotBody string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		writeOK(w, map[string]string{"echo": gotBody})
	})
	rec = httptest.NewRecorder()
	second.apiCryptoMiddleware(handler).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("跨實例加密請求失敗 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotBody != string(plaintext) {
		t.Fatalf("跨實例解密內容不符：%q", gotBody)
	}
}

func TestAPICryptoRoundTrip(t *testing.T) {
	srv := &Server{cfg: config.Config{ApiEncryptionMode: "optional"}}
	state := srv.ensureAPICrypto()
	if state == nil {
		t.Fatal("ensureAPICrypto 回 nil")
	}
	session := newCryptoTestSession(t, state)
	nonce := bytes.Repeat([]byte{7}, 12)
	plaintext := []byte(`{"hello":"世界"}`)
	req := session.request(t, state, http.MethodPost, "/api/test?x=1", plaintext, nonce)

	var gotBody string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		writeOK(w, map[string]string{"echo": gotBody})
	})
	rec := httptest.NewRecorder()
	srv.apiCryptoMiddleware(handler).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotBody != string(plaintext) {
		t.Fatalf("handler 收到明文 = %q, want %q", gotBody, plaintext)
	}
	if rec.Header().Get(headerAPIEncrypted) != apiCryptoProtocol {
		t.Fatalf("回應缺少 %s", headerAPIEncrypted)
	}
	serverNonceB64 := rec.Header().Get(headerAPINonce)
	serverNonce, err := base64.RawURLEncoding.DecodeString(serverNonceB64)
	if err != nil {
		t.Fatalf("server nonce 解碼失敗: %v", err)
	}
	clientNonceB64 := base64.RawURLEncoding.EncodeToString(nonce)
	aad := apiResponseAAD(http.MethodPost, "/api/test?x=1", state.keyID, clientNonceB64, serverNonceB64, rec.Code)
	block, _ := aes.NewCipher(session.s2c)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, serverNonce, rec.Body.Bytes(), aad)
	if err != nil {
		t.Fatalf("解密回應失敗: %v", err)
	}
	if !strings.Contains(string(plain), `"echo":"{\"hello\":\"世界\"}"`) {
		t.Fatalf("解密後回應 = %s", plain)
	}
}

func TestAPICryptoRequiredRejectsPlaintext(t *testing.T) {
	srv := &Server{cfg: config.Config{ApiEncryptionMode: "required"}}
	rec := httptest.NewRecorder()
	srv.apiCryptoMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeOK(w, map[string]string{"ok": "yes"})
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/forum/posts", nil))
	if rec.Code != http.StatusUpgradeRequired {
		t.Fatalf("required 模式明文請求 status = %d, want 426", rec.Code)
	}
	if rec.Header().Get(headerAPICryptoError) != "encryption-required" {
		t.Fatalf("缺少 crypto error 標頭: %v", rec.Header())
	}
}

func TestAPICryptoRejectsReplayAndUnknownKey(t *testing.T) {
	srv := &Server{cfg: config.Config{ApiEncryptionMode: "optional"}}
	state := srv.ensureAPICrypto()
	session := newCryptoTestSession(t, state)
	nonce := bytes.Repeat([]byte{9}, 12)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeOK(w, map[string]bool{"ok": true})
	})
	mw := srv.apiCryptoMiddleware(handler)

	req := session.request(t, state, http.MethodGet, "/api/test", nil, nonce)
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("第一次請求 status = %d, want 200", rec.Code)
	}
	replay := session.request(t, state, http.MethodGet, "/api/test", nil, nonce)
	rec2 := httptest.NewRecorder()
	mw.ServeHTTP(rec2, replay)
	if rec2.Code != http.StatusConflict || rec2.Header().Get(headerAPICryptoError) != "replay" {
		t.Fatalf("重播回應 = %d / %s, want 409 replay", rec2.Code, rec2.Header().Get(headerAPICryptoError))
	}

	unknown := session.request(t, state, http.MethodGet, "/api/test", nil, bytes.Repeat([]byte{10}, 12))
	unknown.Header.Set(headerAPIKeyID, "deadbeef")
	rec3 := httptest.NewRecorder()
	mw.ServeHTTP(rec3, unknown)
	if rec3.Code != http.StatusConflict || rec3.Header().Get(headerAPICryptoError) != "unknown-key" {
		t.Fatalf("未知金鑰回應 = %d / %s, want 409 unknown-key", rec3.Code, rec3.Header().Get(headerAPICryptoError))
	}
}

func TestAPICryptoModeOff(t *testing.T) {
	srv := &Server{cfg: config.Config{ApiEncryptionMode: "off"}}
	rec := httptest.NewRecorder()
	srv.handleCryptoHandshake(rec, httptest.NewRequest(http.MethodGet, "/api/crypto/handshake", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("off 模式 handshake status = %d, want 404", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	srv.apiCryptoMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeOK(w, map[string]bool{"ok": true})
	})).ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/forum/posts", nil))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"ok":true`) {
		t.Fatalf("off 模式明文應通過: %d %s", rec2.Code, rec2.Body.String())
	}
}
