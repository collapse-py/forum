import { App } from '@capacitor/app';
import { Browser } from '@capacitor/browser';
import { Capacitor, registerPlugin } from '@capacitor/core';

const RETURN_KEY = 'forum.nativeLoginReturn';
const CALLBACK_PREFIX = 'com.forum.app://auth/callback';

interface NativeAuthPlugin {
  startLogin(options: { url: string }): Promise<{ url: string }>;
}

// 這個外掛不是 npm 套件，而是 iOS app 內建的 Swift 外掛（見
// frontend/ios/App/App/NativeAuthPlugin.swift）。registerPlugin 只是建立一個
// 以 jsName 為鍵的代理；在 Web 或 Android 上不會被呼叫。
const NativeAuth = registerPlugin<NativeAuthPlugin>('NativeAuth');

export function isNativePlatform(): boolean {
  return Capacitor.isNativePlatform();
}

/**
 * 只接受站內絕對路徑。
 *
 * 後端 /auth/google 會用 auth.IsSafeReturnPath 再驗一次，但登入完成後前端是從
 * localStorage 取回跳路徑；若不在前端也驗，`/forum/login?return=https://evil.example`
 * 就會變成一個開放轉向。
 */
function safeReturnPath(value: string | null): string {
  if (!value) return '/forum';
  if (!value.startsWith('/') || value.startsWith('//') || value.startsWith('/\\')) {
    return '/forum';
  }
  return value;
}

async function completeNativeLogin(callbackUrl: string): Promise<void> {
  let code = '';
  try {
    const parsed = new URL(callbackUrl.replace('com.forum.app://', 'http://placeholder/'));
    code = parsed.searchParams.get('code') || '';
  } catch {
    return;
  }
  if (!code) return;

  try {
    const res = await fetch('/auth/handoff', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ code }),
      credentials: 'include',
    });
    if (!res.ok) return;
  } catch {
    return;
  }

  const ret = safeReturnPath(localStorage.getItem(RETURN_KEY));
  localStorage.removeItem(RETURN_KEY);
  window.location.assign(ret);
}

export async function startNativeGoogleLogin(returnPath: string): Promise<void> {
  if (!Capacitor.isNativePlatform()) return;

  const ret = safeReturnPath(returnPath);
  localStorage.setItem(RETURN_KEY, ret);
  const url = `${window.location.origin}/auth/google?return=${encodeURIComponent(ret)}&native=1`;

  if (Capacitor.getPlatform() === 'ios') {
    try {
      // ASWebAuthenticationSession 會把 com.forum.app://auth/callback?code=... 直接
      // 交回這個 Promise，不需要（也不會觸發）appUrlOpen。
      const result = await NativeAuth.startLogin({ url });
      await completeNativeLogin(result.url);
    } catch (error) {
      const code = (error as { code?: string }).code;
      if (code !== 'CANCELLED') console.warn('Native Google login failed:', error);
    }
    return;
  }

  // Android：Browser（Chrome Custom Tab）完成後由系統以 deep link 回到 app，
  // 再由 initNativeAuth 的 appUrlOpen 監聽器接手。
  await Browser.open({ url });
}

let listenerRegistered = false;

export function initNativeAuth(): void {
  if (!Capacitor.isNativePlatform()) return;
  // iOS 走 ASWebAuthenticationSession，回呼直接回到 startNativeGoogleLogin。
  if (Capacitor.getPlatform() === 'ios') return;
  if (listenerRegistered) return;
  listenerRegistered = true;

  void App.addListener('appUrlOpen', async (event) => {
    const url = event.url || '';
    if (!url.startsWith(CALLBACK_PREFIX)) return;
    try {
      await Browser.close();
    } catch {
      // Browser 可能已經關閉。
    }
    await completeNativeLogin(url);
  });
}

// Android 的 deep link 監聽器在模組載入時就註冊，讓每一個可能發起登入的頁面
// （不只 /forum）都能收到回呼。listenerRegistered 保證只註冊一次。
if (Capacitor.isNativePlatform() && Capacitor.getPlatform() !== 'ios') {
  initNativeAuth();
}
