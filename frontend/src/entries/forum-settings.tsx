/*
 * 入口：設定（/forum/settings）
 *
 * 見 src/entries/forum.tsx 的 StrictMode 說明。
 */

import { createRoot } from 'react-dom/client';

import { I18nProvider } from '../i18n';

import { SettingsPage } from '../forum/SettingsPage';

const root = document.getElementById('root');
if (!root) throw new Error('[FORUM] /forum/settings 缺少 #root 掛載點。');

createRoot(root).render(
  <I18nProvider>
    <SettingsPage />
  </I18nProvider>,
);
