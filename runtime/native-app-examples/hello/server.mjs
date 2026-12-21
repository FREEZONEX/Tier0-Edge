import http from 'node:http';
import { readFile } from 'node:fs/promises';

const page = await readFile(new URL('./index.html', import.meta.url));
const base = process.env.APP_BASE_PATH || '';
const server = http.createServer((request, response) => {
  const url = new URL(request.url, 'http://localhost');
  if (url.pathname === '/healthz') return response.end('ok');
  if (url.pathname === `${base}/api/info`) {
    response.setHeader('Content-Type', 'application/json');
    return response.end(JSON.stringify({ appId: process.env.APP_ID, basePath: base, node: process.version }));
  }
  if (url.pathname === `${base}/events`) {
    response.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-cache' });
    response.write(`data: ${JSON.stringify({ now: new Date().toISOString() })}\n\n`);
    const timer = setInterval(() => response.write(`data: ${JSON.stringify({ now: new Date().toISOString() })}\n\n`), 1000);
    request.on('close', () => clearInterval(timer));
    return;
  }
  if (url.pathname !== `${base}/`) {
    response.statusCode = 404;
    return response.end('Not found');
  }
  response.setHeader('Content-Type', 'text/html; charset=utf-8');
  response.end(page);
});
server.listen(Number(process.env.PORT), process.env.HOST || '127.0.0.1');
