import type { FlowTagRow } from './flow-tag-table';
import type { TagLiveValue } from './flow-tag-values';

const REFRESH_INTERVAL_MS = 1000;

export type MqttTagRefresh = { controller: AbortController; samples: Map<string, TagLiveValue> };

export function observeMqttTagValues(
  visibleRows: FlowTagRow[],
  read: (rows: FlowTagRow[], live: MqttTagRefresh) => Promise<void>
) {
  const rows = visibleRows.filter(
    (row) => row.protocol === 'mqtt' && row.direction === 'collect' && row.targetCollectionId
  );
  if (!rows.length) return;
  const samples = new Map<string, TagLiveValue>();
  let timeout: ReturnType<typeof setTimeout>;
  let controller: AbortController | undefined;
  let disposed = false;
  const refresh = async () => {
    if (disposed || document.hidden || controller) return;
    controller = new AbortController();
    try {
      await read(rows, { controller, samples });
    } finally {
      controller = undefined;
      if (!disposed && !document.hidden) timeout = setTimeout(refresh, REFRESH_INTERVAL_MS);
    }
  };
  const onVisibility = () => {
    clearTimeout(timeout);
    if (document.hidden) controller?.abort();
    else void refresh();
  };
  if (!document.hidden) timeout = setTimeout(refresh, REFRESH_INTERVAL_MS);
  document.addEventListener('visibilitychange', onVisibility);
  return () => {
    disposed = true;
    clearTimeout(timeout);
    controller?.abort();
    document.removeEventListener('visibilitychange', onVisibility);
  };
}
