/*
 * 搜尋頁（/forum/search）
 *
 * 搜尋從首頁的「第二種內容來源」拆出來成為獨立一頁：頂部是固定的返回鍵與
 * 搜尋框，沒有關鍵字時顯示引導與熱門話題，送出後才換成結果列表。首頁的
 * 搜尋框、個人頁的放大鏡與底部導覽的搜尋分頁都連到這裡，`?q=` 同步讓結果
 * 可以被分享或加書籤。
 *
 * 資料狀態仍由 useSearch 負責（分頁、429 重試、引擎降級），本檔只把狀態
 * 組裝成頁面；貼文卡沿用 PostCard，因此按讚、收藏、轉發、留言、檢舉、
 * 編輯與刪除都與首頁一致。
 *
 * 視覺沿用 Threads 的單欄版面與 transitions.dev 的動效語言：頂部與結果卡片
 * 以 stagger 上浮去模糊、骨架脈動、操作結果以底部 toast 彈出；全部包在
 * prefers-reduced-motion 的停用規則裡（見 forum-search.html）。
 */

import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type FormEvent,
  type KeyboardEvent,
  type MouseEvent,
} from 'react';

import { LoginRequiredError, errorMessage, formatNumber, goToLogin, requestJSON } from '../core';
import { msg, tr, t, usePageTitle, type Message } from '../i18n';
import type { ForumPost, TrendingResponse, TrendingTag } from '../types';
import { ForumGlyph, SearchGlyph } from '../icons';
import { PostCard } from './PostCard';
import { BottomNav, ForumNav, ForumShell, InstallHint, useAuth, usePwaInstall } from './shell';
import { useComments } from './useComments';
import {
  updateForumPost,
  toggleBookmark,
  toggleLike,
  toggleRepost,
  type PostImageChange,
} from './useFeed';
import { useFollow } from './useFollow';
import { useMediaTokenRelease } from './useMediaTokenRelease';
import { useReport } from './useReport';
import { useSearch, searchStatusText } from './useSearch';

const PRELOAD_DISTANCE = '800px';

function authLabels(): { loggedIn: string; loggedOut: string; error: string } {
  return {
    loggedIn: t('auth.feedLoggedIn'),
    loggedOut: t('auth.feedLoggedOut'),
    error: t('auth.statusUnknown'),
  };
}

export function SearchPage() {
  usePageTitle('title.search');

  const auth = useAuth();
  const install = usePwaInstall();
  const canInteract = auth.phase === 'ready' && auth.loggedIn;

  /* 操作結果（已收藏、已刪除、失敗…）以底部 toast 顯示，3.6 秒後自動收合；
     連續觸發時計時器會因 toast 物件換新而重新起算。 */
  const [toast, setToast] = useState<{ message: Message | string; isError: boolean } | null>(null);
  const showOk = useCallback((message: Message | string) => setToast({ message, isError: false }), []);
  const showFail = useCallback((message: Message | string) => setToast({ message, isError: true }), []);
  useEffect(() => {
    if (toast === null) return;
    const timer = setTimeout(() => setToast(null), 3600);
    return () => clearTimeout(timer);
  }, [toast]);

  const search = useSearch();
  const searching = search.state.phase !== 'idle';
  const [keyword, setKeyword] = useState('');
  const [trending, setTrending] = useState<TrendingTag[]>([]);
  const inputRef = useRef<HTMLInputElement>(null);

  /* 熱門話題是空白狀態的引導內容；失敗時安靜隱藏，不影響搜尋本身。 */
  useEffect(() => {
    let active = true;
    void (async () => {
      try {
        const data = await requestJSON<TrendingResponse>('/api/forum/trending', {
          fallback: t('feed.trendingTitle'),
        });
        if (active) setTrending(Array.isArray(data?.items) ? data.items : []);
      } catch {
        /* 附加內容，失敗時不顯示。 */
      }
    })();
    return () => {
      active = false;
    };
  }, []);

  /* 網址帶 ?q= 進站：直接顯示該關鍵字的結果，讓搜尋頁可以被分享與重新整理。 */
  useEffect(() => {
    const initial = new URLSearchParams(window.location.search).get('q');
    if (initial && initial.trim() !== '') {
      const trimmed = initial.trim();
      setKeyword(trimmed);
      search.submit(trimmed);
    }
    // 僅在掛載時執行一次：search.submit 參考穩定，放進依賴反而會在每次 render 重跑。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const runSearch = useCallback(
    (term: string) => {
      const next = term.trim();
      setKeyword(next);
      search.submit(next);
      const url = new URL(window.location.href);
      if (next === '') url.searchParams.delete('q');
      else url.searchParams.set('q', next);
      window.history.replaceState(null, '', url);
    },
    [search],
  );

  const handleSubmit = useCallback(
    (event: FormEvent<HTMLFormElement>) => {
      event.preventDefault();
      runSearch(keyword);
    },
    [keyword, runSearch],
  );

  const clearKeyword = useCallback(() => {
    setKeyword('');
    search.submit('');
    const url = new URL(window.location.href);
    url.searchParams.delete('q');
    window.history.replaceState(null, '', url);
    inputRef.current?.focus();
  }, [search]);

  const handleInputKeyDown = useCallback(
    (event: KeyboardEvent<HTMLInputElement>) => {
      if (event.key === 'Escape' && (keyword !== '' || searching)) {
        event.preventDefault();
        clearKeyword();
      }
    },
    [clearKeyword, keyword, searching],
  );

  /* 熱門話題是 <a>（可中間鍵／右鍵開新分頁）；一般左鍵點擊改走頁內搜尋，
     避免整頁重新載入。 */
  const handleTrendingClick = useCallback(
    (event: MouseEvent<HTMLAnchorElement>, tag: string) => {
      if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
      event.preventDefault();
      runSearch('#' + tag);
      window.scrollTo({ top: 0, behavior: 'smooth' });
    },
    [runSearch],
  );

  /*
   * 追蹤清單只在登入後載入：GET /api/forum/follows 掛在 requireLogin 後面，
   * 未登入時 requestJSON 會把 303 判成 LoginRequiredError 而把整頁導走。
   */
  const follow = useFollow({ autoLoad: canInteract });

  const findItem = useCallback(
    (postId: number) => search.state.items.find((item) => item.id === postId),
    [search.state.items],
  );

  const comments = useComments({
    onPosted: (postId) => {
      const post = findItem(postId);
      search.patch(postId, { commentCount: (post?.commentCount || 0) + 1 });
    },
    onError: showFail,
  });

  const report = useReport({ onSent: showOk, onError: showFail });

  const commentItems = useMemo(
    () => Object.values(comments.states).flatMap((state) => [...state.items, ...state.local]),
    [comments.states],
  );
  useMediaTokenRelease(search.state.items, commentItems);

  const handleLike = useCallback(
    (post: ForumPost) => {
      void (async () => {
        try {
          const result = await toggleLike(post.id);
          search.patch(post.id, { liked: result.liked, likeCount: result.count });
        } catch (error) {
          if (error instanceof LoginRequiredError) {
            goToLogin();
            return;
          }
          showFail(errorMessage(error, tr(msg('feed.likeFailed'))));
        }
      })();
    },
    [search, showFail],
  );

  const handleBookmark = useCallback(
    (post: ForumPost) => {
      void (async () => {
        try {
          const bookmarked = await toggleBookmark(post.id);
          search.patch(post.id, { bookmarked });
        } catch (error) {
          if (error instanceof LoginRequiredError) {
            goToLogin();
            return;
          }
          showFail(errorMessage(error, tr(msg('error.fallbackBookmark'))));
        }
      })();
    },
    [search, showFail],
  );

  const handleRepost = useCallback(
    async (post: ForumPost) => {
      try {
        const result = await toggleRepost(post.id);
        search.patch(post.id, { reposted: result.reposted, repostCount: result.count });
      } catch (error) {
        if (error instanceof LoginRequiredError) {
          goToLogin();
          return;
        }
        showFail(errorMessage(error, tr(msg('error.fallbackRepost'))));
      }
    },
    [search, showFail],
  );

  const handleDelete = useCallback(
    async (post: ForumPost) => {
      try {
        await requestJSON(`/api/forum/posts/${post.id}`, {
          method: 'DELETE',
          fallback: tr(msg('posts.deleteFailed')),
        });
        search.remove(post.id);
        showOk(msg('posts.deleted'));
      } catch (error) {
        if (error instanceof LoginRequiredError) {
          goToLogin();
          return;
        }
        showFail(errorMessage(error, tr(msg('posts.deleteFailed'))));
      }
    },
    [search, showFail, showOk],
  );

  const handleUpdate = useCallback(
    async (post: ForumPost, content: string, imageChange?: PostImageChange) => {
      try {
        const patch = await updateForumPost(post.id, content, imageChange);
        search.patch(post.id, patch);
        showOk(msg('posts.edited'));
      } catch (error) {
        if (error instanceof LoginRequiredError) {
          goToLogin();
          throw error;
        }
        showFail(errorMessage(error, tr(msg('posts.editFailed'))));
        // 丟回去讓 PostCard 保留編輯框（理由見 PostCard 的 onUpdate 契約）。
        throw error;
      }
    },
    [search, showFail, showOk],
  );

  /* 無限載入：只有搜尋結果存在時 sentinel 才會掛上，因此搜尋狀態一變就重建
     觀察器；loadMore 是 useCallback，可以安全放進依賴。 */
  const sentinelRef = useRef<HTMLDivElement>(null);
  const loadMoreSearch = search.loadMore;
  useEffect(() => {
    const node = sentinelRef.current;
    if (!node) return;
    const observer = new IntersectionObserver(
      (entries) => {
        if (!entries[0]?.isIntersecting) return;
        loadMoreSearch();
      },
      { rootMargin: PRELOAD_DISTANCE },
    );
    observer.observe(node);
    return () => observer.disconnect();
  }, [loadMoreSearch, searching]);

  const renderPost = (post: ForumPost) => (
    <PostCard
      key={post.id}
      post={post}
      canInteract={canInteract}
      comments={comments}
      report={report}
      follow={follow}
      onLike={handleLike}
      onBookmark={handleBookmark}
      onRepost={handleRepost}
      onDelete={handleDelete}
      onUpdate={handleUpdate}
      onRequireLogin={goToLogin}
    />
  );

  return (
    <ForumShell className="forum-search-shell">
      <ForumNav
        auth={auth}
        labels={authLabels()}
        loginReturn="/forum/search"
        install={install}
        showSearchLink={false}
      />

      <main className="forum-main search-main search-page" id="main">
        <h1 className="sr-only">{t('bottomNav.search')}</h1>

        <header className="search-topbar">
          <a
            className="search-back"
            href="/forum"
            aria-label={t('common.backToHome')}
            title={t('common.backToHome')}
          >
            <ForumGlyph name="arrow_back" />
          </a>
          <form className="search-bar search-bar--page" role="search" onSubmit={handleSubmit}>
            <div className="search-field search-field--page">
              <SearchGlyph className="search-field__icon" />
              <input
                ref={inputRef}
                className="search-input search-input--page"
                type="search"
                name="q"
                value={keyword}
                maxLength={100}
                placeholder={t('feed.searchPlaceholder')}
                aria-label={t('feed.searchAriaLabel')}
                autoComplete="off"
                enterKeyHint="search"
                onChange={(event) => setKeyword(event.target.value)}
                onKeyDown={handleInputKeyDown}
              />
              {keyword !== '' ? (
                <button
                  className="search-clear"
                  type="button"
                  onClick={clearKeyword}
                  aria-label={t('search.clear')}
                  title={t('search.clear')}
                >
                  <ForumGlyph name="close" />
                </button>
              ) : null}
              <button className="search-go search-go--page" type="submit">
                {t('common.search')}
              </button>
            </div>
          </form>
        </header>

        {searching ? (
          <p className="status search-status" role="status" aria-live="polite">
            {searchStatusText(search.state)}
          </p>
        ) : null}

        {!searching ? (
          <section className="search-idle" aria-labelledby="search-idle-title">
            <div className="search-idle__hero">
              <span className="search-idle__icon" aria-hidden="true">
                <SearchGlyph />
              </span>
              <h2 id="search-idle-title">{t('search.idleTitle')}</h2>
              <p>{t('search.idleHint')}</p>
            </div>
            {trending.length > 0 ? (
              <section className="trending-card search-trending" aria-label={t('feed.trendingTitle')}>
                <h2 className="trending-card__title">{t('feed.trendingTitle')}</h2>
                <ol className="trending-list">
                  {trending.map((item, index) => (
                    <li key={item.tag}>
                      <a
                        className="trending-item"
                        href={`/forum/search?q=${encodeURIComponent('#' + item.tag)}`}
                        onClick={(event) => handleTrendingClick(event, item.tag)}
                      >
                        <span className="trending-item__rank" aria-hidden="true">
                          {index + 1}
                        </span>
                        <span className="trending-item__body">
                          <span className="trending-item__tag">#{item.tag}</span>
                          <span className="trending-item__count">{formatNumber(item.count)}</span>
                        </span>
                      </a>
                    </li>
                  ))}
                </ol>
              </section>
            ) : null}
          </section>
        ) : (
          <section className="feed search-results" aria-label={t('feed.searchResultsLabel')}>
            {search.state.phase === 'loading' ? (
              <div className="feed-skeleton" role="status" aria-label={t('feed.searching')}>
                <span className="sr-only">{t('feed.searching')}</span>
                {[0, 1, 2].map((item) => (
                  <div className="skeleton-card" key={item} aria-hidden="true">
                    <span className="skeleton-card__avatar" />
                    <span className="skeleton-card__lines">
                      <span />
                      <span />
                      <span />
                    </span>
                  </div>
                ))}
              </div>
            ) : null}

            {search.state.phase === 'failed' ? (
              <div className="empty search-empty">
                <p>{t('feed.searchFailed')}</p>
                <button
                  className="search-retry"
                  type="button"
                  onClick={() => search.submit(search.state.query)}
                >
                  {t('common.refresh')}
                </button>
              </div>
            ) : null}

            {search.state.phase === 'ready' && search.state.items.length === 0 ? (
              <div className="empty search-empty">
                <p>{t('feed.searchNoResults', { query: search.state.query })}</p>
                <button className="search-retry" type="button" onClick={clearKeyword}>
                  {t('search.clear')}
                </button>
              </div>
            ) : null}

            {search.state.items.map(renderPost)}

            <div className="feed-status" ref={sentinelRef} role="status" aria-live="polite">
              {search.state.phase === 'ready' && search.state.items.length < search.state.total
                ? tr(search.state.status)
                : null}
            </div>
          </section>
        )}
      </main>

      {toast !== null ? (
        <div
          className={`search-toast${toast.isError ? ' search-toast--error' : ''}`}
          role="status"
          aria-live="polite"
        >
          {tr(toast.message)}
        </div>
      ) : null}

      <BottomNav active="search" loggedIn={canInteract} />

      <footer>
        <a href="/forum">{t('common.backToForumHome')}</a>
      </footer>
      <InstallHint hint={install.hint} />
    </ForumShell>
  );
}
