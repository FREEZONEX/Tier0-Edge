import { OPCUAClient, OPCUACertificateManager, MessageSecurityMode, SecurityPolicy } from 'node-opcua';
import { join } from 'node:path';
import { mkdir, mkdtemp, rm } from 'node:fs/promises';
import { failure } from './diagnostics.mjs';

function endpointIdentity(value) {
  const endpoint = new URL(value);
  if (endpoint.protocol !== 'opc.tcp:' || !endpoint.hostname || endpoint.username || endpoint.password || endpoint.search || endpoint.hash) {
    throw new Error('Invalid OPC UA endpoint');
  }
  return `${endpoint.hostname.toLowerCase()}:${endpoint.port || '4840'}${endpoint.pathname || '/'}`;
}

// 只读取当前地址的端点描述，不建立设备 Session，也不信任发现的证书。
export async function discoverEndpointSecurity(endpoint, pkiRoot, signal) {
  const expected = endpointIdentity(endpoint);
  await mkdir(pkiRoot, { recursive: true });
  const rootFolder = await mkdtemp(join(pkiRoot, 'endpoint-discovery-'));
  const manager = new OPCUACertificateManager({ rootFolder, automaticallyAcceptUnknownCertificate: false });
  const client = OPCUAClient.create({
    applicationName: 'Tier0-Endpoint-Discovery', clientCertificateManager: manager,
    securityMode: MessageSecurityMode.None, securityPolicy: SecurityPolicy.None,
    endpointMustExist: false, keepSessionAlive: false, connectionStrategy: { maxRetry: 0 },
    transportTimeout: 5000, defaultTransactionTimeout: 5000,
  });
  const abort = () => { void client.disconnect().catch(() => {}); };
  signal.addEventListener('abort', abort, { once: true });
  try {
    if (signal.aborted) throw new Error('canceled');
    try {
      await client.connect(endpoint);
    } catch (error) {
      throw failure('SourceStream.deviceConnectFailed', error);
    }
    const endpoints = await client.getEndpoints();
    const matched = endpoints.some((entry) => {
      try {
        return endpointIdentity(entry.endpointUrl) === expected &&
          entry.securityMode === MessageSecurityMode.SignAndEncrypt && entry.securityPolicyUri === SecurityPolicy.Basic256Sha256;
      } catch { return false; }
    });
    if (!matched) throw Object.assign(new Error('Secure endpoint unavailable'), { code: 'SourceStream.opcuaSecurityUnsupported' });
    return { endpoint, securityMode: 'SignAndEncrypt', securityPolicy: 'Basic256Sha256' };
  } finally {
    signal.removeEventListener('abort', abort);
    try { await client.disconnect(); } finally {
      try { await manager.dispose(); } finally { await rm(rootFolder, { recursive: true, force: true }); }
    }
  }
}
