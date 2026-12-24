import { parseKioskNetworks } from './native-app-kiosk-networks.ts';

// This gateway uses a human session cookie and plain JSON, outside the core API envelope.
export const kioskPath = '/__tier0/kiosk/';

export interface KioskView {
  key: string;
  name?: string;
  description?: string;
  entryPath: string;
  readPaths: string[];
  scopeHash: string;
}

export interface KioskGrant {
  id: string;
  name: string;
  appId: string;
  releaseId: string;
  viewKey: string;
  scopeChanged: boolean;
  createdAt: number;
  lastSeenAt: number;
  expiresAt: number;
  revokedAt: number;
}

export interface KioskAccess {
  appId: string;
  releaseId: string;
  version: string;
  serverTime: number;
  httpLAN: boolean;
  httpPolicy: { enabled: boolean; cidrs: string[]; revision: number };
  views: KioskView[];
  grants: KioskGrant[];
}

export function kioskScreenPath(access: KioskAccess) {
  if (!access.releaseId || !access.views.some((view) => view.scopeHash)) return;
  if (!access.httpLAN) return kioskPath;
  if (access.httpPolicy.enabled) return kioskPath + 'screen/' + encodeURIComponent(access.appId);
}

export function kioskState(access: KioskAccess, grant: KioskGrant) {
  if (grant.revokedAt) return 'nativeApp.kiosk.revoked';
  if (grant.expiresAt && grant.expiresAt <= access.serverTime) return 'nativeApp.kiosk.expired';
  if (
    !access.releaseId ||
    grant.releaseId !== access.releaseId ||
    grant.scopeChanged ||
    !access.views.some((view) => view.key === grant.viewKey)
  )
    return 'nativeApp.kiosk.changed';
  return 'nativeApp.kiosk.active';
}

export function kioskError(error: unknown) {
  switch (error instanceof Error && error.message) {
    case 'login_required':
      return 'nativeApp.kiosk.login';
    case 'admin_required':
      return 'nativeApp.kiosk.admin';
    case 'app_access_required':
      return 'nativeApp.kiosk.appAccess';
    case 'https_required':
      return 'nativeApp.kiosk.https';
    case 'network_denied':
      return 'nativeApp.kiosk.networkDenied';
    case 'invalid_networks':
      return 'nativeApp.kiosk.invalidNetworks';
    case 'policy_changed':
      return 'nativeApp.kiosk.policyChanged';
    case 'code_expired':
      return 'nativeApp.kiosk.invalidCode';
    case 'release_changed':
    case 'view_removed':
    case 'conflict':
      return 'nativeApp.kiosk.conflict';
    default:
      return 'nativeApp.kiosk.unavailable';
  }
}

async function request(path: string, signal: AbortSignal, body?: object) {
  const response = await fetch(kioskPath + 'admin/' + path, {
    signal: AbortSignal.any([signal, AbortSignal.timeout(15000)]),
    credentials: 'same-origin',
    cache: 'no-store',
    redirect: 'error',
    ...(body && { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }),
  });
  const value = await response.json();
  if (!response.ok || (body && value?.ok !== true)) throw new Error(value?.error);
  return value;
}

export async function getKioskAccess(appId: string, signal: AbortSignal): Promise<KioskAccess> {
  const result: KioskAccess = await request('grants/' + encodeURIComponent(appId), signal);
  if (
    result?.appId !== appId ||
    !Number.isFinite(result.serverTime) ||
    typeof result.httpLAN !== 'boolean' ||
    typeof result.httpPolicy?.enabled !== 'boolean' ||
    !Number.isSafeInteger(result.httpPolicy.revision) ||
    result.httpPolicy.revision < 0 ||
    !Array.isArray(result.httpPolicy.cidrs) ||
    result.httpPolicy.cidrs.some((cidr) => typeof cidr !== 'string') ||
    (result.httpPolicy.enabled && !result.httpPolicy.cidrs.length) ||
    !Array.isArray(result.views) ||
    !Array.isArray(result.grants) ||
    result.grants.some((grant) => grant.appId !== appId)
  ) {
    throw new Error('unavailable');
  }
  return result;
}

export async function saveKioskHttpPolicy(
  access: KioskAccess,
  enabled: boolean,
  networks: string,
  signal: AbortSignal
) {
  const { appId, releaseId, httpPolicy } = access;
  if (!releaseId) throw new Error('release_changed');
  const cidrs = enabled ? parseKioskNetworks(networks) : [];
  if (!cidrs) throw new Error('invalid_networks');
  return request('http-policy', signal, { appId, releaseId, revision: httpPolicy.revision, enabled, cidrs });
}

export interface PairScreen {
  name: string;
  code: string;
  viewKey: string;
  hours: number;
  continuous: boolean;
}

export async function approveKiosk(access: KioskAccess, values: PairScreen, signal: AbortSignal) {
  const { appId, releaseId } = access;
  const { name, code, viewKey, hours, continuous } = values;
  const view = access.views.find((item) => item.key === viewKey);
  if (!view?.scopeHash || !releaseId) throw new Error('view_removed');
  if (access.httpLAN && !access.httpPolicy.enabled) throw new Error('network_denied');
  if (!continuous && (!Number.isInteger(hours) || hours < 1 || hours > 8760)) throw new Error('invalid_request');
  return request('approve', signal, {
    appId,
    releaseId,
    scopeHash: view.scopeHash,
    viewKey,
    code: code.trim().toUpperCase(),
    name: name.trim(),
    hours: continuous ? 0 : hours,
  });
}

export const revokeKiosk = (appId: string, id: string, signal: AbortSignal) => request('revoke', signal, { appId, id });
