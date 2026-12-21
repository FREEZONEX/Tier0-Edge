import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { MAX_LENGTHS } from '../../../../utils/limits.ts';
import type { tableGroups } from './opcua-table-groups.ts';

export type TableDraft = { name: string; parentId: string };
export type TableDrafts = Record<string, TableDraft>;
type Groups = ReturnType<typeof tableGroups>;
type Targets = Record<string, string>;

// Namespace sibling names are case-insensitive and scoped to the destination folder.
function siblingKey(parentId: string, name: string) {
  return JSON.stringify([parentId, name.trim().toLowerCase()]);
}

function existingNames(items: UnsMetadata[]) {
  return new Set(
    items
      .filter((item) => !item.deletedAt && !item.mountId)
      .map(({ data }) => siblingKey(data.parentId || '', data.name))
  );
}

export function activeTableDrafts(groups: Groups, drafts: TableDrafts | undefined, targets: Targets) {
  return groups.flatMap(({ key }) => (!targets[key] && drafts?.[key] ? [{ ...drafts[key], key }] : []));
}

export function planTableDrafts(
  groups: Groups,
  items: UnsMetadata[],
  drafts: TableDrafts | undefined,
  targets: Targets,
  parentId: string,
  fallbackName: string
): TableDrafts {
  // Keep previous levels' edits when navigating back or adjusting the selected points.
  const result = { ...drafts };
  const used = existingNames(items);
  for (const draft of activeTableDrafts(groups, drafts, targets)) used.add(siblingKey(draft.parentId, draft.name));
  for (const group of groups) {
    if (targets[group.key] || result[group.key]) continue;
    const base = Array.from(group.path.at(-1)?.name.trim() || fallbackName.trim());
    let name = base.slice(0, MAX_LENGTHS.name).join('').trimEnd();
    for (let index = 2; name && used.has(siblingKey(parentId, name)); index++) {
      const suffix = ` (${index})`;
      name =
        base
          .slice(0, MAX_LENGTHS.name - suffix.length)
          .join('')
          .trimEnd() + suffix;
    }
    result[group.key] = { name, parentId };
    used.add(siblingKey(parentId, name));
  }
  return result;
}

export function draftNameErrors(
  groups: Groups,
  drafts: TableDrafts | undefined,
  targets: Targets,
  items: UnsMetadata[]
) {
  const errors: Record<string, string> = {};
  const used = existingNames(items);
  const planned = new Map<string, string>();
  for (const { key, name, parentId } of activeTableDrafts(groups, drafts, targets)) {
    const trimmed = name.trim();
    const sibling = siblingKey(parentId, trimmed);
    const other = planned.get(sibling);
    if (!trimmed) errors[key] = 'UnsMeta.requiredValue';
    else if (Array.from(trimmed).length > MAX_LENGTHS.name) errors[key] = 'uns.namespaceSegmentTooLong';
    else if (used.has(sibling) || other) {
      errors[key] = 'UnsMeta.nameTaken';
      if (other) errors[other] = 'UnsMeta.nameTaken';
    }
    planned.set(sibling, key);
  }
  return errors;
}
