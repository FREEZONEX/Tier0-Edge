import { X509Certificate } from 'node:crypto';
import { readFile, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { OPCUAServer, OPCUACertificateManager, Variant, DataType, MessageSecurityMode, SecurityPolicy } from 'node-opcua';

const directory = process.argv[2];
const managers = [];
const day = 24 * 60 * 60 * 1000;
const certificates = new Map();
const deviceIdentity = new OPCUACertificateManager({
  rootFolder: join(directory, 'device-pki'),
  automaticallyAcceptUnknownCertificate: false,
});
const device = new OPCUAServer({
  port: 0,
  serverCertificateManager: deviceIdentity,
  securityModes: [MessageSecurityMode.SignAndEncrypt],
  securityPolicies: [SecurityPolicy.Basic256Sha256],
});
let temperature = 17;

async function client(name, validity, startOffset = -1, uri = `urn:tier0:test:rotation:${name}`) {
  const manager = new OPCUACertificateManager({ rootFolder: join(directory, `${name}-pki`) });
  managers.push(manager);
  await manager.initialize();
  const certificate = join(directory, `${name}.pem`);
  await manager.createSelfSignedCertificate({
    applicationUri: uri, subject: `CN=Tier0 Rotation ${name}`, dns: ['localhost'],
    outputFile: certificate, startDate: new Date(Date.now() + startOffset * day), validity,
  });
  certificates.set(name, new X509Certificate(await readFile(certificate)).raw);
  await writeFile(join(directory, `${name}.key`), await readFile(manager.privateKey), { mode: 0o600 });
}

try {
  await device.initialize();
  device.engine.addressSpace.getOwnNamespace().addVariable({
    organizedBy: device.engine.addressSpace.rootFolder.objects,
    browseName: 'RotationTemperature',
    nodeId: 'ns=1;s=RotationTemperature',
    dataType: 'Double',
    minimumSamplingInterval: 100,
    value: { get: () => new Variant({ dataType: DataType.Double, value: temperature }) },
  });
  await client('old', 90);
  await client('next', 10);
  await client('expired', 1, -3);
  await client('future', 10, 1);
  await client('no-uri', 10, -1, '');
  await deviceIdentity.trustCertificate(certificates.get('old'));
  await deviceIdentity.trustCertificate(certificates.get('next'));
  await device.start();

  await writeFile(join(directory, 'device.pem'), await readFile(device.certificateFile));
  await writeFile(join(directory, 'ready.json'), JSON.stringify({ endpoint: device.getEndpointUrl() }));

  for await (const line of createInterface({ input: process.stdin })) {
    const command = JSON.parse(line);
    switch (command.action) {
      case 'write':
        if (!Number.isFinite(command.value)) throw new Error('invalid fixture value');
        temperature = command.value;
        break;
      case 'reject':
        await deviceIdentity.rejectCertificate(certificates.get(command.identity));
        break;
      case 'trust':
        await deviceIdentity.trustCertificate(certificates.get(command.identity));
        break;
      default:
        throw new Error('invalid fixture command');
    }
    await writeFile(join(directory, `ack-${command.sequence}`), 'ok');
  }
} finally {
  await device.shutdown(0);
  await Promise.all(managers.map(manager => manager.dispose()));
}
