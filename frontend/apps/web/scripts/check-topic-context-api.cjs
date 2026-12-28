// 只测试生产 API 适配器的请求合同，夹具不调用外部服务。
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { test } = require('node:test');
const ts = require('typescript');
const source = fs.readFileSync(path.join(__dirname, '../src/apis/core-api/uns-metadata.ts'), 'utf8');
const compiled = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText;
const idempotencyKey = '7b3987b9-5efb-479f-a754-0c6c752fedfe';

function loadAdapter(request) {
  const fixture = { exports: {} };
  vm.runInNewContext(compiled, {
    module: fixture,
    exports: fixture.exports,
    require: (name) => {
      if (name === 'uuid') return { v4: () => idempotencyKey };
      assert.equal(name, './uns-v2');
      return {
        unsV2Api: { query: request, metadataAction: request },
        committedMetadata: (outcome) => {
          assert.equal(outcome.status, 'committed');
          return outcome;
        },
      };
    },
  });
  return fixture.exports;
}

function adapter(request) {
  return loadAdapter(request).metadataApi;
}

test('nested Topic ancestry uses one namespace request, independent of depth', async () => {
  const calls = [];
  const controller = new AbortController();
  const ancestors = Array.from({ length: 100 }, (_, i) => ({
    id: `level-${i}`,
    kind: 'directory',
    data: { name: `Level ${i}`, parentId: i ? `level-${i - 1}` : null },
  }));
  const api = adapter(async (operation, queries, signal) => {
    calls.push({ operation, queries: JSON.parse(JSON.stringify(queries)), signal });
    return { results: [{ list: [], ancestors }] };
  });
  const result = await api.namespaceAncestors('level-99', controller.signal);
  assert.deepEqual(calls, [
    {
      operation: 'namespace/query',
      queries: [{ queryId: 'query', parentId: 'level-99', includeAncestors: true, size: 1 }],
      signal: controller.signal,
    },
  ]);
  assert.equal(result.length, 100);
  assert.ok(result.every((parent) => parent.kind === 'folder'));
  assert.equal(ancestors[0].kind, 'directory', 'adapter must not mutate the response');
});

test('Topic lookup forwards cancellation and retains exact kind and ID filters', async () => {
  const controller = new AbortController();
  const api = adapter(async (operation, query, signal) => {
    assert.equal(operation, 'find');
    assert.deepEqual(JSON.parse(JSON.stringify(query)), {
      kind: 'topic',
      filter: { _id: 'chosen-topic' },
      state: 'active',
      limit: 1,
    });
    assert.equal(signal, controller.signal);
    return { items: [] };
  });
  assert.equal(await api.find('topic', 'chosen-topic', false, controller.signal), undefined);
});

test('namespace query failure is propagated instead of fabricating a partial path', async () => {
  const failure = new Error('forbidden');
  const api = adapter(async () => {
    throw failure;
  });
  await assert.rejects(api.namespaceAncestors('parent'), (error) => error === failure);
});

test('Collection form preserves hidden configuration while explicitly clearing sample schema and description', async () => {
  const current = {
    id: 'orders',
    kind: 'collection',
    revision: 4,
    data: {
      schemaVersion: 1,
      name: 'Old',
      description: 'Old description',
      recordSchema: { type: 'object' },
      sampleSchema: { type: 'object' },
      indexes: [{ name: 'order-number' }],
      semantics: { domain: 'orders' },
    },
  };
  const calls = [];
  const api = adapter(async (operation, query) => {
    calls.push({ operation, query: JSON.parse(JSON.stringify(query)) });
    if (operation === 'find') return { items: [current] };
    assert.equal(operation, 'replaceOne');
    return { status: 'committed', replayed: false };
  });
  await api.save({
    id: 'orders',
    kind: 'collection',
    expectedRevision: 4,
    document: {
      name: 'Renamed',
      recordSchema: { type: 'object', additionalProperties: false },
    },
  });
  assert.deepEqual(
    calls.map(({ operation }) => operation),
    ['find', 'replaceOne', 'find']
  );
  const { replacement, ...write } = calls[1].query;
  assert.deepEqual(write, { kind: 'collection', filter: { _id: 'orders' }, expectedRevision: 4, idempotencyKey });
  assert.deepEqual(replacement.indexes, current.data.indexes);
  assert.deepEqual(replacement.semantics, current.data.semantics);
  assert.equal(replacement.name, 'Renamed');
  assert.equal(replacement.sampleSchema, undefined);
  assert.equal(replacement.description, undefined);
  assert.ok(current.data.sampleSchema, 'reading the original must not mutate it');
});

test('full metadata reads follow find pagination without per-page counts', async () => {
  for (const deleted of [false, true]) {
    const pages = [];
    const controller = new AbortController();
    const api = loadAdapter(async (action, body, signal) => {
      assert.equal(action, 'find');
      assert.equal(signal, controller.signal);
      assert.equal(body.state, deleted ? 'deleted' : 'active');
      assert.deepEqual([...body.kinds], ['directory', 'topic', 'collection']);
      assert.equal(body.page.mode, 'offset');
      const page = body.page.page;
      pages.push(page);
      return {
        items: [{ id: String(page), kind: page === 1 ? 'directory' : 'topic' }],
        pageInfo: { hasMore: page === 1, nextPage: page === 1 ? 2 : null },
      };
    });
    const items = await api.loadMetadata(deleted, controller.signal);
    assert.deepEqual(pages, [1, 2]);
    assert.deepEqual(
      Array.from(items, (row) => row.kind),
      ['folder', 'topic']
    );
  }
});

test('full metadata reads reject a repeated offset rather than looping or returning partial data', async () => {
  const api = loadAdapter(async () => ({
    items: [{ id: 'first', kind: 'collection' }],
    pageInfo: { hasMore: true, nextPage: 1 },
  }));
  await assert.rejects(api.loadMetadata(), /Invalid metadata page sequence/);
});
