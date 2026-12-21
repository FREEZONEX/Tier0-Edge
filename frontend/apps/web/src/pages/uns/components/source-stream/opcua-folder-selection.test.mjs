import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  applyFolderPoints,
  browseFolderBranch,
  commonFolderPath,
  createFolderCache,
  directoryMembers,
  folderChecks,
  folderOf,
  loadFolderRows,
  resolveFolderPath,
} from './opcua-folder-selection.ts';
import { pointOf } from './opcua-collection.ts';
import { tableGroups } from './opcua-table-groups.ts';

const namespaceUri = 'urn:plant:line';
const folder = (id) => ({ id, name: id, namespaceUri });
const branch = (id) => ({
  id: 'opcua:' + id,
  name: id,
  models: [],
  metadata: { nodeId: id, namespaceUri, browsable: true },
});
const variable = (nodeId, type = 'i=7') => ({
  id: 'opcua:' + nodeId,
  name: nodeId,
  models: ['publish'],
  metadata: { nodeId, namespaceUri, dataType: type, valueRank: -1 },
});
const directory = (id, rows) => [id, { folder: folder(id), rows }];
const eligible = (point) => point.type === 'integer';

test('enabling discovery scopes the scan to the deepest shared folder of the selected points', () => {
  const plant = folder('s=Plant');
  const line = folder('s=Line');
  const first = { path: [plant, line, folder('s=Station')] };
  const otherNamespace = { ...line, namespaceUri: 'urn:second-line' };
  assert.deepEqual(commonFolderPath([first, { path: [plant, line] }]), [plant, line]);
  assert.deepEqual(commonFolderPath([first, { path: [plant, otherNamespace] }]), [plant]);
  assert.equal(commonFolderPath([first, {}]), undefined);
});

test('one folder request serves concurrent readers and a later visit; a separate cache stays isolated', async () => {
  const cache = createFolderCache();
  const otherCache = createFolderCache();
  const current = folder('A');
  const waiting = Promise.withResolvers();
  const rows = [variable('s=Speed')];
  const fresh = [variable('s=Pressure')];
  const unexpected = () => assert.fail('unexpected device read');
  const one = loadFolderRows(cache, current, () => waiting.promise);
  assert.strictEqual(loadFolderRows(cache, current, unexpected), one);
  assert.strictEqual(await loadFolderRows(otherCache, current, async () => fresh), fresh);
  waiting.resolve(rows);
  await one;
  assert.strictEqual(await loadFolderRows(cache, current, unexpected), rows);
  assert.strictEqual(await loadFolderRows(otherCache, current, unexpected), fresh);
  cache.directories.delete(current.id);
  assert.strictEqual(await loadFolderRows(cache, current, async () => fresh), fresh);
});

test('a failed folder request is released and can be retried', async () => {
  const cache = createFolderCache();
  const current = folder('A');
  const cause = new Error('read failed');
  await assert.rejects(
    loadFolderRows(cache, current, async () => {
      throw cause;
    }),
    (err) => err === cause
  );
  assert.equal(cache.directories.size, 0);
  assert.equal(cache.pending.size, 0);
  const rows = [branch('B')];
  assert.strictEqual(await loadFolderRows(cache, current, async () => rows), rows);
});

test('a complete folder response from a cancelled traversal is reused on the next visit', async () => {
  const cache = createFolderCache();
  const current = folder('A');
  const rows = [variable('s=Speed')];
  const waiting = Promise.withResolvers();
  let stopped = false;
  const load = (item) => loadFolderRows(cache, item, () => waiting.promise);
  const browse = browseFolderBranch(['A'], current, cache.directories, load, () => stopped);
  stopped = true;
  waiting.resolve(rows);
  await assert.rejects(browse, { name: 'AbortError' });
  assert.strictEqual(await loadFolderRows(cache, current, () => assert.fail('unexpected retry')), rows);
});

test('lazily browses a DAG once per folder, reuses cached siblings, and excludes ancestor links', async () => {
  const rootPath = ['Objects', 'Factory'];
  const cache = new Map([
    directory('Factory', [branch('A'), branch('B'), branch('A'), branch('Objects')]),
    directory('A', [branch('Shared')]),
  ]);
  const reads = [];
  const result = await browseFolderBranch(
    rootPath,
    folder('Factory'),
    cache,
    async ({ id }) => {
      reads.push(id);
      if (id === 'B') return [branch('Shared')];
      if (id === 'Shared') return [branch('A'), variable('s=Speed')];
      assert.fail('Unexpected folder: ' + id);
    },
    () => false
  );
  assert.deepEqual(reads, ['B', 'Shared']);
  assert.deepEqual([...result.directories.keys()], ['Factory', 'A', 'B', 'Shared']);
  assert.deepEqual(
    result.expanded.map((key) => JSON.parse(key)),
    [rootPath, [...rootPath, 'A'], [...rootPath, 'B'], [...rootPath, 'A', 'Shared']]
  );
  assert.equal(cache.size, 2);
});

test('expanding a hierarchy reveals point leaves even when their folder has no subfolders', async () => {
  const cache = new Map([
    directory('A', [branch('B'), branch('Empty')]),
    directory('B', [variable('s=Speed')]),
    directory('Empty', []),
  ]);
  const result = await browseFolderBranch(
    ['A'],
    folder('A'),
    cache,
    () => assert.fail('unexpected read'),
    () => false
  );
  assert.deepEqual(
    result.expanded.map((key) => JSON.parse(key)),
    [['A'], ['A', 'B']]
  );
});

test('directory members retain the order and first description for repeated folder and point references', () => {
  const speed = variable('ns=3;s=Speed');
  const pressure = variable('s=Pressure');
  const rows = [
    branch('B'),
    speed,
    branch('A'),
    pressure,
    { ...branch('B'), name: 'another B' },
    variable('ns=5;s=Speed'),
  ];
  const members = directoryMembers(rows);
  assert.deepEqual(members, {
    folders: [folder('B'), folder('A')],
    points: [pointOf(speed), pointOf(pressure)],
  });
  assert.strictEqual(directoryMembers(rows), members);
  assert.notStrictEqual(directoryMembers([...rows]), members);
});

test('publishes each complete directory before loading its sibling, and skips a cancelled response', async () => {
  const cache = new Map([directory('Root', [branch('A'), branch('B'), branch('C')])]);
  const waiting = Promise.withResolvers();
  const startedB = Promise.withResolvers();
  const events = [];
  let cancelled = false;
  const browse = browseFolderBranch(
    ['Root'],
    folder('Root'),
    cache,
    async ({ id }) => {
      events.push(['read', id]);
      if (id === 'A') return [];
      if (id === 'B') {
        startedB.resolve();
        return waiting.promise;
      }
      assert.fail('an extra sibling was requested');
    },
    () => cancelled,
    (item, path, expanded) => events.push(['visit', item.folder.id, path, expanded])
  );
  await startedB.promise;
  const beforeCancel = [
    ['visit', 'Root', ['Root'], true],
    ['read', 'A'],
    ['visit', 'A', ['Root', 'A'], false],
    ['read', 'B'],
  ];
  assert.deepEqual(events, beforeCancel);
  cancelled = true;
  waiting.resolve([variable('s=Speed')]);
  await assert.rejects(browse, { name: 'AbortError' });
  assert.deepEqual(events, beforeCancel);
});

test('failed and cancelled browsing never returns a partial result or mutates the input cache', async () => {
  const cache = new Map([directory('A', [branch('B')])]);
  const invoke = (load, cancelled) => browseFolderBranch(['A'], folder('A'), cache, load, cancelled);
  await assert.rejects(
    invoke(
      async () => {
        throw new Error('discover failed');
      },
      () => false
    ),
    /discover failed/
  );
  let stop = false;
  await assert.rejects(
    invoke(
      async () => {
        stop = true;
        return [branch('C')];
      },
      () => stop
    ),
    { name: 'AbortError' }
  );
  await assert.rejects(
    invoke(
      () => assert.fail('should not call discover'),
      () => true
    ),
    { name: 'AbortError' }
  );
  assert.deepEqual([...cache.keys()], ['A']);
});

test('a selection limit stops discovery before requesting any siblings and preserves the original error', async () => {
  const cache = new Map([directory('Root', [branch('A'), branch('B')])]);
  const reads = [];
  const visited = [];
  const limit = new Error('too many points');
  const load = async ({ id }) => {
    reads.push(id);
    return [branch('Deeper' + id), variable('s=' + id)];
  };
  await assert.rejects(
    browseFolderBranch(
      ['Root'],
      folder('Root'),
      cache,
      load,
      () => false,
      (item) => {
        visited.push(item.folder.id);
        if (item.folder.id === 'A') throw limit;
      }
    ),
    (error) => error === limit
  );
  assert.deepEqual(visited, ['Root', 'A']);
  assert.deepEqual(reads, ['A']);
  assert.deepEqual([...cache.keys()], ['Root']);
});

test('folder selection keeps other folders and aliases, deduplicates by stable point key, skips incompatible types', () => {
  const speed = variable('ns=7;s=Speed');
  const movedSpeed = variable('ns=9;s=Speed');
  const pressure = variable('s=Pressure');
  const outside = pointOf(variable('s=Outside'));
  const selected = [{ ...pointOf(speed), alias: 'Saved label' }, outside];
  const directories = new Map([
    directory('A', [branch('B'), speed]),
    directory('B', [movedSpeed, pressure, variable('s=Active', 'i=1')]),
  ]);
  const updated = applyFolderPoints(selected, directories.values(), eligible, true);
  assert.deepEqual(updated, [...selected, pointOf(pressure)]);
  assert.deepEqual(applyFolderPoints(updated, directories.values(), eligible, false), [outside]);
  assert.equal(selected.length, 2);
  assert.deepEqual(folderOf(pressure), []);
});

test('manual point edits take precedence over a pending folder selection or deselection', () => {
  const keptResource = variable('s=Kept');
  const removedResource = variable('s=Removed');
  const untouchedResource = variable('s=Untouched');
  const kept = { ...pointOf(keptResource), alias: 'User label' };
  const untouched = pointOf(untouchedResource);
  const modified = new Set([kept.key, pointOf(removedResource).key]);
  const directories = new Map([directory('A', [keptResource, removedResource, untouchedResource])]);
  assert.deepEqual(applyFolderPoints([kept], directories.values(), eligible, true, modified), [kept, untouched]);
  assert.deepEqual(applyFolderPoints([kept, untouched], directories.values(), eligible, false, modified), [kept]);
});

test('source paths follow browse edges and a saved rule can reopen unloaded ancestors', () => {
  const root = folder('i=85');
  const area = { ...folder('s=some/id.with.dots'), name: 'Line' };
  const device = { ...folder('i=71'), name: 'Machine' };
  const ids = [root.id, area.id, device.id];
  const cache = new Map([
    directory(root.id, [{ ...branch(area.id), name: area.name }]),
    directory(area.id, [{ ...branch(device.id), name: device.name }]),
  ]);
  const trail = [root, area, device];
  assert.deepEqual(resolveFolderPath(ids, root, cache), trail);
  assert.deepEqual(resolveFolderPath(ids, root, new Map(), trail), trail);
  assert.equal(resolveFolderPath([area.id, device.id], root, cache), undefined);
  assert.equal(resolveFolderPath([root.id, device.id], root, cache, trail), undefined);
  cache.get(area.id).rows = [];
  assert.equal(resolveFolderPath(ids, root, cache, trail), undefined);
});

test('a folder checked on the visible tree retains its hierarchy on immediate navigation with a fresh request cache', async () => {
  const root = folder('i=85');
  const device = folder('ProtocolTestDevice');
  const visible = new Map([directory(root.id, [branch(device.id)])]);
  const fresh = createFolderCache();
  const rows = {
    ProtocolTestDevice: [
      branch('Control'),
      branch('DeviceInfo'),
      variable('Temperature'),
      variable('Pressure'),
      variable('RPM'),
      variable('Count'),
    ],
    Control: [variable('Enabled')],
    DeviceInfo: [variable('Brand')],
  };
  const ids = [root.id, device.id];
  const rootPath = resolveFolderPath(ids, root, visible);
  assert.equal(resolveFolderPath(ids, root, fresh.directories), undefined);
  const branchRows = await browseFolderBranch(
    ids,
    device,
    fresh.directories,
    async (child) => rows[child.id],
    () => false
  );
  const selected = applyFolderPoints([], branchRows.directories.values(), eligible, true, undefined, rootPath);
  assert.equal(selected.length, 6);
  assert.deepEqual(
    tableGroups(selected, 1).map(({ path, points }) => [path.map(({ name }) => name), points.length]),
    [
      [['ProtocolTestDevice'], 4],
      [['ProtocolTestDevice', 'Control'], 1],
      [['ProtocolTestDevice', 'DeviceInfo'], 1],
    ]
  );
});

test('bulk selection associates browsed points with their folder and keeps an existing choice of parent', () => {
  const speed = variable('s=Speed');
  const temp = variable('s=Temperature');
  const feed = variable('s=Feed');
  const root = folder('A');
  const child = folder('B');
  const dirs = new Map([directory('A', [branch('B'), speed, feed]), directory('B', [speed, temp])]);
  const oldPoint = { ...pointOf(speed), alias: 'Rotation' };
  const externalParent = { ...pointOf(feed), path: [folder('External')] };
  const selected = applyFolderPoints([oldPoint, externalParent], dirs.values(), eligible, true, undefined, [root]);
  assert.deepEqual(selected, [
    { ...oldPoint, path: [root] },
    externalParent,
    { ...pointOf(temp), path: [root, child] },
  ]);
});

test('known selected descendants are mixed until every lazily discovered branch is accounted for', () => {
  const speed = variable('s=Speed');
  const cache = new Map([directory('A', [branch('B'), branch('C')]), directory('B', [speed])]);
  const keys = new Set([pointOf(speed).key]);
  let state = folderChecks(cache, keys, eligible);
  assert.equal(state(['A']), 'mixed');
  assert.equal(state(['A', 'B']), 'checked');
  assert.equal(state(['A', 'C']), 'unchecked');
  cache.set(...directory('C', [variable('s=Enabled', 'i=1')]));
  state = folderChecks(cache, keys, eligible);
  assert.equal(state(['A']), 'checked');
  assert.equal(state(['A', 'C']), 'empty');
  assert.equal(folderChecks(cache, new Set(), eligible)(['A']), 'unchecked');
});

test('a cycle reflects only the selectable descendants of the displayed path', () => {
  const speed = variable('s=Speed');
  const cache = new Map([
    directory('A', [variable('s=Outside'), branch('B')]),
    directory('B', [branch('A'), branch('Shared')]),
    directory('Shared', [speed]),
  ]);
  const state = folderChecks(cache, new Set([pointOf(speed).key]), eligible);
  assert.equal(state(['A']), 'mixed');
  assert.equal(state(['A', 'B']), 'checked');
  assert.equal(state(['B']), 'mixed');
});

test('deep cached chains compute checkbox states without recursive calls', () => {
  const depth = 5000;
  const point = variable('s=Leaf');
  const cache = new Map(
    Array.from({ length: depth }, (_, i) => directory(String(i), i < depth - 1 ? [branch(String(i + 1))] : [point]))
  );
  const state = folderChecks(cache, new Set([pointOf(point).key]), eligible);
  assert.equal(state(['0']), 'checked');
  assert.equal(state([String(depth - 1)]), 'checked');
});
