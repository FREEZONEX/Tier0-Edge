import { test } from 'node:test';
import assert from 'node:assert/strict';
import { credentialPayload, supportsTLSCredentials } from './source-credentials.ts';
import { sourceProtocolId, sourceTypeLabelKey, validSourceType } from './source-types.ts';

test('TLS follows the transport independently of the application login', () => {
  const https = { protocol: 'http-api', endpoint: 'https://db.example', http: { authentication: 'none' } };
  const tls = { caCertificatePem: 'test trust anchor' };
  const anonymous = { kind: 'none', username: '', secret: '', tls };
  assert.equal(credentialPayload(https, anonymous).values.caCertificatePem, tls.caCertificatePem);
  const basic = credentialPayload(
    { ...https, http: { authentication: 'basic' } },
    { ...anonymous, kind: 'basic', username: 'reader', secret: 'test' }
  );
  assert.equal(basic.kind, 'basic');
  assert.equal(basic.values.caCertificatePem, tls.caCertificatePem);
  assert.equal(credentialPayload({ ...https, endpoint: 'http://db.example' }, anonymous), undefined);
  assert.equal(supportsTLSCredentials({ ...https, protocol: 'oauth2' }), true);
  assert.equal(supportsTLSCredentials({ ...https, role: 'server' }), false);
  assert.equal(supportsTLSCredentials({ protocol: 'edge-sql', sql: {} }), true);
  assert.equal(supportsTLSCredentials({ protocol: 'edge-sql', sql: { tlsMode: 'disable' } }), false);
});

test('HTTP templates and OAuth share a display type without changing their stored identity', () => {
  const sources = [
    { protocol: 'http-api' },
    { protocol: 'http-api', sourceType: 'sap-odata' },
    { protocol: 'oauth2', sourceType: 'salesforce' },
  ];
  const before = structuredClone(sources);
  assert.deepEqual([...new Set(sources.map((source) => sourceProtocolId(source.protocol)))], ['http-api']);
  for (const source of sources) {
    assert.equal(sourceTypeLabelKey(source), 'SourceStream.catalogName.http-client');
  }
  assert.deepEqual(sources, before);
  assert.equal(sourceTypeLabelKey({ protocol: 'http-api', role: 'server' }), 'SourceStream.catalogName.http-server');
  assert.equal(sourceProtocolId('mqtt'), 'mqtt');
});

test('stored database connections keep their transport and display their engine', () => {
  for (const [scheme, engine] of [
    ['postgres', 'postgresql'],
    ['postgresql', 'postgresql'],
    ['mysql', 'mysql'],
    ['sqlserver', 'sqlserver'],
  ]) {
    assert.equal(
      sourceTypeLabelKey({ protocol: 'edge-sql', endpoint: scheme + '://db/inventory' }),
      'SourceStream.catalogName.' + engine
    );
  }
  const influx = { protocol: 'http-api', extensions: { influxdb18: { database: 'history' } } };
  assert.equal(sourceTypeLabelKey(influx), 'SourceStream.catalogName.influxdb');
  const v2 = { protocol: 'http-api', extensions: { influxdb2: { org: 'qa', bucket: 'ua' } } };
  assert.equal(sourceTypeLabelKey(v2), sourceTypeLabelKey(influx));
  assert.equal(sourceTypeLabelKey({ ...v2, role: 'server' }), 'SourceStream.catalogName.http-server');
  assert.equal(sourceTypeLabelKey({ ...influx, role: 'server' }), 'SourceStream.catalogName.http-server');
});

test('existing Plant0 HTTP connections remain readable without admitting arbitrary vendor types', () => {
  assert.equal(validSourceType({ protocol: 'http-api', sourceType: 'plant0-simctl' }), true);
  assert.equal(validSourceType({ protocol: 'mqtt', sourceType: 'plant0-simctl' }), false);
  assert.equal(validSourceType({ protocol: 'http-api', role: 'server', sourceType: 'plant0-simctl' }), false);
  assert.equal(validSourceType({ protocol: 'http-api', sourceType: 'unknown' }), false);
});

test('InfluxDB 2.x requires a token and stores it as a named Source credential', () => {
  const doc = { protocol: 'http-api', extensions: { influxdb2: { org: 'plant', bucket: 'ua' } } };
  const draft = { kind: 'custom', username: '', secret: 'test-write-only' };
  assert.equal(credentialPayload(doc, { ...draft, secret: '' }), undefined);
  assert.deepEqual(credentialPayload(doc, draft), { kind: 'custom', values: { token: draft.secret } });
  assert.ok(!JSON.stringify(doc).includes(draft.secret));
});
