import test from 'node:test';
import assert from 'node:assert/strict';
import { sourceCheckMessage, sourceCheckSuccess } from './source-check-message.ts';

const translate = (key, _values, fallback) =>
  key === 'SourceStream.check.SOURCE_POINT_READ_FAILED' ? 'translated generic message' : (fallback ?? key);

test('MQTT handshake does not imply subscription or data verification', () => {
  const check = { mode: 'connection', stage: 'protocol' };
  const client = { protocol: 'mqtt', document: { role: 'client' } };
  const server = { protocol: 'mqtt', document: { role: 'server' } };
  assert.equal(sourceCheckSuccess(check, client, translate), 'SourceStream.mqttHandshakeOnly');
  assert.equal(sourceCheckSuccess(check, server, translate), 'SourceStream.mqttBridgeOnly');
  assert.equal(sourceCheckSuccess({ ...check, mode: 'data' }, server, translate), 'SourceStream.dataVerified');
  assert.equal(sourceCheckSuccess(check, { protocol: 'opcua' }, translate), 'SourceStream.connectionVerified');
  for (const errorCode of ['SOURCE_PROTOCOL_MISMATCH', 'SOURCE_CONNECTION_UNAVAILABLE']) {
    const message = sourceCheckMessage({ errorCode, message: 'adapter' }, 'mqtt', (key) => 'localized ' + key);
    assert.equal(message, 'localized SourceStream.check.' + errorCode + ' (' + errorCode + ')');
  }
});

test('OPC DA Validate data keeps per-point unreadable details', () => {
  const check = {
    mode: 'data',
    health: 'unhealthy',
    stage: 'pointRead',
    errorCode: 'SOURCE_POINT_READ_FAILED',
    message: '1 of 2 OPC DA points unreadable: QA_OPCDA_1217.NoSuchItem (HRESULT 0xC0040007); 1 readable',
    checkedAt: 1,
    latencyMs: 2,
  };
  assert.equal(sourceCheckMessage(check, 'opcda', translate), check.message);
  // Other protocols keep the existing localized generic message path.
  assert.notEqual(
    sourceCheckMessage({ ...check, message: 'private adapter text' }, 'opcua', translate),
    'private adapter text'
  );
});

test('RTSP probe failures explain the decoder, codec or credentials without exposing adapter text', () => {
  const failures = {
    SOURCE_CAMERA_DECODER_MISSING: 'SourceStream.cameraDecoderMissing',
    SOURCE_CAMERA_CODEC_UNSUPPORTED: 'SourceStream.cameraCodecUnsupported',
    SOURCE_AUTH_FAILED: 'SourceStream.credentialInvalid',
  };
  for (const [errorCode, key] of Object.entries(failures)) {
    assert.equal(sourceCheckMessage({ errorCode, message: 'private adapter text' }, 'rtsp', translate), key);
  }
});
