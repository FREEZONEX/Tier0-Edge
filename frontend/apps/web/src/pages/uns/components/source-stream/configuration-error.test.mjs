import assert from 'node:assert/strict';
import test from 'node:test';
import { sourceRequestErrorMessage, savedPublishErrorMessage } from './configuration-error.ts';

const conflict = { code: 409, msg: 'conflict' };
const draft = { draftManifest: { sources: [{ id: '1' }, { id: '2' }] } };
const translate = (key, params) => params?.sources ?? key;

test('a publish conflict identifies current unavailable connections from the saved draft', async () => {
  const sources = {
    1: { name: 'UA', desiredState: 'disabled', health: 'healthy' },
    2: { name: 'Broker', desiredState: 'enabled', health: 'unverified' },
  };
  assert.equal(
    await savedPublishErrorMessage(conflict, draft, async (id) => sources[id], translate),
    'UA (SourceStream.status.disabled), Broker (SourceStream.health.unverified)'
  );
});

test('a real revision conflict stays a conflict when sources are healthy or cannot be read', async () => {
  const readSource = async (id) => {
    if (id === 2) throw new Error('inaccessible');
    return { name: 'UA', health: 'healthy' };
  };
  assert.equal(
    await savedPublishErrorMessage(conflict, draft, readSource, translate),
    'Acquisition.draftPublishConflict'
  );
  assert.equal(
    await savedPublishErrorMessage(conflict, draft, undefined, translate),
    'Acquisition.draftPublishConflict'
  );
});

test('other publish failures retain their reason without reading any sources', async () => {
  let reads = 0;
  const forbidden = { code: 403, msg: 'common.noPermission' };
  assert.equal(
    await savedPublishErrorMessage(
      forbidden,
      draft,
      () => {
        reads++;
      },
      translate
    ),
    'Acquisition.savedDeployFailed common.noPermission'
  );
  assert.equal(reads, 0);
});

test('execution failures include the script message, host reason and ordered logs', () => {
  const data = {
    scriptFailure: { message: '设备温度超限' },
    hostError: { message: 'gateway offline' },
    logs: [
      { level: 'debug', message: 'reading sensor' },
      { level: 'warn', message: '[REDACTED]' },
    ],
    input: 'never display arbitrary fields',
  };
  assert.equal(
    sourceRequestErrorMessage({ msg: 'SourceStream.scriptExecution', data }, translate),
    'SourceStream.scriptExecution\n设备温度超限\ngateway offline\n[debug] reading sensor\n[warn] [REDACTED]'
  );
});
