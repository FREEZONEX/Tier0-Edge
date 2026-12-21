import {
  compareRuntimeInt64,
  requireRuntimeInt64,
  type RuntimeInt64,
} from '../../../../../apis/core-api/runtime-int64.ts';
import { useEffect, useMemo, useState } from 'react';
import { createMqttTopicObserver } from '@/apis/core-api/mqtt-auth';
import { useBaseStore } from '@/stores/base';
import { resolveMqttWebsocketUrl } from '@/utils/mqtt';
import { hasPermission } from '@/utils/auth';
import { ButtonPermission } from '@/common-types/button-permission';
import {
  idleTopics,
  observeNamespaceTopics,
  type TopicPayloadMode,
  type TopicSnapshot,
} from './namespace-topic-subscription';

export function useNamespaceTopics(
  sourceIDs: readonly RuntimeInt64[],
  mode: TopicPayloadMode = 'history',
  configKey = ''
): TopicSnapshot {
  const systemInfo = useBaseStore((state) => state.systemInfo);
  const url = systemInfo?.managedMqttEnabled ? resolveMqttWebsocketUrl(systemInfo) : '';
  const allowed = !!url && hasPermission(ButtonPermission['uns.sourceManage']);
  const sourceKey = JSON.stringify([...new Set(sourceIDs.map(requireRuntimeInt64))].sort(compareRuntimeInt64));
  const scope = useMemo(
    () => ({ ids: JSON.parse(sourceKey) as string[], allowed, configKey, url }),
    [sourceKey, allowed, configKey, url]
  );
  const [snapshot, setSnapshot] = useState<{ scope: typeof scope; data: TopicSnapshot }>();
  useEffect(() => {
    if (!scope.allowed || !scope.ids.length) return;
    const controller = new AbortController();
    const stop = observeNamespaceTopics(
      async () => {
        const [lease, { default: mqtt }] = await Promise.all([
          createMqttTopicObserver(scope.ids, controller.signal),
          import('mqtt'),
        ]);
        controller.signal.throwIfAborted();
        if (!lease.sources.length || !lease.username || !lease.password)
          throw new Error('Topic observation unavailable');
        // Only connect to the platform endpoint. Never send credentials to a Source's external broker.
        const client = mqtt.connect(scope.url, {
          clientId: lease.clientId,
          username: lease.username,
          password: lease.password,
          clean: true,
          reconnectPeriod: 0,
          resubscribe: false,
          connectTimeout: 8000,
        });
        return { client, sources: lease.sources, partial: false };
      },
      (data) => setSnapshot({ scope, data }),
      mode
    );
    return () => {
      controller.abort();
      stop();
    };
  }, [scope, mode]);
  if (!allowed) return { ...idleTopics, status: 'unavailable' };
  return snapshot?.scope === scope ? snapshot.data : idleTopics;
}
