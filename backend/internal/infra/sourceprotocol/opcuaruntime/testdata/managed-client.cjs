// Managed OPC UA server interop probe: connects to the Go managed server with
// node-opcua exactly the way a foreign device SDK would — certificate-backed
// Basic256Sha256 SignAndEncrypt, a per-Source user account — and exercises
// authentication, reads, writes, browse isolation and method calls. Prints one
// JSON document ({results: [{name, ok, detail}, ...]}) on stdout; progress and
// diagnostics go to stderr. Exits non-zero when any check fails.
//
// Usage:
//   managed-client.cjs <endpoint> <serverCertPath> <clientCertPath> <clientKeyPath>
//     <user1> <pass1> <user2> <pass2>
//     <s1FolderId> <temperatureId> <sensorId> <commandId> <resetMethodId>
//     <s2FolderId> <secretId>
//
// Source 2's credentials are carried for wiring symmetry but the probe holds
// only a Source 1 session: cross-Source denial is proven from Source 1's side.
'use strict';
const path = require('node:path');
const fs = require('node:fs');
const os = require('node:os');
const {
  OPCUAClient, OPCUACertificateManager, MessageSecurityMode, SecurityPolicy,
  UserTokenType, DataType, Variant, BrowseDirection, ObjectIds, resolveNodeId,
} = require('node-opcua');

const argv = process.argv.slice(2);
if (argv.length !== 15) {
  console.error('usage: managed-client.cjs <endpoint> <serverCert> <clientCert> <clientKey>'
    + ' <user1> <pass1> <user2> <pass2>'
    + ' <s1Folder> <temperature> <sensor> <command> <resetMethod> <s2Folder> <secret>');
  process.exit(2);
}
const [endpoint, serverCertPath, clientCertPath, clientKeyPath,
  user1, pass1, user2, pass2,
  s1Folder, temperature, sensor, command, resetMethod, s2Folder, secret] = argv;
void user2; void pass2;

const results = [];
const record = (name, ok, detail) => {
  results.push({ name, ok, detail: detail || '' });
  console.error(`${ok ? 'PASS' : 'FAIL'} ${name}${detail ? ' :: ' + detail : ''}`);
};
const expect = (condition, message) => { if (!condition) throw new Error(message); };
const statusName = (status) => (status && typeof status === 'object' && status.name) ? status.name : String(status);
const isGood = (status) => statusName(status) === 'Good';

// One certificate manager per client, each with a store of its own inside one
// probe-owned root: the Go server's self-signed identity is accepted on first
// sight (automaticallyAcceptUnknownCertificate) instead of pre-pinning it.
const pkiRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'managed-client-pki-'));
const managers = [];
function makeClient(storeName) {
  const manager = new OPCUACertificateManager({
    rootFolder: path.join(pkiRoot, storeName),
    automaticallyAcceptUnknownCertificate: true,
  });
  managers.push(manager);
  return OPCUAClient.create({
    endpointMustExist: false,
    applicationUri: 'urn:tier0:test:node-client',
    applicationName: 'NodeExternalClient',
    certificateFile: clientCertPath,
    privateKeyFile: clientKeyPath,
    clientCertificateManager: manager,
    securityMode: MessageSecurityMode.SignAndEncrypt,
    securityPolicy: SecurityPolicy.Basic256Sha256,
    connectionStrategy: { maxRetry: 0 },
    requestedSessionTimeout: 20000,
  });
}

async function check(name, body) {
  try {
    const detail = await body();
    record(name, true, typeof detail === 'string' ? detail : '');
  } catch (err) {
    record(name, false, (err && (err.message || err.statusCode?.toString())) || String(err));
  }
}

async function main() {
  let client = null;
  let session = null;
  const guarded = (name, body) => check(name, async () => {
    expect(session, 'no Source 1 session (create-session failed earlier)');
    return body();
  });

  await check('secure-channel', async () => {
    // Discovery (unsecured) must offer the secured endpoint; 2.186.x serves
    // getEndpoints only over an established channel, so connect first.
    const discovery = OPCUAClient.create({
      securityMode: MessageSecurityMode.None, securityPolicy: SecurityPolicy.None,
      endpointMustExist: false, connectionStrategy: { maxRetry: 0 },
    });
    await discovery.connect(endpoint);
    const endpoints = await discovery.getEndpoints({ endpointUrl: endpoint });
    await discovery.disconnect().catch(() => {});
    const secured = endpoints.find((entry) => entry.securityPolicyUri === SecurityPolicy.Basic256Sha256
      && entry.securityMode === MessageSecurityMode.SignAndEncrypt);
    expect(secured, 'discovery does not offer Basic256Sha256/SignAndEncrypt');
    // ...and the real connection must negotiate it: connect selects an endpoint
    // matching the requested security exactly and verifies the Go server's
    // self-signed certificate against the (auto-accepting) trust store.
    client = makeClient('probe');
    console.error('[stage] connect');
    await client.connect(endpoint);
    expect(client.securityPolicy === SecurityPolicy.Basic256Sha256, `channel policy ${client.securityPolicy}`);
    expect(client.securityMode === MessageSecurityMode.SignAndEncrypt, `channel mode ${client.securityMode}`);
    expect(client.serverCertificate && client.serverCertificate.length > 0, 'no server certificate received');
    expect(fs.readdirSync(path.join(pkiRoot, 'probe', 'trusted', 'certs')).length >= 1,
      'server certificate not recorded into the trust store');
    return `policy=${client.securityPolicy} mode=${client.securityMode}`
      + ` userTokenPolicies=${JSON.stringify(secured.userIdentityTokens)}`;
  });

  await check('create-session', async () => {
    // Activating a session with the Source's own account must succeed; this is
    // the step the whole probe stands on.
    expect(client, 'no secured channel: secure-channel failed earlier');
    console.error('[stage] createSession');
    session = await client.createSession({ type: UserTokenType.UserName, userName: user1, password: pass1 });
    console.error('[stage] session created');
    return `session=${session.sessionId}`;
  });

  await guarded('wrong-password', async () => {
    const bad = makeClient('probe-wrong-password');
    await bad.connect(endpoint);
    try {
      const impostor = await bad.createSession({ type: UserTokenType.UserName, userName: user1, password: pass1 + '-wrong' });
      await impostor.close().catch(() => {});
      throw new Error('session accepted a wrong password');
    } catch (err) {
      const text = (err && err.message) || String(err);
      expect(/BadUserAccessDenied/.test(text), `refused with ${text}`);
      return text.length > 120 ? text.slice(0, 120) : text;
    } finally {
      await bad.disconnect().catch(() => {});
    }
  });

  await guarded('read-before-write', async () => {
    const initial = await session.readVariableValue(temperature);
    expect(statusName(initial.statusCode) === 'BadWaitingForInitialData',
      `expected BadWaitingForInitialData, got ${statusName(initial.statusCode)}`);
    return `statusCode=${statusName(initial.statusCode)}`;
  });

  await guarded('write', async () => {
    const status = await session.writeSingleNode(temperature, new Variant({ dataType: DataType.Double, value: 12.5 }));
    expect(isGood(status), `write refused with ${statusName(status)}`);
    return `statusCode=${statusName(status)}`;
  });

  await guarded('read-back', async () => {
    const after = await session.readVariableValue(temperature);
    expect(isGood(after.statusCode), `read failed with ${statusName(after.statusCode)}`);
    expect(after.value?.value === 12.5, `expected 12.5, got ${after.value?.value}`);
    return `value=${after.value?.value}`;
  });

  await guarded('ingress-write', async () => {
    // Ingress is the device's upstream: the external client pushes a sample.
    const status = await session.writeSingleNode(sensor, new Variant({ dataType: DataType.Double, value: 7.25 }));
    expect(isGood(status), `ingress write refused with ${statusName(status)}`);
    const after = await session.readVariableValue(sensor);
    expect(isGood(after.statusCode), `read-back failed with ${statusName(after.statusCode)}`);
    expect(after.value?.value === 7.25, `expected 7.25, got ${after.value?.value}`);
    return `statusCode=${statusName(status)} readBack=${after.value?.value}`;
  });

  await guarded('egress-write-denied', async () => {
    // Egress is platform-to-device downlink: a device must not write it.
    // Any bad status denies; the concrete code is recorded for parity review.
    const status = await session.writeSingleNode(command, new Variant({ dataType: DataType.Double, value: 1 }));
    expect(!isGood(status), `egress write was accepted (${statusName(status)})`);
    return `statusCode=${statusName(status)}`;
  });

  await guarded('browse', async () => {
    const browse = await session.browse({
      nodeId: resolveNodeId(ObjectIds.ObjectsFolder),
      browseDirection: BrowseDirection.Forward,
      referenceTypeId: resolveNodeId('Organizes'),
      includeSubtypes: true,
      resultMask: 63,
    });
    expect(isGood(browse.statusCode), `browse failed with ${statusName(browse.statusCode)}`);
    const seen = (browse.references || []).map((entry) => entry.nodeId?.toString() || '');
    expect(seen.includes(s1Folder), `own folder ${s1Folder} missing from [${seen.join(', ')}]`);
    expect(!seen.includes(s2Folder), `foreign folder ${s2Folder} visible in [${seen.join(', ')}]`);
    return `references=[${seen.join(', ')}]`;
  });

  await guarded('method-call', async () => {
    const called = await session.call({
      objectId: s1Folder, methodId: resetMethod,
      inputArguments: [new Variant({ dataType: DataType.String, value: '{"probe":"interop"}' })],
    });
    expect(isGood(called.statusCode), `method call failed with ${statusName(called.statusCode)}`);
    const receipt = JSON.parse(called.outputArguments?.[0]?.value);
    expect(receipt.receipt === 'server-accepted', `receipt ${receipt.receipt}`);
    return `receipt=${receipt.receipt} deviceExecuted=${receipt.deviceExecuted}`;
  });

  await guarded('cross-source-denied', async () => {
    const foreign = await session.readVariableValue(secret);
    expect(statusName(foreign.statusCode) === 'BadUserAccessDenied',
      `expected BadUserAccessDenied, got ${statusName(foreign.statusCode)}`);
    return `statusCode=${statusName(foreign.statusCode)}`;
  });

  if (session) await session.close().catch(() => {});
  if (client) await client.disconnect().catch(() => {});
}

main()
  .catch((err) => record('fatal', false, (err && (err.message || err.toString())) || String(err)))
  .finally(async () => {
    for (const manager of managers) await manager.dispose().catch(() => {});
    console.log(JSON.stringify({ results }));
    process.exit(results.some((entry) => !entry.ok) ? 1 : 0);
  });
