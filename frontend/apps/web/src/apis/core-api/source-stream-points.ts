import { subscribeAuthenticatedEventStream } from '@/utils/request';
import { requireRuntimeInt64 } from './runtime-int64.ts';
import type { StreamSubscription } from './source-stream';

export type PointReading = { key: string; value: unknown; quality: string; sampleTime: number };
export type PointListener = {
  onReadings: (rows: PointReading[], replace: boolean) => void;
  onDisconnect: (retry: boolean) => void;
};

export function subscribeStreamPoints(
  streamId: string,
  body: StreamSubscription & { keys: string[] },
  { onReadings, onDisconnect }: PointListener
) {
  return subscribeAuthenticatedEventStream<{ list?: PointReading[]; retryable?: boolean }>(
    `/api/core/uns/streams/${requireRuntimeInt64(streamId)}/points/subscribe`,
    {
      body,
      onMessage: (data, event) => {
        if (event === 'reset') onDisconnect(data.retryable === true);
        else if (event === 'snapshot' || event === 'change') onReadings(data.list ?? [], event === 'snapshot');
      },
      onError: (error) => {
        const status = error && typeof error === 'object' && 'status' in error ? Number(error.status) : 0;
        onDisconnect(!status || status >= 500 || status === 408 || status === 429);
      },
      onClose: () => onDisconnect(true),
    }
  );
}
