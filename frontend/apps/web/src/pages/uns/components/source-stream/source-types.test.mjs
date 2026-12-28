import { test } from 'node:test';
import assert from 'node:assert/strict';
import { sourceFieldIssues } from './source-field-validation.ts';
import { credentialPayload, supportsTLSCredentials } from './source-credentials.ts';
import { sourceProtocolId, sourceTypeLabelKey, validSourceType } from './source-types.ts';

test('OPC DA field errors identify the broken input while points remain optional', () => {
  const clsid = 'D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001';
  const issues = (options) =>
    sourceFieldIssues({
      name: 'Line',
      description: '',
      protocol: 'opcda',
      endpoint: 'opcda://plant',
      opcda: { clsid, ...options },
    });
  assert.deepEqual(issues({}), {});
  for (const pollIntervalMs of [0, 1000, 3600000]) assert.deepEqual(issues({ pollIntervalMs }), {});
  for (const pollIntervalMs of [999, 1000.1, 3600001]) {
    assert.deepEqual(issues({ pollIntervalMs }), { opcdaPollInterval: 'validation.opcda.pollIntervalMs' });
  }
  assert.deepEqual(issues({ itemIds: [], writableItemIds: [] }), {});
  assert.deepEqual(issues({ clsid: 'invalid' }), { opcdaClsid: 'validation.opcda.clsid' });
  for (const itemIds of [[' '], ['A', 'A'], ['测'.repeat(342)], Array.from({ length: 1025 }, (_, i) => String(i))]) {
    assert.deepEqual(issues({ itemIds }), { opcdaItemIds: 'validation.opcda.itemIds' });
  }
  const id = '测'.repeat(341) + 'A';
  assert.deepEqual(issues({ itemIds: [id], writableItemIds: [id] }), {});
  for (const writableItemIds of [['B'], [id, id]]) {
    assert.deepEqual(issues({ itemIds: [id], writableItemIds }), {
      opcdaWritableItemIds: 'validation.opcda.writableItemIds',
    });
  }
});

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

test('RTSP accepts fixed local sampling and keeps credentials out of the endpoint', () => {
  const camera = { maxFps: 0.2, maxWidth: 640, jpegQuality: 80, sampling: { mode: 'fixed' } };
  const source = {
    name: 'Gate',
    description: '',
    protocol: 'rtsp',
    role: 'client',
    runtimeLocation: 'local',
    endpoint: 'rtsp://camera.local:554/video/main',
    camera,
  };
  assert.deepEqual(sourceFieldIssues(source), {});
  assert.equal(sourceTypeLabelKey(source), 'SourceStream.catalogName.rtsp');
  assert.equal(credentialPayload(source, { kind: 'none' }), undefined);
  const basic = { kind: 'basic', username: 'camera', secret: 'test' };
  assert.deepEqual(credentialPayload(source, basic), basic);
  assert.equal(credentialPayload(source, { ...basic, secret: '' }), undefined);
  for (const endpoint of [
    'http://camera.local/video',
    'rtsp://user:pass@camera.local/main',
    'rtsp://camera.local/main?token=test',
    'rtsp://camera.local/main#test',
    'rtsp://camera.local:0/main',
    'rtsp://camera.local/main?',
  ])
    assert.ok(sourceFieldIssues({ ...source, endpoint }).endpoint);
  assert.ok(sourceFieldIssues({ ...source, runtimeLocation: 'remote' }).camera);
  assert.ok(sourceFieldIssues({ ...source, role: 'server' }).camera);
  assert.ok(sourceFieldIssues({ ...source, camera: { ...camera, sampling: { mode: 'adaptive' } } }).camera);
  for (const [key, min, max, invalid] of [
    ['maxFps', 0.01, 5, [0, 0.001, 5.1, NaN]],
    ['maxWidth', 64, 4096, [63, 64.5, 4097]],
    ['jpegQuality', 1, 100, [0, 70.1, 101]],
  ]) {
    const issues = (value) => sourceFieldIssues({ ...source, camera: { ...camera, [key]: value } });
    assert.deepEqual(issues(min), {});
    assert.deepEqual(issues(max), {});
    for (const value of invalid)
      assert.equal(issues(value)['camera.' + key], 'validation.camera.' + key + '.outOfRange');
  }
});
