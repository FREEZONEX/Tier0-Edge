import type { PointListener, PointReading } from '@/apis/core-api/source-stream-points';

// Only the cells for the visible keys subscribe. Bulk SSE frames never rebuild the point list or its metadata.
export function pointValueFeed(keys: string[], open: (listener: PointListener) => { close: () => void }) {
  const allowed = new Set(keys);
  const readings = new Map<string, PointReading>();
  const listeners = new Set<() => void>();
  const notify = () => listeners.forEach((listener) => listener());
  let offline = false;
  let terminal = false;

  function start() {
    let connection: ReturnType<typeof open> | undefined;
    let retry: ReturnType<typeof setTimeout> | undefined;
    let delay = 1000;
    function connect() {
      const current = open({
        onReadings(rows, replace) {
          if (connection !== current) return;
          if (replace) readings.clear();
          for (const row of rows) if (allowed.has(row.key)) readings.set(row.key, row);
          delay = 1000;
          offline = false;
          notify();
        },
        onDisconnect(retryable) {
          if (connection !== current) return;
          connection = undefined;
          current.close();
          readings.clear();
          terminal = !retryable;
          offline = true;
          notify();
          if (retryable) {
            retry = setTimeout(connect, delay);
            delay = Math.min(15000, delay * 2);
          }
        },
      });
      connection = current;
    }
    if (!terminal) connect();
    return () => {
      clearTimeout(retry);
      const previous = connection;
      connection = undefined;
      previous?.close();
      readings.clear();
      offline = terminal;
      notify();
    };
  }

  return {
    subscribe(listener: () => void) {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    read: (key: string) => readings.get(key),
    offline: () => offline,
    start,
  };
}
