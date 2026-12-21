import { test } from 'node:test';
import assert from 'node:assert/strict';
import { editorStream, editorStreamPage, nativeProgramDocument, readCreatedProgramStream } from './source-stream-program-codec.ts';

test('local and Fleet program requests round-trip the script, timeout, bindings, and guided configuration', async () => {
  const document = {
    name: 'Temperature',
    description: '',
    script: 'module.exports = api => {}',
    timeoutMs: 5000,
    sources: [{ alias: 'points', sourceId: '7', configRevision: 3, resources: ['opcua:ns=2;i=16'] }],
    extensions: { opcuaCollection: { sourceId: 7, points: [] } },
  };
  const native = nativeProgramDocument(document);
  assert.deepEqual(native.script, { code: document.script, timeoutMs: document.timeoutMs });
  assert.equal('timeoutMs' in native, false);
  const item = { id: 10, model: 'program', document: native, activeDocument: native };
  assert.deepEqual(await editorStream(Promise.resolve(item)), { ...item, document, activeDocument: document });
  const summary = { id: 11, model: 'program' };
  const legacy = { id: 12, model: 'publish', document: { collection: { opcua: {} } } };
  const page = await editorStreamPage(Promise.resolve({ list: [item, summary, legacy], total: 3 }));
  assert.deepEqual(page, { list: [{ ...item, document, activeDocument: document }, summary, legacy], total: 3 });
});

test('private workflow confirmation requires a canonical native Program Stream receipt', async () => {
  const document = { name: 'Temperature', description: '', script: 'export default () => {}', timeoutMs: 5000 };
  const response = {
    id: '9007199254740993',
    sourceId: '0',
    activeVersion: '0',
    pendingVersion: '0',
    model: 'program',
    status: 'draft',
    name: document.name,
    revision: '9223372036854775807',
    createdAt: 1795651200000,
    updatedAt: 1795651200000,
    document: nativeProgramDocument(document),
  };
  const stream = await readCreatedProgramStream(response);
  assert.deepEqual(stream, { ...response, document });
  for (const id of ['0', '00123', '1e2', '9223372036854775808', 123, Number.MAX_SAFE_INTEGER + 1]) {
    await assert.rejects(() => readCreatedProgramStream({ ...response, id }), /native Stream receipt/);
  }
  await assert.rejects(
    () => readCreatedProgramStream({ id: '123', kind: 'stream_setup', state: 'created' }),
    /native Stream receipt/
  );
  await assert.rejects(
    () => readCreatedProgramStream({ ...response, document: { ...response.document, name: 'Other' } }),
    /native Stream receipt/
  );
});
