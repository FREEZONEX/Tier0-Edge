import test from 'node:test';
import assert from 'node:assert/strict';
import { sourceCheckMessage } from './source-check-message.ts';

const translate = (key, _values, fallback) =>
  key === 'SourceStream.check.SOURCE_POINT_READ_FAILED' ? 'translated generic message' : (fallback ?? key);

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
