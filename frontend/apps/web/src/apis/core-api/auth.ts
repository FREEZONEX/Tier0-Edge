import {
  authApi,
  buttonUrisForResourceKeys,
  coreResourcesForResourceKeys,
  iamApi,
  routeUrisForResourceKeys,
  type CoreResource,
} from './core-adapter';
import { removeToken, setToken } from '@/utils/auth';

const isSuperAdmin = (user?: any) => {
  const roleCode = String(user?.roleCode || '')
    .trim()
    .toLowerCase();
  if (roleCode) {
    return roleCode === 'admin' || roleCode === 'builder';
  }
  const roleCodes = Array.isArray(user?.roleList)
    ? user.roleList
        .map((role: { roleCode?: string }) =>
          String(role?.roleCode || '')
            .trim()
            .toLowerCase()
        )
        .filter(Boolean)
    : [];
  if (roleCodes.length > 0) {
    return roleCodes.some((code: string) => code === 'admin' || code === 'builder');
  }
  // 仅兼容未返回角色信息的旧接口，明确角色不能被同名账号覆盖。
  return ['tier0', 'admin'].includes(String(user?.userName || '').trim());
};
const defaultHomePage = '/home';
const defaultProfileEmail = 'tier0@example.com';
const validEmailPattern = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;

const normalizeProfileEmail = (email?: string, user?: any) => {
  const value = String(email || '').trim();
  if (validEmailPattern.test(value)) return value;
  return isSuperAdmin(user) && String(user?.userName || '').trim() === 'tier0' ? defaultProfileEmail : value;
};

const normalizeHomePage = (homePage?: string | null) => {
  const value = String(homePage || '').trim();
  return value.startsWith('/') && !value.startsWith('//') ? value : '';
};

const routeUri = (item: any) => String(item?.uri || '').trim();
const isLaunchpadAppHomePage = (value: string) => /^\/launchpad\/[^/?#]+\/[^/?#]+\/?$/i.test(value);

export const resolveAllowedHomePage = (homePage?: string | null, resourceList: any[] = [], superAdmin = false) => {
  const normalized = normalizeHomePage(homePage);
  if (superAdmin) {
    return normalized || defaultHomePage;
  }
  const allowedRoutes = resourceList.map(routeUri).filter((uri) => uri.startsWith('/'));
  if (!allowedRoutes.length) {
    return defaultHomePage;
  }
  const permissionRoute = isLaunchpadAppHomePage(normalized) ? '/launchpad' : normalized;
  if (permissionRoute && allowedRoutes.some((uri) => uri.toLowerCase() === permissionRoute.toLowerCase())) {
    return normalized;
  }
  return allowedRoutes.find((uri) => uri.toLowerCase() === defaultHomePage) || allowedRoutes[0] || defaultHomePage;
};

const getCurrentUserConfig = async () => {
  try {
    return await authApi.get('/config');
  } catch {
    return { homePage: defaultHomePage };
  }
};

const getPermissionResources = async (user: any = {}) => {
  const resourceKeys = user?.resourceKeys || [];
  if (user?.superAdmin !== true) {
    return coreResourcesForResourceKeys(resourceKeys);
  }
  try {
    const resources = (await iamApi.get('/resources')) as CoreResource[];
    return Array.isArray(resources) ? resources : [];
  } catch {
    return coreResourcesForResourceKeys(resourceKeys);
  }
};

const buildUserPermissions = (resources: CoreResource[] = [], user?: any, config?: any) => {
  const resourceList = routeUrisForResourceKeys(resources, user?.resourceKeys || []);
  const uiButtons = (user?.uiActions || []).filter(
    (item: string) => item === 'button:*' || String(item || '').startsWith('button:')
  );
  const buttonList = uiButtons.length > 0 ? uiButtons : buttonUrisForResourceKeys(resources, user?.resourceKeys || []);
  const superAdmin = isSuperAdmin(user);

  return {
    resourceList,
    buttonList: superAdmin ? ['button:*'] : buttonList,
    homePage: resolveAllowedHomePage(config?.homePage, resourceList, superAdmin),
    superAdmin,
  };
};

const completeLogin = async (result: any) => {
  if (result?.token) {
    // The backend owns production cookies and their expiry; dev keeps its
    // existing per-origin bearer session without writing a readable JWT cookie.
    setToken(result.token);
  }
  const [resources, config] = await Promise.all([getPermissionResources(result), getCurrentUserConfig()]);
  const permissions = buildUserPermissions(resources as CoreResource[], result, config);
  return {
    ...result,
    sub: String(result?.userId || ''),
    preferredUsername: result?.userName,
    firstName: result?.nickName || result?.userName,
    forceChangePassword: Boolean(result?.forceChangePassword),
    phone: result?.phone,
    email: normalizeProfileEmail(result?.email, result),
    ...permissions,
  };
};

export const loginApi = async (data?: Record<string, unknown>) => {
  const result = await authApi.post('/login', data);
  return completeLogin(result);
};

export type ExternalSSOPending = {
  allowRegistration?: boolean;
  displayName?: string;
  email?: string;
  suggestedUsername?: string;
  mfaAuthenticated?: boolean;
  redirectUri?: string;
};

export const getExternalSSOPending = (provider: string, ticket: string): Promise<ExternalSSOPending> =>
  authApi.get(`/sso/${encodeURIComponent(provider)}/pending`, { params: { ticket }, _noMessage: true });

export const checkExternalSSOUsername = (
  provider: string,
  ticket: string,
  username: string
): Promise<{ available: boolean }> =>
  authApi.get(`/sso/${encodeURIComponent(provider)}/username-availability`, {
    params: { ticket, username },
    _noMessage: true,
  });

export const completeExternalSSO = async (provider: string, ticket: string, username: string) => {
  const result = await authApi.post(
    `/sso/${encodeURIComponent(provider)}/complete`,
    { ticket, username },
    { _noMessage: true }
  );
  return completeLogin(result);
};

export const linkExternalSSO = async (provider: string, ticket: string, username: string, password: string) => {
  const result = await authApi.post(
    `/sso/${encodeURIComponent(provider)}/link`,
    { ticket, username, password },
    { _noMessage: true }
  );
  return completeLogin(result);
};

export const externalSSOStartURL = (provider: string, redirectUri?: string) => {
  const query = redirectUri ? `?redirectUri=${encodeURIComponent(redirectUri)}` : '';
  return `/api/core/auth/sso/${encodeURIComponent(provider)}/start${query}`;
};
// 获取用户信息
export const getUserInfo = async () => {
  const user = await authApi.get('/me');
  const [resources, config] = await Promise.all([getPermissionResources(user), getCurrentUserConfig()]);
  const coreResources = resources as CoreResource[];
  const permissions = buildUserPermissions(coreResources, user, config);
  return {
    firstTimeLogin: user?.isRandomPwd ? 1 : 0,
    forceChangePassword: Boolean(user?.forceChangePassword),
    tipsEnable: 0,
    sub: String(user?.userId || ''),
    preferredUsername: user?.userName,
    roleCode: user?.roleCode,
    firstName: user?.nickName || user?.userName,
    email: normalizeProfileEmail(user?.email, user),
    phone: user?.phone,
    enabled: true,
    roleList: [],
    resourceKeys: user?.resourceKeys || [],
    ...permissions,
    denyResourceList: [],
  };
};

export const logoutApi = async () => {
  // HttpOnly credentials can only be cleared by the server. Do not present a
  // failed logout as a cleared session while the credential is still active.
  await authApi.post('/logout');
  removeToken();
};
