import assert from 'node:assert/strict';
import { test } from 'node:test';
import { parseKioskNetworks } from './native-app-kiosk-networks.ts';
import {
  approveKiosk,
  getKioskAccess,
  kioskError,
  kioskScreenPath,
  kioskState,
  revokeKiosk,
  saveKioskHttpPolicy,
} from './native-app-kiosk.ts';

const signal = new AbortController().signal;
const grant = { id: 'device', appId: 'app', releaseId: 'r1', viewKey: 'line', expiresAt: 0, revokedAt: 0 };
const access = {
  appId: 'app',
  releaseId: 'r1',
  serverTime: 100,
  httpLAN: false,
  httpPolicy: { enabled: false, revision: 0, cidrs: [] },
  views: [{ key: 'line', scopeHash: 'approved' }],
  grants: [grant],
};
const values = { code: ' abcdefg234 ', name: ' Line A ', viewKey: 'line', hours: 24, continuous: false };

test('the access tab fetches a single App with same-origin session credentials', async (t) => {
  const fetch = t.mock.method(globalThis, 'fetch', async () => Response.json(access));
  assert.deepEqual(await getKioskAccess('app', signal), access);
  const [url, init] = fetch.mock.calls[0].arguments;
  assert.equal(url, '/__tier0/kiosk/admin/grants/app');
  assert.equal(init.credentials, 'same-origin');
  assert.equal(init.cache, 'no-store');
  assert.equal(init.redirect, 'error');
  assert.equal(init.headers, undefined);
  assert.equal(init.body, undefined);
  await assert.rejects(getKioskAccess('another', signal));
  fetch.mock.mockImplementation(async () => Response.json({ grants: [] }));
  await assert.rejects(getKioskAccess('app', signal));
  fetch.mock.mockImplementation(async () => Response.json({ ...access, grants: [{ ...grant, appId: 'another' }] }));
  await assert.rejects(getKioskAccess('app', signal));
  for (const patch of [
    { httpLAN: 'false' },
    { httpPolicy: null },
    { httpPolicy: { ...access.httpPolicy, revision: -1 } },
    { httpPolicy: { ...access.httpPolicy, enabled: true } },
    { httpPolicy: { ...access.httpPolicy, cidrs: [null] } },
  ]) {
    fetch.mock.mockImplementation(async () => Response.json({ ...access, ...patch }));
    await assert.rejects(getKioskAccess('app', signal), /unavailable/);
  }
});

test('display addresses use the saved policy only for non-loopback HTTP', async (t) => {
  const fetch = t.mock.method(globalThis, 'fetch', async () => Response.json({ ok: true }));
  const lan = { ...access, httpLAN: true };
  const httpPolicy = { enabled: true, revision: 3, cidrs: ['10.0.0.0/24'] };
  assert.equal(kioskScreenPath(access), '/__tier0/kiosk/');
  assert.equal(kioskScreenPath({ ...access, httpPolicy }), '/__tier0/kiosk/');
  assert.equal(kioskScreenPath(lan), undefined);
  assert.equal(kioskScreenPath({ ...lan, httpPolicy }), '/__tier0/kiosk/screen/app');
  assert.equal(kioskScreenPath({ ...lan, httpPolicy, views: [] }), undefined);
  assert.equal(kioskScreenPath({ ...access, releaseId: '' }), undefined);
  await assert.rejects(approveKiosk(lan, values, signal), /network_denied/);
  assert.equal(fetch.mock.callCount(), 0);
  await approveKiosk({ ...lan, httpPolicy }, values, signal);
  await revokeKiosk(lan.appId, grant.id, signal);
  assert.deepEqual(
    fetch.mock.calls.map((call) => call.arguments[0]),
    ['/__tier0/kiosk/admin/approve', '/__tier0/kiosk/admin/revoke']
  );
});

test('network form validates entire private CIDRs and rejects duplicates or overlapping networks', () => {
  const privateRanges = ['10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16', 'fc00::/7'];
  assert.deepEqual(parseKioskNetworks(privateRanges.join('\r\n')), privateRanges);
  const valid = [
    '172.31.255.255/32',
    '10.128.0.0/9',
    'FD00::1/128',
    'fc80::/9',
    'fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff/128',
  ];
  assert.deepEqual(parseKioskNetworks('  ' + valid.join(' \n\n ') + '  '), valid);
  const max = Array.from({ length: 16 }, (_, n) => '10.0.0.' + n + '/32');
  assert.deepEqual(parseKioskNetworks(max.join('\n')), max);
  for (const invalid of [
    '',
    '   ',
    [...max, '10.0.0.16/32'].join('\n'),
    '0.0.0.0/0',
    '127.0.0.1/32',
    '100.64.0.1/32',
    '192.168.1.1',
    '192.168.1.1/24',
    '192.168.0.0/15',
    '172.15.255.255/32',
    '172.16.0.0/11',
    '172.32.0.0/12',
    '10.0.0.0/7',
    '10.0.0.0/33',
    '10.0.0.1/032',
    '10.0.0.256/32',
    '10.0.00.1/32',
    '10.1/16',
    '10.0.0.1/32 extra',
    '::/0',
    '::1/128',
    '::ffff:10.0.0.1/128',
    'fe80::/64',
    '2001:db8::/32',
    'fc00::/6',
    'fd00::1/64',
    'fd00::/129',
    'fd00::a::b/128',
    'fd00::%eth0/128',
    'fd00:0:0:0:0:0:0:1/128\nFD00::1/128',
    '10.0.0.0/8\n10.0.0.0/8',
    '10.12.0.0/16\n10.0.0.0/8',
    'fc00::/7\nfd00::/64',
  ])
    assert.equal(parseKioskNetworks(invalid), undefined, invalid);
});

test('policy writes pin the release and revision, explicitly clear on disable and never replay conflicts', async (t) => {
  const fetch = t.mock.method(globalThis, 'fetch', async () => Response.json({ ok: true }));
  const networks = ' 10.2.0.0/16 \nfd00::a/128 ';
  await assert.rejects(saveKioskHttpPolicy(access, true, '0.0.0.0/0', signal), /invalid_networks/);
  await assert.rejects(saveKioskHttpPolicy({ ...access, releaseId: '' }, true, networks, signal), /release_changed/);
  assert.equal(fetch.mock.callCount(), 0);
  await saveKioskHttpPolicy(access, true, networks, signal);
  const [url, init] = fetch.mock.calls[0].arguments;
  assert.equal(url, '/__tier0/kiosk/admin/http-policy');
  assert.equal(init.method, 'POST');
  assert.equal(init.credentials, 'same-origin');
  assert.equal(init.headers['Content-Type'], 'application/json');
  const cidrs = ['10.2.0.0/16', 'fd00::a/128'];
  assert.deepEqual(JSON.parse(init.body), { appId: 'app', releaseId: 'r1', enabled: true, revision: 0, cidrs });
  const current = { ...access, httpPolicy: { enabled: true, revision: 4, cidrs } };
  await saveKioskHttpPolicy(current, false, networks, signal);
  assert.deepEqual(JSON.parse(fetch.mock.calls[1].arguments[1].body), {
    appId: 'app',
    releaseId: 'r1',
    enabled: false,
    revision: 4,
    cidrs: [],
  });
  fetch.mock.mockImplementation(async () => Response.json({ error: 'policy_changed' }, { status: 409 }));
  await assert.rejects(
    saveKioskHttpPolicy(current, true, networks, signal),
    (err) => kioskError(err) === 'nativeApp.kiosk.policyChanged'
  );
  assert.equal(fetch.mock.callCount(), 3);
  assert.equal(kioskError(new Error('invalid_networks')), 'nativeApp.kiosk.invalidNetworks');
  assert.equal(kioskError(new Error('network_denied')), 'nativeApp.kiosk.networkDenied');
  assert.equal(kioskError(new Error('https_required')), 'nativeApp.kiosk.https');
});

test('approval pins the reviewed release and scope, with continuous display opt-in', async (t) => {
  const fetch = t.mock.method(globalThis, 'fetch', async () => Response.json({ ok: true }));
  for (const hours of [24, 1, 8760, 0]) {
    await approveKiosk(access, { ...values, hours: hours || 24, continuous: hours === 0 }, signal);
    const [url, init] = fetch.mock.calls.at(-1).arguments;
    assert.equal(url, '/__tier0/kiosk/admin/approve');
    assert.equal(init.method, 'POST');
    assert.deepEqual(JSON.parse(init.body), {
      appId: 'app',
      releaseId: 'r1',
      scopeHash: 'approved',
      viewKey: 'line',
      code: 'ABCDEFG234',
      name: 'Line A',
      hours,
    });
  }
  for (const hours of [0, -1, null, 1.5, 8761])
    await assert.rejects(approveKiosk(access, { ...values, hours }, signal));
  for (const patch of [{ views: [] }, { releaseId: '' }, { views: [{ key: 'line' }] }])
    await assert.rejects(approveKiosk({ ...access, ...patch }, values, signal));
  assert.equal(fetch.mock.callCount(), 4);
});

test('an invalid pairing code can be corrected without fetching or changing the reviewed scope', async (t) => {
  const fetch = t.mock.method(globalThis, 'fetch', async () =>
    Response.json({ error: 'code_expired' }, { status: 409 })
  );
  await assert.rejects(
    approveKiosk(access, values, signal),
    (err) => kioskError(err) === 'nativeApp.kiosk.invalidCode'
  );
  assert.equal(fetch.mock.callCount(), 1);
  fetch.mock.mockImplementation(async () => Response.json({ ok: true }));
  const code = 'ABCDEFG235';
  await approveKiosk(access, { ...values, code }, signal);
  assert.equal(fetch.mock.callCount(), 2);
  const [first, corrected] = fetch.mock.calls.map((call) => JSON.parse(call.arguments[1].body));
  assert.deepEqual(corrected, { ...first, code });
});

test('revocation uses the selected device and App, never replaying a failed write', async (t) => {
  const fetch = t.mock.method(globalThis, 'fetch', async () =>
    Response.json({ error: 'login_required' }, { status: 401 })
  );
  await assert.rejects(revokeKiosk('app', 'device', signal), (err) => kioskError(err) === 'nativeApp.kiosk.login');
  assert.equal(fetch.mock.callCount(), 1);
  const [url, init] = fetch.mock.calls[0].arguments;
  assert.equal(url, '/__tier0/kiosk/admin/revoke');
  assert.deepEqual(JSON.parse(init.body), { appId: 'app', id: 'device' });
  assert.equal(kioskError(new Error('release_changed')), 'nativeApp.kiosk.conflict');
  assert.equal(kioskError(new Error('untrusted response')), 'nativeApp.kiosk.unavailable');
});

test('display status uses server time and distinguishes release and scope changes', () => {
  for (const [patch, state] of [
    [{}, 'active'],
    [{ expiresAt: 101 }, 'active'],
    [{ expiresAt: 100 }, 'expired'],
    [{ releaseId: 'r2' }, 'changed'],
    [{ scopeChanged: true }, 'changed'],
    [{ viewKey: 'missing' }, 'changed'],
    [{ revokedAt: 10, expiresAt: 30 }, 'revoked'],
  ])
    assert.equal(kioskState(access, { ...grant, ...patch }), 'nativeApp.kiosk.' + state);
  assert.equal(kioskState({ ...access, views: [] }, grant), 'nativeApp.kiosk.changed');
});
