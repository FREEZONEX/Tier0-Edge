// Pure compiler contracts. Test fixtures never connect to devices or write databases.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { test } = require('node:test');
const ts = require('typescript');
const file = path.resolve(__dirname, '../src/pages/uns/components/source-stream/program-workflow.ts');
function loadTypescript(file, dependencies = {}) {
  const fixture = { exports: {} };
  vm.runInNewContext(
    ts.transpileModule(fs.readFileSync(file, 'utf8'), {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX },
    }).outputText,
    {
      module: fixture,
      exports: fixture.exports,
      TextEncoder,
      require: (name) => {
        name = name.replace(/\.tsx?$/, '');
        assert.ok(Object.hasOwn(dependencies, name), `Unexpected dependency: ${name}`);
        return dependencies[name];
      },
    }
  );
  return fixture;
}
const programDocument = require(path.join(path.dirname(file), 'program-document.ts'));
const acquisitionModules = {
  './odbc': require(path.join(path.dirname(file), 'odbc.ts')),
  './program-document': programDocument,
  '../../../../apis/core-api/runtime-int64': require(path.resolve(__dirname, '../src/apis/core-api/runtime-int64.ts')),
  './workflow-collector': require(path.join(path.dirname(file), 'workflow-collector.ts')),
  './program-limits': require(path.join(path.dirname(file), 'program-limits.ts')),
  './point-output': require(path.join(path.dirname(file), 'point-output.ts')),
  './tag-table-acquisition': require(path.join(path.dirname(file), 'tag-table-acquisition.ts')),
};
const moduleFixture = loadTypescript(file, acquisitionModules);
const readmeHelpers = loadTypescript(path.join(path.dirname(file), 'stream-readme.ts'), {
  './program-workflow': moduleFixture.exports,
}).exports;
const connectionHelpers = loadTypescript(path.join(path.dirname(file), 'workflow-connections.ts'), {
  './program-workflow': moduleFixture.exports,
  './program-document': programDocument,
}).exports;
const workflowData = loadTypescript(path.join(path.dirname(file), 'workflow-data.ts'), {
  './program-workflow': moduleFixture.exports,
});
const { inferRecordSchema, identityFields, recordLists } = loadTypescript(
  path.join(path.dirname(file), 'workflow-records.ts'),
  { './workflow-data': workflowData.exports }
).exports;
const {
  newWorkflow,
  newWorkflowAction,
  withWorkflow,
  readWorkflow,
  workflowTagSampleRef,
  workflowOpcuaOutputPoints,
  compileWorkflow,
  workflowIssues,
  workflowThrough,
  outputPaths,
  workflowSource,
  mqttDynamicSourceIssue,
  restoreLocalBrokerPublish,
  WORKFLOW_LIMITS,
  validWorkflowInterval,
  requestAllowsBody,
  editedProgramDocument,
  executableWorkflowDocument,
  withoutWorkflow,
} = moduleFixture.exports;
const normalize = (value) => JSON.parse(JSON.stringify(value));

// 直接渲染生产 README，隔离主题、路由和重量级 UI 依赖；不伪造业务接口。
const React = require('react');
const { renderToStaticMarkup } = require('react-dom/server');
const element = ({ children }) => React.createElement('div', null, children);
const { programPreview } = require(path.join(path.dirname(file), 'program-preview.ts'));
const previewDeps = {
  'react/jsx-runtime': require('react/jsx-runtime'),
  '@carbon/icons-react': require('@carbon/icons-react'),
  '@/hooks': { useTranslate: () => (key) => key },
  './program-workflow': moduleFixture.exports,
  './tag-table-acquisition': acquisitionModules['./tag-table-acquisition'],
  './opcua-collection': require(path.join(path.dirname(file), 'opcua-collection.ts')),
};
const steps = loadTypescript(path.join(path.dirname(file), 'workflow-steps.tsx'), previewDeps).exports;
// Render the selected read-only inspector and real step labels without mounting the interactive canvas.
function renderPreview(document, index) {
  const Preview = loadTypescript(path.join(path.dirname(file), 'WorkflowPreview.tsx'), {
    ...previewDeps,
    react: { ...React, useState: () => [index, () => {}] },
    './workflow-steps': steps,
    './AuthoringSteps': {
      default: ({ items, children }) => React.createElement('div', null, items[index].title, children),
    },
    './PointOutputEditor': { PointOutputSummary: element },
    './ResourceRefs': { default: element },
    './stream-readme.module.scss': { default: {} },
  }).exports.default;
  return renderToStaticMarkup(
    React.createElement(Preview, {
      preview: programPreview(document),
      timeoutMs: document.timeoutMs,
      showSource: (_, label) => label,
      showTarget: (ref) => ref.collectionId ?? ref.topicId,
      targetName: () => undefined,
    })
  );
}
const Readme = loadTypescript(path.join(path.dirname(file), 'StreamReadme.tsx'), {
  ...acquisitionModules,
  react: React,
  'react/jsx-runtime': require('react/jsx-runtime'),
  antd: { Alert: element, Segmented: element, Spin: element },
  '@carbon/icons-react': previewDeps['@carbon/icons-react'],
  '@codemirror/lang-javascript': {},
  'react-markdown': { default: element },
  'remark-gfm': { default: () => {} },
  '@/apis/core-api/source-stream': {},
  '@/apis/core-api/source-stream-scope': loadTypescript(
    path.resolve(__dirname, '../src/apis/core-api/source-stream-scope.ts'),
    {
      react: React,
      './connect-workspace': {},
      './uns-v2': { unsV2Api: {} },
      './source-stream': {},
      './uns-metadata': { metadataApi: {} },
    }
  ).exports,
  '@/apis/core-api/uns-metadata': {},
  '@/apis/core-api/uns': {},
  '@/common-types/button-permission': { ButtonPermission: {} },
  '@/utils/auth': { hasPermission: () => false },
  '@/components/com-button': { default: element },
  '@/components/pro-codemirror': { default: element },
  '@/components/help-tooltip': { default: element },
  '@/hooks': { useTranslate: () => (key) => key },
  '@/stores/theme-store': { useThemeStore: (select) => select({ theme: 'light' }) },
  '@/stores/base': { useBaseStore: (select) => select({}) },
  '../../metadata-permission': loadTypescript(path.join(path.dirname(file), '../../metadata-permission.ts')).exports,
  '../../agent/integration-agent-control': { useIntegrationAgent: () => undefined },
  './IntegrationTabs': { useIntegrationRoute: () => ({ go: () => {} }) },
  './stream-readme': readmeHelpers,
  './program-document': programDocument,
  './workflow-connections': connectionHelpers,
  './program-workflow': moduleFixture.exports,
  './stream-codemirror-theme': {},
  './ProgramScriptView': { default: element },
  './writeback-program': require(path.join(path.dirname(file), 'writeback-program.ts')),
  './WorkflowPreview': { default: element },
  './WritebackPreview': { default: element },
  './ResourceRefs': { default: element },
  '@/apis/core-api/runtime-int64': require(path.resolve(__dirname, '../src/apis/core-api/runtime-int64.ts')),
  './index.module.scss': { default: {} },
  './stream-readme.module.scss': { default: {} },
}).exports.default;

test('README renders valid minimal drafts with omitted description and missing/null manifest arrays', () => {
  const document = { name: 'Minimal', script: 'module.exports = function(api) {};' };
  for (const manifest of [undefined, {}, { sources: null, topics: null, entries: null }]) {
    const html = renderToStaticMarkup(
      React.createElement(Readme, { stream: {}, document, manifest, canManage: false })
    );
    assert.ok(html.includes('Minimal'));
    assert.ok(html.includes('Workflow.javascript'));
    assert.ok(html.includes('StreamReadme.noManifest'));
    assert.ok(!html.includes('NaN'));
  }
});

test('README renders registered Sources without resources and does not mutate the stored manifest', () => {
  const manifest = { sources: [{ id: '23', resources: null }], topics: [], entries: [] };
  const before = JSON.stringify(manifest);
  const html = renderToStaticMarkup(
    React.createElement(Readme, {
      stream: {},
      document: { name: 'Source draft', description: null, script: '' },
      manifest,
      canManage: false,
    })
  );
  assert.ok(html.includes('23'));
  assert.ok(!html.includes('StreamReadme.unclassified'));
  assert.equal(JSON.stringify(manifest), before);
});

test('README never describes stale workflow metadata as the saved Agent script', () => {
  const workflow = newWorkflow();
  workflow.actions.push({ ...newWorkflowAction('script', 'process', 'trigger'), code: 'return input;' });
  const document = withWorkflow({ name: 'README', description: '', script: '', timeoutMs: 5000 }, workflow);
  assert.ok(readmeHelpers.documentedWorkflow(document));
  const changed = { ...document, script: 'module.exports = function(api) { api.log.info("agent"); };' };
  const snapshot = JSON.stringify(changed);
  assert.equal(readmeHelpers.documentedWorkflow(changed), undefined);
  assert.equal(JSON.stringify(changed), snapshot);
});

test('README identifies the broker and shows the fixed or upstream MQTT topic', () => {
  const flow = newWorkflow();
  const source = { id: '31', name: 'Factory Broker', resource: 'mqtt:factory/temperature' };
  const publish = { ...newWorkflowAction('mqtt', 'publish', 'map'), source };
  flow.actions = [newWorkflowAction('script', 'map', 'trigger'), publish];
  const render = () => {
    const document = withWorkflow({ name: 'UA to MQTT', description: '', script: '', timeoutMs: 5000 }, flow);
    return renderPreview(document, 2);
  };
  assert.match(render(), /Factory Broker.*factory\/temperature/);
  publish.source = { ...source, resource: '' };
  publish.topic = { kind: 'field', step: 'map', path: 'topic' };
  const html = render();
  assert.ok(html.includes('Workflow.deviceOp.publish'));
  assert.match(html, /Factory Broker.*Workflow\.function \/ topic/);
  assert.ok(!html.includes('StreamReadme.logic.device-write'));
});

test('switching to manual execution hides a previous subscription without losing its draft settings', () => {
  const flow = newWorkflow();
  flow.trigger.source = { id: '31', name: 'Unused broker', resource: 'mqtt:old', qos: 0 };
  flow.actions.push(newWorkflowAction('script', 'map', 'trigger'));
  const document = withWorkflow({ name: 'Manual', script: '', timeoutMs: 5000 }, flow);
  const before = JSON.stringify(document);
  assert.deepEqual(programPreview(document).points.refs, []);
  assert.doesNotMatch(renderPreview(document, 0), /Unused broker|SourceStream.qos/);
  assert.equal(JSON.stringify(document), before);
});

test('README describes the saved write mode, identity and optional samples', () => {
  const write = { ...newWorkflowAction('write', 'save', 'trigger'), target: 'temperatures' };
  const recordId = { kind: 'text', value: 'sensor-1' };
  const sample = { kind: 'field', step: 'trigger', path: 'reading' };
  const cases = [
    [write, 'Output.mode.create'],
    [{ ...write, recordId }, 'Output.mode.create'],
    [{ ...write, mode: 'update', recordId }, 'Output.mode.update'],
    [{ ...write, mode: 'upsert', recordId, sample }, 'Output.mode.upsert'],
    [{ ...write, mode: undefined, recordId }, 'Output.mode.replace'],
  ];
  for (const [action, detail] of cases) {
    const workflow = { ...newWorkflow(), actions: [action] };
    const document = withWorkflow({ name: 'UA to table', script: '', timeoutMs: 5000 }, workflow);
    const html = renderPreview(document, 1);
    assert.ok(html.includes(detail), detail);
    assert.equal(html.includes('Output.recordIdentity'), !!action.recordId.value);
    if (action.recordId.value) assert.ok(html.includes('sensor-1'));
    if (action.sample) assert.match(html, /Workflow.sample.*reading/);
  }
});

test('README groups message entries without presenting a continuously running script', () => {
  assert.equal(readmeHelpers.entryMode('source-event'), 'message');
  assert.equal(readmeHelpers.entryMode('uns-event'), 'message');
  assert.equal(readmeHelpers.entryMode('interval'), 'interval');
  assert.equal(readmeHelpers.entryMode('request'), 'request');
  assert.equal(readmeHelpers.entryMode('http-request'), 'http');
});

test('README distinguishes incoming HTTP routes from manually invoked entries', () => {
  const document = { name: 'HTTP route', script: '' };
  for (const [kind, mode] of [
    ['http-request', 'http'],
    ['request', 'request'],
  ]) {
    const manifest = {
      sources: [],
      topics: [],
      entries: [{ id: 'create-order', kind, sourceId: '23', method: 'POST', path: '/orders/:id' }],
    };
    const before = JSON.stringify(manifest);
    const html = renderToStaticMarkup(
      React.createElement(Readme, { stream: {}, document, manifest, canManage: false })
    );
    assert.ok(html.includes(`StreamReadme.mode.${mode}`));
    assert.ok(html.includes(`StreamReadme.run.${mode}`));
    assert.ok(!html.includes(`StreamReadme.mode.${mode === 'http' ? 'request' : 'http'}`));
    if (kind === 'http-request') assert.ok(html.includes('POST /orders/:id'));
    assert.equal(JSON.stringify(manifest), before);
  }
});

test('README HTTP and manual trigger descriptions exist independently in both business locales', () => {
  for (const locale of ['zh_CN', 'en_US']) {
    const messages = JSON.parse(
      fs.readFileSync(path.resolve(__dirname, '../../../../backend/etc/i18n', `${locale}.json`), 'utf8')
    );
    for (const prefix of ['mode', 'run']) {
      const http = messages[`StreamReadme.${prefix}.http`];
      const manual = messages[`StreamReadme.${prefix}.request`];
      assert.equal(typeof http, 'string');
      assert.ok(http.trim());
      assert.equal(typeof manual, 'string');
      assert.notEqual(http, manual);
    }
  }
});

test('schema inference preserves unknown/null/mixed values without inventing required fields', () => {
  const schema = normalize(
    inferRecordSchema([
      { id: 1, name: 'A', note: null, amount: 2, extra: { enabled: true }, tags: ['a'] },
      { id: 2, note: 'present', amount: 'unknown', extra: { code: 'x' }, tags: [] },
    ])
  );
  assert.equal(schema.additionalProperties, true);
  assert.equal(schema.required, undefined);
  assert.equal(schema.properties.id.type, 'number');
  assert.equal(schema.properties.name.type, 'string');
  assert.equal(schema.properties.note, undefined);
  assert.equal(schema.properties.amount, undefined);
  assert.equal(schema.properties.extra.required, undefined);
  assert.deepEqual(schema.properties.tags, { type: 'array', items: { type: 'string' } });
});

test('record identity candidates exclude missing, unsafe and string-normalized duplicate IDs', () => {
  assert.deepEqual(
    normalize(
      identityFields([
        { Id: 0, name: 'A' },
        { Id: 1, name: 'A' },
      ])
    ),
    ['Id']
  );
  assert.deepEqual(normalize(identityFields([{ id: 1 }, { id: '1' }])), []);
  assert.deepEqual(normalize(identityFields([{ id: Number.MAX_SAFE_INTEGER + 1 }, { id: 2 }])), []);
  assert.deepEqual(normalize(identityFields([{ id: '' }, {}])), []);
});

test('record list discovery selects object arrays and rejects unsafe or ambiguous paths', () => {
  const lists = normalize(recordLists({ data: { records: [{ id: 'a' }] }, numbers: [1], 'a.b': [{ id: 'b' }] }));
  assert.deepEqual(lists, [{ path: 'data.records', records: [{ id: 'a' }] }]);
  assert.deepEqual(normalize(recordLists({ data: [null, { id: 'a' }] })), []);
});
const field = (step, path = '') => ({ kind: 'field', step, path });
const json = (value) => ({ kind: 'json', value: JSON.stringify(value) });
const doc = { name: 'Contract test', description: '', timeoutMs: 1000, script: '' };
function fixture(workflow, sourceValue = { value: 12 }, previewFailure = false, document) {
  let dryRun = true;
  const entries = [],
    sources = [],
    targets = [],
    calls = [],
    writes = [];
  const register = (kind) => (config, handler) => entries.push({ kind, config, handler });
  const api = {
    stream: {
      onEvent: register('uns-event'),
      onRequest: register('request'),
      onTimer: register('interval'),
      onMessage: register('source-event'),
    },
    sources: {
      use: (config) => {
        if (typeof config === 'string') {
          const binding = document.sources.find((item) => item.alias === config);
          assert.ok(binding, config);
          config = { id: binding.sourceId, resources: binding.resources ?? [], alias: config };
        }
        sources.push(config);
        return {
          publish: async (topic, payload) => {
            if (dryRun) return { status: 'planned', dispatched: false, resourceRef: topic };
            calls.push(['publish', config.id, topic, payload]);
            return { receipt: 'broker-accepted' };
          },
          read: async (...input) => {
            calls.push(['read', ...input]);
            return sourceValue;
          },
          request: async (input) => {
            calls.push(['request', input]);
            return typeof sourceValue === 'function'
              ? sourceValue(input)
              : 'status' in sourceValue
                ? sourceValue
                : { status: 200, data: sourceValue };
          },
        };
      },
    },
    uns: {
      use: (config) => {
        targets.push(config);
        return {
          write: async (value) => {
            writes.push(value);
            return { stage: 'buffered' };
          },
        };
      },
    },
  };
  const module = { exports: undefined };
  vm.runInNewContext(compileWorkflow(workflow, previewFailure, document), { module });
  module.exports(api);
  return {
    entries,
    sources,
    targets,
    calls,
    writes,
    run: (input, preview = true, runId, resourceRef) => {
      dryRun = preview;
      return entries[0].handler({ input, dryRun, runId, resourceRef });
    },
  };
}

test('point preview reports the failed step and still previews the next point independently', async () => {
  const flow = newWorkflow();
  flow.actions = [
    {
      ...newWorkflowAction('script', 'map-point', 'trigger'),
      code: 'if (input.nodeId === "B") throw new Error("No topic for B"); return input.value;',
    },
  ];
  const runtime = fixture(flow, undefined, true);
  const failed = await runtime.run({ nodeId: 'B', value: 10 });
  assert.deepEqual(normalize(failed.failure), { step: 'map-point', message: 'No topic for B' });
  assert.deepEqual(normalize(failed.steps.map((step) => step.id)), ['trigger']);
  assert.equal((await runtime.run({ nodeId: 'A', value: 20 })).result, 20);
  await assert.rejects(runtime.run({ nodeId: 'B' }, false), /No topic for B/);
});

test('record lists preserve stable numeric/string identities and validate all rows before writing', async () => {
  const workflow = newWorkflow();
  workflow.actions = [
    {
      ...newWorkflowAction('write', 'save', 'trigger'),
      mode: 'upsert',
      target: 'collection:11111111-1111-4111-8111-111111111111',
      each: { records: field('trigger'), identityPath: 'id', fields: ['name'] },
    },
  ];
  const run = fixture(workflow);
  const result = await run.run([
    { id: 0, name: 'Zero', other: 1 },
    { id: 'B', name: 'Beta' },
  ]);
  assert.deepEqual(normalize(run.writes), [
    { recordId: '0', record: { name: 'Zero' }, mode: 'upsert' },
    { recordId: 'B', record: { name: 'Beta' }, mode: 'upsert' },
  ]);
  assert.equal(result.result.count, 2);
  for (const rows of [
    [{ id: 'A' }, { id: 'A' }],
    [{ id: 1 }, { id: '1' }],
    [{ id: 'A' }, { name: 'missing' }],
    [{ id: [] }],
  ]) {
    const bad = fixture(workflow);
    await assert.rejects(bad.run(rows), /identity/);
    assert.equal(bad.writes.length, 0);
  }
  assert.equal((await fixture(workflow).run([])).result.count, 0);
});

test('cursor pagination collects every page and fails repeated, missing or excessive cursors', async () => {
  const workflow = newWorkflow();
  workflow.actions = [
    {
      ...newWorkflowAction('source', 'read', 'trigger'),
      source: { id: '1', name: 'API', resource: '' },
      path: '/customers',
      pagination: {
        mode: 'cursor',
        itemsPath: 'items',
        nextPath: 'next',
        parameter: 'cursor',
        sizeParameter: 'limit',
        maxPages: 3,
        pageSize: 1,
        startPage: 1,
      },
    },
    {
      ...newWorkflowAction('write', 'save', 'read'),
      target: 'collection:11111111-1111-4111-8111-111111111111',
      each: { records: field('read', 'data.items'), identityPath: 'id' },
    },
  ];
  const run = fixture(workflow, (req) => ({
    status: 200,
    data: req.query.cursor ? { items: [{ id: 'B' }], next: null } : { items: [{ id: 'A' }], next: 'second' },
  }));
  await run.run({});
  assert.deepEqual(
    normalize(run.writes).map((row) => row.recordId),
    ['A', 'B']
  );
  assert.equal(run.calls[1][1].query.cursor, 'second');
  for (const next of ['again', undefined]) {
    const bad = fixture(workflow, () => ({ status: 200, data: { items: [{ id: 'A' }], next } }));
    await assert.rejects(bad.run({}), /cursor/);
    assert.equal(bad.writes.length, 0);
  }
  let page = 0;
  const capped = fixture(workflow, () => ({
    status: 200,
    data: { items: [{ id: String(++page) }], next: String(page) },
  }));
  await assert.rejects(capped.run({}), /page limit/);
  assert.equal(capped.writes.length, 0);
});

test('page-number pagination sends initial page and size and stops at an empty page', async () => {
  const workflow = newWorkflow();
  workflow.actions = [
    {
      ...newWorkflowAction('source', 'read', 'trigger'),
      source: { id: '1', name: 'API', resource: '' },
      pagination: {
        mode: 'page',
        itemsPath: '',
        nextPath: '',
        parameter: 'page',
        sizeParameter: 'limit',
        maxPages: 4,
        pageSize: 1,
        startPage: 0,
      },
    },
  ];
  const run = fixture(workflow, (req) => ({
    status: 200,
    data: Number(req.query.page) < 2 ? [{ id: req.query.page }] : [],
  }));
  const result = await run.run({});
  assert.deepEqual(
    normalize(run.calls).map((call) => call[1].query),
    [
      { limit: '1', page: '0' },
      { limit: '1', page: '1' },
      { limit: '1', page: '2' },
    ]
  );
  assert.equal(result.result.data.length, 2);
  const failed = fixture(workflow, { status: 401, data: {} });
  await assert.rejects(failed.run({}), /401/);
});

test('output field mapping keeps the explicitly saved replacement contract', async () => {
  const workflow = newWorkflow();
  workflow.actions = [
    {
      id: 'write',
      kind: 'write',
      target: 'collection:11111111-1111-4111-8111-111111111111',
      recordId: field('trigger', 'id'),
      record: field('trigger', 'absent'),
      fields: [
        { key: 'name', value: field('trigger', 'name') },
        { key: 'active', value: json(true) },
      ],
    },
  ];
  assert.deepEqual(normalize(workflowIssues(workflow)), []);
  const runtime = fixture(workflow);
  await runtime.run({ id: 'customer-1', name: 'Customer', ignored: 'not mapped' });
  assert.deepEqual(normalize(runtime.writes), [{ recordId: 'customer-1', record: { name: 'Customer', active: true } }]);
  assert.deepEqual(normalize(readWorkflow(withWorkflow(doc, workflow))), normalize(workflow));
});

test('single-record writes check known identities while preserving upstream references and numeric IDs', () => {
  const workflow = newWorkflow();
  const write = { ...newWorkflowAction('write', 'save', 'trigger'), target: 'collection:equipment' };
  workflow.actions = [write];
  const codes = (value) => {
    write.recordId = value;
    return normalize(workflowIssues(workflow)).map((issue) => issue.code);
  };
  for (const value of [field('trigger', 'deviceKey'), json(0), json(120), json('sensor:42'), json('a'.repeat(128))])
    assert.deepEqual(codes(value), []);
  assert.deepEqual(codes({ kind: 'text', value: '007' }), []);
  assert.deepEqual(codes(field('unknown-step', 'key')), ['reference']);
  assert.deepEqual(codes({ kind: 'json', value: '{' }), ['json']);
  for (const value of [json(''), { kind: 'text', value: '  ' }]) assert.deepEqual(codes(value), ['recordId']);
  for (const value of [
    null,
    true,
    {},
    [],
    1.5,
    -1,
    Number.MAX_SAFE_INTEGER + 1,
    'a'.repeat(129),
    'tier0.system.stream.x',
    'a/b',
    'a b',
  ])
    assert.deepEqual(codes(json(value)), ['recordIdFormat']);
  write.each = { records: field('trigger', 'items'), identityPath: 'key' };
  assert.deepEqual(codes({ kind: 'text', value: '' }), []);
});

test('mapped fields compare known literals against the selected column type without a test run', () => {
  const workflow = newWorkflow();
  const write = {
    ...newWorkflowAction('write', 'save', 'trigger'),
    target: 'collection:equipment',
    recordId: json('sensor'),
  };
  workflow.actions = [write];
  const codes = (value, type) => {
    write.fields = [{ key: 'temp', value }];
    return normalize(
      workflowIssues(workflow, true, (target) => {
        assert.equal(target, write.target);
        return { type: 'object', properties: { temp: { type } } };
      })
    ).map((issue) => issue.code);
  };
  const text = (value) => ({ kind: 'text', value });
  for (const [value, type] of [
    [text('temp'), 'number'],
    [text('2.3'), 'number'],
    [json(2.1), 'integer'],
    [json(false), 'string'],
    [json(null), 'object'],
    [json({}), 'array'],
    [json([]), 'object'],
    [json(''), 'null'],
  ])
    assert.deepEqual(codes(value, type), ['fieldType']);
  for (const [value, type] of [
    [json(3), 'integer'],
    [json(2.1), 'number'],
    [text('2.1'), 'string'],
    [json(false), 'boolean'],
    [json(null), 'null'],
    [json([]), 'array'],
    [json({}), 'object'],
    [text(''), 'number'],
    [field('trigger', 'temp'), 'number'],
  ])
    assert.deepEqual(codes(value, type), []);
  assert.deepEqual(codes({ kind: 'json', value: '{' }, 'number'), ['json']);
  assert.deepEqual(codes(field('missing', 'temp'), 'number'), ['reference']);
  write.fields = [{ key: 'temp', value: text('temp') }];
  assert.deepEqual(normalize(workflowIssues(workflow)), []);
});

test('write field requirements depend on record mode and each problem appears once per step', () => {
  const workflow = newWorkflow();
  const fields = [{ key: 'note', value: json('test') }];
  const write = {
    ...newWorkflowAction('write', 'save', 'trigger'),
    target: 'collection:equipment',
    recordId: json('pump'),
    fields,
  };
  workflow.actions = [write];
  const schema = () => ({ type: 'object', required: ['temp'], properties: { temp: { type: 'number' } } });
  const codes = () => normalize(workflowIssues(workflow, true, schema)).map((issue) => issue.code);
  for (const mode of ['create', 'replace', undefined]) {
    write.mode = mode;
    assert.deepEqual(codes(), ['missingRequiredFields']);
  }
  for (const mode of ['upsert', 'update']) {
    write.mode = mode;
    assert.deepEqual(codes(), []);
  }
  write.mode = 'create';
  write.fields = [];
  assert.deepEqual(codes(), ['writeFields']);
  write.fields = ['', '', 'temp', 'temp', 'temp'].map((key) => ({ key, value: { kind: 'text', value: 'temp' } }));
  assert.deepEqual(codes(), ['fields', 'fieldType']);
  write.fields = undefined;
  assert.deepEqual(codes(), []);
});

test('new writes create a record from the preceding transform without requiring an input identity', async () => {
  const workflow = newWorkflow();
  const opcua = {
    ...workflow.trigger,
    kind: 'source-event',
    source: { id: '7', name: 'UA', resource: 'opcua:ns=2;s=Temp' },
    opcua: {
      method: 'subscribe',
      nodeIds: ['ns=2;s=Temp'],
      namespaceUris: { 2: 'urn:test:sensors' },
      samplingIntervalMs: 1000,
    },
  };
  const write = newWorkflowAction('write', 'store', 'mapped');
  assert.equal(write.mode, 'create');
  assert.deepEqual(normalize(write.recordId), { kind: 'text', value: '' });
  assert.deepEqual(normalize(write.record), field('mapped'));
  workflow.trigger = opcua;
  workflow.actions = [
    { id: 'mapped', kind: 'map', fields: [{ key: 'temp', value: field('trigger', 'value') }] },
    { ...write, target: 'collection:measurements' },
  ];
  const runtime = fixture(workflow);
  await runtime.run({ value: 23.6 }, false, 'run-a');
  assert.deepEqual(normalize(runtime.writes), [{ recordId: 'flow-run-a-1-0', record: { temp: 23.6 }, mode: 'create' }]);

  const saved = withWorkflow(doc, {
    ...workflow,
    actions: [workflow.actions[0], { ...workflow.actions[1], mode: 'upsert', recordId: field('trigger', 'recordId') }],
  });
  const legacy = fixture(readWorkflow(saved));
  await legacy.run({ recordId: 'stable-point-key', value: 23.6 });
  assert.deepEqual(normalize(legacy.writes), [
    { recordId: 'stable-point-key', record: { temp: 23.6 }, mode: 'upsert' },
  ]);
});

test('automatic record IDs distinguish runs, actions and list rows and repeat exactly on retry', async () => {
  const single = { ...newWorkflowAction('write', 'single', 'trigger'), target: 'collection:measurements' };
  const workflow = {
    ...newWorkflow(),
    actions: [
      single,
      { ...single, id: 'list', each: { records: field('trigger', 'items'), identityPath: '' } },
      { ...single, id: 'explicit', recordId: json('existing-key') },
      { ...single, id: 'keyedList', each: { records: field('trigger', 'items'), identityPath: 'key' } },
    ],
  };
  assert.deepEqual(normalize(workflowIssues(workflow)), []);
  const input = { items: [{ key: 'a' }, { key: 'b' }] };
  const ids = async (preview, runId) => {
    const runtime = fixture(workflow);
    await runtime.run(input, preview, runId);
    return runtime.writes.map((write) => write.recordId);
  };
  const live = await ids(false, 'run-a');
  assert.equal(new Set(live.slice(0, 3)).size, 3);
  assert.deepEqual(live.slice(3), ['existing-key', 'a', 'b']);
  assert.deepEqual(await ids(false, 'run-a'), live);
  const later = await ids(false, 'run-b');
  assert.ok(later.slice(0, 3).every((id) => !live.includes(id)));
  const preview = await ids(true);
  assert.deepEqual(preview.slice(0, 3), ['flow-preview-0-0', 'flow-preview-1-0', 'flow-preview-1-1']);
  const missingRun = fixture(workflow);
  await assert.rejects(missingRun.run(input, false), /Missing execution ID/);
  assert.deepEqual(missingRun.writes, []);
});

test('matching modes require a key and explicit create bindings never silently generate a key', async () => {
  const write = { ...newWorkflowAction('write', 'save', 'trigger'), target: 'collection:items' };
  const workflow = { ...newWorkflow(), actions: [write] };
  for (const mode of ['upsert', 'update', 'replace', undefined]) {
    write.mode = mode;
    delete write.each;
    assert.deepEqual(normalize(workflowIssues(workflow)), [{ step: 'save', code: 'recordId' }]);
    write.each = { records: field('trigger'), identityPath: '' };
    assert.deepEqual(normalize(workflowIssues(workflow)), [{ step: 'save', code: 'recordId' }]);
  }
  write.mode = 'create';
  write.each.identityPath = 'key';
  await assert.rejects(fixture(workflow).run([{}]), /identity/);
  delete write.each;
  write.recordId = field('trigger', 'key');
  await assert.rejects(fixture(workflow).run({ key: '' }), /identity/);
});

test('write modes survive serialization and preserve numeric identity, null and explicit removal', async () => {
  const workflow = newWorkflow();
  workflow.actions = [
    {
      ...newWorkflowAction('write', 'save', 'trigger'),
      target: 'collection:11111111-1111-4111-8111-111111111111',
      recordId: field('trigger', 'id'),
      record: field('trigger', 'data'),
    },
  ];
  assert.equal(workflow.actions[0].mode, 'create');
  for (const mode of ['create', 'upsert', 'update', 'replace']) {
    workflow.actions[0].mode = mode;
    const runtime = fixture(workflow);
    await runtime.run({ id: 0, data: { name: 'Beta', nullable: null } });
    assert.deepEqual(normalize(runtime.writes[0]), { mode, recordId: '0', record: { name: 'Beta', nullable: null } });
    assert.equal(readWorkflow(JSON.parse(JSON.stringify(withWorkflow(doc, workflow)))).actions[0].mode, mode);
  }
  workflow.actions[0].mode = 'update';
  workflow.actions[0].unset = ['old'];
  const runtime = fixture(workflow);
  await runtime.run({ id: 'A', data: { name: 'Beta' } });
  assert.deepEqual(normalize(runtime.writes[0].unset), ['old']);
  await assert.rejects(fixture(workflow).run({ id: 'A', data: { old: null } }), /same field/);
  workflow.actions[0].mode = 'replace';
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'fields'));
});

test('pagination retains explicit query parameters and headers across every request', async () => {
  const workflow = newWorkflow();
  workflow.actions = [
    {
      ...newWorkflowAction('source', 'read', 'trigger'),
      source: { id: '1', name: 'API', resource: '' },
      path: '/customers',
      query: [{ key: 'region', value: 'north' }],
      headers: [{ key: 'Accept', value: 'application/json' }],
      pagination: {
        mode: 'page',
        itemsPath: 'items',
        nextPath: '',
        parameter: 'page',
        sizeParameter: 'limit',
        maxPages: 3,
        pageSize: 1,
        startPage: 1,
      },
    },
  ];
  const runtime = fixture(workflow, (request) => ({
    status: 200,
    data: { items: Number(request.query.page) === 1 ? [{ id: 'A' }] : [] },
  }));
  await runtime.run({});
  assert.equal(runtime.calls.length, 2);
  for (const [, request] of runtime.calls) {
    assert.equal(request.query.region, 'north');
    assert.equal(request.headers.Accept, 'application/json');
  }
  workflow.actions[0].headers.push({ key: 'accept', value: 'other' });
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'requestOptions'));
});

test('separate output steps retain their own collections and record identities', async () => {
  const workflow = newWorkflow();
  const output = (id, target, recordId, key) => ({
    id,
    kind: 'write',
    target: `collection:${target}`,
    recordId: json(recordId),
    record: json({}),
    fields: [{ key, value: field('trigger', key) }],
  });
  workflow.actions = [
    output('customers', '11111111-1111-4111-8111-111111111111', 'c-1', 'name'),
    output('machines', '22222222-2222-4222-8222-222222222222', 'm-1', 'temperature'),
  ];
  const runtime = fixture(workflow);
  await runtime.run({ name: 'Customer', temperature: 24 });
  assert.equal(runtime.targets.length, 2);
  assert.deepEqual(normalize(runtime.writes), [
    { recordId: 'c-1', record: { name: 'Customer' } },
    { recordId: 'm-1', record: { temperature: 24 } },
  ]);
});

test('mapped output rejects unsafe keys, duplicate keys and deleted-step references', () => {
  const workflow = newWorkflow();
  const write = {
    id: 'write',
    kind: 'write',
    target: 'collection:11111111-1111-4111-8111-111111111111',
    recordId: json('id'),
    record: json({}),
    fields: [],
  };
  workflow.actions = [write];
  assert(workflowIssues(workflow).some((issue) => issue.code === 'writeFields'));
  for (const fields of [
    [{ key: '__proto__', value: json({}) }],
    [
      { key: 'name', value: json(1) },
      { key: 'name', value: json(2) },
    ],
  ]) {
    write.fields = fields;
    assert(workflowIssues(workflow).some((issue) => issue.code === 'fields'));
  }
  write.fields = [{ key: 'name', value: field('deleted-step') }];
  assert(workflowIssues(workflow).some((issue) => issue.code === 'reference'));
});

test('one trigger; ordered mapping produces values and dry-run traces', async () => {
  const workflow = newWorkflow();
  workflow.actions.push({
    id: 'map',
    kind: 'map',
    fields: [
      { key: 'customer', value: field('trigger', 'company.name') },
      { key: 'active', value: json(true) },
    ],
  });
  const runtime = fixture(workflow);
  assert.equal(runtime.entries.length, 1);
  assert.deepEqual(normalize(await runtime.run({ company: { name: 'Acme' } }, false)), {
    customer: 'Acme',
    active: true,
  });
  const dry = await runtime.run({ company: { name: 'Acme' } });
  assert.equal(dry.steps.length, 2);
  assert.equal(dry.steps[1].output.customer, 'Acme');
});
test('a failed filter stops all later writes; missing fields fail with step context', async () => {
  const workflow = newWorkflow();
  workflow.actions = [
    { id: 'filter', kind: 'filter', left: field('trigger', 'amount'), operator: 'gt', right: json(10) },
    {
      id: 'write',
      kind: 'write',
      target: 'collection:00000000-0000-0000-0000-000000000001',
      recordId: { kind: 'text', value: 'r1' },
      record: field('trigger'),
    },
  ];
  const runtime = fixture(workflow);
  assert.equal((await runtime.run({ amount: 3 })).stoppedAt, 'filter');
  assert.equal(runtime.writes.length, 0);
  await assert.rejects(runtime.run({}), /Step filter: Missing field/);
  await assert.rejects(runtime.run({ amount: '20' }), /requires numbers/);
  await runtime.run({ amount: 20 });
  assert.equal(runtime.writes.length, 1);
});
test('existence filter permits a missing leaf without throwing', async () => {
  const workflow = newWorkflow();
  workflow.actions.push({
    id: 'filter',
    kind: 'filter',
    left: field('trigger', 'missing.value'),
    operator: 'exists',
    right: json(null),
  });
  assert.equal((await fixture(workflow).run({})).stoppedAt, 'filter');
});
test('resource reads share a registered source with explicit resource grants', async () => {
  const workflow = newWorkflow();
  workflow.actions = ['temp', 'pressure'].map((resource) => ({
    id: resource,
    kind: 'source',
    source: { id: '42', name: 'Device', resource },
    operation: 'read',
    method: 'GET',
    path: '/',
  }));
  const runtime = fixture(workflow);
  assert.deepEqual(normalize(runtime.sources), [{ id: '42', resources: ['temp', 'pressure'] }]);
  await runtime.run({});
  assert.deepEqual(normalize(runtime.calls), [
    ['read', 'temp', null],
    ['read', 'pressure', null],
  ]);
});
test('HTTP body is structured data; malicious text cannot escape generated code', async () => {
  const workflow = newWorkflow();
  const text = '"}); globalThis.compromised=true; //';
  workflow.actions.push({
    id: 'http',
    kind: 'source',
    source: { id: '42', name: 'API', resource: '' },
    operation: 'request',
    method: 'POST',
    path: '/items',
    input: { kind: 'text', value: text },
  });
  const runtime = fixture(workflow);
  await runtime.run({});
  assert.equal(runtime.calls[0][1].json, text);
});
test('records and time series target the existing UNS SDK write contract', async () => {
  const workflow = newWorkflow();
  workflow.actions.push({
    id: 'write',
    kind: 'write',
    target: 'topic:00000000-0000-0000-0000-000000000002',
    recordId: field('trigger', 'id'),
    record: field('trigger', 'record'),
    sample: field('trigger', 'sample'),
    time: json(1000),
  });
  const runtime = fixture(workflow);
  await runtime.run({ id: 'r1', record: { name: 'Acme' }, sample: { temperature: 22 } });
  assert.deepEqual(normalize(runtime.targets), [{ topicId: '00000000-0000-0000-0000-000000000002', access: 'write' }]);
  assert.deepEqual(normalize(runtime.writes), [
    { recordId: 'r1', record: { name: 'Acme' }, sample: { temperature: 22 }, time: 1000 },
  ]);
  await assert.rejects(runtime.run({ id: {}, record: {} }), /identity/);
});
test('broken references, reordered steps, unsafe keys and duplicate ids block validation', () => {
  const workflow = newWorkflow();
  const first = { id: 'first', kind: 'map', fields: [{ key: 'value', value: field('trigger') }] };
  const second = { id: 'second', kind: 'map', fields: [{ key: 'value', value: field('first') }] };
  workflow.actions = [first, second];
  assert.equal(workflowIssues(workflow).length, 0);
  workflow.actions = [second, first];
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'reference'));
  workflow.actions = [first, { ...first }];
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'id'));
  first.fields[0] = { key: '__proto__', value: field('trigger', 'constructor.name') };
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'fields'));
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'path'));
});
test('workflow definition determines mode; generated artifact changes do not hide steps', () => {
  const workflow = newWorkflow();
  const saved = withWorkflow({ ...doc, extensions: { unrelated: { keep: true } } }, workflow);
  assert.deepEqual(normalize(readWorkflow(JSON.parse(JSON.stringify(saved)))), normalize(workflow));
  const reorder = (value) =>
    Array.isArray(value)
      ? value.map(reorder)
      : value && typeof value === 'object'
        ? Object.fromEntries(
            Object.keys(value)
              .sort()
              .reverse()
              .map((key) => [key, reorder(value[key])])
          )
        : value;
  assert.deepEqual(normalize(readWorkflow(reorder(saved))), normalize(workflow), 'JSONB key order is immaterial');
  assert.equal(saved.extensions.unrelated.keep, true);
  const stored = { ...saved, script: '// Previously generated artifact' };
  assert.deepEqual(normalize(readWorkflow(stored)), normalize(workflow));
  assert.equal(executableWorkflowDocument(stored).script, compileWorkflow(workflow));
  assert.equal(stored.script, '// Previously generated artifact', 'viewing must not mutate the saved document');
  assert.equal(readWorkflow({ ...saved, extensions: { tier0Workflow: { version: 99 } } }), undefined);
  assert.equal(readWorkflow({ ...saved, extensions: { tier0Workflow: null } }), undefined);
});
test('explicit script edits detach workflow metadata while ordinary edits retain it', () => {
  const saved = withWorkflow({ ...doc, extensions: { unrelated: { keep: true } } }, newWorkflow());
  const script = 'module.exports = function(api) { /* custom program */ };';
  const edited = editedProgramDocument(saved, { ...saved, script });
  assert.equal(readWorkflow(edited), undefined);
  assert.equal(edited.script, script);
  assert.equal(edited.extensions.unrelated.keep, true);
  assert.equal(executableWorkflowDocument(edited), edited);
  assert.equal(readWorkflow(withoutWorkflow(saved)), undefined);
  const renamed = editedProgramDocument(saved, { ...saved, name: 'Renamed' });
  assert.ok(readWorkflow(renamed));
  const workflow = newWorkflow();
  workflow.actions = [newWorkflowAction('script', 'calculate', 'trigger')];
  const changed = editedProgramDocument(saved, withWorkflow(saved, workflow));
  assert.deepEqual(normalize(readWorkflow(changed)), normalize(workflow));
});
test('test prefix cannot run later actions, schedule and source subscriptions retain real registrations', () => {
  const workflow = newWorkflow();
  workflow.actions = [newWorkflowAction('filter', 'one', 'trigger'), newWorkflowAction('filter', 'two', 'one')];
  assert.equal(workflowThrough(workflow, 'one').actions.length, 1);
  assert.equal(workflowThrough(workflow, 'trigger').actions.length, 0);
  workflow.trigger.kind = 'interval';
  assert.equal(fixture(workflow).entries[0].config.intervalMs, 60000);
  workflow.trigger = {
    ...workflow.trigger,
    kind: 'source-event',
    source: { id: '42', name: 'MQTT', resource: 'mqtt:factory/#' },
  };
  const runtime = fixture(workflow);
  assert.equal(runtime.entries[0].kind, 'source-event');
  assert.deepEqual(normalize(runtime.entries[0].config.resourceRefs), ['mqtt:factory/#']);
});
test('suggested field paths exclude prototype and ambiguous dot keys', () => {
  const paths = outputPaths(JSON.parse('{"safe":{"value":1},"__proto__":{"bad":true},"a.b":2}'));
  assert.deepEqual(normalize(paths), ['safe', 'safe.value']);
});
const dataFixture = { exports: {} };
vm.runInNewContext(
  ts.transpileModule(
    fs.readFileSync(path.resolve(__dirname, '../src/pages/uns/components/source-stream/workflow-data.ts'), 'utf8'),
    {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
    }
  ).outputText,
  { module: dataFixture, exports: dataFixture.exports, require: () => moduleFixture.exports }
);
const { workflowStages, outputAt, displayValue } = dataFixture.exports;

test('manual trigger skips configuration; incomplete Source blocks setup and test', () => {
  const flow = newWorkflow();
  assert.equal(workflowStages(flow, 'trigger').configure, false);
  assert.equal(workflowStages(flow, 'trigger').issues.length, 0);
  flow.actions = [newWorkflowAction('source', 'read', 'trigger')];
  assert.equal(workflowStages(flow, 'read').setupIssues[0].code, 'source');
  flow.actions[0].source = { id: '42', name: 'API', resource: '' };
  assert.equal(workflowStages(flow, 'read').issues.length, 0);
});
test('invalid upstream blocks downstream test; incomplete downstream does not block trigger', () => {
  const flow = newWorkflow();
  flow.trigger.kind = 'interval';
  flow.trigger.intervalMs = 0;
  flow.actions = [newWorkflowAction('map', 'map', 'trigger')];
  flow.actions[0].fields[0].key = 'value';
  assert.equal(workflowStages(flow, 'map').issues[0].code, 'interval');
  flow.trigger.intervalMs = 1000;
  flow.actions[0].fields[0].key = '';
  assert.equal(workflowStages(flow, 'trigger').issues.length, 0);
  assert.equal(workflowStages(flow, 'map').issues[0].code, 'fields');
});
test('field previews preserve scalar types and cannot traverse inherited or reserved keys', () => {
  const data = { rows: [{ value: 0, enabled: false, blank: '', nullable: null }] };
  assert.equal(outputAt(data, 'rows.0.value'), 0);
  assert.equal(displayValue(outputAt(data, 'rows.0.enabled')), 'false');
  assert.equal(displayValue(outputAt(data, 'rows.0.blank')), '""');
  assert.equal(displayValue(outputAt(data, 'rows.0.nullable')), 'null');
  assert.equal(outputAt(data, 'rows.0.missing'), undefined);
  assert.equal(outputAt(data, 'constructor.name'), undefined);
  assert.equal(outputAt(Object.create({ inherited: 1 }), 'inherited'), undefined);
});

test('Source call limit accepts 64 calls and rejects the 65th before execution', async () => {
  const workflow = newWorkflow();
  workflow.actions = Array.from({ length: WORKFLOW_LIMITS.sourceCalls }, (_, index) => ({
    ...newWorkflowAction('source', `read-${index}`, 'trigger'),
    source: { id: '42', name: 'API', resource: '' },
  }));
  assert.equal(workflowIssues(workflow).length, 0);
  const runtime = fixture(workflow);
  await runtime.run({});
  assert.equal(runtime.calls.length, 64);
  workflow.actions.push({ ...workflow.actions[0], id: 'overflow' });
  assert.deepEqual(normalize(workflowIssues(workflow)), [{ step: 'overflow', code: 'callLimit' }]);
  assert.equal(workflowStages(workflow, 'overflow').issues[0].code, 'callLimit');
  assert.throws(() => fixture(workflow).run({}), /Incomplete workflow/);
});

test('schedule boundaries match the host ceiling and reject non-integer/out-of-range input', () => {
  const backend = fs.readFileSync(
    path.resolve(__dirname, '../../../../backend/internal/streamexec/program.go'),
    'utf8'
  );
  assert.match(backend, new RegExp(`const MaxProgramCalls = ${WORKFLOW_LIMITS.sourceCalls}\\b`));
  assert.match(backend, new RegExp(`entry.IntervalMs <= ${WORKFLOW_LIMITS.maxIntervalMs}\\b`));
  const workflow = newWorkflow();
  workflow.trigger.kind = 'interval';
  for (const value of [1000, WORKFLOW_LIMITS.maxIntervalMs]) {
    workflow.trigger.intervalMs = value;
    assert.equal(validWorkflowInterval(value), true);
    assert.equal(workflowIssues(workflow, false).length, 0);
    assert.equal(fixture(workflow).entries[0].config.intervalMs, value);
  }
  for (const value of [0, 999, 1000.5, WORKFLOW_LIMITS.maxIntervalMs + 1, NaN, Infinity]) {
    workflow.trigger.intervalMs = value;
    assert.equal(validWorkflowInterval(value), false);
    assert.equal(workflowIssues(workflow, false)[0].code, 'interval');
  }
});

test('GET and HEAD cannot send JSON bodies; body-capable methods preserve them', async () => {
  const workflow = newWorkflow();
  const action = { ...newWorkflowAction('source', 'http', 'trigger'), source: { id: '42', name: 'API', resource: '' } };
  workflow.actions = [action];
  for (const method of ['GET', 'HEAD']) {
    action.method = method;
    assert.equal(requestAllowsBody(method), false);
    assert.equal(workflowIssues(workflow).length, 0);
    const runtime = fixture(workflow);
    await runtime.run({});
    assert.equal(Object.hasOwn(runtime.calls[0][1], 'json'), false);
    action.input = json({ value: 3 });
    assert.equal(workflowIssues(workflow)[0].code, 'body');
    assert.throws(() => fixture(workflow).run({}), /Incomplete workflow/);
    delete action.input;
  }
  for (const method of ['POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS']) {
    action.method = method;
    action.input = json({ value: 3 });
    assert.equal(requestAllowsBody(method), true);
    assert.equal(workflowIssues(workflow).length, 0);
    const runtime = fixture(workflow);
    await runtime.run({});
    assert.deepEqual(normalize(runtime.calls[0][1].json), { value: 3 });
  }
});

test('JSON filters compare structure, preserve scalar types and respect array order', async () => {
  const workflow = newWorkflow();
  const action = { id: 'filter', kind: 'filter', left: field('trigger'), operator: 'eq', right: json(null) };
  workflow.actions = [action];
  const cases = [
    [{ a: 1, b: [2, { enabled: false }] }, { b: [2, { enabled: false }], a: 1 }, true],
    [[1, 2], [2, 1], false],
    [{ a: 1 }, { a: 1, b: null }, false],
    [[], {}, false],
    [null, {}, false],
    [1, '1', false],
    [false, 0, false],
    [null, null, true],
    [0, 0, true],
    [JSON.parse('{"__proto__": {"value": 1}}'), JSON.parse('{"__proto__": {"value": 1}}'), true],
  ];
  for (const [left, right, equal] of cases) {
    action.right = json(right);
    for (const operator of ['eq', 'ne']) {
      action.operator = operator;
      const result = await fixture(workflow).run(left);
      assert.equal(!result.stoppedAt, operator === 'eq' ? equal : !equal);
    }
  }
});

function loadHelper(name, modules = {}) {
  const result = { exports: {} };
  vm.runInNewContext(
    ts.transpileModule(fs.readFileSync(path.resolve(path.dirname(file), name + '.ts'), 'utf8'), {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
    }).outputText,
    {
      module: result,
      exports: result.exports,
      require: (id) => {
        id = id.replace(/\.tsx?$/, '');
        assert.ok(modules[id], id);
        return modules[id];
      },
    }
  );
  return result.exports;
}
const { initialCollectionWorkflow, initialOpcuaWorkflow, initialTagWorkflow } = loadHelper('workflow-initial', {
  ...acquisitionModules,
  './program-document': programDocument,
  './program-workflow': moduleFixture.exports,
  './source-types': loadHelper('source-types', {
    './business-source-profiles': loadHelper('business-source-profiles'),
    './source-catalog-preset': loadHelper('source-catalog-preset'),
  }),
});

test('MQTT publish sends the complete preceding JSON result directly to one exact broker topic', async () => {
  const flow = newWorkflow();
  const publish = newWorkflowAction('mqtt', 'send', 'process');
  assert.equal(publish.operation, 'publish');
  assert.deepEqual(normalize(publish.payload), field('process'));
  publish.source = workflowSource(
    {
      id: 31,
      name: 'Local Broker',
      builtin: 'local-mqtt-broker',
      protocol: 'mqtt',
      configRevision: 3,
      document: { role: 'client', mqtt: { qos: 1 } },
    },
    'mqtt:line/temperature'
  );
  flow.actions = [
    { ...newWorkflowAction('script', 'process', 'trigger'), code: 'return {temp: input.c, valid: true};' },
    publish,
  ];
  assert.deepEqual(normalize(workflowIssues(flow)), []);
  const runtime = fixture(flow);
  const result = await runtime.run({ c: 21.5 });
  assert.equal(result.result.dispatched, false);
  assert.deepEqual(runtime.calls, []);
  await runtime.run({ c: 21.5 }, false);
  assert.deepEqual(normalize(runtime.calls), [['publish', '31', 'mqtt:line/temperature', { temp: 21.5, valid: true }]]);
  assert.deepEqual(normalize(runtime.sources), [{ id: '31', resources: ['mqtt:line/temperature'] }]);
});

test('reopened Functions offer paths from downstream bindings without evaluating scripts or exposing sample values', () => {
  const prepare = { ...newWorkflowAction('script', 'prepare', 'trigger'), code: 'throw new Error("must not run");' };
  const publish = {
    ...newWorkflowAction('mqtt', 'publish', 'prepare'),
    topic: field('prepare', 'topic'),
    payload: field('prepare', 'payload'),
  };
  const flow = {
    ...newWorkflow(),
    actions: [
      { kind: 'map', id: 'earlier', fields: [{ key: 'wrong', value: field('prepare', 'future') }] },
      prepare,
      publish,
      {
        kind: 'map',
        id: 'map',
        fields: [
          { key: 'again', value: field('prepare', 'topic') },
          { key: 'temperature', value: field('prepare', 'payload.temperature') },
          { key: 'whole', value: field('prepare') },
          { key: 'bad', value: field('prepare', '__proto__.value') },
          { key: 'literal', value: json({ kind: 'field', step: 'prepare', path: 'pretend' }) },
        ],
      },
    ],
  };
  const reopened = readWorkflow(JSON.parse(JSON.stringify(withWorkflow(doc, flow))));
  const bindings = workflowData.exports.referencedFunctionPaths(reopened.actions);
  assert.deepEqual(normalize([...bindings]), [['prepare', ['topic', 'payload', 'payload.temperature']]]);
  assert.equal(workflowData.exports.referencedFunctionPaths([prepare]).size, 0);
});

test('a bound MQTT topic and payload resolve independently per message without changing fixed publishes', async () => {
  const flow = newWorkflow();
  const source = { id: '31', name: 'Broker', resource: '', builtin: 'local-mqtt-broker' };
  const transform = {
    ...newWorkflowAction('script', 'prepare', 'trigger'),
    code: "return {route: 'line/' + input.line, reading: {temp: input.temp}};",
  };
  const publish = {
    ...newWorkflowAction('mqtt', 'send', 'prepare'),
    source,
    topic: field('prepare', 'route'),
    payload: field('prepare', 'reading'),
  };
  const fixed = { ...newWorkflowAction('mqtt', 'audit', 'prepare'), source: { ...source, resource: 'mqtt:audit/log' } };
  flow.actions = [transform, publish, fixed];
  const docWithTopic = withWorkflow(doc, flow);
  assert.deepEqual(normalize(readWorkflow(JSON.parse(JSON.stringify(docWithTopic)))), normalize(flow));
  assert.deepEqual(normalize(workflowIssues(flow)), []);
  const runtime = fixture(flow);
  assert.deepEqual(normalize(runtime.sources), [{ id: '31', resources: ['mqtt-publish', 'mqtt:audit/log'] }]);
  const preview = await runtime.run({ line: 'A', temp: 12 });
  assert.deepEqual(normalize(preview.steps[2].input), { topic: 'line/A', payload: { temp: 12 } });
  assert.equal(preview.steps[2].output.dispatched, false);
  assert.deepEqual(runtime.calls, []);
  for (const line of ['A', 'B']) await runtime.run({ line, temp: 12 }, false);
  assert.deepEqual(normalize(runtime.calls), [
    ['publish', '31', 'mqtt-publish', { topic: 'line/A', payload: { temp: 12 } }],
    ['publish', '31', 'mqtt:audit/log', { route: 'line/A', reading: { temp: 12 } }],
    ['publish', '31', 'mqtt-publish', { topic: 'line/B', payload: { temp: 12 } }],
    ['publish', '31', 'mqtt:audit/log', { route: 'line/B', reading: { temp: 12 } }],
  ]);
});

test('dynamic MQTT topics reject non-strings, wildcards, reserved namespaces and stale field references', async () => {
  const flow = newWorkflow();
  const source = { id: '31', name: 'Broker', resource: '', builtin: 'local-mqtt-broker' };
  const publish = {
    ...newWorkflowAction('mqtt', 'send', 'trigger'),
    source,
    topic: field('trigger', 'topic'),
    payload: json(0),
  };
  flow.actions = [publish];
  assert.equal(connectionHelpers.testUsesTriggerInput(flow), true);
  for (const value of [
    undefined,
    null,
    false,
    5,
    {},
    [],
    '',
    ' ',
    'line/#',
    'line/+',
    'a\u0000b',
    '温'.repeat(682),
    '$SYS/a',
    'fleet/v1',
    'fleet/v1/command',
  ]) {
    const runtime = fixture(flow);
    await assert.rejects(runtime.run({ topic: value }), /Step send:/);
    await assert.rejects(runtime.run({ topic: value }, false), /Step send:/);
    assert.deepEqual(runtime.calls, []);
  }
  delete source.builtin;
  const external = fixture(flow);
  await external.run({ topic: '$custom/dev' }, false);
  assert.deepEqual(normalize(external.calls), [
    ['publish', '31', 'mqtt-publish', { topic: '$custom/dev', payload: 0 }],
  ]);
  publish.topic = field('removed', 'route');
  assert.deepEqual(normalize(workflowIssues(flow)), [{ step: 'send', code: 'reference' }]);
  publish.topic = field('trigger', '__proto__.route');
  assert.deepEqual(normalize(workflowIssues(flow)), [{ step: 'send', code: 'path' }]);
});

test('dynamic publish hints use the Source declarations and sample without assuming a TLS credential type', () => {
  const source = (mqtt, document = {}) => ({ protocol: 'mqtt', document: { mqtt, ...document } });
  assert.equal(mqttDynamicSourceIssue(source({ payloadFormat: 'sparkplug-b' })), 'mqttDynamicSource');
  assert.equal(mqttDynamicSourceIssue(source({}, { role: 'server' })), 'mqttDynamicSource');
  for (const mqtt of [{ topicFilters: ['qa/#'] }, { subscriptions: { 'qa/+': 0 } }, { deviceIdentity: true }]) {
    assert.equal(mqttDynamicSourceIssue(source(mqtt)), 'mqttPublishTopicsRequired');
    const declared = source({ ...mqtt, publishTopics: ['qa/A'] });
    assert.equal(mqttDynamicSourceIssue(declared), undefined);
    assert.equal(mqttDynamicSourceIssue(declared, 'qa/A'), undefined);
    assert.equal(mqttDynamicSourceIssue(declared, 'qa/B'), 'mqttPublishTopicNotDeclared');
    assert.equal(mqttDynamicSourceIssue({ ...declared, builtin: 'local-mqtt-broker' }, 'qa/B'), undefined);
  }
  assert.equal(
    mqttDynamicSourceIssue(source({}, { credentialRef: 'saved', extensions: { tls: { caRef: 'ca' } } })),
    undefined
  );
});

test('broker topic validation rejects unusable references and reserves platform topics only on the built-in broker', () => {
  const flow = newWorkflow();
  const publish = newWorkflowAction('mqtt', 'send', 'trigger');
  flow.actions = [publish];
  assert.deepEqual(normalize(workflowIssues(flow)), [{ step: 'send', code: 'source' }]);
  publish.source = { id: '31', name: 'MQTT', resource: '' };
  const codes = (ref) => {
    publish.source.resource = ref;
    return normalize(workflowIssues(flow)).map((issue) => issue.code);
  };
  for (const topic of [
    '',
    'mqtt:',
    'mqtt:   ',
    'undefined/topic',
    'mqtt:a/+',
    'mqtt:a/#',
    'mqtt:a\u0000b',
    'mqtt:' + '温'.repeat(682),
  ])
    assert.deepEqual(codes(topic), ['mqttPublishTopic']);
  for (const topic of ['mqtt:$custom/telemetry', 'mqtt:fleet/v1', 'mqtt:fleet/v1/device', 'mqtt:' + '温'.repeat(681)])
    assert.deepEqual(codes(topic), []);
  publish.source.builtin = 'local-mqtt-broker';
  for (const topic of ['mqtt:$SYS/status', 'mqtt:fleet/v1', 'mqtt:fleet/v1/devices/a'])
    assert.deepEqual(codes(topic), ['localBrokerPublishTopic']);
  assert.deepEqual(codes('mqtt:fleet/v10/measurements'), []);
});

test('a saved scalar action is restored only for the identified built-in broker and preserves explicit payloads', async () => {
  const flow = newWorkflow();
  const source = { id: '31', configRevision: 3, name: 'Historical name', resource: 'factory/finished' };
  const publish = {
    ...newWorkflowAction('device-write', 'send', 'trigger'),
    source,
    payload: field('trigger', 'order'),
  };
  const device = {
    ...newWorkflowAction('device-write', 'write', 'trigger'),
    source: { id: '32', name: 'Local Broker', resource: 'opcua:ns=2;s=write' },
  };
  flow.actions = [device, publish];
  const original = withWorkflow(doc, flow);
  const restored = restoreLocalBrokerPublish(readWorkflow(original), '31');
  assert.equal(restored.actions[0], device);
  assert.equal(publish.operation, 'write');
  const step = restored.actions[1];
  assert.equal(step.operation, 'publish');
  assert.deepEqual(normalize(step.source), {
    ...source,
    resource: 'mqtt:factory/finished',
    builtin: 'local-mqtt-broker',
  });
  assert.deepEqual(normalize(step.payload), field('trigger', 'order'));
  assert.equal(restoreLocalBrokerPublish(restored, '31'), restored);
  assert.equal(restoreLocalBrokerPublish(flow, '99'), flow);
  const runtime = fixture({ ...restored, actions: [step] });
  await runtime.run({ order: { id: 'ORD-5' }, ignored: 42 }, false);
  assert.deepEqual(normalize(runtime.calls), [['publish', '31', 'mqtt:factory/finished', { id: 'ORD-5' }]]);
});

for (const [protocol, prefix, key] of [
  ['modbus-tcp', 'modbus', 'ranges'],
  ['s7', 's7', 'points'],
  ['bacnet-ip', 'bacnet', 'points'],
]) {
  test(
    protocol + ' workflows collect configured tags once and pass the engineering value to a publish action',
    async () => {
      const draft = initialTagWorkflow({
        id: 11,
        configRevision: 2,
        name: 'PLC',
        protocol,
        document: {},
        resources: [],
      });
      const flow = readWorkflow(draft);
      assert.deepEqual(normalize(flow.actions), []);
      assert.deepEqual(normalize(workflowIssues(flow, false)), []);
      assert.equal(draft.extensions.pointOutput.policy.mode, 'every');
      assert.equal(compileWorkflow(flow), draft.script);
      assert.ok(readmeHelpers.documentedWorkflow(normalize(draft)));
      assert.deepEqual(normalize(withWorkflow(draft, flow)), normalize(draft));
      const spec = flow.trigger.tags;
      const row = spec.tags[0];
      row.tagCode = 'temperature';
      row.scale = 0.1;
      spec.tags.push({ ...row, id: 'disabled', enabled: false, tagCode: 'disabled' });
      spec.pointOutput = {
        policy: { mode: 'change', threshold: 0.2, deadband: 'absolute' },
        overrides: { temperature: { mode: 'window', windowMs: 10000, aggregation: 'max' } },
      };
      const publish = newWorkflowAction('mqtt', 'send', 'trigger');
      publish.source = { id: '22', configRevision: 4, name: 'MQTT', resource: 'mqtt:line/temperature' };
      flow.actions.push(publish);
      const saved = withWorkflow(draft, flow);
      const output = saved.extensions.pointOutput;
      assert.equal(saved.extensions.tier0Workflow.trigger.tags.pointOutput, undefined);
      const ref = prefix + ':temperature';
      assert.equal(output.tags.length, 1);
      assert.equal(output.tags[0].resourceRef, ref);
      assert.equal(output.tags[0].scale, 0.1);
      assert.deepEqual(normalize(output.overrides), spec.pointOutput.overrides);
      assert.equal(saved.sourceBindings[0].acquisition[key][0].id, 'temperature');
      assert.equal(saved.sourceBindings[0].acquisition[key].length, 1);
      assert.equal(saved.sourceBindings[1].sourceId, '22');
      const reopened = readWorkflow(normalize(saved));
      assert.deepEqual(normalize(withWorkflow(saved, reopened)), normalize(saved));
      const input = {
        recordId: 'temperature',
        value: 21.5,
        quality: 'good',
        statusCode: 'Good',
        sampleTime: 1,
        reason: 'window',
      };
      assert.equal(workflowTagSampleRef(spec, input), ref);
      assert.equal(workflowTagSampleRef(spec, { ...input, recordId: 'disabled' }), undefined);
      assert.equal(workflowTagSampleRef(spec, { recordId: 'temperature' }), undefined);
      const runtime = fixture(reopened);
      assert.deepEqual(normalize(runtime.entries[0].config.resourceRefs), [ref]);
      assert.equal(runtime.targets.length, 0);
      await runtime.run(input);
      assert.deepEqual(runtime.calls, []);
      await runtime.run(input, false);
      assert.deepEqual(normalize(runtime.calls), [['publish', '22', 'mqtt:line/temperature', input]]);
      const partial = withWorkflow(saved, workflowThrough(reopened, 'trigger'));
      assert.deepEqual(normalize(partial.sourceBindings), [normalize(saved.sourceBindings[0])]);
      assert.deepEqual(normalize(partial.extensions.pointOutput), normalize(output));
      assert.equal(withWorkflow(saved, newWorkflow()).extensions.pointOutput, undefined);
      spec.pointOutput.policy.threshold = -1;
      assert.ok(workflowIssues(flow).some((issue) => issue.code === 'tagPoints'));
      assert.equal(
        readWorkflow({ extensions: { tier0Workflow: { ...flow, trigger: { ...flow.trigger, tags: {} } } } }),
        undefined
      );
    }
  );
}

for (const protocol of ['modbus-tcp', 's7', 'bacnet-ip', 'opcua']) {
  test(protocol + ' compiles 1000 point overrides without duplicating the table or losing action grants', async () => {
    const source = { id: 11, name: 'PLC', configRevision: 2, protocol, document: {}, resources: [] };
    const draft = protocol === 'opcua' ? initialOpcuaWorkflow(source) : initialTagWorkflow(source);
    const flow = readWorkflow(draft);
    const { tags, opcua } = flow.trigger;
    const { defaultTagRow, uniqueTagResources } = acquisitionModules['./tag-table-acquisition'];
    const { MAX_STREAM_SCRIPT_BYTES, acquisitionLimit } = acquisitionModules['./program-limits'];
    const rule = { mode: 'window', aggregation: 'last', windowMs: 1000 };
    let refs, keys;
    if (tags) {
      tags.tags = Array.from({ length: 1000 }, (_, index) => ({
        ...defaultTagRow(protocol, index + 1, new Set()),
        name: '车间温度测点' + index,
        dataType: ['number', 'integer', 'boolean', 'string'][index % 4],
      }));
      refs = uniqueTagResources(tags);
      keys = tags.tags.map((tag) => tag.tagCode);
    } else {
      opcua.namespaceUris = { 2: 'urn:plant' };
      opcua.nodeIds = Array.from({ length: 1000 }, (_, index) => 'ns=2;s=车间温度测点_' + index);
      refs = opcua.nodeIds.map((id) => 'opcua:' + id);
      keys = workflowOpcuaOutputPoints(opcua).map((point) => point.key);
    }
    (tags || opcua).pointOutput = {
      policy: { mode: 'change' },
      overrides: Object.fromEntries(keys.map((key) => [key, rule])),
    };
    const publish = newWorkflowAction('mqtt', 'publish', 'trigger');
    publish.source = { id: '22', configRevision: 4, name: 'MQTT', resource: 'mqtt:factory/temperature' };
    flow.actions.push(publish);
    const saved = withWorkflow(draft, flow);
    assert.equal(acquisitionLimit(saved), undefined);
    assert.ok(Buffer.byteLength(saved.script) <= MAX_STREAM_SCRIPT_BYTES);
    assert.equal(saved.script.split(JSON.stringify(refs.at(-1))).length, 2);
    const reopened = readmeHelpers.documentedWorkflow(normalize(saved));
    assert.deepEqual(normalize(reopened), normalize(flow));
    assert.equal(compileWorkflow(reopened), saved.script);
    assert.equal(readmeHelpers.documentedWorkflow({ ...saved, script: saved.script + ' ' }), undefined);
    const runtime = fixture(reopened);
    assert.deepEqual(normalize(runtime.entries[0].config.resourceRefs), normalize(refs));
    assert.deepEqual(normalize(runtime.sources[0].resources), normalize(refs));
    const input = { recordId: keys.at(-1), value: 23, quality: 'good' };
    await runtime.run(input, false);
    assert.deepEqual(normalize(runtime.calls), [['publish', '22', 'mqtt:factory/temperature', input]]);
    const preview = fixture(reopened, {}, true);
    await preview.run(input, true);
    assert.deepEqual(preview.calls, []);
    // Reuse one resource as an action-only grant without exceeding the per-Source limit.
    if (tags) tags.tags.pop();
    else opcua.nodeIds.pop();
    delete (tags || opcua).pointOutput.overrides[keys.at(-1)];
    const read = newWorkflowAction('source', 'read', 'trigger');
    read.operation = 'read';
    read.source = { ...flow.trigger.source, resource: refs.at(-1) };
    flow.actions.push(read);
    const shared = fixture(flow);
    assert.equal(moduleFixture.exports.workflowResourceRefs(flow).sourceRefs.get(flow.trigger.source.id).size, 1000);
    assert.deepEqual(normalize(shared.sources[0].resources), normalize(refs));
    assert.deepEqual(normalize(shared.entries[0].config.resourceRefs), normalize(refs.slice(0, -1)));
  });
}

test('OPC UA workflow output keys include the namespace URI and an unset policy preserves old triggers', () => {
  const draft = initialOpcuaWorkflow({
    id: 11,
    configRevision: 2,
    name: 'PLC',
    protocol: 'opcua',
    document: {},
    resources: [],
  });
  const flow = readWorkflow(draft);
  const ua = flow.trigger.opcua;
  Object.assign(ua, { nodeIds: ['ns=2;s=temperature'], namespaceUris: { 2: 'urn:plant' } });
  assert.equal(withWorkflow(draft, flow).extensions.pointOutput, undefined);
  const [point] = workflowOpcuaOutputPoints(ua);
  assert.equal(point.key, JSON.stringify(['urn:plant', 's=temperature']));
  ua.pointOutput = {
    policy: { mode: 'every' },
    overrides: { [point.key]: { mode: 'change', deadband: 'absolute', threshold: 1 } },
  };
  const saved = withWorkflow(draft, flow);
  assert.deepEqual(normalize(saved.extensions.pointOutput), ua.pointOutput);
  assert.equal(saved.extensions.tier0Workflow.trigger.opcua.pointOutput, undefined);
  const manual = normalize(saved);
  manual.extensions.pointOutput.overrides[point.key].threshold = 3;
  const reopened = readWorkflow(manual);
  assert.equal(reopened.trigger.opcua.pointOutput.overrides[point.key].threshold, 3);
  reopened.trigger.opcua.descriptions = { [point.key]: { type: 'boolean' } };
  assert.ok(workflowIssues(reopened, false).some((issue) => issue.code === 'pointOutput'));
  delete reopened.trigger.opcua.pointOutput;
  assert.equal(withWorkflow(saved, reopened).extensions.pointOutput, undefined);
});

test('adding a Function and MQTT to an OPC UA trigger freezes both Source revisions and traces transformed messages', async () => {
  const draft = initialOpcuaWorkflow({
    id: 11,
    configRevision: 2,
    name: 'PLC',
    protocol: 'opcua',
    document: { opcua: { samplingIntervalMs: 500 } },
    resources: [],
  });
  const flow = readWorkflow(draft);
  assert.deepEqual(normalize(flow.actions), []);
  assert.deepEqual(normalize(workflowIssues(flow).map(({ code }) => code)), ['opcuaPoints', 'action']);
  const points = ['ns=2;s=temperature', 'ns=2;s=pressure'];
  Object.assign(flow.trigger.opcua, { nodeIds: points, namespaceUris: { 2: 'urn:fixture:plc' }, method: 'poll' });
  flow.actions.push(
    newWorkflowAction('script', 'function', 'trigger'),
    newWorkflowAction('mqtt', 'publish', 'function')
  );
  flow.actions[0].code = 'return {tag: input.nodeId, reading: input.value};';
  flow.actions[1].source = { id: '22', configRevision: 4, name: 'Customer MQTT', resource: 'mqtt:line/telemetry' };
  assert.deepEqual(normalize(workflowIssues(flow)), []);
  const saved = withWorkflow(draft, flow);
  assert.deepEqual(normalize(saved.sourceBindings), [
    {
      sourceId: '11',
      configRevision: 2,
      acquisition: {
        samplingIntervalMs: 500,
        method: 'poll',
        pointIdentity: true,
        namespaceUris: { 2: 'urn:fixture:plc' },
      },
    },
    { sourceId: '22', configRevision: 4 },
  ]);
  assert.equal(compileWorkflow(readWorkflow(JSON.parse(JSON.stringify(saved)))), saved.script);
  const runtime = fixture(flow);
  const refs = points.map((point) => 'opcua:' + point);
  assert.deepEqual(normalize(runtime.sources), [
    { id: '11', resources: refs },
    { id: '22', resources: ['mqtt:line/telemetry'] },
  ]);
  assert.equal(runtime.entries[0].kind, 'source-event');
  assert.deepEqual(normalize(runtime.entries[0].config.resourceRefs), refs);
  assert.equal(runtime.targets.length, 0);
  const input = { nodeId: points[1], value: 12 };
  const payload = { tag: points[1], reading: 12 };
  const preview = await runtime.run(input);
  assert.deepEqual(normalize(preview.steps), [
    { id: 'trigger', input, output: input },
    { id: 'function', input, output: payload, stopped: false },
    {
      id: 'publish',
      input: payload,
      output: { status: 'planned', dispatched: false, resourceRef: 'mqtt:line/telemetry' },
      stopped: false,
    },
  ]);
  assert.equal(runtime.calls.length, 0);
  await runtime.run(input, false);
  assert.deepEqual(normalize(runtime.calls), [['publish', '22', 'mqtt:line/telemetry', payload]]);
  const partial = withWorkflow(saved, workflowThrough(flow, 'function'));
  assert.deepEqual(normalize(partial.sourceBindings), [normalize(saved.sourceBindings[0])]);
  assert.equal(withWorkflow(saved, newWorkflow()).sourceBindings, undefined);
  flow.trigger.opcua.nodeIds.push(points[0]);
  assert.ok(workflowIssues(flow).some((issue) => issue.code === 'opcuaPoints'));
  flow.trigger.opcua.nodeIds = points.slice(0, 2);
  flow.trigger.opcua.namespaceUris = { 3: 'urn:fixture:other' };
  assert.ok(workflowIssues(flow).some((issue) => issue.code === 'opcuaPoints'));
  flow.trigger.opcua.samplingIntervalMs = 99;
  assert.ok(workflowIssues(flow).some((issue) => issue.code === 'opcuaSampling'));
  flow.actions[1].source.resource = 'mqtt:line/#';
  assert.ok(workflowIssues(flow).some((issue) => issue.step === 'publish' && issue.code === 'mqttPublishTopic'));
});

test('editing or removing an OPC UA trigger preserves other Sources’ acquisition settings', () => {
  const draft = initialOpcuaWorkflow({
    id: 11,
    configRevision: 2,
    name: 'PLC',
    protocol: 'opcua',
    document: {},
    resources: [],
  });
  const workflow = readWorkflow(draft);
  Object.assign(workflow.trigger.opcua, { nodeIds: ['i=42'], namespaceUris: { 0: 'urn:opcfoundation' } });
  workflow.actions.push({
    ...newWorkflowAction('source', 'read', 'trigger'),
    operation: 'read',
    source: { id: '33', name: 'Meter', resource: 'modbus:line', configRevision: 5 },
  });
  const meter = { sourceId: '33', configRevision: 5, acquisition: { pollIntervalMs: 1500 } };
  const document = withWorkflow({ ...draft, sourceBindings: [...draft.sourceBindings, meter] }, workflow);
  assert.deepEqual(normalize(document.sourceBindings.find((binding) => binding.sourceId === '33')), meter);
  const manual = { ...workflow, trigger: newWorkflow().trigger };
  assert.deepEqual(normalize(withWorkflow(document, manual).sourceBindings), [meter]);
});

test('new outputs share upstream data without passing a write envelope or a publish receipt to the next output', async () => {
  const { previousWorkflowInput } = workflowData.exports;
  const flow = newWorkflow();
  const add = (kind, id, position = flow.actions.length) => {
    const step = newWorkflowAction(kind, id, previousWorkflowInput(flow.actions, position, kind));
    flow.actions.splice(position, 0, step);
    return step;
  };
  const transform = add('script', 'prepare');
  transform.code = 'return {route: "line/" + input.id, speed: input.speed};';
  const publish = add('mqtt', 'publish');
  publish.source = { id: '31', name: 'Broker', resource: '' };
  publish.topic = field('prepare', 'route');
  const write = add('write', 'save', 1);
  write.target = 'collection:11111111-1111-4111-8111-111111111111';
  assert.equal(previousWorkflowInput(flow.actions, 0, 'write'), 'trigger');
  for (const kind of ['mqtt', 'write', 'device-write']) {
    assert.equal(previousWorkflowInput(flow.actions, 3, kind), 'prepare');
    assert.equal(previousWorkflowInput([write, publish], 2, kind), 'trigger');
  }
  assert.equal(previousWorkflowInput(flow.actions, 3, 'script'), 'publish');
  const reopened = readWorkflow(JSON.parse(JSON.stringify(withWorkflow(doc, flow))));
  const runtime = fixture(reopened);
  await runtime.run({ id: 'A', speed: 12 }, false, 'run-1');
  const expected = { route: 'line/A', speed: 12 };
  assert.deepEqual(normalize(runtime.writes[0].record), expected);
  assert.deepEqual(normalize(runtime.calls), [
    ['publish', '31', 'mqtt-publish', { topic: 'line/A', payload: expected }],
  ]);
});

test('deleted and forward inputs survive a draft round trip and block execution until repaired', () => {
  const prepare = newWorkflowAction('script', 'prepare', 'trigger');
  const write = {
    ...newWorkflowAction('write', 'save', 'prepare'),
    target: 'collection:11111111-1111-4111-8111-111111111111',
  };
  const publish = {
    ...newWorkflowAction('mqtt', 'publish', 'prepare'),
    source: { id: '31', name: 'Broker', resource: 'mqtt:line/speed' },
  };
  const map = { id: 'map', kind: 'map', fields: [{ key: 'speed', value: field('prepare', 'speed') }] };
  for (const actions of [
    [write, publish, map],
    [write, publish, map, prepare],
  ]) {
    const draft = withWorkflow(doc, { ...newWorkflow(), actions });
    const reopened = readWorkflow(JSON.parse(JSON.stringify(draft)));
    assert.deepEqual(normalize(reopened.actions), normalize(actions));
    assert.deepEqual(normalize(workflowIssues(reopened)), [
      { step: 'save', code: 'reference' },
      { step: 'publish', code: 'reference' },
      { step: 'map', code: 'reference' },
    ]);
    assert.match(compileWorkflow(reopened), /Incomplete workflow/);
    reopened.actions[0].record = field('trigger');
    reopened.actions[1].payload = field('save', 'record');
    reopened.actions[2].fields[0].value = field('trigger', 'speed');
    assert.deepEqual(normalize(workflowIssues(reopened)), []);
  }
});

test('source collection templates bind protocol inputs and require a Namespace destination', () => {
  for (const protocol of ['mqtt', 'modbus-tcp', 'usb-hid', 'tcp']) {
    const workflow = readWorkflow(
      initialCollectionWorkflow({ id: 1, name: protocol, protocol, document: {}, resources: [] })
    );
    assert.equal(workflow.trigger.kind, 'source-event');
    assert.equal(workflow.trigger.source.id, '1');
    assert.deepEqual(normalize(workflow.actions.map((step) => step.kind)), ['write']);
    assert.equal(workflow.actions[0].record.step, 'trigger');
    assert(workflowIssues(workflow).some((issue) => issue.code === 'target'));
    if (protocol === 'usb-hid') assert.equal(workflow.trigger.source.resource, 'usb-hid:text');
  }
  for (const protocol of ['file-read', 'open-protocol', 'http-api', 'oauth2', 'edge-sql']) {
    const workflow = readWorkflow(
      initialCollectionWorkflow({ id: 1, name: protocol, protocol, document: {}, resources: [] })
    );
    assert.equal(workflow.trigger.kind, 'interval');
    assert.deepEqual(normalize(workflow.actions.map((step) => step.kind)), ['source', 'write']);
    assert.equal(workflow.actions[1].record.step, workflow.actions[0].id);
    assert.equal(workflow.actions[0].operation, ['http-api', 'oauth2'].includes(protocol) ? 'request' : 'read');
  }
  const listener = readWorkflow(
    initialCollectionWorkflow({
      id: 1,
      name: 'Listener',
      protocol: 'http-api',
      document: { role: 'server' },
      resources: [],
    })
  );
  assert.equal(listener.trigger.ingress.source.name, 'Listener');
  assert.equal(listener.trigger.ingress.path, '/ingress');
  assert.deepEqual(normalize(listener.actions.map((step) => step.kind)), ['write']);
  assert.equal(listener.actions[0].record.step, 'trigger');
});

test('generic workflow templates can create single records and lists without source identity fields', async () => {
  const cases = [
    { protocol: 'mqtt', resource: 'mqtt:measurements', input: { temp: 12 }, records: [{ temp: 12 }] },
    {
      protocol: 'open-protocol',
      resource: 'openprotocol:results',
      input: { items: [{ temp: 1 }, { temp: 1 }] },
      records: [{ temp: 1 }, { temp: 1 }],
    },
  ];
  for (const { protocol, resource, input, records } of cases) {
    const source = {
      id: 7,
      protocol,
      name: protocol,
      document: {},
      resources: [{ id: resource, models: ['publish'] }],
    };
    const target = 'collection:measurements';
    const flow = readWorkflow(initialCollectionWorkflow(source, target, 'create'));
    const write = flow.actions.at(-1);
    assert.equal(write.mode, 'create');
    assert.deepEqual(normalize(write.recordId), { kind: 'text', value: '' });
    if (write.each) assert.equal(write.each.identityPath, '');
    assert.deepEqual(normalize(workflowIssues(flow)), []);
    const runtime = fixture(flow);
    await runtime.run(input, false, 'run-1');
    assert.deepEqual(normalize(runtime.writes.map((item) => item.record)), records);
    assert.equal(new Set(runtime.writes.map((item) => item.recordId)).size, records.length);
    const collect = readWorkflow(initialCollectionWorkflow(source, target)).actions.at(-1);
    assert.equal(collect.mode, 'upsert');
    assert.equal(collect.each?.identityPath ?? collect.recordId.path, write.each ? 'tighteningId' : 'id');
  }
});

test('selected MQTT QoS survives initialization, resource selection and document round-trip', () => {
  for (const qos of [0, 1, 2]) {
    const source = {
      id: 42,
      name: 'MQTT',
      protocol: 'mqtt',
      document: { mqtt: { qos } },
      resources: [{ id: 'mqtt:factory/#', models: ['publish'] }],
    };
    const document = initialCollectionWorkflow(source, 'collection:factory');
    const workflow = readWorkflow(JSON.parse(JSON.stringify(document)));
    assert.equal(workflow.trigger.source.qos, qos);
    assert.equal(fixture(workflow).entries[0].config.qos, qos);
    workflow.trigger.source = workflowSource(source, 'mqtt:factory/other');
    assert.equal(fixture(workflow).entries[0].config.qos, qos);
    assert.deepEqual(normalize(fixture(workflow).entries[0].config.resourceRefs), ['mqtt:factory/other']);
  }
  const workflow = newWorkflow();
  workflow.trigger.kind = 'source-event';
  workflow.trigger.source = { id: '42', name: 'MQTT', resource: 'mqtt:factory/#', qos: 3 };
  assert.equal(workflowStages(workflow, 'trigger').setupIssues[0].code, 'qos');
  assert.equal(workflowSource({ id: 43, name: 'HTTP', protocol: 'http-api', document: {} }).qos, undefined);
});

test('an HTTP listener collection binds its source and writes the request body', async () => {
  const workflow = readWorkflow(
    initialCollectionWorkflow({
      id: 42,
      name: 'Ingress',
      protocol: 'http-api',
      document: { role: 'server' },
      resources: [],
    })
  );
  workflow.actions[0].target = 'collection:orders';
  assert.deepEqual(normalize(workflowIssues(workflow)), []);
  const { entries, sources, writes } = fixture(workflow);
  assert.deepEqual(normalize(sources), [{ id: '42', resources: [] }]);
  assert.equal(entries[0].config.method, 'POST');
  assert.equal(entries[0].config.path, '/ingress');
  const body = { id: 'order-3', quantity: 3 };
  const result = await entries[0].handler({ request: { body } });
  assert.equal(result.status, 200);
  assert.deepEqual(normalize(writes[0]), { recordId: 'order-3', record: body, mode: 'upsert' });
});

test('manual UNS events subscribe to selected metadata topics, including namespaced identifiers', () => {
  const workflow = newWorkflow();
  workflow.trigger = { ...workflow.trigger, kind: 'uns-event', topics: ['topic:line:one'] };
  workflow.actions = [newWorkflowAction('filter', 'present', 'trigger')];
  const result = fixture(workflow);
  assert.equal(result.entries[0].kind, 'uns-event');
  assert.deepEqual(normalize(result.targets), [{ topicId: 'line:one', space: 'metadata', access: 'read' }]);
  workflow.trigger.topics = [];
  assert(workflowIssues(workflow).some((issue) => issue.step === 'trigger'));
});

test('current UUID Topic targets remain prefilled even with a Source context', () => {
  const id = '00000000-0000-0000-0000-000000000002';
  for (const kind of ['topic', 'collection']) {
    const target = `${kind}:${id}`;
    for (const source of [
      { id: 42, name: 'API', protocol: 'http-api', document: {}, resources: [] },
      {
        id: 43,
        name: 'OPC UA',
        protocol: 'opcua',
        document: { role: 'client' },
        resources: [{ id: 'opcua:ns=2;i=1', models: ['publish'], metadata: { nodeClass: 2 } }],
      },
      { id: 44, name: 'MQTT', protocol: 'mqtt', document: {}, resources: [{ id: 'mqtt:pump/#', models: ['publish'] }] },
    ]) {
      const workflow = readWorkflow(initialCollectionWorkflow(source, target));
      assert.equal(workflowIssues(workflow).length, 0);
      assert.equal(workflow.actions.at(-1).target, target);
      assert.equal(workflow.actions.at(-1).record.step, source.protocol === 'mqtt' ? 'trigger' : 'read-source');
      assert.deepEqual(normalize(fixture(workflow).targets), [{ [`${kind}Id`]: id, access: 'write' }]);
    }
  }
  const workflow = newWorkflow();
  workflow.actions = [{ ...newWorkflowAction('write', 'write', 'trigger'), target: 'topic:42' }];
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'target'));
});

test('JavaScript step receives selected input, awaits output and feeds later steps', async () => {
  const workflow = newWorkflow();
  workflow.actions = [
    {
      ...newWorkflowAction('script', 'calculate', 'trigger'),
      input: field('trigger', 'order'),
      code: 'input.price = await Promise.resolve(input.price * 2); return { total: input.price * input.quantity };',
    },
    { id: 'map', kind: 'map', fields: [{ key: 'amount', value: field('calculate', 'total') }] },
  ];
  const input = { order: { price: 12, quantity: 3 } };
  const result = await fixture(workflow).run(input);
  assert.deepEqual(normalize(result.result), { amount: 72 });
  assert.deepEqual(normalize(result.steps[1].input), { price: 12, quantity: 3 });
  assert.deepEqual(input, { order: { price: 12, quantity: 3 } });
  assert.deepEqual(normalize(result.steps[0].output), input);
  assert.deepEqual(
    normalize(readWorkflow(JSON.parse(JSON.stringify(withWorkflow(doc, workflow))))),
    normalize(workflow)
  );
  assert.deepEqual(normalize(await fixture(workflow).run(input, false)), { amount: 72 });
});

test('JavaScript errors and missing returns stop downstream writes with step identity', async () => {
  for (const [code, error] of [
    ['throw new Error("invalid amount");', /Step calculate: invalid amount/],
    ['const amount = input;', /Step calculate: Script must return a JSON value/],
    ['const value = {}; value.self = value; return value;', /Step calculate:/],
  ]) {
    const workflow = newWorkflow();
    workflow.actions = [
      { ...newWorkflowAction('script', 'calculate', 'trigger'), code },
      {
        ...newWorkflowAction('write', 'write', 'calculate'),
        target: 'collection:00000000-0000-0000-0000-000000000002',
        recordId: { kind: 'text', value: 'test' },
      },
    ];
    const runtime = fixture(workflow);
    await assert.rejects(runtime.run({}), error);
    assert.equal(runtime.writes.length, 0);
  }
});

test('JavaScript supports JSON scalars, rejects missing references and respects step-test boundaries', async () => {
  const workflow = newWorkflow();
  workflow.actions = [newWorkflowAction('script', 'calculate', 'trigger')];
  for (const input of [null, false, 0, '', [1, 2], { x: 1 }]) {
    assert.deepEqual(normalize((await fixture(workflow).run(input)).result), input);
  }
  workflow.actions[0].input = field('later');
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'reference'));
  workflow.actions[0].input = field('trigger');
  workflow.actions[0].code = '   ';
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'script'));
  workflow.actions[0].code = 'return input;';
  workflow.actions.push({ ...newWorkflowAction('script', 'later', 'calculate'), code: 'return { broken: ;' });
  assert.throws(() => fixture(workflow), /SyntaxError/);
  assert.equal((await fixture(workflowThrough(workflow, 'calculate')).run(7)).result, 7);
});

test('Source references declare scoped handles without adding requests, entries or outputs', async () => {
  const workflow = newWorkflow();
  workflow.connections = [
    { alias: 'crm', id: '41', name: 'CRM', resource: '', mode: 'request' },
    { alias: 'temperature', id: '42', name: 'PLC', resource: 'opcua:temperature', mode: 'read' },
    { alias: 'pressure', id: '42', name: 'PLC', resource: 'opcua:pressure', mode: 'read' },
  ];
  workflow.actions = [{ ...newWorkflowAction('script', 'process', 'trigger'), code: 'return input;' }];
  const compiled = fixture(workflow);
  assert.equal(compiled.entries.length, 1);
  assert.equal(compiled.calls.length, 0);
  assert.equal(compiled.targets.length, 0);
  assert.deepEqual(normalize(compiled.sources), [
    { id: '41', resources: [] },
    { id: '42', resources: ['opcua:temperature'] },
    { id: '42', resources: ['opcua:pressure'] },
  ]);
  assert.deepEqual(normalize((await compiled.run({ value: 7 })).result), { value: 7 });
  assert.equal(compiled.calls.length, 0);
  const stored = JSON.parse(JSON.stringify(withWorkflow(doc, workflow)));
  assert.deepEqual(normalize(readWorkflow(stored).connections), workflow.connections);
});

test('a script can call a declared Source without a read step or database output', async () => {
  const workflow = newWorkflow();
  workflow.connections = [{ alias: 'crm', id: '41', name: 'CRM', resource: '', mode: 'request' }];
  workflow.actions = [
    {
      ...newWorkflowAction('script', 'process', 'trigger'),
      code: "const response = await connections.crm.request({method: 'GET', path: '/customers'}); return response.data;",
    },
  ];
  const compiled = fixture(workflow, { status: 200, data: [{ id: 'C001' }] });
  assert.deepEqual(normalize((await compiled.run({})).result), [{ id: 'C001' }]);
  assert.equal(compiled.calls.length, 1);
  assert.equal(compiled.writes.length, 0);
  const calls = connectionHelpers.workflowTestCalls(workflow);
  assert.equal(calls[0].optional, true);
  assert.equal(calls[0].safeFetch, false);
  assert.equal(calls[0].key, '41/request');
});

test('subscriptions feed script input directly without a read call', async () => {
  const workflow = newWorkflow();
  workflow.trigger = {
    id: 'trigger',
    kind: 'source-event',
    intervalMs: 60000,
    source: { id: '42', name: 'MQTT', resource: 'mqtt:factory/temperature', qos: 1 },
  };
  workflow.actions = [
    { ...newWorkflowAction('script', 'process', 'trigger'), code: 'return {temperature: input.value};' },
  ];
  const compiled = fixture(workflow);
  assert.equal(compiled.entries[0].kind, 'source-event');
  assert.deepEqual(normalize((await compiled.run({ value: 24 })).result), { temperature: 24 });
  assert.equal(compiled.calls.length, 0);
  assert.equal(compiled.writes.length, 0);
});

test('Source reference aliases and resource scopes are checked before compilation', () => {
  for (const alias of ['__proto__', 'constructor', 'prototype', 'a-b', '1crm', '']) {
    const workflow = newWorkflow();
    workflow.connections = [{ alias, id: '41', name: 'CRM', resource: '', mode: 'request' }];
    assert.ok(workflowIssues(workflow, false).some((issue) => issue.code === 'connectionAlias'));
  }
  const workflow = newWorkflow();
  workflow.connections = [
    { alias: 'crm', id: '41', name: 'CRM', resource: '', mode: 'request' },
    { alias: 'crm', id: '42', name: 'PLC', resource: '', mode: 'read' },
  ];
  const issues = workflowIssues(workflow, false);
  assert.ok(issues.some((issue) => issue.code === 'connectionAlias'));
  assert.ok(issues.some((issue) => issue.code === 'resource'));
});

test('HTTP output defaults to the response and can pass only its payload to the next step', async () => {
  const workflow = newWorkflow();
  const step = {
    ...newWorkflowAction('source', 'http', 'trigger'),
    operation: 'request',
    source: { id: '42', name: 'API', resource: '' },
  };
  workflow.actions = [step];
  const response = { status: 200, headers: {}, data: { value: 42 } };
  assert.deepEqual(normalize((await fixture(workflow, response).run({})).result), response);
  step.responseBodyOnly = true;
  assert.deepEqual(normalize((await fixture(workflow, response).run({})).result), response.data);
});

test('step tests ask for trigger data only when the tested steps consume it', () => {
  const workflow = newWorkflow();
  const usesInput = () => connectionHelpers.testUsesTriggerInput(workflow);
  const trigger = { kind: 'field', step: 'trigger', path: 'temperature' };
  assert.equal(usesInput(), true);
  const request = newWorkflowAction('source', 'http', 'trigger');
  workflow.actions.push(request);
  assert.equal(usesInput(), false);
  request.input = trigger;
  assert.equal(usesInput(), true);
  delete request.input;
  const filter = {
    kind: 'filter',
    operator: 'exists',
    left: { kind: 'field', step: 'http', path: 'data' },
    right: trigger,
  };
  workflow.actions.push(filter);
  assert.equal(usesInput(), false);
  filter.operator = 'eq';
  assert.equal(usesInput(), true);
  assert.equal(connectionHelpers.testUsesTriggerInput(workflowThrough(workflow, 'http')), false);
});

const { acquisitionProgram, initialAcquisition } = require(path.join(path.dirname(file), 'opcua-collection.ts'));
const { collectorSourceSamples, collectorTestInput, mqttTriggerSample, sampleTrigger } = require(
  path.join(path.dirname(file), 'workflow-test-input.ts')
);
test('MQTT trigger samples use only complete messages matching the selected subscription', () => {
  const sample = (id, samplePayload) => ({ id, metadata: { observed: true, samplePayload } });
  const items = [sample('mqtt:other', 'ignore'), sample('mqtt:line/1/temp', '{"temp":22}')];
  const received = mqttTriggerSample('mqtt:line/+/temp', items);
  assert.equal(received.topic, 'line/1/temp');
  assert.deepEqual(JSON.parse(received.input), { temp: 22 });
  assert.equal(mqttTriggerSample('mqtt:line/2/#', items), undefined);
  assert.equal(mqttTriggerSample('mqtt:other', items).input, '"ignore"');
  assert.equal(mqttTriggerSample('mqtt:#', [sample('mqtt:line/1', 'x'.repeat(4096))]), undefined);
});

function collectorFlow(collector, publish = true) {
  const flow = newWorkflow();
  flow.trigger = {
    ...flow.trigger,
    kind: 'source-event',
    source: { id: '11', configRevision: 2, name: 'PLC', resource: '' },
    collector,
  };
  if (publish) {
    const action = newWorkflowAction('mqtt', 'publish', 'trigger');
    action.source = { id: '22', configRevision: 4, name: 'MQTT', resource: 'mqtt:factory/output' };
    flow.actions.push(action);
  }
  return flow;
}
function uaCollector(count = 1) {
  const points = Array.from({ length: count }, (_, i) => ({
    ref: 'opcua:ns=2;s=t' + i,
    key: JSON.stringify(['urn:line', 's=t' + i]),
    type: 'number',
    ...(i === 0 && { name: 'Temperature' }),
  }));
  return acquisitionProgram(doc, {
    ...initialAcquisition,
    sourceId: 11,
    revision: 2,
    points,
    target: 'line',
    storage: 'recordTable',
    pointOutput: { policy: { mode: 'change' } },
  });
}

test('a converted collector preserves its entry, output and pending edits without accepting untrusted code', async () => {
  const original = uaCollector();
  const flow = collectorFlow('opcua', false);
  assert.deepEqual(normalize(workflowIssues(flow)), []);
  const saved = withWorkflow({ ...original, script: 'throw Error("untrusted");' }, flow);
  assert.ok(!saved.script.includes('untrusted'));
  assert.equal(saved.script, original.script);
  assert.deepEqual(normalize(saved.sources), original.sources);
  assert.deepEqual(normalize(saved.extensions.pointOutput), original.extensions.pointOutput);
  assert.deepEqual(normalize(readmeHelpers.documentedWorkflow(normalize(saved))), normalize(flow));
  assert.deepEqual(normalize(executableWorkflowDocument(saved)), normalize(saved));
  const selected = sampleTrigger(saved, flow.trigger);
  assert.deepEqual(selected.opcua.nodeIds, ['ns=2;s=t0']);
  assert.equal(selected.collector, undefined);
  const input = await collectorTestInput(saved, flow.trigger, { nodeId: 'ns=2;s=t0', value: 12, sampleTime: 1000 });
  assert.match(input.recordId, /^[0-9a-f]{64}$/);
  assert.equal(input.namespaceUri, 'urn:line');
  assert.equal(input.name, 'Temperature');
  const runtime = fixture(flow, {}, true, saved);
  const result = await runtime.run(input);
  assert.deepEqual(normalize(result.steps.map((step) => step.id)), ['trigger']);
  assert.deepEqual(normalize(runtime.writes[0].sample), { value: 12 });
  const pending = collectorFlow('opcua', false);
  pending.actions.push(newWorkflowAction('mqtt', 'send', 'trigger'));
  const draft = withWorkflow(saved, pending);
  assert.ok(workflowIssues(pending).some((item) => item.code === 'source'));
  assert.deepEqual(normalize(readmeHelpers.documentedWorkflow(normalize(draft))), normalize(pending));
  assert.equal(readmeHelpers.documentedWorkflow({ ...saved, script: saved.script + ' ' }), undefined);
  assert.equal(readWorkflow(editedProgramDocument(saved, { ...saved, script: 'custom' })), undefined);
});

test('10,000 OPC UA points with a static publish keep one original binding and use the direct template only outside preview', async () => {
  const original = uaCollector(10000);
  const flow = collectorFlow('opcua');
  const saved = withWorkflow(original, flow);
  assert.equal(acquisitionModules['./program-limits'].acquisitionLimit(saved), undefined);
  assert.equal(saved.sourceBindings, undefined);
  assert.equal(saved.extensions.tier0Workflow.trigger.opcua, undefined);
  assert.deepEqual(normalize(saved.sources[0]), original.sources[0]);
  assert.deepEqual(normalize(saved.sources[1]), {
    alias: 'action1',
    sourceId: '22',
    configRevision: 4,
    resources: ['mqtt:factory/output'],
  });
  assert.match(saved.script, /const mqtt = api.sources.use\("action1"\);/);
  assert.match(saved.script, /await mqtt.publish\("mqtt:factory\/output", point\);/);
  assert.ok(!saved.script.includes('runWorkflow'));
  assert.deepEqual(normalize(readmeHelpers.documentedWorkflow(normalize(saved))), normalize(flow));
  const input = await collectorTestInput(saved, flow.trigger, { nodeId: 'ns=2;s=t9999', value: 0, sampleTime: 1000 });
  const runtime = fixture(flow, {}, false, saved);
  assert.deepEqual(
    runtime.entries.map((entry) => entry.config.id),
    ['collect']
  );
  await runtime.run(input, false);
  assert.deepEqual(normalize(runtime.writes[0].sample), { value: 0 });
  assert.deepEqual(normalize(runtime.calls), [['publish', '22', 'mqtt:factory/output', input]]);
  const preview = fixture(flow, {}, true, saved);
  const result = await preview.run(input, true);
  assert.equal(result.steps[1].id, 'publish');
  assert.deepEqual(preview.calls, []);
  const tampered = normalize(saved);
  tampered.sources[1].resources = ['mqtt:other'];
  assert.equal(readmeHelpers.documentedWorkflow(tampered), undefined);
  flow.actions[0].payload = field('trigger', 'value');
  const scalar = withWorkflow(saved, flow);
  assert.ok(scalar.script.includes('runWorkflow'));
  const scalarRuntime = fixture(flow, {}, false, scalar);
  await scalarRuntime.run(input, false);
  assert.deepEqual(normalize(scalarRuntime.calls), [['publish', '22', 'mqtt:factory/output', 0]]);
});

test('converted tag collectors expose engineering values to both the existing writer and following actions', async () => {
  const { initialTagTableSpec, tagTableProgram } = acquisitionModules['./tag-table-acquisition'];
  for (const protocol of ['modbus-tcp', 's7', 'bacnet-ip']) {
    const spec = initialTagTableSpec({ id: 11, configRevision: 2, protocol, document: {} }, 'line');
    spec.tags[0].scale = 0.1;
    const original = tagTableProgram(doc, spec);
    const flow = collectorFlow('tags');
    const saved = withWorkflow(original, flow);
    const reopened = readmeHelpers.documentedWorkflow(normalize(saved));
    assert.deepEqual(normalize(reopened), normalize(flow));
    assert.equal(saved.extensions.tier0Workflow.trigger.tags, undefined);
    assert.equal(saved.extensions.pointOutput.policy.mode, 'every');
    assert.equal(saved.extensions.pointOutput.tags[0].scale, 0.1);
    const runtime = fixture(reopened, {}, false, saved);
    const ref = saved.sources[0].resources[0];
    const input = await collectorTestInput(saved, flow.trigger, {
      recordId: spec.tags[0].tagCode,
      value: 5,
      sampleTime: 10,
    });
    await runtime.run(input, false, undefined, ref);
    await runtime.run([50], false, undefined, ref);
    assert.equal(runtime.writes.length, 1);
    assert.deepEqual(normalize(runtime.writes[0].sample), { value: 5 });
    assert.equal(runtime.writes[0].quality, 'Good');
    assert.deepEqual(normalize(runtime.calls), [['publish', '22', 'mqtt:factory/output', input]]);
  }
});

test('converted workflows scope each additional Source, preserve SQL and remove only downstream grants on truncation', () => {
  const flow = collectorFlow('opcua');
  const source = { id: '33', configRevision: 5, name: 'SQL', resource: 'sql:line', statement: 'SELECT 1' };
  flow.actions.push({ ...newWorkflowAction('source', 'read', 'trigger'), operation: 'read', source });
  flow.connections = [{ ...flow.trigger.source, resource: 'opcua:ns=2;s=t0', alias: 'sensor', mode: 'read' }];
  const saved = withWorkflow(uaCollector(), flow);
  assert.deepEqual(normalize(saved.sources[2]), {
    alias: 'action2',
    sourceId: '33',
    configRevision: 5,
    resources: ['sql:line'],
    acquisition: { queries: { line: 'SELECT 1' } },
  });
  assert.deepEqual(normalize(saved.sources[3]), {
    alias: 'connection1',
    sourceId: '11',
    configRevision: 2,
    resources: ['opcua:ns=2;s=t0'],
  });
  assert.deepEqual(
    fixture(flow, {}, false, saved).sources.map((s) => s.alias),
    ['points', 'action1', 'action2', 'connection1']
  );
  const sensor = { 'opcua:ns=2;s=t0': { value: 42 } };
  const query = { 'sql:line': [{ value: 1 }] };
  assert.deepEqual(collectorSourceSamples(saved, { 11: sensor, 33: query }), { '11:connection1': sensor, 33: query });
  const clipped = withWorkflow(saved, workflowThrough(flow, 'trigger'));
  assert.deepEqual(normalize(clipped.sources.map((s) => s.alias)), ['points', 'connection1']);
  flow.connections[0].configRevision = 3;
  assert.ok(workflowIssues(flow).some((issue) => issue.code === 'source'));
});

test('collector actions can push a medium-size industrial point table past the script limit', async () => {
  const { initialTagTableSpec, tagTableProgram, defaultTagRow } = acquisitionModules['./tag-table-acquisition'];
  for (const [protocol, count] of [
    ['modbus-tcp', 525],
    ['s7', 600],
    ['bacnet-ip', 575],
  ]) {
    const spec = initialTagTableSpec({ id: 11, configRevision: 2, protocol, document: {} }, 'line');
    spec.tags = Array.from({ length: count }, (_, index) => ({
      ...defaultTagRow(protocol, index + 1, new Set()),
      name: '车间温度测点' + index,
      unit: '℃',
      scale: 0.5,
      writable: true,
      offset: 2,
    }));
    const base = tagTableProgram(doc, spec);
    const flow = collectorFlow('tags');
    const saved = withWorkflow(base, flow);
    assert.equal(acquisitionModules['./program-limits'].acquisitionLimit(saved), undefined, protocol);
    assert.deepEqual(normalize(readmeHelpers.documentedWorkflow(normalize(saved))), normalize(flow));
    const input = {
      recordId: spec.tags.at(-1).tagCode,
      value: 10,
      quality: 'good',
      statusCode: 'Good',
      sampleTime: 1000,
    };
    const runtime = fixture(flow, {}, false, saved);
    await runtime.run(input, false, undefined, saved.sources[0].resources.at(-1));
    assert.deepEqual(normalize(runtime.writes[0].sample), { value: 10 });
    assert.deepEqual(normalize(runtime.calls), [['publish', '22', 'mqtt:factory/output', input]]);
  }
});

test('a large OPC UA folder moves aliases to point options only when the composed program needs the space', () => {
  const points = Array.from({ length: 2100 }, (_, i) => ({
    key: JSON.stringify(['urn:line', 's=t' + i]),
    ref: 'opcua:ns=2;s=t' + i,
    type: 'number',
    alias: '车间温度采集测点' + i,
  }));
  const original = acquisitionProgram(doc, {
    ...initialAcquisition,
    sourceId: 11,
    revision: 2,
    mode: 'rule',
    policy: 'auto',
    points,
    storage: 'recordTable',
    target: 'line',
    type: 'declared',
  });
  assert.equal(original.extensions.opcuaPointOptions, undefined);
  const flow = collectorFlow('opcua');
  const direct = withWorkflow(original, flow);
  assert.equal(direct.extensions.opcuaPointOptions, undefined);
  const preview = withWorkflow(direct, flow, true);
  assert.equal(preview.script, compileWorkflow(flow, true, direct));
  assert.equal(preview.extensions.opcuaPointOptions.points[points[0].key].name, points[0].alias);
  assert.equal(acquisitionModules['./program-limits'].acquisitionLimit(preview), undefined);
  flow.actions[0].payload.path = 'value';
  const saved = withWorkflow(original, flow);
  assert.equal(acquisitionModules['./program-limits'].acquisitionLimit(saved), undefined);
  assert.equal(saved.extensions.opcuaPointOptions.points[points.at(-1).key].name, points.at(-1).alias);
  assert.deepEqual(normalize(readmeHelpers.documentedWorkflow(normalize(saved))), normalize(flow));
});

test('a manual 10k point trigger binds its list outside the script without granting action resources to the watch', () => {
  const base = initialOpcuaWorkflow({
    id: 42,
    configRevision: 3,
    protocol: 'opcua',
    name: 'Plant',
    document: {},
    resources: [],
  });
  const workflow = readWorkflow(base);
  const { opcua, source } = workflow.trigger;
  opcua.namespaceUris = { 2: 'urn:plant' };
  opcua.nodeIds = Array.from({ length: 10000 }, (_, i) => 'ns=2;s=Plant.Line.PT' + i);
  const step = newWorkflowAction('source', 'read', 'trigger');
  step.operation = 'read';
  step.source = { ...source, resource: 'opcua:ns=2;s=outside' };
  workflow.actions.push(step);
  const saved = withWorkflow(base, workflow);
  assert.equal(acquisitionModules['./program-limits'].acquisitionLimit(saved), undefined);
  assert.equal(saved.sources[0].resources.length, 10000);
  assert.ok(!saved.script.includes('Plant.Line.PT'));
  assert.deepEqual(normalize(saved.sources[1].resources), [step.source.resource]);
  assert.ok(!saved.sources[0].resources.includes(step.source.resource));
  const opened = readmeHelpers.documentedWorkflow(normalize(saved));
  assert.ok(opened);
  assert.equal(fixture(opened, {}, false, saved).entries.length, 1);
  const changed = normalize(saved);
  changed.sources[0].resources.pop();
  assert.equal(readmeHelpers.documentedWorkflow(changed), undefined);
  opcua.nodeIds = opcua.nodeIds.slice(0, 1);
  const narrowed = withWorkflow(saved, workflow);
  assert.equal(narrowed.sources, undefined);
  assert.equal(narrowed.sourceBindings[0].acquisition.pointIdentity, true);
});

test('folder discovery binds a single root with the namespace, recursive flag and scan interval', () => {
  const base = initialOpcuaWorkflow({ id: 42, configRevision: 3, name: 'Plant', document: {}, resources: [] });
  const workflow = readWorkflow(base);
  const rule = { root: 'ns=2;s=Plant', namespaceUri: 'urn:plant', recursive: true, intervalMs: 60000, prefix: 'PT' };
  workflow.trigger.opcua.discovery = rule;
  workflow.actions.push(newWorkflowAction('script', 'first', 'trigger'));
  const saved = withWorkflow(base, workflow);
  assert.deepEqual(normalize(saved.sources[0].resources), ['opcua:ns=2;s=Plant']);
  assert.equal(saved.sources[0].acquisition.pointSchema, true);
  assert.deepEqual(normalize(saved.sources[0].acquisition.discovery), {
    ...rule,
    autoInclude: true,
    valueType: 'declared',
    approved: null,
  });
  assert.ok(readmeHelpers.documentedWorkflow(normalize(saved)));
  rule.intervalMs = 900;
  assert.ok(workflowIssues(workflow).some((i) => i.code === 'discovery'));
});

test('a multi-resource trigger retains QoS and selects an actual event for downstream tests', () => {
  const { sampleResource } = require(path.join(path.dirname(file), 'workflow-test-input.ts'));
  const flow = newWorkflow();
  flow.trigger = {
    ...flow.trigger,
    kind: 'source-event',
    source: { id: '42', name: 'MQTT', resource: 'mqtt:line/+/temp', additionalResources: ['mqtt:status'], qos: 2 },
  };
  flow.actions.push(newWorkflowAction('script', 'first', 'trigger'));
  const runtime = fixture(flow);
  assert.equal(runtime.entries.length, 1);
  assert.deepEqual(normalize(runtime.entries[0].config.resourceRefs), ['mqtt:line/+/temp', 'mqtt:status']);
  assert.equal(runtime.entries[0].config.qos, 2);
  const through = workflowThrough(flow, 'first');
  assert.equal(sampleResource(through.trigger), undefined);
  assert.equal(sampleResource(through.trigger, 'mqtt:line/x/temp'), 'mqtt:line/x/temp');
  assert.equal(sampleResource(through.trigger, 'mqtt:wrong'), undefined);
  assert.equal(sampleResource(through.trigger, 'mqtt:status'), 'mqtt:status');
  flow.trigger.source.additionalResources = Array.from({ length: 1000 }, (_, i) => 'mqtt:status/' + i);
  assert.ok(workflowIssues(flow).some((i) => i.code === 'resourceLimit'));
});

test('MQTT folders respect level boundaries and wildcard previews exclude system topics', () => {
  const { topicFolders, topicMatcher } = require(path.join(path.dirname(file), 'workflow-topics.ts'));
  const topics = Array.from({ length: 10000 }, (_, i) => 'plant/line' + Math.floor(i / 100) + '/PT' + i);
  assert.equal(topicFolders(topics).length, 101);
  assert.equal(topics.filter(topicMatcher('plant/line1/#')).length, 100);
  assert.equal(topics.filter(topicMatcher('plant/+/PT123')).length, 1);
  assert.equal(topicMatcher('#')('$SYS/uptime'), false);
  assert.equal(topicMatcher('$SYS/#')('$SYS/uptime'), true);
});
