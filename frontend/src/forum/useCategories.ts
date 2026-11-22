/*
 * 分類清單（src/forum/useCategories.ts）
 *
 * 一份每個頁面都會用到的靜態維度：首頁的膠囊列、發文頁的選單、貼文卡的編輯表單。
 *
 * 為什麼是模組層快照而不是每次掛載都抓：分類一個月也不會變動幾次，而它出現在
 * 三個地方、每個地方都可能在同一次瀏覽裡被建立（首頁 → 新增 → 回首頁）。讓每頁
 * 各抓一次的代價是「同一份清單在三個請求裡回來」，而它的內容完全相同。
 *
 * 這裡刻意**不**在背景定時更新：分類不是會過期的資料，而「分類改名了但這個分頁
 * 還是舊名字」的修法是一次重新載入，不是一個輪詢。
 *
 * 失敗時回傳 items: [] 而不是把整頁導向錯誤：分類是裝飾性的維度（膠囊列少幾顆、
 * 選單只剩「未分類」），而首頁的動態本身與它無關 —— 讓一個輔助查詢把整個頁面
 * 拉掉，是這個專案在別處也避開的形狀（見 useFollow 的 autoLoad 說明）。
 */

import { useCallback, useEffect, useState } from 'react';

import { errorMessage, requestJSON } from '../core';
import { msg, tr, type Message } from '../i18n';
import type { ForumCategory, ItemsResponse } from '../types';

export type CategoriesPhase = 'idle' | 'loading' | 'ready' | 'failed';

export interface CategoriesState {
  phase: CategoriesPhase;
  items: ForumCategory[];
  /** 失敗訊息（Message，切換語言後會重新翻譯）。 */
  error: Message | null;
}

/*
 * 模組層快照。
 *
 * 與 notificationStream 的未讀數快照同一種做法：同一次瀏覽裡，不論多少人同時
 * 需要這份清單，只會有一個請求在飛；回來之後所有呼叫端共用同一份結果。
 */
let cache: ForumCategory[] | null = null;
let pending: Promise<ForumCategory[]> | null = null;

/**
 * 取得分類清單（有快照就直接回快照）。
 *
 * force=true 會重抓並覆寫快照。目前只有「分類剛被改過」這種情況需要它，而這個
 * 版本沒有分類的後台（改名要等下一階段），因此它現在唯一的呼叫者是 reload()。
 */
export function fetchForumCategories(force = false): Promise<ForumCategory[]> {
  if (!force && cache) return Promise.resolve(cache);
  if (!force && pending) return pending;
  pending = requestJSON<ItemsResponse<ForumCategory>>('/api/forum/categories', {
    fallback: tr(msg('category.loadFailed')),
  })
    .then((data) => {
      const items = Array.isArray(data?.items) ? data.items : [];
      cache = items;
      pending = null;
      return items;
    })
    .catch((error: unknown) => {
      // 失敗不寫進快照：下一次呼叫應該再試一次，而不是把這次失敗快取成
      // 「這個站沒有分類」。
      pending = null;
      throw error;
    });
  return pending;
}

export interface CategoriesController extends CategoriesState {
  /** 丟掉快照並重抓。 */
  reload: () => void;
}

export function useCategories(): CategoriesController {
  const [state, setState] = useState<CategoriesState>(() =>
    cache ? { phase: 'ready', items: cache, error: null } : { phase: 'idle', items: [], error: null },
  );

  const load = useCallback((force: boolean) => {
    setState((current) => ({ ...current, phase: 'loading', error: null }));
    void fetchForumCategories(force)
      .then((items) => {
        setState({ phase: 'ready', items, error: null });
      })
      .catch((error: unknown) => {
        setState({ phase: 'failed', items: [], error: msg('category.loadFailed') });
        void errorMessage(error, tr(msg('category.loadFailed')));
      });
  }, []);

  const reload = useCallback(() => load(true), [load]);

  useEffect(() => {
    if (cache) return;
    load(false);
  }, [load]);

  return { ...state, reload };
}