import { test } from 'node:test';
import assert from 'node:assert/strict';
import { MAX_LENGTHS } from '../../../../utils/limits.ts';
import { suggestedTableGroups, tableGroups } from './opcua-table-groups.ts';
import { activeTableDrafts, draftNameErrors, planTableDrafts } from './opcua-table-plan.ts';

function address(path, label) {
  return {
    name: label,
    key: JSON.stringify([path, label]),
    path: path.map((name, i) => ({ id: 's=' + path.slice(0, i + 1).join('.'), name, namespaceUri: 'urn:plant' })),
  };
}

const points = [
  address(['Machine'], 'State'),
  address(['Machine', 'Control'], 'Speed'),
  address(['Machine', 'Control', 'Feedback'], 'Torque'),
];

test('each resulting table covers its direct points or its whole branch at the chosen level', () => {
  const grouped = tableGroups(points, 1);
  assert.deepEqual(suggestedTableGroups(points), { depth: 1, groups: grouped });
  const drafts = planTableDrafts(grouped, [], undefined, {}, '', 'Stream');
  assert.deepEqual(
    grouped.map(({ key, points }) => [drafts[key].name, points.map((p) => p.name)]),
    [
      ['Machine', ['State']],
      ['Control', ['Speed', 'Torque']],
    ]
  );
  const [machine, control] = grouped;
  drafts[control.key].name = 'Drive controls';
  const coarse = tableGroups(points, 0);
  const roundTrip = planTableDrafts(coarse, [], drafts, {}, '', 'Stream');
  assert.deepEqual(
    activeTableDrafts(coarse, roundTrip, {}).map((d) => d.key),
    [machine.key]
  );
  assert.deepEqual(planTableDrafts(grouped, [], roundTrip, {}, '', 'Stream'), drafts);
  const targets = { [control.key]: 'existing' };
  assert.deepEqual(
    activeTableDrafts(grouped, drafts, targets).map((d) => d.key),
    [machine.key]
  );
  assert.deepEqual(activeTableDrafts(grouped, undefined, targets), []);
});

test('defaults fit the Unicode limit and allocate unique sibling names against all active destinations', () => {
  const base = '🌱'.repeat(MAX_LENGTHS.name);
  const grouped = tableGroups([address(['A', base], 'State'), address(['B', base], 'State'), address([], 'Other')], 1);
  const items = [{ data: { name: base, parentId: 'plant' } }, { data: { name: 'Stream' } }];
  const drafts = planTableDrafts(grouped, items, undefined, {}, 'plant', 'Stream');
  assert.deepEqual(
    Object.values(drafts).map((d) => d.name),
    ['🌱'.repeat(MAX_LENGTHS.name - 4) + ' (2)', '🌱'.repeat(MAX_LENGTHS.name - 4) + ' (3)', 'Stream']
  );
  assert.deepEqual(draftNameErrors(grouped, drafts, {}, items), {});
});

test('renamed tables validate against siblings only and existing target selections override drafts', () => {
  const groups = tableGroups(points, 1);
  const [left, right] = groups.map((g) => g.key);
  const drafts = { [left]: { name: ' renamed ', parentId: '' }, [right]: { name: 'ReNaMeD', parentId: '' } };
  const metadata = [{ data: { name: 'RENAMED', parentId: 'other' } }];
  assert.deepEqual(draftNameErrors(groups, drafts, {}, metadata), {
    [left]: 'UnsMeta.nameTaken',
    [right]: 'UnsMeta.nameTaken',
  });
  assert.deepEqual(draftNameErrors(groups, drafts, { [right]: 'existing' }, metadata), {});
  drafts[right].parentId = 'other';
  assert.deepEqual(draftNameErrors(groups, drafts, {}, metadata), { [right]: 'UnsMeta.nameTaken' });
  assert.deepEqual(draftNameErrors(groups, drafts, {}, [{ ...metadata[0], deletedAt: 1 }]), {});
  drafts[left].name = ' ';
  drafts[right].name = '测'.repeat(MAX_LENGTHS.name + 1);
  assert.deepEqual(draftNameErrors(groups, drafts, {}, []), {
    [left]: 'UnsMeta.requiredValue',
    [right]: 'uns.namespaceSegmentTooLong',
  });
});
