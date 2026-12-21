import { ApiWrapper } from '@/utils';

const dataCatalogApi = new ApiWrapper('/api/core/datacatalog');

export type OpenLineageProfile = 'atlan' | 'snowflake' | 'generic';

export type OpenLineageAuthType = 'bearer' | 'none';

export interface OpenLineageSettings {
  enabled: boolean;
  endpoint?: string;
  authType?: OpenLineageAuthType;
  /** Read-only: a token is saved. The token itself is never returned. */
  hasToken?: boolean;
  path?: string;
  profile?: OpenLineageProfile;
  jobNamespace?: string;
  datasetNamespace?: string;
  intervalSeconds?: number;
  includeApps: boolean;
  revision: number;
  updatedAt?: number;
}

export interface OpenLineageFailure {
  job: string;
  attempts: number;
  error: string;
  updatedAt: number;
  abandoned: boolean;
}

export interface OpenLineageStatus {
  lastRunAt: number;
  lastError?: string;
  lastSummary: { jobs: number; enqueued: number; removed: number; retried: number; full: boolean };
  jobs: number;
  delivered: number;
  pending: number;
  retrying: number;
  failed: number;
  failures: OpenLineageFailure[];
}

export interface OpenLineageView {
  settings: OpenLineageSettings;
  /** The saved token can no longer be decrypted and must be entered again. */
  tokenUnreadable?: boolean;
  defaultDatasetNamespace: string;
  defaultPaths: Record<OpenLineageProfile, string>;
  status: OpenLineageStatus;
}

export const getOpenLineage = async (signal?: AbortSignal) =>
  dataCatalogApi.get('/openlineage', { signal }) as Promise<OpenLineageView>;

/** An empty token keeps the saved one while the address keeps its scheme, host and port. */
export const updateOpenLineage = async (settings: Omit<OpenLineageSettings, 'hasToken'> & { token?: string }) =>
  dataCatalogApi.put('/openlineage', settings) as Promise<OpenLineageView>;

export const syncOpenLineage = async (full = false) =>
  dataCatalogApi.post('/openlineage/sync', { full }) as Promise<OpenLineageView>;
