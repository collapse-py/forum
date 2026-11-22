/*
 * 論壇首頁（/forum）
 *
 * 職責：文章動態（向下捲動無限載入）、留言層展開與分頁、按讚、檢舉，
 * 以及貼文搜尋（關鍵字 → 以全文檢索取代動態列表）。
 *
 * 這裡沒有 fetch：資料狀態在 useFeed / useSearch / useComments / useReport，
 * 本檔只負責把狀態組裝成頁面。舊版同一支檔案同時是狀態機、事件代理與模板，
 * 一篇貼文的生命週期要跨四處閱讀才看得完。
 *
 * 動態與搜尋是同一頁的兩種「內容來源」，而不是兩個頁面：使用者搜尋完想
 * 回到動態只要清掉關鍵字，不必重新導向（也不必讓瀏覽器多存一份歷史狀態）。
 * 兩者的卡片同為 PostCard，因為後端保證搜尋結果與列表的欄位形狀一致
 * （見 httpapi/search.go 的說明）。
 *
 * 順帶修掉一個舊版的靜默失敗：舊版在這裡有 status 元素，卻只在
 * forum-new 與 forum-profile 的 HTML 裡存在；forum.html 沒有，所以
 * setStatus() 在首頁是 no-op —— 按讚、留言、檢舉的失敗訊息全被丟掉，
 * 使用者只會看到按鈕沒反應。現在首頁有一行真正的狀態列。
 */

import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from 'react';

import { LoginRequiredError, errorMessage, formatNumber, goToLogin, requestJSON } from '../core';
import { msg, tr, t, usePageTitle, type Message } from '../i18n';
import type { ForumPost } from '../types';
import { SearchGlyph } from '../icons';
import { AnnouncementBanner } from './AnnouncementBanner';
import { PostCard } from './PostCard';
import { BottomNav, ForumNav, ForumShell, InstallHint, useAuth, usePwaInstall } from './shell';
import { useComments } from './useComments';
import {
  updateForumPost,
  useFeed,
  toggleBookmark,
  toggleLike,
  type PostImageChange,
} from './useFeed';
import { useFollow } from './useFollow';
import { useCategories } from './useCategories';
import { useMediaTokenRelease } from './useMediaTokenRelease';
import { useReport } from './useReport';
import { useSearch, searchStatusText } from './useSearch';

const PAGE_SIZE = 25;
const PRELOAD_DISTANCE = '800px';

/*
 * 導覽列的登入狀態文字是函式而不是模組層常數：模組層的物件會在 import 時把
 * 當下的語言固定住，使用者切換語言後整個 session 都不會跟著換。
 * 這一頁與新增貼文頁、登入閘門各有一組不同的三句，因此是頁面自己的資料。
 */
function authLabels(): { loggedIn: string; loggedOut: string; error: string } {
  return {
    loggedIn: t('auth.feedLoggedIn'),
    loggedOut: t('auth.feedLoggedOut'),
    error: t('auth.statusUnknown'),
  };
}

export function FeedPage() {
  usePageTitle('title.forum');

  const auth = useAuth();
  const install = usePwaInstall();

  // message 存的是 Message（key+參數）或後端回的字串，render 時才用 tr() 解析。
  // 存字串的話切換語言後這一行會停在舊語言（見 runtime.ts 的「延後翻譯的訊息」）。
  const [status, setStatus] = useState<{ message: Message | string | null; isError: boolean }>({
    message: null,
    isError: false,
  });
  const setOk = useCallback((message: Message | string) => setStatus({ message, isError: false }), []);
  const setFail = useCallback((message: Message | string) => setStatus({ message, isError: true }), []);

  /*
   * 目前選的分類（slug）。空字串 = 全部。
   *
   * 初始值來自網址（?c=tech）：分類的膠囊列是「可以被分享的位置」，而使用者
   * 重新整理或從書籤進入時該看到同一區。用網址而不是元件狀態當唯一來源，
   * 也讓「按上一頁回到某一區」是瀏覽器本來就對的事。
   *
   * 變更時同步 history（replaceState 而不是 pushState）：每一區都是同一份動態
   * 的不同篩選，把它們塞進歷史紀錄會讓「按上一頁」變成「在分類之間來回跳」，
   * 而那不是使用者期望的返回。
   */
  const [categorySlug, setCategorySlug] = useState(() => new URLSearchParams(window.location.search).get('c') ?? '');
  const categories = useCategories();

  const selectCategory = useCallback(
    (slug: string) => {
      setCategorySlug(slug);
      const url = new URL(window.location.href);
      if (slug === '') url.searchParams.delete('c');
      else url.searchParams.set('c', slug);
      window.history.replaceState(null, '', url);
    },
    [],
  );

  const { state: feed, load: loadFeed, patch: patchFeedPost, remove: removeFeedPost, items: feedItems } = useFeed({
    pageSize: PAGE_SIZE,
    // 分類:'全部' 時不帶 endpoint（用 useFeed 的預設全站動態），選了某一區時
    // 才換成帶條件的端點。刻意傳 undefined 而不是空字串：空字串會被拼成
    // "?limit=25" 這種沒有路徑的請求。
    endpoint: categorySlug ? `/api/forum/posts?category=${encodeURIComponent(categorySlug)}` : undefined,
  });
  const search = useSearch();
  const canInteract = auth.phase === 'ready' && auth.loggedIn;

  /*
   * 追蹤清單在這一頁只讀一次，動態與搜尋結果共用同一個 controller。
   *
   * autoLoad 綁在 canInteract 上是必要的，不是最佳化：GET /api/forum/follows
   * 掛在 requireLogin 後面，未登入時回 303 轉址到登入頁，requestJSON 會把它
   * 判成 LoginRequiredError 而把整頁導走 —— 匿名訪客會連首頁都開不了。
   * auth 從 checking 翻成 ready+loggedIn 時這個 effect 會重跑並補上載入。
   */
  const follow = useFollow({ autoLoad: canInteract });

  /*
   * 搜尋結果與動態各有一份 patch。兩個都呼叫、各自略過不屬於自己的 ID，
   * 比「判斷目前在哪個模式再選一個」少一個會忘記更新分支的地方。
   */
  const patchPost = useCallback(
    (postId: number, update: Partial<ForumPost>) => {
      patchFeedPost(postId, update);
      search.patch(postId, update);
    },
    [patchFeedPost, search],
  );
  const removePost = useCallback(
    (postId: number) => {
      removeFeedPost(postId);
      search.remove(postId);
    },
    [removeFeedPost, search],
  );
  // 留言數要從「目前看得到的那份列表」找出該篇貼文；兩種模式都找一次。
  const findItem = useCallback(
    (postId: number) => feedItems.find((item) => item.id === postId) ?? search.state.items.find((item) => item.id === postId),
    [feedItems, search.state.items],
  );

  const comments = useComments({
    onPosted: (postId) => {
      const post = findItem(postId);
      patchPost(postId, { commentCount: (post?.commentCount || 0) + 1 });
    },
    onError: setFail,
  });

  const report = useReport({ onSent: setOk, onError: setFail });
  const { cancel: cancelReport } = report;

  /* --- 搜尋 --------------------------------------------------------------- */

  /*
   * 輸入框的值與「已送出的關鍵字」是兩個狀態：前者隨打隨變，後者決定畫面
   * 顯示哪一份結果。刻意不綁在一起 —— 綁在一起會讓使用者每打一個字就送出
   * 一次請求（每個字都產生一次全文檢索），而且中途打錯的字也會立刻影響畫面。
   */
  const [keyword, setKeyword] = useState('');
  const searching = search.state.phase !== 'idle';

  // 網址帶 ?q= 進站：讓搜尋結果可以被分享，也讓重新整理不會掉回動態。
  // 取代而不是新增歷史紀錄，否則按返回會被一堆搜尋步驟塞滿。
  useEffect(() => {
    const initial = new URLSearchParams(window.location.search).get('q');
    if (initial && initial.trim() !== '') {
      setKeyword(initial);
      search.submit(initial);
    }
    // 僅在掛載時執行一次：search.submit 依賴穩定，但把它放進依賴會讓這段
    // 在每次 useSearch 內部回圈時重跑，造成無限請求。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const handleSearch = useCallback(
    (event: FormEvent<HTMLFormElement>) => {
      event.preventDefault();
      const next = keyword.trim();
      search.submit(next);
      const url = new URL(window.location.href);
      if (next === '') url.searchParams.delete('q');
      else url.searchParams.set('q', next);
      window.history.replaceState(null, '', url);
    },
    [keyword, search],
  );

  const clearSearch = useCallback(() => {
    setKeyword('');
    search.submit('');
    const url = new URL(window.location.href);
    url.searchParams.delete('q');
    window.history.replaceState(null, '', url);
  }, [search]);

  /* --- 圖片 token 釋放 ---------------------------------------------------- */

  /*
   * 動態與搜尋結果的圖片都要納入：兩者是同一頁的內容，離開時一併釋放。
   * 實作見 useMediaTokenRelease（為什麼走 sendBeacon、為什麼只送一次）。
   *
   * 第三批是這一頁展開過的留言：每則留言的作者頭像來自 GET /comments 自己簽發
   * 的 token，與貼文那把不是同一把（見 useMediaTokenRelease 檔頭第 6 點）。
   * 少了它，首頁每展開一次留言就留下一把沒人刪的 key —— 而展開留言是這一頁
   * 最常見的操作，且完全不會有任何錯誤訊息。
   *
   * local（這個工作階段剛po出的留言）也要算：它們同樣帶著一把這次簽發的頭像
   * 網址，而不在分頁回傳的 items 裡（見 useComments 的兩個桶）。
   */
  const commentItems = useMemo(
    () => Object.values(comments.states).flatMap((state) => [...state.items, ...state.local]),
    [comments.states],
  );
  useMediaTokenRelease(feedItems, search.state.items, commentItems);

  /* --- 動作 --------------------------------------------------------------- */

  const handleLike = useCallback(
    (post: ForumPost) => {
      void (async () => {
        try {
          const result = await toggleLike(post.id);
          patchPost(post.id, { liked: result.liked, likeCount: result.count });
        } catch (error) {
          if (error instanceof LoginRequiredError) {
            goToLogin();
            return;
          }
          setFail(errorMessage(error, tr(msg('feed.likeFailed'))));
        }
      })();
    },
    [patchPost, setFail],
  );

  /*
   * 收藏／取消收藏。
   *
   * 與 handleLike 同一條路徑，但沒有「數量」要同步：收藏是私人的，後端不回
   * 收藏數（見 useFeed 的 toggleBookmark）。成功之後以伺服器確認的狀態 patch
   * 這一張卡，而不是本地翻轉 —— 連點兩下的合併結果只有後端知道。
   */
  const handleBookmark = useCallback(
    (post: ForumPost) => {
      void (async () => {
        try {
          const bookmarked = await toggleBookmark(post.id);
          patchPost(post.id, { bookmarked });
        } catch (error) {
          if (error instanceof LoginRequiredError) {
            goToLogin();
            return;
          }
          setFail(errorMessage(error, tr(msg('error.fallbackBookmark'))));
        }
      })();
    },
    [patchPost, setFail],
  );

  const handleDelete = useCallback(
    async (post: ForumPost) => {
      try {
        await requestJSON(`/api/forum/posts/${post.id}`, {
          method: 'DELETE',
          fallback: tr(msg('posts.deleteFailed')),
        });
        removePost(post.id);
        setOk(msg('posts.deleted'));
      } catch (error) {
        if (error instanceof LoginRequiredError) {
          goToLogin();
          return;
        }
        setFail(errorMessage(error, tr(msg('posts.deleteFailed'))));
      }
    },
    [removePost, setFail, setOk],
  );

  /*
   * 編輯自己的貼文之後就地換掉列表裡的那一份，而不是重新載入整頁：重新載入會
   * 把使用者捲回頂端，而他們剛剛只是改了一句話。edited 一併補上，否則改完
   * 之後「已編輯」標記要等到下一次載入才出現。
   */
  const handleUpdate = useCallback(
    async (post: ForumPost, content: string, imageChange?: PostImageChange) => {
      try {
        const patch = await updateForumPost(post.id, content, imageChange);
        /*
         * 整包套用而不是只挑 content：換圖與移除附圖時 imageUrl 也在 patch
         * 裡（見 useFeed 的 PostUpdatePatch），而漏掉它正是「編輯成功但畫面
         * 還是舊圖」那條路徑。
         */
        patchPost(post.id, patch);
        setOk(msg('posts.edited'));
      } catch (error) {
        if (error instanceof LoginRequiredError) {
          goToLogin();
          throw error;
        }
        setFail(errorMessage(error, tr(msg('posts.editFailed'))));
        // 丟回去：PostCard 靠它決定要不要保留編輯框（失敗就關掉，使用者剛
        // 打的字會消失）。這一行的作用與回報訊息並存，兩者都需要。
        throw error;
      }
    },
    [patchPost, setFail, setOk],
  );

  /* --- 預載 --------------------------------------------------------------- */

  /*
   * 同一個 sentinel 服務動態與搜尋兩種結果：IntersectionObserver 只認得
   * 「畫面底部」，不該關心底部是動態的第 3 頁還是搜尋的第 2 頁。要觸發哪一個
   * 由 searching 決定。
   *
   * 依賴刻意不放 searching 本身以外的狀態值：IntersectionObserver 重建一次
   * 成本很低，但每個關鍵字都重建會讓舊的 observer 在 disconnect 前觸發一次，
   * 導致送出兩個請求。
   *
   * **不能把 search 放進依賴**：它每次 render 都是新的物件字面量（見 useSearch
   * 的 return），因此依賴陣列每 render 都變，observer 每 render 都重建。
   * observer.observe() 會立刻回報一次「目前是否 intersecting」，所以只要
   * sentinel 還在 800px 預載區內（重新整理後瀏覽器把捲動位置回到短清單底部，
   * 正是這種情形），每一次重建就多送一頁 —— 載入讓清單變長、觸發 render、
   * 再重建、再送一頁，一路請求到最底。真正穩定的只有 loadMore（它是
   * useCallback），所以先取出來再放進依賴。
   *
   * **兩個分支都必須掛 sentinelRef**（見下方兩處 ref）。React 只會把 ref
   * 交給「當下掛著的那一個」節點，因此少了任何一邊，那一邊的期間就拿不到
   * 節點、effect 會直接 return、觀察器從未被建立 —— 症狀是那一種結果
   * 永遠停在第一頁。
   */
  const sentinelRef = useRef<HTMLDivElement>(null);
  const loadMoreSearch = search.loadMore;
  useEffect(() => {
    const node = sentinelRef.current;
    if (!node) return;
    const observer = new IntersectionObserver(
      (entries) => {
        if (!entries[0]?.isIntersecting) return;
        if (searching) loadMoreSearch();
        else loadFeed(false);
      },
      { rootMargin: PRELOAD_DISTANCE },
    );
    observer.observe(node);
    return () => observer.disconnect();
  }, [loadFeed, loadMoreSearch, searching]);

  const handleHome = useCallback(() => {
    window.scrollTo({ top: 0, behavior: 'smooth' });
    cancelReport();
    // 首頁鈕的語意是「回到動態的最新一頁」，因此連搜尋狀態一起清掉；
    // 否則按首頁會停在同一份搜尋結果上，看起來像沒反應。
    //
    // 分類同理：某一區的動態也是「動態的一個篩選」，而首頁鈕是使用者唯一
    // 隨手可得的「回到全部」入口（膠囊列的第一顆也可以，但它在捲動之後就不
    // 在視野裡了）。清掉分類會讓 useFeed 換端點並自動重載，因此這裡不再
    // 呼叫 loadFeed —— 那會對**舊的**端點多打一次。
    if (searching) clearSearch();
    else if (categorySlug !== '') selectCategory('');
    else loadFeed(true);
  }, [cancelReport, categorySlug, clearSearch, loadFeed, searching, selectCategory]);

  /*
   * 動態區塊的可及名稱。選了分類時用分類名（「技術」比「論壇文章」更能說明
   * 這個清單是什麼），否則用原來的字串。
   *
   * 找不到對應分類（網址帶著一個已不存在的 slug）時退回「論壇文章」：後端會回
   * 404，而這一頁此時顯示的是載入失敗 —— 名稱至少要還是對的。
   */
  const feedSectionLabel = useMemo(() => {
    if (categorySlug === '') return t('feed.postsLabel');
    const current = categories.items.find((item) => item.slug === categorySlug);
    return current ? current.name : t('feed.postsLabel');
  }, [categories.items, categorySlug]);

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
      onDelete={handleDelete}
      onUpdate={handleUpdate}
      onRequireLogin={goToLogin}
    />
  );

  /*
   * 搜尋欄傳給 ForumNav 渲染，因此它位於導覽列內、整頁的最上方：
   * 使用者找東西時不必先捲到內容區，搜尋中想放棄也不用往回捲。
   *
   * 這裡只送出 form 本身；結果的狀態列（找到幾筆、降級模式）留在 <main> 內，
   * 那是「關於結果」的訊息，擺在結果上方才對，而塞進導覽列會讓那裡同時
   * 帶著輸入框與說明、在手機上換行成三行。
   */
  const searchForm = (
    <form className="search-bar" role="search" onSubmit={handleSearch}>
      {/*
        放大鏡、輸入框與兩個動作鈕都在同一顆藥丸內（.search-field），因此置中
        的是整顆搜尋框而不是「框 + 框外的按鈕」那一組 —— 後者的輸入框會因為
        右側的按鈕而偏離導覽列正中心約 32px。
        圖示不包 <label>：輸入框已有 aria-label，再包一層 label 會讓螢幕閱讀器
        讀出兩次名稱。
      */}
      <div className="search-field">
        <SearchGlyph className="search-field__icon" />
        <input
          className="search-input"
          type="search"
          name="q"
          value={keyword}
          maxLength={100}
          placeholder={t('feed.searchPlaceholder')}
          aria-label={t('feed.searchAriaLabel')}
          onChange={(event) => setKeyword(event.target.value)}
        />
        {searching ? (
          // type="button"：它與表單的送出鈕在同一個 <form> 裡，預設的 submit
          // 會讓「取消」變成「送出並取消」。
          <button className="search-go search-go--quiet" type="button" onClick={clearSearch}>
            {t('common.cancel')}
          </button>
        ) : null}
        <button className="search-go" type="submit">
          {t('common.search')}
        </button>
      </div>
    </form>
  );

  return (
    <ForumShell>
      <ForumNav auth={auth} labels={authLabels()} loginReturn="/forum" install={install} search={searchForm} />

      {/* id="main" 是 ForumShell 的「跳至主要內容」連結的目標（見 shell.tsx）。 */}
      <main className="forum-main" id="main">
        {/*
         * 公告橫幅放在狀態列**之前**。
         *
         * 順序的理由：橫幅是「站方現在要說的事」，狀態列是「你剛才的操作結果」。
         * 反過來的話，一次失敗的操作訊息會被推到橫幅下方，而那則站方公告會
         * 被一個只與該使用者有關的訊息擋住 —— 而公告是給所有人看的。
         */}
        <AnnouncementBanner />

        {/*
         * 分類膠囊列。
         *
         * 只在**非搜尋**時出現：搜尋是另一種內容來源（全站全文），此時顯示
         * 「某一區的膠囊」會讓使用者以為搜尋被限制在那一區 —— 而它沒有。
         *
         * 用 <button> + aria-pressed 而不是 <a>：這一列的作用是把「目前這一頁
         * 顯示哪一批貼文」告訴使用者與讀屏，而切換是同一頁內的篩選（URL 另外
         * 用 replaceState 同步，讓它仍然可以被分享）。做成連結的話，每一顆都需要
         * 一次完整的頁面載入，而那些載入除了重新抓同一份分類清單之外沒有別的事。
         *
         * 沒有分類（或分類載入失敗）時整列不渲染：一個只有「全部」的膠囊列是
         * 介面噪音，而它會讓使用者問「其他區呢？」。
         */}
        {!searching && categories.items.length > 0 ? (
          <nav className="category-bar" aria-label={t('category.navLabel')}>
            <button
              className={`category-chip${categorySlug === '' ? ' active' : ''}`}
              type="button"
              aria-pressed={categorySlug === ''}
              onClick={() => selectCategory('')}
            >
              {t('category.all')}
            </button>
            {categories.items.map((category) => (
              <button
                key={category.id}
                className={`category-chip${categorySlug === category.slug ? ' active' : ''}`}
                type="button"
                aria-pressed={categorySlug === category.slug}
                onClick={() => selectCategory(category.slug)}
              >
                {category.name}
                {/*
                 * 貼文數只在 > 0 時顯示：每個空分類都掛一個「0」會讓這一列看
                 * 起來像一整排錯誤，而那個 0 對「要不要點進去」沒有任何資訊。
                 */}
                {category.postCount ? <span className="category-chip__count">{formatNumber(category.postCount)}</span> : null}
              </button>
            ))}
          </nav>
        ) : null}

        {searching ? (
          <p className="status" role="status" aria-live="polite">
            {searchStatusText(search.state)}
          </p>
        ) : follow.state.error !== null ? (
          /*
           * 追蹤的錯誤優先於這一頁自己的狀態列：兩者不會同時發生（追蹤失敗
           * 不影響按讚或留言），但畫面只有一行，因此讓較新的那一則佔用它。
           * 用 tr() 而非 errorMessage()：這是存進 state 的訊息，切換語言
           * 後必須重新翻譯。
           */
          <p className="status error" role="status" aria-live="polite">
            {tr(follow.state.error)}
          </p>
        ) : (
          <p className={`status${status.isError ? ' error' : ''}`} role="status" aria-live="polite">
            {status.message === null ? null : tr(status.message)}
          </p>
        )}

        {searching ? (
          <section className="feed" aria-label={t('feed.searchResultsLabel')}>
            {search.state.phase === 'failed' ? <div className="empty">{t('feed.searchFailed')}</div> : null}
            {search.state.phase === 'ready' && search.state.items.length === 0 ? (
              <div className="empty">
                {t('feed.searchNoResults', { query: search.state.query })}
              </div>
            ) : null}
            {search.state.items.map(renderPost)}
            {/*
              * 這裡也必須掛 sentinelRef：搜尋分支與動態分支是同一顆 sentinel
              * 的兩個宿主，而 React 只會讓「當下掛著的那一個」拿到 ref。
              * 若只有動態分支掛，搜尋一開始（動態區段被卸載 → ref 變成
              * null）effect 就會因為「拿不到節點」而直接 return，觀察器
              * 從未被建立 —— 症狀是搜尋結果永遠停在第一頁，狀態列一直寫
              * 「載入更多搜尋結果...」而怎麼捲都不會有新的內容。
              */}
            <div className="feed-status" ref={sentinelRef} role="status" aria-live="polite">
              {tr(search.state.status)}
            </div>
          </section>
        ) : (
          <section className="feed" aria-label={feedSectionLabel}>
            {feed.phase === 'loading' ? <div className="loading">{t('feed.loadingPosts')}</div> : null}
            {feed.phase === 'failed' ? <div className="empty">{t('feed.postsFailed')}</div> : null}
            {feed.phase === 'ready' && feedItems.length === 0 ? (
              <div className="empty">{t('feed.noPosts')}</div>
            ) : null}
            {feedItems.map(renderPost)}
            <div className="feed-status" ref={sentinelRef} role="status" aria-live="polite">
              {tr(feed.status)}
            </div>
          </section>
        )}
      </main>

      <BottomNav active="home" onHome={handleHome} loggedIn={canInteract} />

      <footer>
        <a href="/forum">{t('common.backToForumHome')}</a>
      </footer>
      <InstallHint hint={install.hint} />
    </ForumShell>
  );
}
