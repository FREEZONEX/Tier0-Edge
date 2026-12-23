import { CustomAxiosConfigEnum } from '@/utils/request';
import { unsV2Api } from './uns-v2';
import { coreApi } from './core-adapter';

type NativeAppErrorFormatter = (key: string, values: Record<string, string | number>, fallback: string) => string;

const configurationErrors: Record<string, string> = {
  'App trash impact changed; review the affected Collections again': 'nativeApp.impactChanged',
  'Invalid App access mode': 'nativeApp.invalidAccessMode',
  'Invalid App access port': 'nativeApp.invalidAccessPort',
  'Invalid App domain': 'nativeApp.invalidDomain',
  'Duplicate App domain': 'nativeApp.duplicateDomain',
  'App domain limit exceeded': 'nativeApp.domainLimit',
  'App gateway is unavailable': 'nativeApp.accessUnavailable',
  'App gateway public host is unavailable': 'nativeApp.publicHostUnavailable',
  'App gateway ownership conflict': 'nativeApp.gatewayOwnershipConflict',
  'App domain is required': 'nativeApp.domainRequired',
  'App domain suffix is unavailable': 'nativeApp.domainSuffixUnavailable',
  'App entry is unavailable': 'nativeApp.entryUnavailable',
  'App access port is outside the configured range': 'nativeApp.accessPortRange',
  'App access port is already in use': 'nativeApp.accessPortConflict',
  'App domain is already in use': 'nativeApp.domainConflict',
  'App domain conflicts with a platform entry': 'nativeApp.platformDomainConflict',
  'App operation conflicts with an existing request': 'nativeApp.configurationConflict',
  'App configuration unavailable': 'nativeApp.configurationUpdateFailed',
  'App configuration update failed; previous configuration restored': 'nativeApp.configurationRestored',
  'App configuration update failed and rollback failed': 'nativeApp.configurationRollbackFailed',
  'Only runtime environment variables can be updated here': 'nativeApp.runtimeEnvironmentOnly',
  'Secret environment variables must remain secret': 'nativeApp.secretRequired',
};
export const nativeAppErrorMessage = (error: unknown, fallback: string, format?: NativeAppErrorFormatter): string => {
  const translated = (key: string, values: Record<string, string | number> = {}, original = key) =>
    format ? format(key, values, original) : original;
  if (typeof error !== 'object' || error === null) return translated(fallback);
  const failure = error as { msg?: unknown; message?: unknown };
  const message =
    typeof failure.msg === 'string' && failure.msg.trim()
      ? failure.msg.trim()
      : typeof failure.message === 'string'
        ? failure.message.trim()
        : '';
  if (/^timeout of \d+ms exceeded$/i.test(message)) return translated('common.requestTimeout');
  if (message === 'Network Error') return translated('common.networkFailed');
  if (message === 'This App is in the Recycle Bin; restore it before updating')
    return translated('nativeApp.recycleBinUpdateBlocked', {}, message);
  if (configurationErrors[message]) return translated(configurationErrors[message], {}, message);
  if (message.startsWith('App gateway TLS certificate: '))
    return translated(
      'nativeApp.gatewayTLSCertificate',
      { reason: message.slice('App gateway TLS certificate: '.length) },
      message
    );
  return translated(message || fallback);
};

export interface NativeAppEnvironment {
  key: string;
  value?: string;
  scope: 'build' | 'runtime' | 'both';
  secret: boolean;
  configured?: boolean;
}
export type NativeAppAccessMode = 'path' | 'port' | 'subdomain';
export interface NativeAppAccessCapabilities {
  enabled: boolean;
  modes: NativeAppAccessMode[];
  defaultMode: NativeAppAccessMode;
  portRangeStart: number;
  portRangeEnd: number;
  domainSuffix: string;
  externalHost: string;
  reasonCode?: string;
}
export interface NativeAppConfiguration {
  accessMode: NativeAppAccessMode;
  port: number;
  domains: string[];
  name: string;
  description: string;
  iconAssetId: string;
  coverAssetId: string;
  environment: NativeAppEnvironment[];
}
export interface NativeAppCapabilities {
  access?: NativeAppAccessCapabilities;
  reason?: string;
}
export type NativeAppMetadataChange =
  'schema' | 'sampleSchema' | 'indexes' | 'name' | 'description' | 'directory' | 'permissions';
export interface NativeAppMetadataChangeDetail {
  kind: string;
  path: string;
  before: string;
  after: string;
}
export interface NativeAppBundle {
  configuration?: NativeAppConfiguration;
  capabilities?: NativeAppCapabilities;
  name: string;
  description?: string;
  version?: string;
  sourceAppId?: string;
  packageName?: string;
  existingApp?: { appId: string; name: string; version: string; samePackage: boolean };
  runtime: { entry?: string; startScript?: string; buildScript?: string; packageManager?: string };
  ignoredResources: string[];
  invalidRoles?: boolean;
  rolePlan?: {
    digest: string;
    items: {
      role_key: string;
      name: string;
      description?: string;
      existingName?: string;
      existingDescription?: string;
    }[];
  };
  metadata?: { schemaVersion: number; namespace: string };
  collectionPlanDigest?: string;
  cloudCollections?: {
    collections: {
      alias: string;
      collectionId: string;
      exportedCount: number;
      ownedBySourceApp: boolean;
      truncated: boolean;
    }[];
  };
  metadataPlan?: {
    kind: 'collection' | 'source' | 'stream';
    key: string;
    resourceId?: string;
    alias: string;
    collectionId: string;
    name: string;
    action: 'create' | 'reuse' | 'update' | 'retain';
    changes?: NativeAppMetadataChange[];
    changeDetails?: NativeAppMetadataChangeDetail[];
    permissions: string[];
  }[];
}
export interface NativeAppGrant {
  alias: string;
  collectionId: string;
  permissions: string[];
}
export interface NativeAppInstallation {
  updatedAt?: number;
  purgePending?: boolean;
  iconAssetId?: string;
  coverAssetId?: string;
  iconUrl?: string;
  coverUrl?: string;
  importTruncated?: boolean;
  description: string;
  definitionRevision: number;
  roles?: { id: string; name: string }[];
  canOpen: boolean;
  appId: string;
  name: string;
  version: string;
  status: string;
  desiredState: string;
  stage: string;
  lastError: string;
  entryPath: string;
  entryUrl?: string;
  accessUrls?: string[];
  openUrl?: string;
}
export const nativeAppOpenUrl = (app: NativeAppInstallation) => app.openUrl || app.entryPath;

export const NATIVE_APP_DOMAIN_LIMIT = 20;
const domainLabel = '[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?';
const domainPattern = new RegExp(`^(?:${domainLabel}\\.)+${domainLabel}$`);
const normalizeNativeAppDomain = (domain: string) => {
  const name = domain.trim().toLowerCase();
  if (!/[^\p{ASCII}]/u.test(name)) return name;
  try {
    return new URL(`http://${name}`).hostname;
  } catch {
    return name;
  }
};

export const nativeAppAccessError = (
  configuration: NativeAppConfiguration,
  capabilities?: NativeAppCapabilities
): string => {
  const mode = configuration.accessMode || 'path';
  if (!['path', 'port', 'subdomain'].includes(mode)) return 'nativeApp.invalidAccessMode';
  if (mode === 'path') return '';
  const access = capabilities?.access;
  if (!access?.enabled || !access.modes.includes(mode)) return 'nativeApp.accessUnavailable';
  if (mode === 'port') {
    if (!Number.isInteger(configuration.port) || configuration.port < 0 || configuration.port > 65535)
      return 'nativeApp.invalidAccessPort';
    if (configuration.port && (configuration.port < access.portRangeStart || configuration.port > access.portRangeEnd))
      return 'nativeApp.accessPortRange';
    return '';
  }
  if (!configuration.domains.length) return 'nativeApp.domainRequired';
  if (configuration.domains.length > NATIVE_APP_DOMAIN_LIMIT) return 'nativeApp.domainLimit';
  const domains = configuration.domains.map(normalizeNativeAppDomain);
  if (
    configuration.domains.some((domain) => /[\s\\/:*?#@%]/u.test(domain.trim())) ||
    domains.some(
      (domain) => domain.length > 253 || !domainPattern.test(domain) || /^(?:\d{1,3}\.){3}\d{1,3}$/.test(domain)
    )
  )
    return 'nativeApp.invalidDomain';
  if (new Set(domains).size !== domains.length) return 'nativeApp.duplicateDomain';
  return '';
};

export const normalizeNativeAppAccess = (configuration: NativeAppConfiguration): NativeAppConfiguration => ({
  name: configuration.name,
  description: configuration.description,
  iconAssetId: configuration.iconAssetId,
  coverAssetId: configuration.coverAssetId,
  environment: configuration.environment,
  accessMode: configuration.accessMode || 'path',
  port: configuration.accessMode === 'port' ? configuration.port : 0,
  domains: configuration.accessMode === 'subdomain' ? configuration.domains.map(normalizeNativeAppDomain) : [],
});

export interface NativeAppJob {
  jobId: string;
  appId: string;
  status: 'pending' | 'running' | 'succeeded' | 'failed' | 'canceled';
  stage: string;
  error?: string;
}
const quiet = { [CustomAxiosConfigEnum.NoMessage]: true };
export const listNativeApps = (archived = false, launchable = false) =>
  coreApi.get('/app-runtime/apps', { ...quiet, params: { archived, launchable } }) as Promise<{
    items: NativeAppInstallation[];
    total: number;
  }>;
export const previewNativeApp = (fileId: string) =>
  coreApi.post('/app-runtime/preview', { fileId }, quiet) as Promise<NativeAppBundle>;
export const getNativeAppConfiguration = (appId: string) =>
  coreApi.get(`/app-runtime/apps/${encodeURIComponent(appId)}/configuration`, quiet) as Promise<{
    configuration: NativeAppConfiguration;
    capabilities: NativeAppCapabilities;
    revision: number;
  }>;
export const updateNativeAppConfiguration = (
  appId: string,
  data: { expectedRevision: number; environment: NativeAppEnvironment[] }
) =>
  coreApi.put(
    `/app-runtime/apps/${encodeURIComponent(appId)}/configuration`,
    {
      expectedRevision: data.expectedRevision,
      environment: data.environment.map(({ key, value, scope, secret }) => ({ key, value, scope, secret })),
    },
    {
      ...quiet,
      timeout: 180000,
    }
  ) as Promise<{
    appId: string;
    configuration: NativeAppConfiguration;
    revision: number;
    changed: boolean;
    restarted: boolean;
  }>;
export const nativeAppAssetUrl = (assetId?: string) =>
  assetId ? `/api/core/assets/${encodeURIComponent(assetId)}/download` : undefined;
export const installNativeApp = (data: {
  configuration?: NativeAppConfiguration;
  fileId: string;
  appId?: string;
  idempotencyKey: string;
  collections: NativeAppGrant[];
  skipInvalidRoles?: boolean;
  rolePlanDigest?: string;
  collectionPlanDigest?: string;
  renameRoleKeys?: string[];
}) => coreApi.post('/app-runtime/install', data, quiet) as Promise<NativeAppJob>;
export const getNativeAppJob = (jobId: string) =>
  coreApi.get(`/app-runtime/jobs/${encodeURIComponent(jobId)}`, quiet) as Promise<NativeAppJob>;
export type NativeAppAction = 'start' | 'stop' | 'restart' | 'uninstall' | 'refreshCredentials';
export const actOnNativeApp = (appId: string, action: NativeAppAction) =>
  coreApi.post(`/app-runtime/apps/${encodeURIComponent(appId)}/actions`, { action }, { ...quiet, timeout: 180000 });
export const getNativeAppLogs = (appId: string) =>
  coreApi.get(`/app-runtime/apps/${encodeURIComponent(appId)}/logs`, quiet) as Promise<{ text: string }>;

// 本地文件上传不依赖 S3/分片直传；使用精确的字符串 filePath，避免雪花 ID 的 JS 精度损失。
export const uploadNativeApp = async (file: File, signal: AbortSignal, onProgress: (percent: number) => void) => {
  const result = (await coreApi.uploads('/assets', [{ name: 'file', value: file, fileName: file.name }], {
    ...quiet,
    method: 'post',
    timeout: 0,
    signal,
    onUploadProgress: (event) => {
      if (event.total) onProgress(Math.min(100, Math.round((event.loaded / event.total) * 100)));
    },
  })) as { list: { filePath: string }[] };
  return result.list[0];
};

export type WorkspaceRole = {
  key: string;
  name: string;
  description: string;
  revision: number;
  canDelete: boolean;
  userIds?: string[];
  groupIds?: string[];
};
type DirectoryEntry = { id: string; name: string; memberIds?: string[] };
export interface BusinessRoleDirectory {
  roles: WorkspaceRole[];
  users: DirectoryEntry[];
  groups: DirectoryEntry[];
  bindings: (DirectoryEntry & { key: string; trashed: boolean })[];
}
export const getBusinessRoles = () =>
  coreApi.get('/app-runtime/business-roles', quiet) as Promise<BusinessRoleDirectory>;
const rolesUpdated = <T>(result: T): T => {
  window.dispatchEvent(new Event('native-app-roles-updated'));
  return result;
};
export type RoleAssignmentTarget = { kind: 'user' | 'group' | 'role'; id: string; name: string };
export const replaceBusinessRoleAssignments = (
  target: RoleAssignmentTarget,
  roleKeys: string[],
  expectedRoleKeys: string[]
) =>
  coreApi
    .post(
      '/app-runtime/business-role-assignments/update',
      { targetType: target.kind, targetId: target.id, roleKeys, expectedRoleKeys },
      quiet
    )
    .then(rolesUpdated);
export const getEffectiveRoleMembers = (directory: BusinessRoleDirectory, role: WorkspaceRole) =>
  directory.users.filter(
    (user) =>
      role.userIds?.includes(user.id) ||
      directory.groups.some((group) => role.groupIds?.includes(group.id) && group.memberIds?.includes(user.id))
  );
export const saveBusinessRole = (role: WorkspaceRole) => {
  const { revision, ...fields } = role;
  return coreApi
    .post(
      '/app-runtime/business-roles/' + (revision ? 'update' : 'create'),
      { ...fields, expectedRevision: revision },
      quiet
    )
    .then(rolesUpdated);
};
export const deleteBusinessRole = (role: WorkspaceRole) =>
  coreApi
    .post('/app-runtime/business-roles/delete', { key: role.key, expectedRevision: role.revision }, quiet)
    .then(rolesUpdated);
export interface NativeAppTrashImpact {
  digest: string;
  collections: {
    id: string;
    name: string;
    archived: boolean;
    references: { kind: 'app' | 'topic' | 'source' | 'stream'; id: string; name: string }[];
  }[];
}
export const getNativeAppTrashImpact = (appId: string) =>
  coreApi.get(`/app-runtime/apps/${encodeURIComponent(appId)}/trash-impact`, quiet) as Promise<NativeAppTrashImpact>;
export const purgeNativeApp = (app: NativeAppInstallation, impactDigest: string) =>
  coreApi.post(
    `/app-runtime/apps/${encodeURIComponent(app.appId)}/purge`,
    { expectedRevision: app.definitionRevision, impactDigest },
    quiet
  ) as Promise<string[]>;
export const trashNativeApp = (app: NativeAppInstallation, trashed: boolean, impactDigest?: string) =>
  coreApi.post(
    `/app-runtime/apps/${encodeURIComponent(app.appId)}/trash`,
    { expectedRevision: app.definitionRevision, trashed, impactDigest },
    quiet
  );
export const saveAppDetails = (
  id: string,
  name: string,
  description: string,
  idempotencyKey: string,
  app?: NativeAppInstallation
) =>
  unsV2Api.resourceWrite(app ? '/apps/update' : '/apps/create', {
    id,
    name,
    description,
    idempotencyKey,
    ...(app ? { expectedRevision: app.definitionRevision } : { entry: { basePath: '/apps/' + id, path: '/' } }),
  });
