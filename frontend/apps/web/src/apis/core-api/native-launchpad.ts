import { CustomAxiosConfigEnum } from '@/utils/request';
import { coreApi } from './core-adapter';
import type { NativeAppInstallation } from './native-app';

export type NativeLaunchpadItem = NativeAppInstallation & { lastOpenedAt?: number; isPinned?: boolean };
export interface NativeLaunchpadFolder {
  id: string;
  name: string;
  appIds: string[];
}

export interface NativeLaunchpadPreferences {
  revision: number;
  orderedAppIds: string[];
  pinnedAppIds: string[];
  folders?: NativeLaunchpadFolder[];
}
export interface NativeLaunchpadSnapshot {
  items: NativeLaunchpadItem[];
  preferences: NativeLaunchpadPreferences;
}

const quiet = { [CustomAxiosConfigEnum.NoMessage]: true };
export const getNativeLaunchpad = () =>
  coreApi.get('/app-runtime/launchpad', quiet) as Promise<NativeLaunchpadSnapshot>;
export const saveNativeLaunchpadPreferences = (preferences: NativeLaunchpadPreferences) =>
  coreApi.put('/app-runtime/launchpad/preferences', preferences, quiet) as Promise<NativeLaunchpadPreferences>;
export const recordNativeLaunchpadView = (appId: string) =>
  coreApi.post(`/app-runtime/launchpad/apps/${encodeURIComponent(appId)}/view`, {}, quiet) as Promise<{
    appId: string;
    lastOpenedAt: number;
  }>;
