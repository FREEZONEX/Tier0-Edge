#!/usr/bin/env node
// Parity fixture: a real node-opcua server for the opcuaruntime connect
// tests. It exposes Basic256Sha256 Sign and SignAndEncrypt endpoints with
// username/password authentication and a few readable variables, so the Go
// client can be exercised against the implementation it replaces.
//
// Usage:
//   NODE_PATH=<node_modules containing node-opcua> \
//   node node_opcua_parity_server.mjs --port 48440 \
//       --certificate-file server.pem --private-key-file server.key \
//       --username parity --password secret [--pki-dir /tmp/parity-pki]
//
// The certificate and key are plain PEM files (the tests generate a fresh
// self-signed pair). Once the server is up, one JSON line is printed on
// stdout:
//   {"ready":true,"endpoint":"opc.tcp://127.0.0.1:48440","statsPort":48441,
//    "nodes":{"constant":"ns=2;s=parity.constant","text":"ns=2;s=parity.text"}}
//
// A small control server answers GET /stats on statsPort with
// {"createSession":N,"sessionActivated":M}, counted through the server's
// own create_session and session_activated events, so a test can prove that
// a rejected client never reached session activation.
import http from 'node:http';
import { parseArgs } from 'node:util';
import { join } from 'node:path';
import { mkdtemp } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import {
  OPCUAServer, OPCUACertificateManager, Variant, DataType,
  MessageSecurityMode, SecurityPolicy,
} from 'node-opcua';

const { values: args } = parseArgs({
  options: {
    port: { type: 'string', default: '48440' },
    'certificate-file': { type: 'string' },
    'private-key-file': { type: 'string' },
    username: { type: 'string', default: 'parity' },
    password: { type: 'string', default: 'secret' },
    'pki-dir': { type: 'string' },
  },
});

let createSessionCount = 0;
let sessionActivatedCount = 0;

const pkiDir = args['pki-dir'] || await mkdtemp(join(tmpdir(), 'parity-pki-'));
const server = new OPCUAServer({
  port: Number(args.port),
  alternateHostname: ['127.0.0.1'],
  certificateFile: args['certificate-file'],
  privateKeyFile: args['private-key-file'],
  securityPolicies: [SecurityPolicy.Basic256Sha256],
  securityModes: [MessageSecurityMode.Sign, MessageSecurityMode.SignAndEncrypt],
  allowAnonymous: false,
  // The fixture accepts any application certificate so the client under
  // test can present the identity its own store generated.
  serverCertificateManager: new OPCUACertificateManager({
    rootFolder: join(pkiDir, 'server'), automaticallyAcceptUnknownCertificate: true,
  }),
  userCertificateManager: new OPCUACertificateManager({
    rootFolder: join(pkiDir, 'users'), automaticallyAcceptUnknownCertificate: true,
  }),
  userManager: {
    isValidUser(username, password) {
      return username === args.username && password === args.password;
    },
  },
});

server.on('create_session', () => { createSessionCount += 1; });
server.on('session_activated', () => { sessionActivatedCount += 1; });

await server.initialize();
const namespace = server.engine.addressSpace.registerNamespace('urn:tier0:parity');
const objects = server.engine.addressSpace.rootFolder.objects;
const nodes = {};
for (const [name, variable] of Object.entries({
  constant: { dataType: DataType.Int32, value: 42 },
  text: { dataType: DataType.String, value: 'parity-ok' },
})) {
  const node = namespace.addVariable({
    organizedBy: objects,
    nodeId: `ns=${namespace.index};s=parity.${name}`,
    browseName: `Parity${name[0].toUpperCase()}${name.slice(1)}`,
    dataType: variable.dataType,
    value: new Variant({ dataType: variable.dataType, value: variable.value }),
  });
  nodes[name] = node.nodeId.toString();
}
await server.start();

const stats = http.createServer((request, response) => {
  if (request.url !== '/stats') {
    response.statusCode = 404;
    response.end();
    return;
  }
  response.setHeader('content-type', 'application/json');
  response.end(JSON.stringify({ createSession: createSessionCount, sessionActivated: sessionActivatedCount }));
});
await new Promise((resolve, reject) => stats.listen(0, '127.0.0.1', error => (error ? reject(error) : resolve())));

const shutdown = async () => {
  stats.close();
  await server.shutdown(0).catch(() => {});
  process.exit(0);
};
process.on('SIGTERM', shutdown);
process.on('SIGINT', shutdown);

console.log(JSON.stringify({
  ready: true,
  endpoint: `opc.tcp://127.0.0.1:${Number(args.port)}`,
  statsPort: stats.address().port,
  nodes,
}));
