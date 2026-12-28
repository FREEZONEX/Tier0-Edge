import assert from 'node:assert/strict';
import test from 'node:test';
import { validOdbcTargets, odbcTargets, odbcSql } from './odbc.ts';
import { sourceFieldIssues } from './source-field-validation.ts';
import { credentialKindForDocument, supportsTLSCredentials } from './source-credentials.ts';
import { sourceTypeLabelKey } from './source-types.ts';
import { sourceInsertionModes } from './program-document.ts';
import { resolveProtocolAdapter } from './protocol-adapters.ts';
import { initialWritebackSpec, targetFromCandidate, writebackProgram } from './writeback-program.ts';
import { initialCollectionWorkflow } from './workflow-initial.ts';
import { canLiveFetchCollection } from './collection-flow.ts';
import { readWorkflow, workflowSource, withWorkflow, matchesWorkflow } from './program-workflow.ts';

const source = (sql = {}) => ({
  id: 15,
  configRevision: 33,
  protocol: 'edge-sql',
  name: 'ODBC',
  resources: [],
  document: { protocol: 'edge-sql', name: 'ODBC', description: '', endpoint: 'odbc://Plant_45.Lab', sql },
});
const writes = {
  queryTimeoutMs: 20000,
  insertTargets: { log: { table: 'ops.Log', columns: ['id', 'status'] } },
  updateTargets: { setPoint: { table: 'ops.Setpoints', columns: ['temperature'], keys: ['plant', 'id'] } },
  procedures: {
    reset: { procedure: 'ops.Reset', parameters: ['id'] },
    flush: { procedure: 'ops.Flush', parameters: [] },
  },
};

test('ODBC keeps a case-sensitive DSN, basic credentials and DSN-managed TLS', () => {
  const { document } = source();
  assert.equal(sourceTypeLabelKey(document), 'SourceStream.catalogName.odbc');
  assert.equal(credentialKindForDocument(document), 'basic');
  assert.equal(supportsTLSCredentials(document), false);
  assert.deepEqual(sourceFieldIssues(document), {});
  assert.deepEqual(sourceFieldIssues({ ...document, endpoint: 'odbc://' + 'A'.repeat(32) }), {});
  for (const dsn of [
    '',
    '.bad',
    'Name With Space',
    'uid:token@db',
    'name:555',
    'name?driver=test',
    'name;driver=x',
    'name/path',
    'A'.repeat(33),
  ]) {
    assert.ok(sourceFieldIssues({ ...document, endpoint: 'odbc://' + dsn }).endpoint, dsn);
  }
});

test('ODBC target editing preserves parameter order and prevents combining queries and writes', () => {
  const rows = odbcTargets(writes);
  assert.equal(validOdbcTargets(rows), true);
  assert.deepEqual(JSON.parse(JSON.stringify(odbcSql(writes, rows, [['q', 'SELECT 1']]))), writes);
  assert.deepEqual(odbcSql(writes, undefined, [['q', 'SELECT 1']]), {
    queryTimeoutMs: 20000,
    queries: { q: 'SELECT 1' },
  });
  assert.equal(validOdbcTargets([]), false);
  assert.equal(validOdbcTargets([...rows, rows[0]]), false);
  for (const patch of [
    { keys: '' },
    { keys: 'Temperature' },
    { keys: 'id,Id' },
    { object: 'a.b.c' },
    { fields: 'x; y' },
    { name: '1abc' },
  ]) {
    assert.equal(validOdbcTargets([{ ...rows[1], ...patch }]), false);
  }
});

test('ODBC named reads and streamed queries stay read-only during live fetch', () => {
  const db = source({ queries: { orders: 'SELECT id FROM orders' } });
  db.resources = [{ id: 'sql:orders', name: 'orders', models: ['subscribe'] }];
  const flow = readWorkflow(initialCollectionWorkflow(db));
  assert.equal(flow.actions[0].source.resource, 'sql:orders');
  assert.equal(canLiveFetchCollection(db, flow), true);
  assert.equal(canLiveFetchCollection(source(writes), flow), false);
  assert.equal(workflowSource(db, 'sql:orders').previewSQL, true);
  assert.equal(workflowSource(source(writes), 'sql:orders').previewSQL, undefined);
  assert.deepEqual(sourceInsertionModes(db, 'sql:orders'), ['read']);
  assert.deepEqual(sourceInsertionModes(source({ queries: { 'a:b': 'SELECT 1' } }), 'sql:a:b'), ['read']);
  assert.deepEqual(sourceInsertionModes(db, 'sql:missing'), []);
  assert.deepEqual(sourceInsertionModes(db, 'sql-insert:orders'), []);
  const doc = initialCollectionWorkflow(source());
  const read = readWorkflow(doc);
  read.actions[0].source = { ...workflowSource(source(), 'sql:step1'), statement: 'SELECT id FROM orders' };
  assert.deepEqual(withWorkflow(doc, read).sourceBindings[0].acquisition.queries, { step1: 'SELECT id FROM orders' });
});

function scriptHandler(doc, write) {
  const mod = {};
  let handler;
  new Function('module', doc.script)(mod);
  mod.exports({
    sources: { use: () => ({ write }) },
    stream: {
      onRequest: (_, fn) => {
        handler = fn;
      },
    },
  });
  return handler;
}
test('ODBC controlled writeback sends row, batch and procedure envelopes unchanged and reports readback', async () => {
  const db = source(writes);
  const adapter = resolveProtocolAdapter(db);
  assert.deepEqual(adapter.availableIntents(db), ['writeback', 'workflow']);
  assert.deepEqual(sourceInsertionModes(db, 'sql:orders'), []);
  assert.deepEqual(sourceInsertionModes(db, 'sql-update:missing'), []);
  const candidates = adapter.listWritableCandidates(db);
  const spec = initialWritebackSpec(db);
  assert.equal(spec.verifyReadback, false);
  const ids = new Set();
  spec.targets = candidates.map((c) => {
    const t = targetFromCandidate(c, ids);
    ids.add(t.id);
    return t;
  });
  const program = writebackProgram({ name: 'Write', description: '', timeoutMs: 5000 }, spec);
  const refs = ['sql-insert:log', 'sql-update:setPoint', 'sql-call:reset', 'sql-call:flush'];
  assert.deepEqual(program.sources[0].resources, refs);
  for (const ref of refs) assert.deepEqual(sourceInsertionModes(db, ref), ['write']);
  const values = {
    log: {
      rows: [
        { id: '0001', status: 'ok' },
        { id: '0002', status: null },
      ],
    },
    setPoint: { row: { id: '0002', plant: 'B', temperature: '22.9' } },
    reset: { parameters: { id: 27 } },
    flush: { parameters: {} },
  };
  const received = [];
  const run = scriptHandler(program, async (ref, value) => {
    received.push([ref, value]);
    return { receipt: 'operation-accepted', readback: value.row, rowsAffected: value.rows?.length ?? 1 };
  });
  const result = await run({ input: { values } });
  assert.deepEqual(
    received,
    refs.map((ref, i) => [ref, Object.values(values)[i]])
  );
  assert.equal(result.results[0].rowsAffected, 2);
  assert.deepEqual(result.results[1].after, values.setPoint.row);
  let count = 0;
  await assert.rejects(
    scriptHandler(program, async () => {
      count++;
      throw Error('outcome unknown');
    })({ input: { values } }),
    /outcome unknown/
  );
  assert.equal(count, 1);
});
test('ODBC workflow starts at a request and forwards the configured SQL payload without a value wrapper', async () => {
  const db = source({ insertTargets: writes.insertTargets });
  const doc = initialCollectionWorkflow(db);
  const flow = readWorkflow(doc);
  assert.equal(matchesWorkflow(doc, flow), true);
  assert.equal(flow.trigger.kind, 'request');
  const input = { row: { id: '003', status: 'ok' } };
  const calls = [];
  await scriptHandler(doc, async (ref, argument) => {
    calls.push([ref, argument]);
    return { rowsAffected: 1 };
  })({ input });
  assert.deepEqual(calls, [['sql-insert:log', input]]);
});
