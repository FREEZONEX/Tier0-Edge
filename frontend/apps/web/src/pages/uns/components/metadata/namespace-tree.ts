import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { resourceKey } from '../source-stream/connect-model';
import type { UnsTreeNode } from '../../types';

export const nodeKey = (item: UnsMetadata) =>
  resourceKey('metadata', item.kind === 'folder' ? 'directory' : item.kind, item.id);

export function ancestorIds(item: UnsMetadata | undefined, byId: ReadonlyMap<string, UnsMetadata>) {
  const ancestors = new Set<string>();
  let parent = item?.data.parentId;
  while (parent && !ancestors.has(parent)) {
    ancestors.add(parent);
    parent = byId.get(parent)?.data.parentId;
  }
  return ancestors;
}

export function namespaceMatcher(search: string) {
  const query = search.trim().toLowerCase();
  return (item: UnsMetadata) =>
    !query || item.id.toLowerCase().includes(query) || item.data.name.toLowerCase().includes(query);
}

export function namespaceTree(items: UnsMetadata[], search = ''): UnsTreeNode[] {
  const matches = namespaceMatcher(search);
  const byId = new Map(items.map((item) => [item.id, item]));
  const visible = new Set<string>();
  for (const item of items) {
    if (!matches(item)) continue;
    let current: UnsMetadata | undefined = item;
    while (current && !visible.has(current.id)) {
      visible.add(current.id);
      current = current.data.parentId ? byId.get(current.data.parentId) : undefined;
    }
  }
  const children = new Map<string, UnsMetadata[]>();
  for (const item of items) {
    if (!visible.has(item.id)) continue;
    const parent = item.data.parentId || '';
    const siblings = children.get(parent);
    if (siblings) siblings.push(item);
    else children.set(parent, [item]);
  }
  const build = (parent: string): UnsTreeNode[] =>
    (children.get(parent) ?? [])
      .sort((a, b) => Number(b.kind === 'folder') - Number(a.kind === 'folder'))
      .map((item) => ({
        key: item.id,
        title: item.data.name,
        'data-connect-anchor': nodeKey(item),
        pathType: item.kind === 'folder' ? 0 : 2,
        isLeaf: item.kind !== 'folder',
        children: item.kind === 'folder' ? build(item.id) : undefined,
      }));
  return build('');
}

/** 同一显示顺序用于虚拟树和画布边缘的连线定位。 */
export function visibleTreeAnchors(tree: UnsTreeNode[], expanded: string[]) {
  const open = new Set(expanded);
  const anchors: string[] = [];
  const visit = (nodes: UnsTreeNode[]) => {
    for (const node of nodes) {
      anchors.push(node['data-connect-anchor']);
      if (node.children && open.has(String(node.key))) visit(node.children);
    }
  };
  visit(tree);
  return anchors;
}
