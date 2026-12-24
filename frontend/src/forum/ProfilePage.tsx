/*
 * 個人資料頁（/forum/profile）
 *
 * 這一頁的定位是「我的帳號容器」：上方是個人檔案卡（封面、頭像、暱稱、簡介、
 * 加入時間與統計），下方用分頁切換我的貼文／收藏／追蹤中，側欄則放個人資料
 * 完整度與快速入口。桌面上採雙欄（主內容 + 黏性側欄），手機上自動收成單欄。
 *
 * 為什麼統計要走獨立的 /api/forum/profile/stats
 * --------------------------------------------
 * 暱稱、簡介與頭像是一條很小的查詢；統計要掃貼文、按讚、轉發、追蹤、收藏與
 * 通知。把兩者綁在同一條請求會讓「只是想改暱稱」也付出聚合成本，而且統計
 * 失敗時會連帶讓整頁顯示錯誤。分開之後，個人資料照常顯示，統計區自己顯示
 * 重試入口。
 *
 * 為什麼編輯表單與唯讀狀態分開存
 * ------------------------------
 * 舊版直接把輸入框綁在已儲存的暱稱／簡介上，按「取消」時只關閉表單，畫面上
 * 卻已經變成剛剛打了一半的內容。現在 nickname/bio/avatarUrl 是「已儲存」的
 * 真相，draftNickname/draftBio/avatarEdit 是「這次編輯」的暫存；取消一定回到
 * 已儲存值，Hero 區在編輯時則即時預覽暫存值。
 *
 * 圖片 token 釋放
 * ---------------
 * 這一頁可能同時出現四種帶 token 的圖片：自己的頭像、我的貼文與收藏貼文的
 * 附圖／作者頭像、展開留言的作者頭像、追蹤清單的頭像。全部交給
 * useMediaTokenRelease 一次收斂，避免任何一種來源被漏掉。
 */

import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type DragEvent,
  type FormEvent,
} from 'react';

import {
  LoginRequiredError,
  errorText,
  formatDateTime,
  formatNumber,
  goToLogin,
  readJSONObject,
  requestJSON,
} from '../core';
import { encryptedFetch } from '../api/crypto';
import type { ForumPost, ForumProfile, ForumProfileStats, UploadResponse } from '../types';
import { ForumGlyph } from '../icons';
import { msg, tr, t, usePageTitle, type Message } from '../i18n';
import { FollowButton } from './FollowButton';
import { ForumAvatar } from './ForumAvatar';
import { PostCard } from './PostCard';
import { BottomNav, ForumNav, ForumShell, usePwaInstall, type AuthState } from './shell';
import { useComments } from './useComments';
import {
  updateForumPost,
  useFeed,
  toggleLike,
  toggleBookmark,
  toggleRepost,
  type PostImageChange,
} from './useFeed';
import { useFollow } from './useFollow';
import { useMediaTokenRelease } from './useMediaTokenRelease';
import { useReport } from './useReport';

/**
 * 「這次編輯對頭像做了什麼」。
 *
 *   - null  還沒碰頭像 → 儲存時送回現在這一張。
 *   - ''    按了移除     → 儲存時送回空字串，資料庫清掉 avatar_url。
 *   - 網址  選了新圖     → 儲存時送回上傳端點給的那一份。
 */
type AvatarEdit = string | null;

type Phase = 'checking' | 'anonymous' | 'ready' | 'error';
type ProfileTab = 'posts' | 'bookmarks' | 'following';
type StatsPhase = 'loading' | 'ready' | 'failed';
type EditFocus = 'nickname' | 'bio' | 'avatar';

interface ProfileTask {
  key: string;
  done: boolean;
  title: string;
  description: string;
  actionLabel: string;
  href?: string;
  onClick?: () => void;
}

/** 單頁筆數與後端 handleForumMyPosts／handleForumBookmarks 的 pageSize 一致。 */
const PAGE_SIZE = 25;
const PRELOAD_DISTANCE = '400px';

/* 函式而非常數：模組層的物件會在 import 時把當下的語言固定住。 */
function authLabels(): { loggedIn: string; loggedOut: string; error: string } {
  return {
    loggedIn: t('auth.profileLoggedIn'),
    loggedOut: t('auth.profileLoggedOut'),
    error: t('auth.statusUnknown'),
  };
}

function personURL(userKey: string): string {
  return `/forum/others-profile?user=${encodeURIComponent(userKey)}`;
}

function personName(nickname: string | undefined): string {
  return (nickname ?? '').trim() || t('publicProfile.anonymous');
}

export function ProfilePage() {
  usePageTitle('title.profile');

  const install = usePwaInstall();
  const [phase, setPhase] = useState<Phase>('checking');
  const [editing, setEditing] = useState(false);
  const [editFocus, setEditFocus] = useState<EditFocus>('nickname');
  const [tab, setTab] = useState<ProfileTab>('posts');

  /** 已儲存的個人資料（唯讀畫面與取消編輯時的還原來源）。 */
  const [nickname, setNickname] = useState('');
  const [bio, setBio] = useState('');
  const [avatarUrl, setAvatarUrl] = useState('');

  /** 編輯中的暫存值；只有按下儲存且成功後才會寫回上面三個 state。 */
  const [draftNickname, setDraftNickname] = useState('');
  const [draftBio, setDraftBio] = useState('');
  const [avatarEdit, setAvatarEdit] = useState<AvatarEdit>(null);

  const [avatarUploading, setAvatarUploading] = useState(false);
  const [avatarDragActive, setAvatarDragActive] = useState(false);
  const [saving, setSaving] = useState(false);
  const [status, setStatus] = useState<{ message: Message | string | null; isError: boolean }>({
    message: null,
    isError: false,
  });

  const [stats, setStats] = useState<ForumProfileStats | null>(null);
  const [statsPhase, setStatsPhase] = useState<StatsPhase>('loading');

  const nicknameRef = useRef<HTMLInputElement>(null);
  const bioRef = useRef<HTMLTextAreaElement>(null);
  const avatarDropRef = useRef<HTMLDivElement>(null);
  const postSentinelRef = useRef<HTMLDivElement>(null);
  const bookmarkSentinelRef = useRef<HTMLDivElement>(null);
  const followingSentinelRef = useRef<HTMLDivElement>(null);

  const navAuth: AuthState =
    phase === 'ready'
      ? { phase: 'ready', loggedIn: true }
      : phase === 'checking'
        ? { phase: 'checking', loggedIn: false }
        : { phase: 'error', loggedIn: false };

  const loggedIn = phase === 'ready';

  /*
   * useFollow 在這一頁有三個用途：PostCard 判斷自己的貼文（不渲染追蹤鈕、
   * 顯示刪除選項）、「追蹤中」分頁的清單，以及追蹤狀態的即時切換。
   */
  const follow = useFollow({ autoLoad: loggedIn });
  const { loadMorePeople } = follow;

  const {
    state: postsState,
    load: loadPosts,
    patch: patchPost,
    remove: removePost,
    items: postItems,
  } = useFeed({
    pageSize: PAGE_SIZE,
    endpoint: '/api/forum/my-posts',
    enabled: loggedIn,
  });

  /*
   * 收藏分頁延遲到使用者第一次點「收藏」才載入；resetScrollOnLoad=false
   * 讓切換分頁不會把頁面拉回頂端（那會讓使用者看不到剛切換的清單）。
   */
  const {
    state: bookmarksState,
    load: loadBookmarks,
    patch: patchBookmarkPost,
    remove: removeBookmarkPost,
    items: bookmarkItems,
  } = useFeed({
    pageSize: PAGE_SIZE,
    endpoint: '/api/forum/bookmarks',
    enabled: loggedIn && tab === 'bookmarks',
    resetScrollOnLoad: false,
  });

  const findAnyItem = useCallback(
    (postId: number) =>
      postItems.find((item) => item.id === postId) ?? bookmarkItems.find((item) => item.id === postId),
    [postItems, bookmarkItems],
  );

  const comments = useComments({
    onPosted: (postId) => {
      const post = findAnyItem(postId);
      const nextCount = (post?.commentCount || 0) + 1;
      patchPost(postId, { commentCount: nextCount });
      patchBookmarkPost(postId, { commentCount: nextCount });
    },
    onRemoved: (postId, removed) => {
      const post = findAnyItem(postId);
      const nextCount = Math.max(0, (post?.commentCount || 0) - removed);
      patchPost(postId, { commentCount: nextCount });
      patchBookmarkPost(postId, { commentCount: nextCount });
    },
    onError: (message) => setStatus({ message, isError: true }),
  });

  const report = useReport({
    onSent: (message) => setStatus({ message, isError: false }),
    onError: (message) => setStatus({ message, isError: true }),
  });

  const commentItems = useMemo(
    () => Object.values(comments.states).flatMap((state) => [...state.items, ...state.local]),
    [comments.states],
  );
  const followAvatars = useMemo(
    () => follow.state.items.map((person) => person.avatarUrl ?? ''),
    [follow.state.items],
  );
  const ownAvatarSource = useMemo(() => [avatarUrl], [avatarUrl]);
  useMediaTokenRelease(postItems, bookmarkItems, commentItems, followAvatars, ownAvatarSource);

  const loadStats = useCallback(async () => {
    setStatsPhase('loading');
    try {
      const data = await requestJSON<ForumProfileStats>('/api/forum/profile/stats', {
        fallback: t('profile.statsFailed'),
      });
      setStats(data);
      setStatsPhase('ready');
    } catch (error) {
      if (error instanceof LoginRequiredError) {
        goToLogin();
        return;
      }
      setStatsPhase('failed');
    }
  }, []);

  const load = useCallback(async () => {
    setStatus({ message: null, isError: false });
    try {
      const check = await readJSONObject(await encryptedFetch('/api/check'));
      if (!check.ok) {
        setPhase('anonymous');
        return;
      }

      /*
       * 個人資料與統計並行；統計失敗（不是登入失效）只讓統計區顯示失敗，
       * 不拖垮整個個人頁。
       */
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

      const nextNickname = profile.nickname ?? '';
      const nextBio = profile.bio ?? '';
      const nextAvatar = profile.avatarUrl ?? '';
      setNickname(nextNickname);
      setBio(nextBio);
      setAvatarUrl(nextAvatar);
      setDraftNickname(nextNickname);
      setDraftBio(nextBio);
      setAvatarEdit(null);
      if (statsResult) {
        setStats(statsResult);
        setStatsPhase('ready');
      } else {
        setStats(null);
        setStatsPhase('failed');
      }
      setPhase('ready');
      setEditing(false);
    } catch (error) {
      if (error instanceof LoginRequiredError) {
        goToLogin();
        return;
      }
      setStatus({ message: errorText(error, msg('profile.loadFailed')), isError: true });
      setPhase('error');
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  /*
   * 進入編輯模式後把焦點移到對應欄位。用 effect 而不是在點擊事件裡排
   * requestAnimationFrame：背景分頁的 rAF 會被瀏覽器暫停，焦點就永遠留在按鈕上。
   */
  useEffect(() => {
    if (!editing) return;
    if (editFocus === 'bio') {
      bioRef.current?.focus();
      return;
    }
    if (editFocus === 'avatar') {
      avatarDropRef.current?.scrollIntoView({ block: 'center' });
      return;
    }
    nicknameRef.current?.focus();
  }, [editing, editFocus]);

  const formAvatarURL = avatarEdit === null ? avatarUrl : avatarEdit;
  const dirty =
    draftNickname.trim() !== nickname.trim() ||
    draftBio.trim() !== bio.trim() ||
    formAvatarURL !== avatarUrl;

  const displayNickname = (editing ? draftNickname : nickname).trim();
  const displayBio = (editing ? draftBio : bio).trim();
  const displayAvatar = editing ? formAvatarURL : avatarUrl;
  const displayName = displayNickname || t('profile.notSet');
  const formAvatarName = displayNickname || t('newPost.avatarYou');
  const hasFormAvatar = formAvatarURL !== '';

  const publicKey = stats?.authorKey ?? '';
  const publicProfilePath = publicKey ? personURL(publicKey) : '';

  const tasks: ProfileTask[] = [
    {
      key: 'nickname',
      done: displayNickname !== '',
      title: t('profile.cardNicknameTitle'),
      description: t('profile.cardNicknameDesc'),
      actionLabel: t('profile.cardAdd'),
      onClick: () => startEditing('nickname'),
    },
    {
      key: 'bio',
      done: displayBio !== '',
      title: t('profile.cardBioTitle'),
      description: t('profile.cardBioDesc'),
      actionLabel: t('profile.cardAdd'),
      onClick: () => startEditing('bio'),
    },
    {
      key: 'avatar',
      done: displayAvatar !== '',
      title: t('profile.cardAvatarTitle'),
      description: t('profile.cardAvatarDesc'),
      actionLabel: t('profile.cardAdd'),
      onClick: () => startEditing('avatar'),
    },
  ];
  if (typeof stats?.postsCount === 'number') {
    tasks.push({
      key: 'post',
      done: stats.postsCount > 0,
      title: t('profile.cardPostTitle'),
      description: t('profile.cardPostDesc'),
      actionLabel: t('profile.cardPublish'),
      href: '/forum/new',
    });
  }
  const remainingTasks = tasks.filter((task) => !task.done).length;

  const statValue = (value: number | undefined): string => {
    if (statsPhase === 'loading') return '…';
    if (statsPhase !== 'ready' || typeof value !== 'number') return '—';
    return formatNumber(value);
  };

  const startEditing = (focus?: EditFocus) => {
    const target = focus ?? 'nickname';
    setStatus({ message: null, isError: false });
    setDraftNickname(nickname);
    setDraftBio(bio);
    setAvatarEdit(null);
    setAvatarDragActive(false);
    if (editing) {
      if (target === 'bio') bioRef.current?.focus();
      else if (target === 'avatar') avatarDropRef.current?.scrollIntoView({ block: 'center' });
      else nicknameRef.current?.focus();
      return;
    }
    setEditFocus(target);
    setEditing(true);
  };

  const cancelEditing = () => {
    if (saving) return;
    if (dirty && !window.confirm(t('profile.discardConfirm'))) return;
    setDraftNickname(nickname);
    setDraftBio(bio);
    setAvatarEdit(null);
    setAvatarDragActive(false);
    setStatus({ message: null, isError: false });
    setEditing(false);
  };

  /* --- 頭像 --------------------------------------------------------------- */

  const handleAvatarFile = async (file: File) => {
    if (avatarUploading) return;
    // 型別明確不是圖片時先在本地擋下；file.type 為空（某些作業系統的副檔名
    // 對應不到 MIME）則交給後端做最後判斷，避免誤擋合法圖片。
    if (file.type && !file.type.startsWith('image/')) {
      setStatus({ message: msg('profile.avatarInvalidType'), isError: true });
      return;
    }
    setAvatarUploading(true);
    setStatus({ message: t('profile.avatarUploading'), isError: false });
    try {
      const body = new FormData();
      body.append('file', file);
      const uploaded = await requestJSON<UploadResponse>('/api/forum/images', {
        method: 'POST',
        form: body,
        fallback: t('error.fallbackAvatarUpload'),
      });
      if (!uploaded?.url) {
        throw new Error(t('error.fallbackAvatarUpload'));
      }
      setAvatarEdit(uploaded.url);
      setStatus({ message: null, isError: false });
    } catch (error) {
      if (error instanceof LoginRequiredError) {
        goToLogin();
        return;
      }
      setStatus({ message: errorText(error, msg('error.fallbackAvatarUpload')), isError: true });
    } finally {
      setAvatarUploading(false);
    }
  };

  const removeAvatar = () => {
    setStatus({ message: null, isError: false });
    setAvatarEdit('');
  };

  const handleAvatarDrop = (event: DragEvent<HTMLDivElement>) => {
    event.preventDefault();
    setAvatarDragActive(false);
    if (avatarUploading) return;
    const file = event.dataTransfer.files[0];
    if (file) void handleAvatarFile(file);
  };

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (saving || avatarUploading || !dirty || draftNickname.trim() === '') return;
    setSaving(true);
    setStatus({ message: t('profile.saving'), isError: false });
    try {
      const nextAvatar = formAvatarURL;
      const profile = await requestJSON<ForumProfile>('/api/forum/profile', {
        method: 'PUT',
        json: { nickname: draftNickname.trim(), bio: draftBio.trim(), avatarUrl: nextAvatar },
        fallback: t('error.fallbackProfileSave'),
      });
      const nextNickname = profile.nickname ?? draftNickname.trim();
      const nextBio = profile.bio ?? draftBio.trim();
      setNickname(nextNickname);
      setBio(nextBio);
      // PUT 刻意不回 avatarUrl；送出的值就是通過驗證後寫入資料庫的那一份。
      setAvatarUrl(nextAvatar);
      setDraftNickname(nextNickname);
      setDraftBio(nextBio);
      setAvatarEdit(null);
      setEditing(false);
      setStatus({ message: t('profile.updated'), isError: false });
    } catch (error) {
      if (error instanceof LoginRequiredError) {
        goToLogin();
        return;
      }
      setStatus({ message: errorText(error, msg('profile.saveFailed')), isError: true });
    } finally {
      setSaving(false);
    }
  };

  /* --- 分享 --------------------------------------------------------------- */

  const handleShare = useCallback(async () => {
    if (!publicKey) return;
    const url = new URL(publicProfilePath, window.location.origin).toString();
    try {
      const shareNavigator = navigator as Navigator & {
        share?: (data: { title?: string; url?: string }) => Promise<void>;
      };
      if (typeof shareNavigator.share === 'function') {
        await shareNavigator.share({ title: displayName, url });
        return;
      }
      if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
        await navigator.clipboard.writeText(url);
        setStatus({ message: msg('profile.linkCopied'), isError: false });
        return;
      }
      // 沒有 Web Share 也沒有 Clipboard API（例如非 HTTPS 的舊瀏覽器）時，
      // 用 prompt 讓使用者手動複製；它不需要任何 inline style，符合 CSP。
      window.prompt(url, url);
    } catch (error) {
      if (
        typeof error === 'object' &&
        error !== null &&
        'name' in error &&
        (error as { name?: unknown }).name === 'AbortError'
      ) {
        return;
      }
      setStatus({ message: errorText(error, msg('profile.shareFailed')), isError: true });
    }
  }, [displayName, publicKey, publicProfilePath]);

  /* --- 貼文區的動作 ------------------------------------------------------- */

  const handleLike = useCallback(
    (post: ForumPost) => {
      void (async () => {
        try {
          const result = await toggleLike(post.id);
          patchPost(post.id, { liked: result.liked, likeCount: result.count });
          patchBookmarkPost(post.id, { liked: result.liked, likeCount: result.count });
          if (post.authorKey && follow.isSelf(post.authorKey)) {
            const delta = result.liked ? 1 : -1;
            setStats((current) =>
              current ? { ...current, likesReceived: Math.max(0, current.likesReceived + delta) } : current,
            );
          }
        } catch (error) {
          if (error instanceof LoginRequiredError) {
            goToLogin();
            return;
          }
          setStatus({ message: errorText(error, msg('feed.likeFailed')), isError: true });
        }
      })();
    },
    [follow.isSelf, patchBookmarkPost, patchPost],
  );

  const handleRepost = useCallback(
    async (post: ForumPost) => {
      try {
        const result = await toggleRepost(post.id);
        patchPost(post.id, { reposted: result.reposted, repostCount: result.count });
        patchBookmarkPost(post.id, { reposted: result.reposted, repostCount: result.count });
        if (post.authorKey && follow.isSelf(post.authorKey)) {
          const delta = result.reposted ? 1 : -1;
          setStats((current) =>
            current ? { ...current, repostsReceived: Math.max(0, current.repostsReceived + delta) } : current,
          );
        }
      } catch (error) {
        if (error instanceof LoginRequiredError) {
          goToLogin();
          return;
        }
        setStatus({ message: errorText(error, msg('error.fallbackRepost')), isError: true });
      }
    },
    [follow.isSelf, patchBookmarkPost, patchPost],
  );

  const handleBookmark = useCallback(
    (post: ForumPost) => {
      void (async () => {
        try {
          const bookmarked = await toggleBookmark(post.id);
          patchPost(post.id, { bookmarked });
          if (bookmarked) {
            patchBookmarkPost(post.id, { bookmarked: true });
          } else {
            removeBookmarkPost(post.id);
          }
          setStats((current) =>
            current
              ? { ...current, bookmarksCount: Math.max(0, current.bookmarksCount + (bookmarked ? 1 : -1)) }
              : current,
          );
          if (!bookmarked) {
            setStatus({ message: msg('bookmarks.removed'), isError: false });
          }
        } catch (error) {
          if (error instanceof LoginRequiredError) {
            goToLogin();
            return;
          }
          setStatus({ message: errorText(error, msg('error.fallbackBookmark')), isError: true });
        }
      })();
    },
    [patchBookmarkPost, patchPost, removeBookmarkPost],
  );

  const handleDelete = useCallback(
    async (post: ForumPost) => {
      try {
        await requestJSON(`/api/forum/posts/${post.id}`, {
          method: 'DELETE',
          fallback: tr(msg('posts.deleteFailed')),
        });
        removePost(post.id);
        removeBookmarkPost(post.id);
        setStatus({ message: msg('posts.deleted'), isError: false });
        // 刪文會同時改變貼文、獲讚與轉發數，直接重讀統計比本地猜測可靠。
        void loadStats();
      } catch (error) {
        if (error instanceof LoginRequiredError) {
          goToLogin();
          return;
        }
        setStatus({ message: errorText(error, msg('posts.deleteFailed')), isError: true });
      }
    },
    [loadStats, removeBookmarkPost, removePost],
  );

  const handleUpdate = useCallback(
    async (post: ForumPost, content: string, imageChange?: PostImageChange) => {
      try {
        const patch = await updateForumPost(post.id, content, imageChange);
        patchPost(post.id, patch);
        patchBookmarkPost(post.id, patch);
        setStatus({ message: msg('posts.edited'), isError: false });
      } catch (error) {
        if (error instanceof LoginRequiredError) {
          goToLogin();
          throw error;
        }
        setStatus({ message: errorText(error, msg('posts.editFailed')), isError: true });
        throw error;
      }
    },
    [patchBookmarkPost, patchPost],
  );

  const handleFollowChanged = useCallback((_userKey: string, following: boolean) => {
    setStats((current) =>
      current
        ? { ...current, followingCount: Math.max(0, current.followingCount + (following ? 1 : -1)) }
        : current,
    );
  }, []);

  const handleUnfollow = useCallback(
    (userKey: string) => {
      void follow
        .toggle(userKey)
        .then((following) => {
          follow.clearError();
          if (!following) {
            setStats((current) =>
              current
                ? { ...current, followingCount: Math.max(0, current.followingCount - 1) }
                : current,
            );
          }
        })
        .catch(() => undefined);
    },
    [follow],
  );

  /* --- 預載 --------------------------------------------------------------- */

  useEffect(() => {
    if (!loggedIn || tab !== 'posts') return undefined;
    const node = postSentinelRef.current;
    if (!node) return undefined;
    const observer = new IntersectionObserver(
      (entries) => {
        if (!entries[0]?.isIntersecting) return;
        loadPosts(false);
      },
      { rootMargin: PRELOAD_DISTANCE },
    );
    observer.observe(node);
    return () => observer.disconnect();
  }, [loggedIn, tab, loadPosts]);

  useEffect(() => {
    if (!loggedIn || tab !== 'bookmarks') return undefined;
    const node = bookmarkSentinelRef.current;
    if (!node) return undefined;
    const observer = new IntersectionObserver(
      (entries) => {
        if (!entries[0]?.isIntersecting) return;
        loadBookmarks(false);
      },
      { rootMargin: PRELOAD_DISTANCE },
    );
    observer.observe(node);
    return () => observer.disconnect();
  }, [loggedIn, tab, loadBookmarks]);

  useEffect(() => {
    if (!loggedIn || tab !== 'following') return undefined;
    const node = followingSentinelRef.current;
    if (!node) return undefined;
    const observer = new IntersectionObserver(
      (entries) => {
        if (!entries[0]?.isIntersecting) return;
        loadMorePeople();
      },
      { rootMargin: PRELOAD_DISTANCE },
    );
    observer.observe(node);
    return () => observer.disconnect();
  }, [loggedIn, tab, loadMorePeople]);

  const renderPost = (post: ForumPost) => (
    <PostCard
      key={post.id}
      post={post}
      canInteract={loggedIn}
      comments={comments}
      report={report}
      follow={follow}
      onLike={handleLike}
      onBookmark={handleBookmark}
      onRepost={handleRepost}
      onDelete={handleDelete}
      onUpdate={handleUpdate}
      onFollowChanged={handleFollowChanged}
      onRequireLogin={goToLogin}
    />
  );

  return (
    <ForumShell className="forum-profile-shell">
      <ForumNav
        auth={navAuth}
        labels={authLabels()}
        loginReturn="/forum/profile"
        install={install}
        showSearchLink={false}
      />

      <main className="forum-main profile-main profile-page" id="main">
        <header className="profile-topbar">
          <a
            className="profile-icon-button"
            href="/forum"
            aria-label={t('common.backToHome')}
            title={t('common.backToHome')}
          >
            <ForumGlyph name="arrow_back" />
          </a>
          <div className="profile-topbar__actions">
            <a
              className="profile-icon-button"
              href="/forum/search"
              aria-label={t('bottomNav.search')}
              title={t('bottomNav.search')}
            >
              <ForumGlyph name="search" />
            </a>
            <a
              className="profile-icon-button"
              href="/forum/new"
              aria-label={t('profile.actionNewPost')}
              title={t('profile.actionNewPost')}
            >
              <ForumGlyph name="add" />
            </a>
            <a
              className="profile-icon-button"
              href="/forum/settings"
              aria-label={t('settings.title')}
              title={t('settings.title')}
            >
              <ForumGlyph name="settings" />
            </a>
          </div>
        </header>

        {phase === 'checking' ? (
          <div className="profile-page-loading" role="status" aria-label={t('common.loading')}>
            <div className="profile-skeleton" aria-hidden="true">
              <div className="profile-skeleton__head">
                <span className="profile-skeleton__lines">
                  <span />
                  <span />
                  <span />
                </span>
                <span className="profile-skeleton__avatar" />
              </div>
              <span className="profile-skeleton__bar" />
              <div className="profile-skeleton__actions">
                <span />
                <span />
                <span />
              </div>
            </div>
          </div>
        ) : null}

        {phase === 'anonymous' ? (
          <section className="profile-hero profile-hero--anonymous">
            <div className="profile-cover profile-cover--0" aria-hidden="true" />
            <div className="profile-intro">
              <h1 id="profile-title">{t('profile.title')}</h1>
              <p className="profile-bio">{t('profile.loginPrompt')}</p>
              <a className="login-link" href="/auth/google?return=%2Fforum%2Fprofile">
                {t('auth.loginWithGoogle')}
              </a>
            </div>
          </section>
        ) : null}

        {phase === 'error' ? (
          <section className="profile-error-card">
            <p className={`status${status.isError ? ' error' : ''}`} role="status">
              {status.message === null ? null : tr(status.message)}
            </p>
            <button
              className="profile-secondary-button"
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

        {phase === 'ready' ? (
          <div className="profile-layout">
            <section className="profile-hero" aria-labelledby="profile-title">
              <div className="profile-hero__head">
                <div className="profile-intro">
                  <h1 id="profile-title">{displayName}</h1>
                  <p className="profile-bio">{displayBio || t('profile.notSetBio')}</p>
                  {publicKey ? (
                    <a className="profile-public-link" href={publicProfilePath}>
                      {t('profile.actionPublicProfile')}
                    </a>
                  ) : null}
                </div>
                <ForumAvatar
                  className="profile-avatar profile-avatar--hero"
                  url={displayAvatar}
                  name={displayNickname || t('newPost.avatarYou')}
                />
              </div>

              <p className="profile-followline" role="group" aria-label={t('profile.statsLabel')}>
                <strong key={`followers-${statValue(stats?.followersCount)}`}>
                  {statValue(stats?.followersCount)}
                </strong>
                <span>{t('profile.statFollowers')}</span>
                <span className="profile-followline__dot" aria-hidden="true">
                  ·
                </span>
                <strong key={`likes-${statValue(stats?.likesReceived)}`}>
                  {statValue(stats?.likesReceived)}
                </strong>
                <span>{t('profile.statLikes')}</span>
                <span className="profile-followline__dot" aria-hidden="true">
                  ·
                </span>
                <strong key={`posts-${statValue(stats?.postsCount)}`}>{statValue(stats?.postsCount)}</strong>
                <span>{t('profile.statPosts')}</span>
              </p>

              {statsPhase === 'failed' ? (
                <div className="profile-stats-error">
                  <span>{t('profile.statsFailed')}</span>
                  <button className="profile-text-button" type="button" onClick={() => void loadStats()}>
                    {t('common.refresh')}
                  </button>
                </div>
              ) : null}

              <div className="profile-actions">
                <button
                  className="profile-pill-button profile-pill-button--primary"
                  id="profile-edit"
                  type="button"
                  onClick={() => startEditing()}
                >
                  {t('profile.editProfile')}
                </button>
                {publicKey ? (
                  <a className="profile-pill-button" href={publicProfilePath}>
                    {t('profile.viewPublic')}
                  </a>
                ) : (
                  <button className="profile-pill-button" type="button" disabled>
                    {t('profile.viewPublic')}
                  </button>
                )}
                <button
                  className="profile-icon-button profile-icon-button--share"
                  type="button"
                  onClick={() => void handleShare()}
                  disabled={!publicKey}
                  aria-label={t('profile.share')}
                  title={t('profile.share')}
                >
                  <ForumGlyph name="share" />
                </button>
              </div>
            </section>

            {!editing && remainingTasks > 0 ? (
              <section className="profile-tasks" aria-labelledby="profile-tasks-title">
                <div className="profile-tasks__head">
                  <h2 id="profile-tasks-title">{t('profile.completionTitle')}</h2>
                  <span>{t('profile.completionRemaining', { count: remainingTasks })}</span>
                </div>
                <div className="profile-tasks__track">
                  {tasks.map((task) => (
                    <article
                      className={`profile-task-card${task.done ? ' is-done' : ''}`}
                      key={task.key}
                    >
                      <span className="profile-task-card__icon" aria-hidden="true">
                        <ForumGlyph
                          name={task.done ? 'check_circle' : task.key === 'post' ? 'add' : 'edit'}
                        />
                      </span>
                      <h3>{task.title}</h3>
                      <p>{task.description}</p>
                      {task.done ? (
                        <span className="profile-task-card__done">{t('profile.cardDone')}</span>
                      ) : task.href ? (
                        <a className="profile-task-card__action" href={task.href}>
                          {task.actionLabel}
                        </a>
                      ) : (
                        <button
                          className="profile-task-card__action"
                          type="button"
                          onClick={task.onClick}
                        >
                          {task.actionLabel}
                        </button>
                      )}
                    </article>
                  ))}
                </div>
              </section>
            ) : null}

            <div className="profile-content">
              {editing ? (
                <form className="profile-editor" id="profile-form" onSubmit={(event) => void handleSubmit(event)}>
                  <div className="profile-editor__head">
                    <h2>{t('profile.editProfile')}</h2>
                    {dirty ? <span className="profile-unsaved">{t('profile.unsaved')}</span> : null}
                  </div>

                  <div className="profile-editor__avatar">
                    <span className="profile-editor__label">{t('profile.avatarLabel')}</span>
                    <div
                      ref={avatarDropRef}
                      className={`profile-avatar-drop${avatarDragActive ? ' is-dragging' : ''}`}
                      onDragEnter={(event) => {
                        event.preventDefault();
                        setAvatarDragActive(true);
                      }}
                      onDragOver={(event) => {
                        event.preventDefault();
                        setAvatarDragActive(true);
                      }}
                      onDragLeave={(event) => {
                        const next = event.relatedTarget;
                        if (!(next instanceof Node) || !event.currentTarget.contains(next)) {
                          setAvatarDragActive(false);
                        }
                      }}
                      onDrop={handleAvatarDrop}
                    >
                      <ForumAvatar
                        className="profile-avatar profile-avatar--editor"
                        url={formAvatarURL}
                        name={formAvatarName}
                        label={t('profile.avatarPreviewAlt')}
                      />
                      <div className="profile-avatar-actions">
                        <label
                          className={`profile-avatar-choose${avatarUploading ? ' is-uploading' : ''}`}
                          htmlFor="profile-avatar"
                        >
                          {avatarUploading ? t('profile.avatarUploading') : t('profile.avatarChoose')}
                        </label>
                        <input
                          id="profile-avatar"
                          className="profile-avatar-input"
                          type="file"
                          accept="image/jpeg,image/png,image/gif,image/webp"
                          disabled={avatarUploading}
                          hidden
                          onChange={(event) => {
                            const file = event.target.files?.[0];
                            event.target.value = '';
                            if (file) void handleAvatarFile(file);
                          }}
                        />
                        {hasFormAvatar ? (
                          <button
                            className="profile-avatar-remove"
                            id="profile-avatar-remove"
                            type="button"
                            disabled={avatarUploading}
                            onClick={removeAvatar}
                          >
                            {t('profile.avatarRemove')}
                          </button>
                        ) : null}
                      </div>
                      <p className="profile-avatar-drop__hint">{t('profile.avatarDragHint')}</p>
                    </div>
                    <p className="profile-hint">{t('profile.avatarHint')}</p>
                  </div>

                  <div className="profile-field">
                    <div className="profile-field__head">
                      <label htmlFor="profile-nickname">{t('profile.nicknameInput')}</label>
                      <span className="profile-counter" aria-hidden="true">
                        {draftNickname.length}/30
                      </span>
                    </div>
                    <input
                      id="profile-nickname"
                      ref={nicknameRef}
                      maxLength={30}
                      placeholder={t('profile.nicknamePlaceholder')}
                      required
                      value={draftNickname}
                      onChange={(event) => setDraftNickname(event.target.value)}
                    />
                    <p className="profile-hint">{t('profile.nicknameHint')}</p>
                  </div>

                  <div className="profile-field">
                    <div className="profile-field__head">
                      <label htmlFor="profile-bio">{t('profile.bioLabel')}</label>
                      <span className="profile-counter" aria-hidden="true">
                        {draftBio.length}/500
                      </span>
                    </div>
                    <textarea
                      id="profile-bio"
                      ref={bioRef}
                      maxLength={500}
                      placeholder={t('profile.bioPlaceholder')}
                      value={draftBio}
                      onChange={(event) => setDraftBio(event.target.value)}
                    />
                    <p className="profile-hint">{t('profile.bioHint')}</p>
                  </div>

                  <div className="profile-form-actions">
                    <button
                      className="submit-button"
                      type="submit"
                      disabled={saving || avatarUploading || !dirty || draftNickname.trim() === ''}
                    >
                      {saving ? t('profile.saving') : t('common.save')}
                    </button>
                    <button
                      className="logout-button profile-cancel-button"
                      id="profile-cancel"
                      type="button"
                      onClick={cancelEditing}
                      disabled={saving}
                    >
                      {t('common.cancel')}
                    </button>
                  </div>
                  {status.message !== null ? (
                    <p
                      key={tr(status.message)}
                      className={`profile-toast${status.isError ? ' error' : ''}`}
                      id="profile-status"
                      role="status"
                      aria-live="polite"
                    >
                      {tr(status.message)}
                    </p>
                  ) : null}
                </form>
              ) : (
                <>
                  <nav
                    className="profile-tabs"
                    role="tablist"
                    aria-label={t('profile.title')}
                    data-active={tab}
                  >
                    <span className="profile-tabs-pill" aria-hidden="true" />
                    <button
                      id="profile-tab-posts"
                      className={`profile-tab${tab === 'posts' ? ' active' : ''}`}
                      type="button"
                      role="tab"
                      aria-selected={tab === 'posts'}
                      aria-controls="profile-panel-posts"
                      onClick={() => setTab('posts')}
                    >
                      <span>{t('profile.statPosts')}</span>
                    </button>
                    <button
                      id="profile-tab-bookmarks"
                      className={`profile-tab${tab === 'bookmarks' ? ' active' : ''}`}
                      type="button"
                      role="tab"
                      aria-selected={tab === 'bookmarks'}
                      aria-controls="profile-panel-bookmarks"
                      onClick={() => setTab('bookmarks')}
                    >
                      <span>{t('profile.statBookmarks')}</span>
                    </button>
                    <button
                      id="profile-tab-following"
                      className={`profile-tab${tab === 'following' ? ' active' : ''}`}
                      type="button"
                      role="tab"
                      aria-selected={tab === 'following'}
                      aria-controls="profile-panel-following"
                      onClick={() => setTab('following')}
                    >
                      <span>{t('profile.statFollowing')}</span>
                    </button>
                  </nav>

                  {tab === 'posts' ? (
                    <section
                      id="profile-panel-posts"
                      className="feed profile-posts"
                      role="tabpanel"
                      aria-labelledby="profile-tab-posts"
                    >
                      {postsState.phase === 'loading' ? (
                        <div className="loading">{t('feed.loadingPosts')}</div>
                      ) : null}
                      {postsState.phase === 'failed' ? (
                        <div className="empty">{t('feed.postsFailed')}</div>
                      ) : null}
                      {postsState.phase === 'ready' && postItems.length === 0 ? (
                        <div className="empty">{t('profile.emptyPosts')}</div>
                      ) : null}

                      {postItems.map(renderPost)}

                      <div className="feed-status" ref={postSentinelRef} role="status" aria-live="polite">
                        {tr(postsState.status)}
                      </div>
                    </section>
                  ) : null}

                  {tab === 'bookmarks' ? (
                    <section
                      id="profile-panel-bookmarks"
                      className="feed profile-posts"
                      role="tabpanel"
                      aria-labelledby="profile-tab-bookmarks"
                    >
                      {bookmarksState.phase === 'loading' ? (
                        <div className="loading">{t('feed.loadingPosts')}</div>
                      ) : null}
                      {bookmarksState.phase === 'failed' ? (
                        <div className="empty">{t('bookmarks.failed')}</div>
                      ) : null}
                      {bookmarksState.phase === 'ready' && bookmarkItems.length === 0 ? (
                        <div className="empty">{t('bookmarks.empty')}</div>
                      ) : null}

                      {bookmarkItems.map(renderPost)}

                      <div
                        className="feed-status"
                        ref={bookmarkSentinelRef}
                        role="status"
                        aria-live="polite"
                      >
                        {tr(bookmarksState.status)}
                      </div>
                    </section>
                  ) : null}

                  {tab === 'following' ? (
                    <section
                      id="profile-panel-following"
                      className="profile-following"
                      role="tabpanel"
                      aria-labelledby="profile-tab-following"
                    >
                      {follow.state.peoplePhase === 'loading' ? (
                        <div className="loading">{t('following.peopleLoading')}</div>
                      ) : null}
                      {follow.state.peoplePhase === 'failed' ? (
                        <div className="empty">{t('following.peopleFailed')}</div>
                      ) : null}
                      {follow.state.peoplePhase === 'ready' && follow.state.items.length === 0 ? (
                        <div className="empty">{t('following.emptyPeople')}</div>
                      ) : null}
                      {follow.state.error !== null ? (
                        <p className="status error" role="status" aria-live="polite">
                          {tr(follow.state.error)}
                        </p>
                      ) : null}

                      <ul className="following-people profile-following__list">
                        {follow.state.items.map((person) => (
                          <li className="following-person" key={person.key}>
                            <a className="following-person__link" href={personURL(person.key)}>
                              <ForumAvatar
                                className="avatar"
                                url={person.avatarUrl}
                                name={personName(person.nickname)}
                              />
                              <span className="following-person__name">{personName(person.nickname)}</span>
                            </a>
                            {person.followedAt ? (
                              <time className="following-person__time" dateTime={person.followedAt}>
                                {formatDateTime(person.followedAt)}
                              </time>
                            ) : null}
                            <FollowButton
                              userKey={person.key}
                              following
                              busy={follow.pending.has(person.key)}
                              onToggle={() => handleUnfollow(person.key)}
                            />
                          </li>
                        ))}
                      </ul>
                      <div ref={followingSentinelRef} aria-hidden="true" />
                    </section>
                  ) : null}

                  {status.message !== null ? (
                    <p
                      key={tr(status.message)}
                      className={`profile-toast${status.isError ? ' error' : ''}`}
                      role="status"
                      aria-live="polite"
                    >
                      {tr(status.message)}
                    </p>
                  ) : null}
                </>
              )}
            </div>
          </div>
        ) : null}
      </main>

      <BottomNav active="profile" loggedIn={loggedIn} />
    </ForumShell>
  );
}
