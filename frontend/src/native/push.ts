/*
 * Android 推播（FCM）的前端接入（src/native/push.ts）
 *
 * 一、範圍
 *
 * 	只在 Android 原生平台運作。iOS 的 APNs 刻意不實作，因此這裡對 iOS（以及
 * 	瀏覽器）一律 no-op —— 不請求權限、不註冊 token、不對外宣稱 iOS 推播可用。
 *
 * 二、為什麼分成「初始化」與「依登入狀態同步」兩半
 *
 * 	FCM 的 registration token 是裝置層級的，取得時機與「使用者登入了沒」無關：
 * 	使用者可能先在未登入狀態開 App（拿到 token），之後才登入。因此：
 * 	  - initNativePush()：向 FCM 註冊、取得 token、掛上事件監聽。只跑一次。
 * 	  - setNativePushLoggedIn(loggedIn)：登入後把 token 送到後端註冊（讓伺服器
 * 	    知道「這支裝置屬於誰」）；登出時把它從後端註銷。
 * 	兩者以模組層狀態銜接，因此哪一個先發生都不會漏（見 registerToken）。
 *
 * 三、為什麼「註冊／註銷」是 best-effort
 *
 * 	推播是附加功能：註冊 token 失敗（離線、後端 500、429）不該讓登入、登出或任何
 * 	頁面流程失敗，也不會跳出錯誤。註冊只在**成功**後記成已完成（見
 * 	syncRegistration），因此失敗會在網路恢復或回到前景時自動重試，而不是讓
 * 	整個 session 靜默失去推播。
 *
 * 四、為什麼要在 localStorage 記一筆
 *
 * 	每一頁都是獨立文件，模組狀態會歸零 —— 使用者每翻一頁就會重新初始化推播。
 * 	若每次都送 register，等於把「翻頁」變成免費的寫入請求，而 register 與發文、
 * 	留言、按讚共用同一個寫入額度（預設 10 次/分/IP）：行動網路下多人共用出口
 * 	位址時，滑快一點就會讓真正的互動被 429。因此這裡記下「這個 token 已經註冊
 * 	過」，24 小時內不再重送。
 *
 * 	代價是「伺服器那一列不見了」（資料庫重設、手動清表）時，最壞要等 24 小時
 * 	才會重新註冊。這是刻意的取捨：推播是可再生的，額度不是。
 *
 * 	同一份紀錄也存 token 本身：後臺頁面不初始化推播，登出時要靠它找到「這支
 * 	裝置的 token」，否則從後臺登出會把 token 留在伺服器上（見
 * 	unregisterNativePush）。
 *
 * 五、前景時的通知由誰顯示
 *
 * 	FCM 的 notification payload 在 App 前景時走 onMessageReceived，系統**不會**
 * 	代顯示。要顯示就得由 @capacitor/push-notifications 自己發，而那取決於
 * 	capacitor.config.ts 的 PushNotifications.presentationOptions —— 少了它，
 * 	前景收到推播會完全沒有提示。這裡的 pushNotificationReceived 監聽器只是
 * 	保留同一條 listener 路徑，不負責顯示。
 *
 * 六、點擊通知的導向
 *
 * 	後端在 data 裡帶 url（固定 /forum/notifications），使用者點通知時據此導向
 * 	站內通知頁。刻意用 action.notification.data 而不是已棄用的 getNotification()
 * 	（見 @capacitor/push-notifications 的型別定義）。導向一律經過
 * 	safeInternalPath，不允許離開本站。
 */

import { Capacitor } from '@capacitor/core';
import { PushNotifications } from '@capacitor/push-notifications';
import { encryptedFetch } from '../api/crypto';

/** 後端推播 token 註冊／註銷端點。 */
const REGISTER_URL = '/api/forum/push/register';
const UNREGISTER_URL = '/api/forum/push/unregister';

/** 目前裝置的 FCM token；null 代表還沒拿到（或尚未初始化）。 */
let currentToken: string | null = null;

/** 後端是否已知道「這支裝置屬於目前登入的使用者」。 */
let registeredForUser = false;

/** 目前的登入狀態（由 setNativePushLoggedIn 更新）。 */
let loggedIn = false;

/** 是否正在送出註冊請求（避免同一個 session 內重複送出）。 */
let registerInFlight: Promise<void> | null = null;

/** 是否已初始化（監聽器只掛一次）。 */
let initialized = false;

/**
 * 本機推播狀態的 localStorage 鍵。
 *
 * 兩個 HTML 頁面（論壇與後臺）是各自獨立的文件，模組狀態不共用，但
 * localStorage 是同一個源共用 —— 這正是後臺登出能找到 token 的原因。
 */
const PUSH_STATE_KEY = 'forum.push.state';

/**
 * 「已註冊」紀錄的有效期。
 *
 * 24 小時是「重送一次 register 的成本」與「伺服器那一列消失時多久會恢復」的
 * 折衷：正常使用一天只多一次寫入請求，而資料遺失最壞也只影響一天。
 */
const REGISTERED_TTL_MS = 24 * 60 * 60 * 1000;

/** 本機記下的推播狀態。 */
interface PushState {
  /** 這支裝置目前的 FCM token。 */
  token: string;
  /** 後端最後一次確認「這個 token 屬於目前登入的使用者」的時間（epoch ms）；0 = 未確認。 */
  registeredAt: number;
}

/** 讀取本機推播狀態；任何不合法的內容都當作「沒有紀錄」。 */
function readPushState(): PushState | null {
  try {
    const raw = window.localStorage.getItem(PUSH_STATE_KEY);
    if (!raw) return null;
    const parsed: unknown = JSON.parse(raw);
    if (typeof parsed !== 'object' || parsed === null) return null;
    const { token, registeredAt } = parsed as { token?: unknown; registeredAt?: unknown };
    if (typeof token !== 'string' || token === '') return null;
    return {
      token,
      registeredAt: typeof registeredAt === 'number' && Number.isFinite(registeredAt) ? registeredAt : 0,
    };
  } catch {
    // 隱私模式、配額滿、或內容不是我們寫的 JSON：都當作沒有紀錄。
    return null;
  }
}

/**
 * 寫入本機推播狀態。
 *
 * 寫不進去不是錯誤：少了這份紀錄，最壞情況只是每頁多送一次註冊（也就是改這個
 * 機制之前的行為），功能本身不受影響。
 */
function writePushState(state: PushState): void {
  try {
    window.localStorage.setItem(PUSH_STATE_KEY, JSON.stringify(state));
  } catch {
    // 無妨：見上。
  }
}

/**
 * 這個 token 是否在有效期內註冊過。
 *
 * 是的話就不必再送一次 register —— 每一頁都是獨立文件，少了這一步等於把翻頁
 * 變成免費的寫入請求（與發文、留言共用額度）。
 */
function isRegisteredRecently(token: string): boolean {
  const state = readPushState();
  if (!state || state.token !== token || state.registeredAt <= 0) return false;
  return Date.now() - state.registeredAt < REGISTERED_TTL_MS;
}

/** 只有 Android 原生平台才做推播。 */
function isAndroidNative(): boolean {
  return Capacitor.isNativePlatform() && Capacitor.getPlatform() === 'android';
}

/**
 * 註冊／註銷請求的逾時。
 *
 * 這兩個請求不該讓使用者等：登出流程會 await 註銷（見 unregisterNativePush），
 * 而行動網路上沒有回應的連線可能掛住數十秒。
 */
const PUSH_REQUEST_TIMEOUT_MS = 4000;

/** best-effort 的 JSON POST；失敗一律吞掉，改以回傳值讓呼叫端知道成不成。 */
async function postJSON(url: string, body: unknown): Promise<boolean> {
  try {
    const response = await encryptedFetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
      signal: AbortSignal.timeout(PUSH_REQUEST_TIMEOUT_MS),
    });
    return response.ok;
  } catch {
    // 離線、逾時、伺服器暫時不可用：回 false，讓呼叫端保留「還沒註冊」的狀態。
    return false;
  }
}

/**
 * 把目前 token 依登入狀態同步到後端。
 *
 * 這是「登入後註冊、登出前註銷」的單一入口，被兩處呼叫：
 *   - registerToken()：FCM 剛給了 token（可能早於登入狀態揭曉）。
 *   - setNativePushLoggedIn()：登入狀態改變。
 * 兩邊都呼叫它，因此「token 先到」與「登入狀態先到」都不會漏。
 *
 * 註冊只在**成功**後才記成已註冊：離線、429、非 2xx 都不能當成功，否則同一個
 * session 之內不會再試，使用者會在毫無跡象的情況下整個 session 收不到推播。
 * 成功之後再把時間寫進 localStorage，讓下一頁不必重送（見檔頭第四點）。
 */
function syncRegistration(): void {
  if (!currentToken) return;
  if (loggedIn && !registeredForUser) {
    if (registerInFlight) return;
    const token = currentToken;
    // 同一支裝置、同一個 token、而且最近才註冊過：後端已經知道了，不必重送。
    // 這條路徑在「使用者翻頁」時每天都會走到，是這個模組最常被呼叫的分支。
    if (isRegisteredRecently(token)) {
      registeredForUser = true;
      return;
    }
    registerInFlight = (async () => {
      const ok = await postJSON(REGISTER_URL, { token, platform: 'android' });
      // 只有「成功」且「token 沒換、仍處於登入狀態」才算已註冊：逾時或失敗時
      // 保留 registeredForUser = false，下一次 syncRegistration（online／回到
      // 前景）會再試一次，而不是讓整個 session 靜默失去推播。
      if (ok && currentToken === token && loggedIn) {
        registeredForUser = true;
        writePushState({ token, registeredAt: Date.now() });
      }
    })().finally(() => {
      registerInFlight = null;
    });
    return;
  }
  if (!loggedIn && registeredForUser) {
    registeredForUser = false;
    const token = currentToken;
    void postJSON(UNREGISTER_URL, { token });
    // 本機仍留著 token（FCM 下次給的還是同一個），但把「已註冊」標記清掉：
    // 下一個登入的使用者必須重新註冊，否則新帳號收不到推播，而舊帳號仍佔著
    // 這支裝置的 token。
    writePushState({ token, registeredAt: 0 });
  }
}

/** FCM 給了（或輪換了）token。 */
function registerToken(token: string): void {
  currentToken = token;
  // 輪換時後端以 token 為主鍵 upsert；舊的失效 token 會在送出失敗時被清掉。
  // 在飛的舊註冊結果不適用於這個 token（syncRegistration 內有 token 比對）。
  registeredForUser = false;
  // 先寫進本機：後臺等「沒有初始化推播」的頁面在登出時要靠這份紀錄找到 token
  // （見 unregisterNativePush）。同一個 token 要保留原本的 registeredAt，
  // 否則每次冷啟動都會重送一次註冊。
  const state = readPushState();
  const registeredAt = state?.token === token ? state.registeredAt : 0;
  writePushState({ token, registeredAt });
  syncRegistration();
}

/**
 * 初始化 Android 推播：請求權限、向 FCM 註冊、掛上事件監聽。
 *
 * 冪等：重複呼叫只會生效一次。非 Android 原生平台直接回傳。
 */
export async function initNativePush(): Promise<void> {
  if (!isAndroidNative() || initialized) return;
  initialized = true;

  // 註冊成功：取得 token 並依登入狀態同步到後端。
  void PushNotifications.addListener('registration', (token) => registerToken(token.value));
  // 註冊失敗：只記錄，不重試（下一頁或下次啟動會再試）。
  void PushNotifications.addListener('registrationError', (error) => {
    console.warn('[push] 推播註冊失敗:', error.error);
  });
  // 前景收到推播：這裡不做額外處理，但**不是**因為系統會代顯示 ——
  // FCM 的 notification payload 在 App 前景時走 onMessageReceived，系統不會
  // 代顯示，要由 @capacitor/push-notifications 自己發一則。那件事由
  // capacitor.config.ts 的 PushNotifications.presentationOptions 決定
  // （有 alert/banner/list 才會發）；這裡留一個空監聽器是為了讓前景狀態
  // 也走同一條 listener 路徑，而不是漏掉事件。
  void PushNotifications.addListener('pushNotificationReceived', () => undefined);
  // 使用者點通知：導向站內通知頁（後端在 data.url 帶了路徑）。
  void PushNotifications.addListener('pushNotificationActionPerformed', (action) => {
    const url = action.notification?.data?.url;
    window.location.href = safeInternalPath(url);
  });

  // 網路恢復或回到前景時補一次同步：註冊若因為離線而失敗，這是使用者唯一
  // 不需要重開 App 就能恢復的機會。
  window.addEventListener('online', () => syncRegistration());
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') syncRegistration();
  });

  try {
    const permission = await PushNotifications.requestPermissions();
    if (permission.receive !== 'granted') {
      // Android 13+ 的 POST_NOTIFICATIONS 被拒時不會再跳視窗（第二次以後系統
      // 直接回 denied）。這裡只記錄：目前沒有 UI 可以顯示這個狀態。
      console.info('[push] 通知權限未授予，推播不會顯示。');
      return;
    }
    await PushNotifications.register();
  } catch (error) {
    console.warn('[push] 推播初始化失敗:', error);
  }
}

/**
 * 把推播 data.url 轉成本站內的路徑。
 *
 * 後端目前固定送 /forum/notifications，但這個函式的目的正是「不要離開本站」，
 * 而 `startsWith('/')` 擋不住 protocol-relative URL（`//evil.com/x` 也符合）。
 * 因此用 URL 解析後比對 origin，不同源一律退回通知頁。
 */
function safeInternalPath(url: unknown): string {
  if (typeof url !== 'string' || url === '') return '/forum/notifications';
  try {
    const resolved = new URL(url, window.location.href);
    if (resolved.origin !== window.location.origin) return '/forum/notifications';
    return resolved.pathname + resolved.search + resolved.hash;
  } catch {
    return '/forum/notifications';
  }
}

/**
 * 依登入狀態同步推播 token 的歸屬。
 *
 * 由 shell 的 useAuth 在 /api/check 回來後呼叫：登入後註冊、登出後註銷。
 * 冪等，且對非 Android 平台 no-op。
 */
export function setNativePushLoggedIn(next: boolean): void {
  if (!isAndroidNative()) return;
  if (loggedIn === next) return;
  loggedIn = next;
  syncRegistration();
}

/**
 * 登出前把目前 token 從後端註銷。
 *
 * 必須在使用 session 還有效時呼叫（註銷端點掛在 requireLogin 之後）。best-effort：
 * 失敗不阻擋登出，逾時由 postJSON 的 4 秒上限保證不會卡住登出流程。
 *
 * 會先等任何在飛的註冊結束：否則那個註冊會在註銷**之後**才寫入，讓這支裝置
 * 在登出後仍掛在該帳號底下，繼續收到推播。
 *
 * currentToken 為 null 時改讀 localStorage：後臺頁面不初始化推播（它是另一份
 * 文件，模組狀態從零開始），若不在這裡回退，從後臺登出就會把 token 留在伺服器
 * 上 —— 那支裝置會繼續收到前一位使用者的通知。
 */
export async function unregisterNativePush(): Promise<void> {
  if (!isAndroidNative()) return;
  if (registerInFlight) {
    try {
      await registerInFlight;
    } catch {
      // postJSON 已經吞掉所有例外，這裡只是防禦。
    }
  }
  const state = readPushState();
  const token = currentToken ?? state?.token ?? null;
  if (!token) return;
  registeredForUser = false;
  // 無論這次成不成功都清掉「已註冊」標記：成功是因為伺服器那一列已經刪掉；
  // 失敗是因為下一次登入必須重新註冊（否則使用者會在毫無跡象的情況下整個
  // session 收不到推播）。
  writePushState({ token, registeredAt: 0 });
  await postJSON(UNREGISTER_URL, { token });
}

/** 目前是否是支援推播的 Android 原生環境（供 UI 判斷是否顯示相關控制）。 */
export function isNativePushSupported(): boolean {
  return isAndroidNative();
}
