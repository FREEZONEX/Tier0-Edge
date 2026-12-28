import http from 'node:http';
import { readFile } from 'node:fs/promises';

const page = await readFile(new URL('./index.html', import.meta.url));

// Simulate a full snapshot, including faults without a reported code.
function sample() {
  const at = Date.now();
  const speed = 82 + 8 * Math.sin(at / 8000) + Math.sin(at / 1100);
  const phase = Math.floor(at / 6000) % 4;
  const alarms = [];
  if (phase === 1 || phase === 2) alarms.push({ axis: 2, code: 'E-017' });
  if (phase === 2 || phase === 3) alarms.push({ device: '出料传感器', code: null });
  return JSON.stringify({ at, speed: Number(speed.toFixed(1)), alarms });
}

export function createDisplayServer(base = '') {
  const streams = new Set();
  // Sample once per second, independently of reads. Never replay a backlog.
  let latest = sample();
  const timer = setInterval(() => {
    latest = sample();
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
