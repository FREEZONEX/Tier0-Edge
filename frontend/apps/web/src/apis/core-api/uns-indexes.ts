import { ApiWrapper, CustomAxiosConfigEnum } from '@/utils/request';

const api = new ApiWrapper('/api/core/v2/uns');
export type AutoIndexField = { field: string; direction: 'asc' | 'desc'; form: 'json' | 'scalar' };
export type AutoIndexSpec = { paths: string[]; fields: AutoIndexField[] };
export type AutoIndex = {
  id: string;
  name: string;
  physicalNames: string[];
  spec: AutoIndexSpec;
  state: string;
  error?: string;
  pinned: number;
  takenOver: number;
  createdAt: number;
  lastUsedAt: number | null;
  reason: { shapeHash: string; calls: number; p95BeforeMs: number; timeouts: number } | null;
  p95AfterMs: number | null;
  replaces: string[];
};
export type SlowQueryShape = {
  shapeHash: string;
  op: string;
  eq: string[];
  in: string[];
  range: string[];
  sort: { field: string; direction: string }[];
  noIndexable: string[];
  calls: number;
  p95Ms: number;
  timeouts: number;
  advice: { code: string; indexId?: string };
};
export type CollectionIndexes = {
  indexStatus: {
    name: string;
    spec: { path?: string; paths?: string[]; unique?: boolean; target?: string };
    state: string;
    error?: string;
    managedBy: 'app' | 'platform';
  }[];
  autoIndexes: AutoIndex[];
  slowShapes: SlowQueryShape[];
  disabledAutoIndexSpecs: { specKey: string; spec: AutoIndexSpec; disabledAt: number }[];
};
export const unsIndexesApi = {
  read: (collectionId: string, signal?: AbortSignal) =>
    api.post(
      '/discovery/describe',
      { collectionId },
      { signal, [CustomAxiosConfigEnum.NoMessage]: true }
    ) as Promise<CollectionIndexes>,
  pin: (collectionId: string, indexId: string, pinned: boolean) =>
    api.post('/auto-indexes/pin', { collectionId, indexId, action: pinned ? 'pin' : 'unpin' }),
  disable: (collectionId: string, fields: AutoIndexField[], disabled: boolean) =>
    api.post('/auto-indexes/disable', { collectionId, fields, action: disabled ? 'disable' : 'enable' }),
};
