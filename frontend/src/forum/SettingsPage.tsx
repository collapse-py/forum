/*
 * 設定頁（/forum/settings）
 *
 * 版面參考 Threads 的設定清單：上方是帳號摘要，中間以「帳號 / 偏好設定 / 管理」
 * 分組，每一列都是實際可用的入口，最下方是登出。沒有後端資料的項目（洞察報告、
 * 已說讚、典藏、多帳號切換）刻意不放，避免做出點了沒有反應的假入口。
 *
 * 主題與語言直接寫回既有的裝置偏好：主題走 src/theme.ts 的 localStorage，
 * 語言走 i18n 的 setLocale（會同步 cookie）。兩者都不需要額外 API。
 */

import { useCallback, useEffect, useMemo, useState } from 'react';

import {
  LoginRequiredError,
  errorText,
  formatDate,
  formatNumber,
  goToLogin,
  logout,
  readJSONObject,
  requestJSON,
} from '../core';
import { encryptedFetch } from '../api/crypto';
import type { ForumProfile, ForumProfileStats } from '../types';
import { ForumGlyph } from '../icons';
import { msg, tr, t, useI18n, usePageTitle, type LocaleCode, type Message } from '../i18n';
import { unregisterNativePush } from '../native/push';
import { getThemePreference, setThemePreference, type ThemePreference } from '../theme';
import { ForumAvatar } from './ForumAvatar';
import { BottomNav, ForumNav, ForumShell, usePwaInstall, type AuthState } from './shell';
import { useMediaTokenRelease } from './useMediaTokenRelease';

declare const __FORUM_FRONTEND_VERSION__: string;

type Phase = 'checking' | 'anonymous' | 'ready' | 'error';

function authLabels(): { loggedIn: string; loggedOut: string; error: string } {
  return {
    loggedIn: t('auth.profileLoggedIn'),
    loggedOut: t('auth.profileLoggedOut'),
    error: t('auth.statusUnknown'),
  };
}

export function SettingsPage() {
  usePageTitle('title.settings');

  const install = usePwaInstall();
  const { locale, locales, setLocale } = useI18n();

  const [phase, setPhase] = useState<Phase>('checking');
  const [nickname, setNickname] = useState('');
  const [bio, setBio] = useState('');
  const [avatarUrl, setAvatarUrl] = useState('');
  const [stats, setStats] = useState<ForumProfileStats | null>(null);
  const [isAdmin, setIsAdmin] = useState(false);
  const [themePref, setThemePref] = useState<ThemePreference>(() => getThemePreference());
  const [localeBusy, setLocaleBusy] = useState(false);
  const [loggingOut, setLoggingOut] = useState(false);
  const [errorMessage, setErrorMessage] = useState<Message | string | null>(null);

  const loggedIn = phase === 'ready';
  const navAuth: AuthState =
    phase === 'ready'
      ? { phase: 'ready', loggedIn: true }
      : phase === 'checking'
        ? { phase: 'checking', loggedIn: false }
        : { phase: 'error', loggedIn: false };

  const avatarSource = useMemo(() => [avatarUrl], [avatarUrl]);
  useMediaTokenRelease(avatarSource);

  const load = useCallback(async () => {
    setErrorMessage(null);
    try {
      const check = await readJSONObject(await encryptedFetch('/api/check'));
      if (!check.ok) {
        setPhase('anonymous');
        return;
      }
      setIsAdmin(check.isAdmin === true);

      const statsRequest = requestJSON<ForumProfileStats>('/api/forum/profile/stats', {
        fallback: t('profile.statsFailed'),
      }).catch((error: unknown) => {
        if (error instanceof LoginRequiredError) throw error;
        return null;
      });
      const [profile, statsResult] = await Promise.all([
        requestJSON<ForumProfile>('/api/forum/profile', { fallback: t('error.fallbackProfile') }),
        statsRequest,
      ]);

      setNickname(profile.nickname ?? '');
      setBio(profile.bio ?? '');
      setAvatarUrl(profile.avatarUrl ?? '');
      setStats(statsResult);
      setPhase('ready');
    } catch (error) {
      if (error instanceof LoginRequiredError) {
        goToLogin();
        return;
      }
      setErrorMessage(errorText(error, msg('common.loadFailed')));
      setPhase('error');
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const chooseTheme = (next: ThemePreference) => {
    setThemePreference(next);
    setThemePref(next);
  };

  const handleLocale = async (next: LocaleCode) => {
    if (next === locale) return;
    setLocaleBusy(true);
    try {
      await setLocale(next);
    } finally {
      setLocaleBusy(false);
    }
  };

  const handleLogout = useCallback(() => {
    if (loggingOut) return;
    setLoggingOut(true);
    void (async () => {
      try {
        await unregisterNativePush();
      } catch {
        /* 推播註銷失敗不應阻止登出。 */
      }
      await logout();
    })();
  }, [loggingOut]);

  const displayName = nickname.trim() || t('profile.notSet');
  const publicKey = stats?.authorKey ?? '';
  const publicProfilePath = publicKey
    ? `/forum/others-profile?user=${encodeURIComponent(publicKey)}`
    : '';
  const joinedDate = stats?.joinedAt ? formatDate(stats.joinedAt) : null;
  const unread = stats?.unreadNotifications ?? 0;

  const themeOptions: { value: ThemePreference; label: string }[] = [
    { value: 'light', label: t('theme.light') },
    { value: 'dark', label: t('theme.dark') },
    { value: 'system', label: t('theme.system') },
  ];

  return (
    <ForumShell className="forum-settings-shell">
      <ForumNav auth={navAuth} labels={authLabels()} loginReturn="/forum/settings" install={install} />

      <main className="forum-main settings-main settings-page" id="main">
        <header className="settings-header">
          <a
            className="settings-back"
            href="/forum/profile"
            aria-label={t('profile.title')}
            title={t('profile.title')}
          >
            <ForumGlyph name="arrow_back" />
          </a>
          <h1 id="settings-title">{t('settings.title')}</h1>
        </header>

        {phase === 'checking' ? (
          <div className="settings-skeleton" role="status" aria-label={t('common.loading')}>
            <span className="settings-skeleton__account" aria-hidden="true" />
            <span className="settings-skeleton__title" aria-hidden="true" />
            <span className="settings-skeleton__row" aria-hidden="true" />
            <span className="settings-skeleton__row" aria-hidden="true" />
            <span className="settings-skeleton__row" aria-hidden="true" />
            <span className="settings-skeleton__row" aria-hidden="true" />
          </div>
        ) : null}

        {phase === 'anonymous' ? (
          <section className="settings-empty">
            <h2>{t('profile.title')}</h2>
            <p>{t('profile.loginPrompt')}</p>
            <a className="login-link" href="/auth/google?return=%2Fforum%2Fsettings">
              {t('auth.loginWithGoogle')}
            </a>
          </section>
        ) : null}

        {phase === 'error' ? (
          <section className="settings-empty">
            <p className="status error" role="status">
              {errorMessage === null ? null : tr(errorMessage)}
            </p>
            <button
              className="settings-retry"
              type="button"
              onClick={() => {
                setPhase('checking');
                void load();
              }}
            >
              {t('common.refresh')}
            </button>
          </section>
        ) : null}

        {phase === 'anonymous' || phase === 'ready' ? (
          <section className="settings-section" aria-labelledby="settings-admin-heading">
            <h2 className="settings-section__title" id="settings-admin-heading">
              {t('settings.adminSection')}
            </h2>
            <div className="settings-list">
              {isAdmin ? (
                <a className="settings-row" href="/admin">
                  <span className="settings-row__icon" aria-hidden="true">
                    <ForumGlyph name="settings" />
                  </span>
                  <span className="settings-row__label">{t('profile.actionAdmin')}</span>
                  <ForumGlyph name="chevron_right" className="settings-row__chevron" />
                </a>
              ) : null}
              <div className="settings-row settings-row--static">
                <span className="settings-row__icon" aria-hidden="true">
                  <ForumGlyph name="check_circle" />
                </span>
                <span className="settings-row__label">{t('settings.version')}</span>
                <span className="settings-row__value">{__FORUM_FRONTEND_VERSION__}</span>
              </div>
            </div>
          </section>
        ) : null}

        {phase === 'ready' ? (
          <>
            <section className="settings-account" aria-labelledby="settings-account-name">
              <ForumAvatar className="settings-account__avatar" url={avatarUrl} name={displayName} />
              <div className="settings-account__body">
                <h2 id="settings-account-name">{displayName}</h2>
                <p className="settings-account__bio">{bio.trim() || t('profile.notSetBio')}</p>
                {joinedDate ? (
                  <p className="settings-account__meta">
                    {t('profile.joinedAt', { date: joinedDate })}
                  </p>
                ) : null}
              </div>
            </section>

            <section className="settings-section" aria-labelledby="settings-account-heading">
              <h2 className="settings-section__title" id="settings-account-heading">
                {t('settings.account')}
              </h2>
              <div className="settings-list">
                <a className="settings-row" href="/forum/profile">
                  <span className="settings-row__icon" aria-hidden="true">
                    <ForumGlyph name="person" />
                  </span>
                  <span className="settings-row__label">{t('profile.editProfile')}</span>
                  <ForumGlyph name="chevron_right" className="settings-row__chevron" />
                </a>
                {publicKey ? (
                  <a className="settings-row" href={publicProfilePath}>
                    <span className="settings-row__icon" aria-hidden="true">
                      <ForumGlyph name="link" />
                    </span>
                    <span className="settings-row__label">{t('profile.actionPublicProfile')}</span>
                    <ForumGlyph name="chevron_right" className="settings-row__chevron" />
                  </a>
                ) : null}
                <a className="settings-row" href="/forum/notifications">
                  <span className="settings-row__icon" aria-hidden="true">
                    <ForumGlyph name="notifications" />
                  </span>
                  <span className="settings-row__label">{t('profile.actionNotifications')}</span>
                  {unread > 0 ? (
                    <span className="settings-row__badge">{formatNumber(unread)}</span>
                  ) : null}
                  <ForumGlyph name="chevron_right" className="settings-row__chevron" />
                </a>
                <a className="settings-row" href="/forum/bookmarks">
                  <span className="settings-row__icon" aria-hidden="true">
                    <ForumGlyph name="bookmark" />
                  </span>
                  <span className="settings-row__label">{t('profile.bookmarksEntry')}</span>
                  <ForumGlyph name="chevron_right" className="settings-row__chevron" />
                </a>
                <a className="settings-row" href="/forum/following">
                  <span className="settings-row__icon" aria-hidden="true">
                    <ForumGlyph name="group" />
                  </span>
                  <span className="settings-row__label">{t('profile.followingEntry')}</span>
                  <ForumGlyph name="chevron_right" className="settings-row__chevron" />
                </a>
              </div>
            </section>

            <section className="settings-section" aria-labelledby="settings-pref-heading">
              <h2 className="settings-section__title" id="settings-pref-heading">
                {t('settings.preferences')}
              </h2>
              <div className="settings-list">
                <div className="settings-panel-row">
                  <span className="settings-row__icon" aria-hidden="true">
                    <ForumGlyph name="contrast" />
                  </span>
                  <div className="settings-panel-row__body">
                    <span className="settings-row__label" id="settings-theme-label">
                      {t('theme.label')}
                    </span>
                    <div
                      className="settings-segmented"
                      role="group"
                      aria-labelledby="settings-theme-label"
                    >
                      {themeOptions.map((option) => (
                        <button
                          key={option.value}
                          className={`settings-segmented__item${themePref === option.value ? ' is-active' : ''}`}
                          type="button"
                          aria-pressed={themePref === option.value}
                          onClick={() => chooseTheme(option.value)}
                        >
                          {option.label}
                        </button>
                      ))}
                    </div>
                  </div>
                </div>

                <label className="settings-panel-row" htmlFor="settings-language">
                  <span className="settings-row__icon" aria-hidden="true">
                    <ForumGlyph name="translate" />
                  </span>
                  <span className="settings-panel-row__body settings-panel-row__body--inline">
                    <span className="settings-row__label">{t('settings.language')}</span>
                    <select
                      id="settings-language"
                      className="settings-select"
                      value={locale}
                      disabled={localeBusy}
                      onChange={(event) => void handleLocale(event.target.value as LocaleCode)}
                    >
                      {locales.map((item) => (
                        <option key={item.code} value={item.code}>
                          {item.nativeName}
                        </option>
                      ))}
                    </select>
                  </span>
                </label>
              </div>
            </section>

            <div className="settings-logout-wrap">
              <button
                className="settings-logout"
                type="button"
                onClick={handleLogout}
                disabled={loggingOut}
              >
                <ForumGlyph name="logout" />
                <span>{loggingOut ? t('common.loading') : t('auth.logout')}</span>
              </button>
            </div>
          </>
        ) : null}
      </main>

      <BottomNav active="profile" loggedIn={loggedIn} />
    </ForumShell>
  );
}
