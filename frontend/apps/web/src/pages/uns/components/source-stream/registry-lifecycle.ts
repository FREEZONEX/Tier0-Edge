import { hasRuntimeID, type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import type { FleetResourceLifecycle } from '@/apis/core-api/fleet-native-sources';
import type { Source, Stream } from '@/apis/core-api/source-stream';

export type LifecycleAction<T> = {
  label: string;
  hint?: string;
  skip: (row: T) => string | undefined;
  prepare: (row: T, signal: AbortSignal) => Promise<PreparedLifecycleAction>;
};

export type PreparedLifecycleAction = {
  details?: { active: number; draft: number; historical: number };
  apply: () => Promise<'succeeded' | 'pending'>;
};

const hasIdentity = (row: { id: RuntimeInt64; revision: RuntimeInt64 }) =>
  hasRuntimeID(row.id) && hasRuntimeID(row.revision);

export function sourceLifecycleActions(lifecycle: FleetResourceLifecycle): LifecycleAction<Source>[] {
  return (['enabled', 'disabled'] as const).map((desiredState) => ({
    label: desiredState === 'enabled' ? 'SourceStream.enableSource' : 'SourceStream.disableSource',
    skip: (source) => {
      if (!hasIdentity(source) || (source.desiredState !== 'enabled' && source.desiredState !== 'disabled'))
        return 'fleet.resourceBulk.unsupported';
      if (source.desiredState === desiredState) return 'fleet.resourceBulk.already';
    },
    prepare: async (source, signal) => {
      const { impactRevision, counts } = await lifecycle.sourceStateImpact(source, desiredState, signal);
      if (
        !impactRevision ||
        !counts ||
        ![counts.activeRelease, counts.draft, counts.historicalRelease].every(Number.isSafeInteger)
      )
        throw new Error('Source impact is unavailable');
      return {
        details: { active: counts.activeRelease, draft: counts.draft, historical: counts.historicalRelease },
        apply: async () => {
          const result = await lifecycle.setSourceState(source, desiredState, impactRevision);
          if (result.desiredState !== desiredState) throw new Error('Source desired state is unconfirmed');
          return 'succeeded';
        },
      };
    },
  }));
}

export function streamLifecycleActions(lifecycle: FleetResourceLifecycle): LifecycleAction<Stream>[] {
  return (['start', 'stop'] as const).map((action) => ({
    label: `fleet.rollout.action.${action}Stream`,
    hint: action === 'start' ? 'fleet.resourceBulk.startHint' : 'SourceStream.disableHint',
    skip: (stream) => {
      if (!hasIdentity(stream) || stream.model !== 'program' || !Number.isSafeInteger(stream.activeVersion))
        return 'fleet.resourceBulk.unsupported';
      if (stream.pendingVersion) return 'fleet.resourceBulk.pending';
      if (action === 'start') {
        if (stream.status === 'enabled') return 'fleet.resourceBulk.already';
        if (stream.status === 'draft' || !hasRuntimeID(stream.activeVersion)) return 'fleet.resourceBulk.noRelease';
        if (stream.status !== 'disabled') return 'fleet.resourceBulk.unsupported';
      } else {
        if (stream.status === 'disabled') return 'fleet.resourceBulk.already';
        if (stream.status === 'draft' || stream.activeVersion === 0) return 'SourceStream.status.draft';
        if (stream.status !== 'enabled') return 'fleet.resourceBulk.unsupported';
      }
    },
    prepare: async (stream) => ({
      apply: async () => {
        if (action === 'stop') {
          const result = await lifecycle.stopStream(stream);
          if (result.status !== 'disabled') throw new Error('Stream stop is unconfirmed');
          return 'succeeded';
        }
        const result = await lifecycle.startStream(stream);
        if (result.pendingVersion === stream.activeVersion) return 'pending';
        if (result.status === 'enabled' && result.activeVersion === stream.activeVersion) return 'succeeded';
        throw new Error('Stream start is unconfirmed');
      },
    }),
  }));
}
