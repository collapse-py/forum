/*
 * 入口：搜尋（/forum/search）
 *
 * 見 src/entries/forum.tsx 的 StrictMode 說明。
 */

import { createRoot } from 'react-dom/client';

import { I18nProvider } from '../i18n';

import { SearchPage } from '../forum/SearchPage';

const root = document.getElementById('root');
if (!root) throw new Error('[FORUM] /forum/search 缺少 #root 掛載點。');

createRoot(root).render(
  <I18nProvider>
    <SearchPage />
  </I18nProvider>,
);
