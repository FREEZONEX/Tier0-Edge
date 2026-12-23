import assert from 'node:assert/strict';
import { test } from 'node:test';
import { deliverMcpCallback } from './callback.ts';

const callback = 'http://127.0.0.1:41001/callback';
const result = callback + '?code=example&state=state';

function setup(t, hostname = '127.0.0.1') {
  const location = new URL('http://' + hostname + ':18080');
  location.assign = t.mock.fn();
  globalThis.window = { location };
  t.after(() => delete globalThis.window);
  return { assign: location.assign, send: t.mock.method(globalThis, 'fetch', async () => new Response()) };
}

test('local grants and denials use one credential-free GET with manual redirects', async (t) => {
  const { assign, send } = setup(t, 'localhost');
  for (const url of [result, callback + '?error=access_denied&state=state']) {
    await deliverMcpCallback(url, callback, false);
    assert.deepEqual(send.mock.calls.at(-1).arguments, [
      url,
      { mode: 'cors', credentials: 'omit', redirect: 'manual', referrerPolicy: 'no-referrer', cache: 'no-store' },
    ]);
  }
  assert.equal(send.mock.callCount(), 2);
  assert.equal(assign.mock.callCount(), 0);
});

test('an unreadable cross-origin result is not retried or opened as a page', async (t) => {
  const { assign, send } = setup(t, '[::1]');
  send.mock.mockImplementation(async () => {
    throw new TypeError('Missing CORS response headers');
  });
  await deliverMcpCallback(result, callback, true);
  assert.equal(send.mock.callCount(), 1);
  assert.equal(assign.mock.callCount(), 0);
});

test('reject a mismatched destination before delivery', async (t) => {
  const { assign, send } = setup(t);
  for (const uri of [callback + '/other', 'http://127.0.0.1:41002/callback']) {
    await assert.rejects(deliverMcpCallback(uri, callback, false), /callback mismatch/);
  }
  assert.equal(send.mock.callCount(), 0);
  assert.equal(assign.mock.callCount(), 0);
});

test('surface readable callback errors without retrying', async (t) => {
  const { assign, send } = setup(t);
  send.mock.mockImplementation(async () => new Response(null, { status: 500 }));
  await assert.rejects(deliverMcpCallback(result, callback, false), /callback failed/);
  assert.equal(send.mock.callCount(), 1);
  assert.equal(assign.mock.callCount(), 0);
});

test('remote consent pages keep top-level navigation to the registered client', async (t) => {
  const { assign, send } = setup(t, 'edge.example');
  await deliverMcpCallback(result, callback, false);
  assert.deepEqual(assign.mock.calls[0].arguments, [result]);
  assert.equal(send.mock.callCount(), 0);
});
