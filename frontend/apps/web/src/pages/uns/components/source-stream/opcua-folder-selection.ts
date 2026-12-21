import type { NativeResource } from '@/apis/core-api/source-stream';
import { pointOf, type DescribedPoint, type Point } from './opcua-collection.ts';

export type Folder = { id: string; name: string; namespaceUri: string };
export type Directory = { folder: Folder; rows: NativeResource[] };

export type FolderCache = {
  directories: Map<string, Directory>;
  pending: Map<string, Promise<NativeResource[]>>;
};

export function createFolderCache(): FolderCache {
  return { directories: new Map(), pending: new Map() };
}

export function loadFolderRows(
  cache: FolderCache,
  folder: Folder,
  load: (folder: Folder) => Promise<NativeResource[]>
) {
  const cached = cache.directories.get(folder.id);
  if (cached) return Promise.resolve(cached.rows);
  const pending = cache.pending.get(folder.id);
  if (pending) return pending;
  const request = load(folder)
    .then((rows) => {
      cache.directories.set(folder.id, { folder, rows });
      return rows;
    })
    .finally(() => cache.pending.delete(folder.id));
  cache.pending.set(folder.id, request);
  return request;
}

export function folderOf(resource: NativeResource): Folder[] {
  const m = resource.metadata;
  return m?.browsable && typeof m.nodeId === 'string' && typeof m.namespaceUri === 'string'
    ? [{ id: m.nodeId, name: resource.name, namespaceUri: m.namespaceUri }]
    : [];
}

// A refresh replaces the discovery response, invalidating only that directory's members.
const membersByRows = new WeakMap<NativeResource[], { folders: Folder[]; points: DescribedPoint[] }>();

export function directoryMembers(rows: NativeResource[]) {
  const cached = membersByRows.get(rows);
  if (cached) return cached;
  const folders = new Map<string, Folder>();
  const points = new Map<string, DescribedPoint>();
  for (const resource of rows) {
    for (const folder of folderOf(resource)) {
      if (!folders.has(folder.id)) folders.set(folder.id, folder);
    }
    const point = pointOf(resource);
    if (point && !points.has(point.key)) points.set(point.key, point);
  }
  const members = { folders: [...folders.values()], points: [...points.values()] };
  membersByRows.set(rows, members);
  return members;
}

// Only complete, observed paths can be used for grouping. NodeIds have no path syntax.
export function resolveFolderPath(
  ids: string[],
  root: Folder,
  directories: ReadonlyMap<string, Directory>,
  saved?: Folder[]
) {
  if (ids[0] !== root.id) return;
  const result = [root];
  let savedPrefix = saved?.[0]?.id === root.id;
  for (let i = 1; i < ids.length; i++) {
    const id = ids[i];
    savedPrefix = savedPrefix && saved?.[i]?.id === id;
    const parent = directories.get(ids[i - 1]);
    const folder = parent
      ? directoryMembers(parent.rows).folders.find((child) => child.id === id)
      : savedPrefix
        ? saved?.[i]
        : undefined;
    if (!folder) return;
    result.push(folder);
  }
  return result;
}

export async function browseFolderBranch(
  path: string[],
  folder: Folder,
  cache: ReadonlyMap<string, Directory>,
  load: (folder: Folder) => Promise<NativeResource[]>,
  cancelled: () => boolean,
  visitDirectory?: (directory: Directory, path: string[], expanded: boolean) => void
) {
  const directories = new Map<string, Directory>();
  const expanded: string[] = [];
  const queue = [{ path, folder }];
  // UA objects can have several parents or a reference back to an ancestor.
  const seen = new Set(path);
  const checkCancelled = () => {
    if (cancelled()) throw new DOMException('Folder browse cancelled', 'AbortError');
  };
  // A Source session serves one browse at a time. Publish each response before requesting another.
  for (let i = 0; i < queue.length; i++) {
    checkCancelled();
    const { path: currentPath, folder: current } = queue[i];
    const directory = cache.get(current.id) ?? { folder: current, rows: await load(current) };
    checkCancelled();
    const { folders, points } = directoryMembers(directory.rows);
    const children = folders.filter((child) => !currentPath.includes(child.id));
    const hasChildren = children.length > 0 || points.length > 0;
    visitDirectory?.(directory, currentPath, hasChildren);
    directories.set(current.id, directory);
    if (hasChildren) expanded.push(JSON.stringify(currentPath));
    for (const child of children) {
      if (seen.has(child.id)) continue;
      seen.add(child.id);
      queue.push({ path: [...currentPath, child.id], folder: child });
    }
  }
  checkCancelled();
  return { directories, expanded };
}

export function applyFolderPoints(
  selected: Point[],
  directories: Iterable<Directory>,
  eligible: (point: Point) => boolean,
  checked: boolean,
  manualEdits?: ReadonlySet<string>,
  rootPath?: Folder[]
) {
  const next = new Map(selected.map((point) => [point.key, point]));
  const paths = new Map<string, Folder[]>();
  const root = rootPath?.at(-1);
  if (root && rootPath) paths.set(root.id, rootPath);
  for (const directory of directories) {
    const path = paths.get(directory.folder.id);
    const { folders, points } = directoryMembers(directory.rows);
    // browseFolderBranch returns parents first. Carry the exact displayed path into the selection before publishing it.
    if (path) {
      for (const child of folders) {
        if (!paths.has(child.id)) paths.set(child.id, [...path, child]);
      }
    }
    for (const point of points) {
      if (!eligible(point) || manualEdits?.has(point.key)) continue;
      if (!checked) next.delete(point.key);
      else {
        const existing = next.get(point.key);
        if (!existing || (path && !existing.path)) {
          next.set(point.key, path ? { ...(existing ?? point), path } : point);
        }
      }
    }
  }
  return [...next.values()];
}

const hasSelected = 1;
const hasUnselectedOrUnloaded = 2;
const states = ['empty', 'checked', 'unchecked', 'mixed'] as const;

export function folderChecks(
  cache: ReadonlyMap<string, Directory>,
  selectedKeys: ReadonlySet<string>,
  eligible: (point: Point) => boolean
) {
  const graph = new Map<string, { flags: number; children: string[] }>();
  const parents = new Map<string, string[]>();
  const pending = new Map<string, number>();
  const complete = new Map<string, number>();
  const leaves: string[] = [];
  for (const [id, directory] of cache) {
    let flags = 0;
    const { folders, points } = directoryMembers(directory.rows);
    const children = folders.map((folder) => folder.id);
    for (const point of points) {
      if (eligible(point)) flags |= selectedKeys.has(point.key) ? hasSelected : hasUnselectedOrUnloaded;
    }
    let awaiting = 0;
    for (const child of children) {
      if (!cache.has(child)) {
        flags |= hasUnselectedOrUnloaded;
        continue;
      }
      const owners = parents.get(child);
      if (owners) owners.push(id);
      else parents.set(child, [id]);
      awaiting++;
    }
    graph.set(id, { flags, children });
    pending.set(id, awaiting);
    if (!awaiting) leaves.push(id);
  }

  // Fold an ordinary tree (including shared subtrees) just once for all its checkboxes.
  const totals = new Map([...graph].map(([id, node]) => [id, node.flags]));
  for (let i = 0; i < leaves.length; i++) {
    const child = leaves[i];
    const flags = totals.get(child)!;
    complete.set(child, flags);
    for (const parent of parents.get(child) ?? []) {
      totals.set(parent, totals.get(parent)! | flags);
      const remaining = pending.get(parent)! - 1;
      pending.set(parent, remaining);
      if (!remaining) leaves.push(parent);
    }
  }

  return (path: string[]) => {
    const root = path[path.length - 1];
    const summary = complete.get(root);
    if (summary !== undefined) return states[summary];
    // Cyclic references depend on the displayed path. Ignore backlinks to its parents, as browsing does.
    const seen = new Set(path.slice(0, -1));
    const stack = [root];
    let flags = 0;
    while (stack.length && flags !== (hasSelected | hasUnselectedOrUnloaded)) {
      const id = stack.pop()!;
      if (seen.has(id)) continue;
      seen.add(id);
      const cached = complete.get(id);
      if (cached !== undefined) {
        flags |= cached;
      } else {
        const node = graph.get(id);
        flags |= node?.flags ?? hasUnselectedOrUnloaded;
        if (node) for (const child of node.children) stack.push(child);
      }
    }
    return states[flags];
  };
}

// Use the narrowest observed discovery root shared by the manual selections.
export function commonFolderPath(points: Point[]) {
  const first = points[0]?.path;
  if (!first?.length || points.some((p) => !p.path?.length)) return;
  const end = first.findIndex(
    (folder, index) =>
      !points.every((p) => {
        const other = p.path?.[index];
        return other?.id === folder.id && other.namespaceUri === folder.namespaceUri;
      })
  );
  return end === -1 ? first : first.slice(0, end);
}
