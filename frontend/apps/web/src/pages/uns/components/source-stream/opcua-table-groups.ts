import type { AcquisitionForm, OpcuaFolderPathItem, Point } from './opcua-collection.ts';

type Mapping = NonNullable<AcquisitionForm['mapping']>;
export const SINGLE_TABLE_KEY = 'single';

export function groupingPath(point: Point) {
  const path = point.path ?? [];
  return path.length > 1 && path[0]?.id.replace(/^ns=0;/, '') === 'i=85' ? path.slice(1) : path;
}

export function pointGroupKey(point: Point, depth: number) {
  const path = groupingPath(point);
  // Keep source identity separate from display names and local namespace indexes.
  return JSON.stringify(
    path.slice(0, depth + 1).map(({ id, namespaceUri }) => [namespaceUri, id.replace(/^ns=\d+;/, '')])
  );
}

export function folderDestinationKey(point: Point, mapping: Mapping) {
  if (mapping.single) return SINGLE_TABLE_KEY;
  const group = pointGroupKey(point, mapping.depth);
  return mapping.folderRoutes?.[group] ?? group;
}

export function routeFolder(mapping: Mapping, group: string, slot: string): Mapping {
  const folderRoutes = { ...mapping.folderRoutes };
  if (group === slot) delete folderRoutes[group];
  else folderRoutes[group] = slot;
  return { ...mapping, folderRoutes };
}

export function pointDestinationKey(point: Point, mapping: Mapping) {
  return mapping.routes?.[point.key] ?? folderDestinationKey(point, mapping);
}

export function routePoints(mapping: Mapping, points: Point[], slot: string): Mapping {
  const routes = { ...mapping.routes };
  for (const point of points) {
    if (slot === folderDestinationKey(point, mapping)) delete routes[point.key];
    else routes[point.key] = slot;
  }
  return { ...mapping, routes };
}

export function removeTableSlot(mapping: Mapping, slot: string): Mapping {
  const targets = { ...mapping.targets };
  delete targets[slot];
  const drafts = mapping.drafts ? { ...mapping.drafts } : undefined;
  if (drafts) delete drafts[slot];
  const routes = mapping.routes
    ? Object.fromEntries(Object.entries(mapping.routes).filter(([, target]) => target !== slot))
    : undefined;
  return {
    ...mapping,
    targets,
    ...(mapping.folderRoutes && {
      folderRoutes: Object.fromEntries(Object.entries(mapping.folderRoutes).filter(([, target]) => target !== slot)),
    }),
    ...(drafts && Object.keys(drafts).length > 0 ? { drafts } : { drafts: undefined }),
    ...(routes && Object.keys(routes).length > 0 ? { routes } : { routes: undefined }),
  };
}

export function resetTableRouting(mapping: Mapping): Mapping {
  const targets = Object.fromEntries(
    Object.entries(mapping.targets).filter(([key]) => !key.startsWith('table:') && !key.startsWith('draft:'))
  );
  const drafts = mapping.drafts
    ? Object.fromEntries(
        Object.entries(mapping.drafts).filter(([key]) => !key.startsWith('table:') && !key.startsWith('draft:'))
      )
    : undefined;
  return {
    ...mapping,
    targets,
    ...(drafts && Object.keys(drafts).length > 0 ? { drafts } : { drafts: undefined }),
    ...(mapping.folderRoutes && { folderRoutes: undefined }),
    routes: undefined,
  };
}

export function tableGroups(points: Point[], depth: number, mapping?: Mapping) {
  const groups = new Map<string, { key: string; path: OpcuaFolderPathItem[]; direct: boolean; points: Point[] }>();
  for (const point of points) {
    const path = mapping?.single ? [] : groupingPath(point);
    const key = mapping ? pointDestinationKey(point, mapping) : pointGroupKey(point, depth);
    let group = groups.get(key);
    if (!group) {
      group = { key, path: path.slice(0, depth + 1), direct: path.length > 0 && path.length <= depth, points: [] };
      groups.set(key, group);
    }
    group.points.push(point);
  }
  return [...groups.values()];
}

export function routedTableGroups(points: Point[], mapping: Mapping) {
  return tableGroups(points, mapping.depth, mapping);
}

// A folder still receives future points when every current point has an explicit override.
export function activeMappingGroups(form: AcquisitionForm) {
  const mapping = form.mapping;
  if (!mapping) return [];
  const groups = routedTableGroups(form.points, mapping);
  if (form.mode !== 'rule' || mapping.single) return groups;
  const active = new Set(groups.map((group) => group.key));
  for (const group of tableGroups(form.points, mapping.depth)) {
    const key = mapping.folderRoutes?.[group.key] ?? group.key;
    if (group.path.length && !active.has(key)) {
      groups.push({ ...group, key, points: [] });
      active.add(key);
    }
  }
  return groups;
}

export function suggestedTableGroups(points: Point[]) {
  const levels = points.reduce((max, point) => Math.max(max, groupingPath(point).length), 0);
  let depth = 0;
  let groups = tableGroups(points, depth);
  while (groups.length < 2 && depth < levels - 1) {
    depth++;
    groups = tableGroups(points, depth);
  }
  return { depth, groups };
}

export function groupByDestination<T>(items: T[], keyOf: (item: T) => string) {
  const groups = new Map<string, T[]>();
  for (const item of items) {
    const key = keyOf(item);
    const group = groups.get(key);
    if (group) group.push(item);
    else groups.set(key, [item]);
  }
  return groups;
}
