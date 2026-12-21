import { type RuntimeInt64 } from './runtime-int64.ts';
import { coreApi } from './core-adapter';

export interface StreamTraceSample {
  id: string;
  kind: 'run' | 'receipt';
  entryId: string;
  status: string;
  at: number;
  committedWrites?: number;
}

interface TracePage {
  samples: StreamTraceSample[];
  version: string;
  expiresAt: number;
  serverTime: number;
  cursor?: string;
  stopReason?: 'limit' | 'expired' | 'notDeployed';
}

export const readStreamTrace = (streamId: RuntimeInt64, cursor: string, signal: AbortSignal) =>
  coreApi.post(
    `/uns/streams/${streamId}/trace/read`,
    { cursor },
    { signal, timeout: 10000, _noMessage: true }
  ) as Promise<TracePage>;
