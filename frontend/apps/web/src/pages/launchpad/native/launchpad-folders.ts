import type { NativeLaunchpadFolder, NativeLaunchpadItem } from '@/apis/core-api/native-launchpad';

export const MAX_LAUNCHPAD_FOLDERS = 100;
export type LaunchpadEntry = NativeLaunchpadItem | NativeLaunchpadFolder;

export const entryKey = (entry: LaunchpadEntry) => ('appIds' in entry ? `folder:${entry.id}` : entry.appId);

/** 保留原有的扁平排序协议，文件夹在首页占据其首个成员的位置。 */
export function rootEntries(apps: NativeLaunchpadItem[], folders: NativeLaunchpadFolder[]): LaunchpadEntry[] {
  const membership = new Map<string, NativeLaunchpadFolder>();
  for (const folder of folders) {
    for (const id of folder.appIds) membership.set(id, folder);
  }
  const seen = new Set<string>();
  const root: LaunchpadEntry[] = [];
  for (const app of apps) {
    const folder = membership.get(app.appId);
    if (!folder) root.push(app);
    else if (!seen.has(folder.id)) {
      seen.add(folder.id);
      root.push(folder);
    }
  }
  return root;
}

export function folderLayout(root: LaunchpadEntry[]) {
  const orderedAppIds: string[] = [];
  const folders: NativeLaunchpadFolder[] = [];
  for (const entry of root) {
    if ('appIds' in entry) {
      folders.push(entry);
      orderedAppIds.push(...entry.appIds);
    } else orderedAppIds.push(entry.appId);
  }
  return { orderedAppIds, folders };
}

/** 按当前排列移到目标末尾；不指定目标即移到首页。最后一个成员移出时一并移除文件夹。 */
export function moveApps(
  root: LaunchpadEntry[],
  apps: NativeLaunchpadItem[],
  target?: NativeLaunchpadFolder
): LaunchpadEntry[] {
  const ids = new Set(apps.map((app) => app.appId));
  const next: LaunchpadEntry[] = [];
  let appended = false;
  for (const entry of root) {
    if ('appIds' in entry) {
      const appIds = entry.appIds.filter((id) => !ids.has(id));
      if (entry.id === target?.id) {
        appIds.push(...ids);
        appended = true;
      }
      if (appIds.length) next.push({ ...entry, appIds });
    } else if (!ids.has(entry.appId)) next.push(entry);
  }
  if (!target) next.push(...apps);
  else if (!appended && ids.size) next.push({ ...target, appIds: [...ids] });
  return next;
}
