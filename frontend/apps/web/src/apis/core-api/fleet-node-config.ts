import { coreApi } from './core-adapter';

export const DEFAULT_FLEET_UPLOAD_INTERVAL_MS = 5000;
export type FleetUploadPolicy = { mode: 'immediate' } | { mode: 'periodic'; flushIntervalMs: number };
export type FleetUploadPolicyConfig = { revision: number; config: FleetUploadPolicy; effectiveAt: number };

export const DEFAULT_FLEET_RETENTION_DAYS = 7;
export const MAX_FLEET_RETENTION_DAYS = 35;
export type FleetSampleRetentionPolicy = {
  mode: 'disabled' | 'preview' | 'enabled';
  strategy: 'rows';
  maxAgeDays: number;
};
export type FleetSampleRetentionConfig = {
  revision: number;
  config: FleetSampleRetentionPolicy;
  status?: {
    supported: boolean;
    reason?: string;
    eligibleSamples: number;
    deletedSamples: number;
    checkedAt: number;
    more?: boolean;
  };
};

export const getFleetSampleRetention = (): Promise<FleetSampleRetentionConfig> =>
  coreApi.post('/v2/uns/edges/config/get', { section: 'sampleRetention' }, { _noMessage: true });

export const saveFleetSampleRetention = (
  config: FleetSampleRetentionPolicy,
  expectedRevision: number
): Promise<FleetSampleRetentionConfig> =>
  coreApi.post('/v2/uns/edges/config/update', { section: 'sampleRetention', config, expectedRevision }, { _noMessage: true });

export const getFleetUploadPolicy = (): Promise<FleetUploadPolicyConfig> =>
  coreApi.post('/v2/uns/edges/config/get', { section: 'uploadPolicy' }, { _noMessage: true });

export const saveFleetUploadPolicy = (
  config: FleetUploadPolicy,
  expectedRevision: number
): Promise<FleetUploadPolicyConfig> =>
  coreApi.post('/v2/uns/edges/config/update', { section: 'uploadPolicy', config, expectedRevision }, { _noMessage: true });
