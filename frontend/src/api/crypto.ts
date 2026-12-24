/*
 * API 應用層加密（src/api/crypto.ts）
 *
 * 與後端 backend/forum/httpapi/apicrypto.go 的 v1 協定對接：
 *   ECDH P-256 → HKDF-SHA256（salt=SHA-256(clientPub||serverPub)）→
 *   AES-256-GCM（client→server 與 server→client 各一把金鑰）。
 *
 * 這裡包成與 fetch 相同的簽章，讓呼叫端（core.ts、admin.ts、push.ts 等）只需
 * 把 fetch 換成 encryptedFetch，不必各自處理握手、nonce、AAD 與金鑰輪替。
 *
 * 退回明文的情境：
 *   - 非 /api/ 路徑或後端豁免路徑（握手、sendBeacon、WebSocket、CSV 匯出）。
 *   - 瀏覽器沒有 WebCrypto（例如非 HTTPS 的區網 IP，crypto.subtle 為 undefined）。
 *     此時後端 optional 模式仍接受明文；required 模式會回 426，由呼叫端顯示錯誤。
 *   - 握手失敗（後端 API_ENCRYPTION_MODE=off 時握手回 404）。
 */

const PROTOCOL = 'v1';
const HKDF_INFO = 'forum-api-v1';
const HEADER_ENCRYPTED = 'X-Forum-Encrypted';
const HEADER_KEY_ID = 'X-Forum-Key-Id';
const HEADER_CLIENT_KEY = 'X-Forum-Client-Key';
const HEADER_NONCE = 'X-Forum-Nonce';
const HEADER_ENCRYPTED_BODY = 'X-Forum-Encrypted-Body';
const HEADER_CRYPTO_ERROR = 'X-Forum-Crypto-Error';

const EXEMPT_EXACT = new Set([
  '/api/crypto/handshake',
  '/api/forum/image-tokens/release',
  '/api/forum/notifications/ws',
]);

interface Handshake {
  keyId: string;
  serverPublicKey: Uint8Array;
}

interface PreparedRequest {
  init: RequestInit;
  keyId: string;
  clientNonceB64: string;
  s2cKey: CryptoKey;
  method: string;
  target: string;
}

let cachedHandshake: Handshake | null = null;
let handshakePromise: Promise<Handshake> | null = null;

function subtleAvailable(): boolean {
  return typeof crypto !== 'undefined' && typeof crypto.subtle !== 'undefined';
}

function shouldEncrypt(path: string): boolean {
  if (!path.startsWith('/api/')) return false;
  if (EXEMPT_EXACT.has(path)) return false;
  if (path.startsWith('/api/admin/export/')) return false;
  return true;
}

function bytesToBase64Url(bytes: Uint8Array): string {
  let binary = '';
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
}

function base64UrlToBytes(value: string): Uint8Array {
  const normalized = value.replace(/-/g, '+').replace(/_/g, '/');
  const padded = normalized + '='.repeat((4 - (normalized.length % 4)) % 4);
  const binary = atob(padded);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i += 1) out[i] = binary.charCodeAt(i);
  return out;
}

function toArrayBuffer(bytes: Uint8Array): ArrayBuffer {
  const copy = new Uint8Array(bytes.byteLength);
  copy.set(bytes);
  return copy.buffer;
}

function utf8(value: string): Uint8Array {
  return new TextEncoder().encode(value);
}

async function fetchHandshake(): Promise<Handshake> {
  const response = await fetch('/api/crypto/handshake', {
    credentials: 'same-origin',
    cache: 'no-store',
  });
  if (!response.ok) throw new Error('crypto handshake failed');
  const data = (await response.json()) as { protocol?: string; keyId?: string; publicKey?: string };
  if (data.protocol !== PROTOCOL || !data.keyId || !data.publicKey) {
    throw new Error('invalid crypto handshake');
  }
  const serverPublicKey = base64UrlToBytes(data.publicKey);
  if (serverPublicKey.length !== 65) throw new Error('invalid server public key');
  return { keyId: data.keyId, serverPublicKey };
}

function getHandshake(forceRefresh = false): Promise<Handshake> {
  if (!forceRefresh && cachedHandshake) return Promise.resolve(cachedHandshake);
  if (!forceRefresh && handshakePromise) return handshakePromise;
  handshakePromise = fetchHandshake()
    .then((handshake) => {
      cachedHandshake = handshake;
      handshakePromise = null;
      return handshake;
    })
    .catch((error: unknown) => {
      handshakePromise = null;
      throw error;
    });
  return handshakePromise;
}

async function prepareRequest(path: string, init: RequestInit, handshake: Handshake): Promise<PreparedRequest> {
  const method = (init.method ?? 'GET').toUpperCase();
  const url = new URL(path, window.location.href);
  const target = url.pathname + url.search;

  const keyPair = (await crypto.subtle.generateKey(
    { name: 'ECDH', namedCurve: 'P-256' },
    true,
    ['deriveBits'],
  )) as CryptoKeyPair;
  const clientPub = new Uint8Array(await crypto.subtle.exportKey('raw', keyPair.publicKey));
  const serverKey = await crypto.subtle.importKey(
    'raw',
    toArrayBuffer(handshake.serverPublicKey),
    { name: 'ECDH', namedCurve: 'P-256' },
    false,
    [],
  );
  const sharedBits = await crypto.subtle.deriveBits(
    { name: 'ECDH', public: serverKey },
    keyPair.privateKey,
    256,
  );

  const saltInput = new Uint8Array(clientPub.length + handshake.serverPublicKey.length);
  saltInput.set(clientPub, 0);
  saltInput.set(handshake.serverPublicKey, clientPub.length);
  const salt = await crypto.subtle.digest('SHA-256', toArrayBuffer(saltInput));

  const hkdfKey = await crypto.subtle.importKey('raw', sharedBits, 'HKDF', false, ['deriveBits']);
  const okm = await crypto.subtle.deriveBits(
    {
      name: 'HKDF',
      hash: 'SHA-256',
      salt,
      info: toArrayBuffer(utf8(HKDF_INFO)),
    },
    hkdfKey,
    512,
  );
  const okmBytes = new Uint8Array(okm);
  const c2sRaw = okmBytes.slice(0, 32);
  const s2cRaw = okmBytes.slice(32, 64);
  const c2sKey = await crypto.subtle.importKey('raw', toArrayBuffer(c2sRaw), { name: 'AES-GCM' }, false, ['encrypt']);
  const s2cKey = await crypto.subtle.importKey('raw', toArrayBuffer(s2cRaw), { name: 'AES-GCM' }, false, ['decrypt']);

  const clientNonce = new Uint8Array(12);
  crypto.getRandomValues(clientNonce);
  const clientNonceB64 = bytesToBase64Url(clientNonce);
  const clientKeyB64 = bytesToBase64Url(clientPub);
  const reqAAD = utf8(
    `forum-api-v1|req|${method}|${target}|${handshake.keyId}|${clientKeyB64}|${clientNonceB64}`,
  );

  const headers = new Headers(init.headers);
  headers.set(HEADER_ENCRYPTED, PROTOCOL);
  headers.set(HEADER_KEY_ID, handshake.keyId);
  headers.set(HEADER_CLIENT_KEY, clientKeyB64);
  headers.set(HEADER_NONCE, clientNonceB64);

  const nextInit: RequestInit = { ...init, headers };
  if (typeof init.body === 'string') {
    const plaintext = utf8(init.body);
    const ciphertext = await crypto.subtle.encrypt(
      {
        name: 'AES-GCM',
        iv: toArrayBuffer(clientNonce),
        additionalData: toArrayBuffer(reqAAD),
      },
      c2sKey,
      toArrayBuffer(plaintext),
    );
    nextInit.body = new Uint8Array(ciphertext);
    headers.set(HEADER_ENCRYPTED_BODY, '1');
  }

  return { init: nextInit, keyId: handshake.keyId, clientNonceB64, s2cKey, method, target };
}

async function decryptResponse(response: Response, prepared: PreparedRequest): Promise<Response> {
  if (response.headers.get(HEADER_ENCRYPTED) !== PROTOCOL) return response;
  const serverNonceB64 = response.headers.get(HEADER_NONCE);
  if (!serverNonceB64) return response;
  const ciphertext = new Uint8Array(await response.arrayBuffer());
  const serverNonce = base64UrlToBytes(serverNonceB64);
  const respAAD = utf8(
    `forum-api-v1|resp|${prepared.method}|${prepared.target}|${prepared.keyId}|${prepared.clientNonceB64}|${serverNonceB64}|${response.status}`,
  );
  const plaintext = await crypto.subtle.decrypt(
    {
      name: 'AES-GCM',
      iv: toArrayBuffer(serverNonce),
      additionalData: toArrayBuffer(respAAD),
    },
    prepared.s2cKey,
    toArrayBuffer(ciphertext),
  );
  const headers = new Headers(response.headers);
  headers.set('Content-Type', 'application/json');
  headers.delete('Content-Length');
  headers.delete('Content-Encoding');
  headers.delete(HEADER_ENCRYPTED);
  headers.delete(HEADER_NONCE);
  return new Response(plaintext, {
    status: response.status,
    statusText: response.statusText,
    headers,
  });
}

/**
 * 與 fetch 同簽章的加密版本。所有 /api/ 呼叫都應走這裡（豁免路徑除外）。
 */
export async function encryptedFetch(path: string, init: RequestInit = {}): Promise<Response> {
  if (!shouldEncrypt(path) || !subtleAvailable()) return fetch(path, init);

  let handshake: Handshake;
  try {
    handshake = await getHandshake();
  } catch {
    return fetch(path, init);
  }

  let prepared: PreparedRequest;
  try {
    prepared = await prepareRequest(path, init, handshake);
  } catch {
    return fetch(path, init);
  }

  const response = await fetch(path, prepared.init);

  if (response.status === 409 && response.headers.get(HEADER_CRYPTO_ERROR) === 'unknown-key') {
    // 後端已明確拒絕（未執行 handler），可安全地重新握手後重送一次。
    try {
      const refreshed = await getHandshake(true);
      const retried = await prepareRequest(path, init, refreshed);
      const second = await fetch(path, retried.init);
      return await decryptResponse(second, retried);
    } catch {
      return response;
    }
  }

  return decryptResponse(response, prepared);
}
