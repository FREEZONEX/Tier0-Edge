import { useCallback, useEffect, useRef, useState } from 'react';
import { App } from 'antd';
import { useMemoizedFn } from 'ahooks';
import {
  getNativeLaunchpad,
  saveNativeLaunchpadPreferences,
  type NativeLaunchpadPreferences,
  type NativeLaunchpadSnapshot,
} from '@/apis/core-api/native-launchpad';
import { useActivate, usePageIsShow } from '@/contexts/tabs-lifecycle-context';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import { folderLayout, type LaunchpadEntry } from './launchpad-folders';
import { arrangeNativeApps, normalizeNativePreferences } from './launchpad-utils';

/** 每个页面实例独立加载；保存期间锁定变更，避免并发写入同一 revision。 */
export function useNativeLaunchpad() {
  const t = useTranslate('NativeLaunchpad');
  const { message } = App.useApp();
  const userId = useBaseStore((state) => state.currentUserInfo?.sub);
  const isShow = usePageIsShow();
  const [snapshot, setSnapshot] = useState<NativeLaunchpadSnapshot>();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState(false);
  const [saving, setSaving] = useState(false);
  const current = useRef<NativeLaunchpadSnapshot>();
  const mounted = useRef(false);
  const request = useRef(0);
  const mutation = useRef(0);
  const saveLock = useRef(false);

  const reload = useMemoizedFn(async () => {
    if (!mounted.current || saveLock.current || isShow?.current === false) return;
    const sequence = ++request.current;
    const requestedBy = useBaseStore.getState().currentUserInfo?.sub;
    const isCurrent = () =>
      mounted.current && sequence === request.current && useBaseStore.getState().currentUserInfo?.sub === requestedBy;
    setLoading(true);
    try {
      const result = await getNativeLaunchpad();
      if (!isCurrent()) return;
      const items = arrangeNativeApps(result.items, result.preferences.orderedAppIds);
      const next = { items, preferences: normalizeNativePreferences(items, result.preferences) };
      current.current = next;
      setSnapshot(next);
      setError(false);
    } catch {
      if (!isCurrent()) return;
      // 无法确认权限/运行状态时不继续暴露旧卡片，也不把失败显示为空列表。
      current.current = undefined;
      setSnapshot(undefined);
      setError(true);
    } finally {
      if (isCurrent()) setLoading(false);
    }
  });

  useEffect(() => {
    mounted.current = true;
    void reload();
    const refresh = () => {
      if (!document.hidden && isShow?.current !== false) void reload();
    };
    window.addEventListener('focus', refresh);
    window.addEventListener('native-app-roles-updated', refresh);
    document.addEventListener('visibilitychange', refresh);
    const timer = window.setInterval(refresh, 30_000);
    const stop = () => {
      mounted.current = false;
      request.current++;
      mutation.current++;
      window.clearInterval(timer);
      window.removeEventListener('focus', refresh);
      window.removeEventListener('native-app-roles-updated', refresh);
      document.removeEventListener('visibilitychange', refresh);
    };
    return stop;
  }, [reload, isShow]);
  // TabWrapper 在父级 effect 中更新可见性；子级激活回调需等本轮 effects 完成。
  useActivate(
    useCallback(() => {
      queueMicrotask(() => void reload());
    }, [reload])
  );

  const savePreferences = useCallback(
    async (change: (previous: NativeLaunchpadPreferences) => NativeLaunchpadPreferences, optimistic = true) => {
      const previous = current.current;
      if (!previous || saveLock.current) return false;
      saveLock.current = true;
      const sequence = ++mutation.current;
      const savedBy = useBaseStore.getState().currentUserInfo?.sub;
      const isCurrent = () =>
        mounted.current && sequence === mutation.current && useBaseStore.getState().currentUserInfo?.sub === savedBy;
      request.current++;
      setLoading(false);
      setSaving(true);
      const preferences = normalizeNativePreferences(previous.items, change(previous.preferences));
      if (optimistic) {
        current.current = { ...previous, preferences };
        setSnapshot(current.current);
      }
      let success = false;
      try {
        const result = await saveNativeLaunchpadPreferences(preferences);
        if (!isCurrent()) return false;
        const next = { ...previous, preferences: normalizeNativePreferences(previous.items, result) };
        current.current = next;
        setSnapshot(next);
        success = true;
      } catch {
        if (!isCurrent()) return false;
        current.current = previous;
        setSnapshot(previous);
        void message.error(t('saveFailed'));
      } finally {
        if (isCurrent()) {
          saveLock.current = false;
          // 成功也重拉：保存期间停止、撤权或其他窗口的更新必须重新核对。
          await reload();
          if (isCurrent()) setSaving(false);
        }
      }
      return success && isCurrent();
    },
    [message, reload, t]
  );

  const togglePin = useCallback(
    (appId: string) =>
      savePreferences((previous) => ({
        ...previous,
        pinnedAppIds: previous.pinnedAppIds.includes(appId)
          ? previous.pinnedAppIds.filter((id) => id !== appId)
          : [...previous.pinnedAppIds, appId],
      })),
    [savePreferences]
  );
  const saveLayout = useCallback(
    async (root: LaunchpadEntry[], expectedRevision: number, optimistic = false) => {
      if (!mounted.current || userId !== useBaseStore.getState().currentUserInfo?.sub) return false;
      // 弹窗或撤销操作可能晚于下一次刷新，不能用新版本号覆盖后续修改。
      if (current.current?.preferences.revision !== expectedRevision) {
        void message.error(t('saveFailed'));
        await reload();
        return false;
      }
      return savePreferences((previous) => ({ ...previous, ...folderLayout(root) }), optimistic);
    },
    [userId, message, t, reload, savePreferences]
  );

  return {
    apps: arrangeNativeApps(snapshot?.items ?? [], snapshot?.preferences.orderedAppIds ?? []),
    preferences: snapshot?.preferences,
    loading,
    error,
    saving,
    reload,
    togglePin,
    saveLayout,
  };
}
