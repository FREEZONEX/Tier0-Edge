'use strict';

const crypto = require('node:crypto');
const http = require('node:http');
const https = require('node:https');
const expected = Buffer.from(process.env.TIER0_RUNTIME_INGRESS_TOKEN || '');
if (expected.length < 32) throw new Error('Tier0 App ingress identity unavailable');

const authenticated = Symbol('tier0AuthenticatedRequest');
const ingressEvents = new Set(['request', 'upgrade', 'connect', 'checkContinue', 'checkExpectation']);
for (const prototype of [http.Server.prototype, https.Server.prototype]) {
  const emit = prototype.emit;
  prototype.emit = function (event, ...args) {
    if (ingressEvents.has(event)) {
      const request = args[0];
      if (!request[authenticated]) {
        const received = Buffer.from(String(request.headers['x-tier0-runtime-token'] || ''));
        const allowed = received.length === expected.length && crypto.timingSafeEqual(received, expected);
        delete request.headers['x-tier0-runtime-token'];
        if (request.rawHeaders) {
          for (let index = request.rawHeaders.length - 2; index >= 0; index -= 2) {
            if (request.rawHeaders[index].toLowerCase() === 'x-tier0-runtime-token') {
              request.rawHeaders.splice(index, 2);
            }
          }
        }
        if (!allowed) {
          const response = args[1];
          if (event === 'upgrade' || event === 'connect') {
            response.end('HTTP/1.1 403 Forbidden\r\nConnection: close\r\nContent-Length: 0\r\n\r\n');
          } else {
            response.writeHead(403, { 'Content-Type': 'text/plain', Connection: 'close' });
            response.end('App ingress forbidden');
          }
          return true;
        }
        request[authenticated] = true;
      }
    }
    return emit.call(this, event, ...args);
  };
}
