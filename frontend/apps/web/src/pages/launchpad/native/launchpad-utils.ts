import type { NativeLaunchpadItem, NativeLaunchpadPreferences } from '@/apis/core-api/native-launchpad';

export const NATIVE_LAUNCHPAD_SEARCH_EVENT = 'native-launchpad:search';
export const openNativeLaunchpadSearch = () => window.dispatchEvent(new Event(NATIVE_LAUNCHPAD_SEARCH_EVENT));
const nameCollator = new Intl.Collator('zh-Hans-CN', { numeric: true, sensitivity: 'base' });

/** 服务端个人顺序优先；失效/重复项忽略，新应用以稳定名称和 UUID 顺序追加。 */
export function arrangeNativeApps(items: NativeLaunchpadItem[], orderedAppIds: string[]): NativeLaunchpadItem[] {
  const remaining = new Map(
    [...items]
      .filter((app) => app.canOpen && app.status === 'running' && !app.purgePending)
      .sort((a, b) => nameCollator.compare(a.name, b.name) || a.appId.localeCompare(b.appId))
      .map((app) => [app.appId, app])
  );
  const ordered: NativeLaunchpadItem[] = [];
  orderedAppIds.forEach((id) => {
    const app = remaining.get(id);
    if (app) ordered.push(app);
    remaining.delete(id);
  });
  return [...ordered, ...remaining.values()];
}

export function normalizeNativePreferences(
  items: NativeLaunchpadItem[],
  preferences: NativeLaunchpadPreferences
): NativeLaunchpadPreferences {
  const apps = arrangeNativeApps(items, preferences.orderedAppIds);
  const available = new Set(apps.map((app) => app.appId));
  const assigned = new Set<string>();
  const folders = preferences.folders?.flatMap((folder) => {
    const appIds = folder.appIds.filter((id) => {
      if (!available.has(id) || assigned.has(id)) return false;
      assigned.add(id);
      return true;
    });
    return appIds.length ? [{ ...folder, appIds }] : [];
  });
  return {
    revision: preferences.revision,
    ...(folders && { folders }),
    orderedAppIds: apps.map((app) => app.appId),
    pinnedAppIds: [...new Set(preferences.pinnedAppIds)].filter((id) => available.has(id)),
  };
}

export const matchesNativeApp = (app: NativeLaunchpadItem, search: string) =>
  `${app.name}\n${app.description || ''}`.toLocaleLowerCase().includes(search.trim().toLocaleLowerCase());

/** 仅允许 http(s)，拒绝协议相对地址、凭据和控制字符。 */
export function safeNativeAppUrl(value: string | undefined, origin: string): string | undefined {
  if (
    !value ||
    [...value].some((character) => character.charCodeAt(0) <= 32) ||
    value.includes('\\') ||
    value.startsWith('//')
  )
    return undefined;
  try {
    const url = new URL(value, origin);
    if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password) return undefined;
    return url.href;
  } catch {
    return undefined;
  }
}

/** 先同步预留窗口，才能识别弹窗拦截；在加载业务 URL 前断开 opener。 */
export function openNativeAppWindow(url: string, browser: Pick<Window, 'open'> = window): boolean {
  const popup = browser.open('about:blank', '_blank');
  if (!popup) return false;
  try {
    popup.opener = null;
    const referrerPolicy = popup.document.createElement('meta');
    referrerPolicy.name = 'referrer';
    referrerPolicy.content = 'no-referrer';
    popup.document.head.appendChild(referrerPolicy);
    popup.location.replace(url);
    return true;
  } catch {
    popup.close();
    return false;
  }
}
