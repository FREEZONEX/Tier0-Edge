import Cookies from 'js-cookie';
import { APP_COMMUNITY_TOKEN, APP_SESSION_HINT, SYS_COMMUNITY_TOKEN } from '@/common-types/constans.ts';

// 请求层依赖此叶子模块，不能在这里引入 Store 或 API 客户端。
export const isDevScopedTokenEnabled = () => {
  if (!import.meta.env.DEV || typeof window === 'undefined') {
    return false;
  }
  const hostname = window.location.hostname;
  return (
    Boolean(window.location.port) || hostname === 'localhost' || hostname === '127.0.0.1' || hostname === '0.0.0.0'
  );
};

const devScopedTokenKey = () => `${APP_COMMUNITY_TOKEN}:${window.location.host}`;

const getDevScopedToken = () => {
  if (!isDevScopedTokenEnabled()) {
    return undefined;
  }
  try {
    return window.sessionStorage.getItem(devScopedTokenKey()) || undefined;
  } catch {
    return undefined;
  }
};

export const setDevScopedToken = (token: string) => {
  if (!isDevScopedTokenEnabled()) {
    return;
  }
  try {
    window.sessionStorage.setItem(devScopedTokenKey(), token);
  } catch {
    // sessionStorage can be unavailable in strict browser privacy modes.
  }
};

const devScopedHintKey = () => `${APP_SESSION_HINT}:${window.location.host}`;

// Only a completed OIDC redirect opts this development origin into the HttpOnly session.
export function acceptOIDCSession() {
  if (!isDevScopedTokenEnabled()) return;
  const hint = Cookies.get(APP_SESSION_HINT);
  if (!hint) return;
  try {
    window.sessionStorage.setItem(devScopedHintKey(), hint);
    window.sessionStorage.removeItem(devScopedTokenKey());
  } catch {
    // sessionStorage can be unavailable in strict browser privacy modes.
  }
}

export const removeDevScopedToken = () => {
  if (!isDevScopedTokenEnabled()) {
    return;
  }
  try {
    window.sessionStorage.removeItem(devScopedTokenKey());
    window.sessionStorage.removeItem(devScopedHintKey());
  } catch {
    // ignore storage cleanup failures
  }
};

export function getToken() {
  if (isDevScopedTokenEnabled()) {
    return getDevScopedToken();
  }
  // Production credentials are HttpOnly. Only read legacy cookies until /me
  // upgrades them; never substitute the noncredential UI hint for a bearer.
  if (Cookies.get(APP_SESSION_HINT)) return undefined;
  return Cookies.get(APP_COMMUNITY_TOKEN) || Cookies.get(SYS_COMMUNITY_TOKEN);
}

export const getSessionHint = () => {
  if (isDevScopedTokenEnabled()) {
    const token = getDevScopedToken();
    if (token) return token;
    const hint = Cookies.get(APP_SESSION_HINT);
    try {
      return hint && window.sessionStorage.getItem(devScopedHintKey()) === hint ? hint : undefined;
    } catch {
      return undefined;
    }
  }
  return Cookies.get(APP_SESSION_HINT) || getToken();
};

// This is only a routing hint. The API always validates the server session.
export const hasSession = () => Boolean(getSessionHint());
