import http from 'node:http';
import { randomUUID } from 'node:crypto';
import { readFile } from 'node:fs/promises';

const page = await readFile(new URL('./index.html', import.meta.url));

// Simulate a full snapshot, including faults without a reported code.
function sample(previous) {
  const at = Date.now();
  const speed = 82 + 8 * Math.sin(at / 8000) + Math.sin(at / 1100);
  const phase = Math.floor(at / 6000) % 4;
  const alarms = [];
  if (phase === 1 || phase === 2) alarms.push({ axis: 2, code: 'E-017' });
  if (phase === 2 || phase === 3) alarms.push({ device: '出料传感器', code: null });
  // Mark comparable samples at the source. A viewer can miss an entire
  // fault during a reconnect. Axis 2 drives this line, the sensor does not.
  const continuous = previous && at > previous.at && at - previous.at < 5000;
  const speedRun = alarms.some(item => item.axis === 2) ? null :
    (continuous && previous.speedRun) || randomUUID();
  return { at, speed: Number(speed.toFixed(1)), alarms, speedRun };
}

export function createDisplayServer(base = '') {
  const streams = new Set();
  // Sample once per second, independently of reads. Never replay a backlog.
  let current = sample();
  let latest = JSON.stringify(current);
  const timer = setInterval(() => {
    current = sample(current);
    latest = JSON.stringify(current);
    for (const stream of streams) {
      if (!stream.writableNeedDrain) stream.write(`data: ${latest}\n\n`);
    }
  }, 1000).unref();

  const server = http.createServer((req, res) => {
    res.setHeader('Cache-Control', 'no-store');
    if (req.method !== 'GET' || req.headers['transfer-encoding'] || Number(req.headers['content-length'] || 0)) {
      return res.writeHead(405, { Allow: 'GET' }).end();
    }
    if (req.url === '/healthz') return res.end('ok');
    // Edge authenticates the screen and sets the view on its loopback request.
    if (req.headers['x-tier0-kiosk-view'] !== 'line') return res.writeHead(403).end();
    switch (req.url) {
      case base + '/display':
        return res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' }).end(page);
      case base + '/sample':
        return res.writeHead(200, { 'Content-Type': 'application/json' }).end(latest);
      case base + '/events':
        res.writeHead(200, { 'Content-Type': 'text/event-stream' });
        res.write(`data: ${latest}\n\n`);
        streams.add(res);
        res.once('close', () => streams.delete(res));
        return;
      default:
        return res.writeHead(404).end();
    }
  });
  server.once('close', () => clearInterval(timer));
  return server;
}

if (import.meta.main) {
  createDisplayServer(process.env.APP_BASE_PATH).listen(Number(process.env.PORT), '127.0.0.1');
}
