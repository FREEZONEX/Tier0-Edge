import Cookies from 'js-cookie';
import { useBaseStore } from '@/stores/base';
import { APP_COMMUNITY_TOKEN, APP_SESSION_HINT, LOGIN_URL, SYS_COMMUNITY_TOKEN } from '@/common-types/constans.ts';
import { removeDevScopedToken, setDevScopedToken } from './auth-token';

export { acceptOIDCSession, getToken, getSessionHint, hasSession, isDevScopedTokenEnabled } from './auth-token';

export function setToken(token: string) {
  setDevScopedToken(token);
  Cookies.remove(SYS_COMMUNITY_TOKEN, { path: '/' });
}

const tokenCookiePaths = () => {
  const paths = new Set(['/', LOGIN_URL, '/api', '/api/core', '/api/core/auth']);
  if (typeof window !== 'undefined') {
    const parts = window.location.pathname.split('/').filter(Boolean);
    let current = '';
    parts.forEach((part) => {
      current += `/${part}`;
      paths.add(current);
    });
  }
  return Array.from(paths);
};

const tokenCookieDomains = () => {
  if (typeof window === 'undefined') {
    return [undefined];
  }
  const hostname = window.location.hostname;
  const domains: Array<string | undefined> = [undefined, hostname];
  if (hostname && !hostname.includes(':') && !/^\d+\.\d+\.\d+\.\d+$/.test(hostname)) {
    domains.push(`.${hostname}`);
  }
  return domains;
};

const removeTokenCookie = (name: string) => {
  Cookies.remove(name);
  tokenCookiePaths().forEach((path) => {
    tokenCookieDomains().forEach((domain) => {
      const options = domain ? { path, domain } : { path };
      Cookies.remove(name, options);
    });
  });
};

export function removeToken() {
  // Never carry a failed private save (including its binding) into a new login.
  try {
    for (let i = sessionStorage.length - 1; i >= 0; i--) {
      const key = sessionStorage.key(i);
      if (key?.startsWith('tier0:uns:')) sessionStorage.removeItem(key);
    }
  } catch {
    /* Signing out still revokes cookies if browser storage is unavailable. */
  }
  removeDevScopedToken();
  removeTokenCookie(SYS_COMMUNITY_TOKEN);
  removeTokenCookie(APP_COMMUNITY_TOKEN);
  removeTokenCookie(APP_SESSION_HINT);
}

export function getCookie(key: any) {
  return Cookies.get(key);
}

export function setCookie(key: any, value: any, expires?: any) {
  return Cookies.set(key, value, { expires });
}

export function removeCookie(key: any) {
  return Cookies.remove(key);
}

export const hasPermission = (auth: string | string[]) => {
  // 开发环境不控制权限
  if (import.meta.env.DEV) {
    return true;
  }
  const state = useBaseStore.getState();
  if (state.systemInfo?.authEnable === false || state.currentUserInfo?.superAdmin === true) {
    return true;
  }
  // button: 必须要有
  const perms = state.buttonList;
  // 尚未加载或没有获授按钮权限时默认拒绝，不能把空列表当作全部允许。
  if (!perms?.length) {
    return false;
  }
  if (perms?.includes('button:*')) {
    return true;
  }
  if (auth instanceof Array) {
    return auth?.some((item) => perms?.includes(item.startsWith('button:') ? item : 'button:' + item));
  } else {
    return perms?.includes(auth.startsWith('button:') ? auth : 'button:' + auth);
  }
};

export const filterPermissionToList = <T, K extends string = 'auth'>(
  list: (T & { [P in K]?: string | string[] })[],
  key: K = 'auth' as K
): T[] => {
  return list
    ?.filter((item) => {
      const itemAny = item as any;
      if (!itemAny[key]) {
        return true;
      } else {
        return hasPermission(itemAny[key]);
      }
    })
    ?.map((item) => {
      const newItem = { ...item } as any;
      delete newItem[key];
      return newItem as T;
    });
};

let explicitLogout = false;
export const beginExplicitLogout = () => {
  explicitLogout = true;
};
export const isExplicitLogoutInProgress = () => explicitLogout;
