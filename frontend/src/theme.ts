/*
 * 主題偏好（src/theme.ts）
 *
 * 三態：light / dark / system。實際套用到 <html data-theme="..."> 的是解析後的
 * 結果（system 依 prefers-color-scheme 決定），CSS 只需認 data-theme 兩種值。
 * 偏好存 localStorage；隱私模式下存取會拋錯，因此一律包 try/catch。
 */

export type ThemePreference = 'light' | 'dark' | 'system';
export type ResolvedTheme = 'light' | 'dark';

const STORAGE_KEY = 'forum:theme';
const DARK_QUERY = '(prefers-color-scheme: dark)';

let listening = false;

export function getThemePreference(): ThemePreference {
  try {
    const value = window.localStorage.getItem(STORAGE_KEY);
    if (value === 'light' || value === 'dark' || value === 'system') return value;
  } catch {
    /* 無法讀取時退回跟隨系統。 */
  }
  return 'system';
}

function resolveTheme(preference: ThemePreference): ResolvedTheme {
  if (preference === 'light' || preference === 'dark') return preference;
  try {
    return window.matchMedia(DARK_QUERY).matches ? 'dark' : 'light';
  } catch {
    return 'light';
  }
}

export function applyTheme(preference: ThemePreference): void {
  document.documentElement.dataset.theme = resolveTheme(preference);
}

export function setThemePreference(preference: ThemePreference): void {
  try {
    window.localStorage.setItem(STORAGE_KEY, preference);
  } catch {
    /* 隱私模式：仍套用本次選擇，只是下次不記得。 */
  }
  applyTheme(preference);
}

export function initTheme(): void {
  applyTheme(getThemePreference());
  if (listening) return;
  listening = true;
  try {
    window.matchMedia(DARK_QUERY).addEventListener('change', () => {
      if (getThemePreference() === 'system') applyTheme('system');
    });
  } catch {
    /* 舊引擎沒有 addEventListener：主題仍可在手動切換時更新。 */
  }
}
