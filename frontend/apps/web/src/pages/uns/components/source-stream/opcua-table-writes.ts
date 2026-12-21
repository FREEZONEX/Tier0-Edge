import { recordTableSchemas, type AcquisitionForm } from './opcua-collection.ts';
import { activeMappingGroups, folderDestinationKey, pointGroupKey } from './opcua-table-groups.ts';
import { activeTableDrafts } from './opcua-table-plan.ts';

export type PlannedTableWrite = {
  key: string;
  request: {
    kind: 'collection';
    id: string;
    expectedRevision: 0;
    idempotencyKey: string;
    document: { name: string; parentId?: string } & typeof recordTableSchemas;
  };
};

export function plannedTableWrites(
  drafts: ReturnType<typeof activeTableDrafts>,
  uncertain: PlannedTableWrite | undefined,
  newId: () => string
): PlannedTableWrite[] {
  return drafts.map(({ key, name, parentId }) =>
    uncertain?.key === key
      ? uncertain
      : {
          key,
          request: {
            kind: 'collection',
            id: newId(),
            expectedRevision: 0,
            idempotencyKey: newId(),
            document: { name: name.trim(), parentId: parentId || undefined, ...recordTableSchemas },
          },
        }
  );
}

/** Only the currently selected points' destinations belong in the saved Stream. */
export function applyTableWrites(form: AcquisitionForm, writes: PlannedTableWrite[]): AcquisitionForm {
  const { mapping } = form;
  if (!mapping) return form;
  const created = new Map(writes.map(({ key, request }) => [key, request.id]));
  const targets: Record<string, string> = {};
  const drafts: NonNullable<typeof mapping.drafts> = {};
  const routes: Record<string, string> = {};
  for (const { key, points } of activeMappingGroups(form)) {
    const id = created.get(key) || mapping.targets[key];
    if (id) targets[key] = id;
    else if (mapping.drafts?.[key]) drafts[key] = mapping.drafts[key];
    for (const point of points) {
      const defaultKey = folderDestinationKey(point, mapping);
      if (defaultKey !== key) routes[point.key] = key;
    }
  }
  const folderRoutes: Record<string, string> = {};
  for (const point of form.points) {
    const group = pointGroupKey(point, mapping.depth);
    const slot = mapping.folderRoutes?.[group];
    if (!mapping.single && slot && (targets[slot] || drafts[slot])) folderRoutes[group] = slot;
  }
  return {
    ...form,
    mapping: {
      depth: mapping.depth,
      ...(mapping.single && { single: true }),
      targets,
      ...(Object.keys(folderRoutes).length > 0 && { folderRoutes }),
      ...(Object.keys(routes).length > 0 && { routes }),
      ...(Object.keys(drafts).length > 0 && { drafts, parentId: mapping.parentId }),
    },
  };
}
