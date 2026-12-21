import { CustomAxiosConfigEnum } from '@/utils/request';
import { coreApi } from './core-adapter';
const silentConfig = {
  [CustomAxiosConfigEnum.NoMessage]: true,
};

export type AppWorkView = 'recent' | 'favorite';
export type AppWorkAction = 'visit' | 'activity' | 'remove' | 'favorite' | 'unfavorite';
export type AppWorkItem = { appId: string; name: string; recordedAt: number; favorite: boolean };
export type AppWorkPage = { items: AppWorkItem[]; total: number; size: number };

export const getAppWork = (view: AppWorkView, page: number): Promise<AppWorkPage> =>
  coreApi.get('/app-runtime/work', { ...silentConfig, params: { view, page } });

export const updateAppWork = (appId: string, action: AppWorkAction) =>
  coreApi.put(`/app-runtime/apps/${encodeURIComponent(appId)}/work`, { action }, silentConfig);

// 访问记录写入失败不影响 App 本身的打开或保存。
export const recordAppWork = (appId: string, action: 'visit' | 'activity') =>
  void updateAppWork(appId, action).catch(() => undefined);
