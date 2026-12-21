import type { NativeResource } from '@/apis/core-api/source-stream';
import type { WorkflowTrigger } from './program-workflow';
import { pointOf } from './opcua-collection.ts';
import { remapPointOutput } from './point-output.ts';
import { pointNodeId } from './opcua-points.ts';

export type PointSelection = Pick<
  NonNullable<WorkflowTrigger['opcua']>,
  'nodeIds' | 'namespaceUris' | 'descriptions' | 'pointOutput'
>;
const namespaceIndex = (nodeId: string) => /^ns=(\d+);/.exec(nodeId)?.[1] ?? '0';

export function readableNodeId(resource: NativeResource) {
  const id = resource.metadata?.nodeId;
  const uri = resource.metadata?.namespaceUri;
  if (typeof id !== 'string' || typeof uri !== 'string' || !uri.trim() || !pointOf(resource)) return;
  return pointNodeId(id);
}

export function addWorkflowPoint(selection: PointSelection, row: NativeResource): PointSelection | undefined {
  return readableNodeId(row) ? addWorkflowPoints(selection, [row]) : undefined;
}

// Check the complete batch before publishing it. A conflicting namespace
// must leave both the existing selection and its URI bindings intact.
export function addWorkflowPoints(
  selection: PointSelection,
  rows: Iterable<NativeResource>
): PointSelection | undefined {
  const nodeIds = [...selection.nodeIds];
  const seen = new Set(nodeIds.map(pointNodeId));
  const namespaceUris = { ...selection.namespaceUris };
  const descriptions = { ...selection.descriptions };
  for (const row of rows) {
    const id = readableNodeId(row);
    if (!id) continue;
    const index = namespaceIndex(id);
    const uri = row.metadata!.namespaceUri as string;
    if (namespaceUris[index] && namespaceUris[index] !== uri) return;
    namespaceUris[index] = uri;
    const point = pointOf(row)!;
    if (point.type !== 'unresolved' && (point.type !== 'unsupported' || point.dataType || point.unit)) {
      descriptions[point.key] = { type: point.type, ...(point.unit && { unit: point.unit }) };
    }
    if (!seen.has(id)) {
      seen.add(id);
      nodeIds.push(id);
    }
  }
  return { nodeIds, namespaceUris, ...(Object.keys(descriptions).length && { descriptions }) };
}

export function removeWorkflowPoint(selection: PointSelection, id: string): PointSelection {
  return removeWorkflowPoints(selection, new Set([pointNodeId(id)]));
}

export function removeWorkflowPoints(selection: PointSelection, ids: ReadonlySet<string>): PointSelection {
  const nodeIds = selection.nodeIds.filter((saved) => !ids.has(pointNodeId(saved)));
  const indices = new Set(nodeIds.map(namespaceIndex));
  const remaining = new Set(
    nodeIds.map((id) => JSON.stringify([selection.namespaceUris?.[namespaceIndex(id)], id.replace(/^ns=\d+;/, '')]))
  );
  const keepSelected = <T>(items: Record<string, T>) =>
    Object.fromEntries(Object.entries(items).filter(([key]) => remaining.has(key)));

  return {
    nodeIds,
    ...(selection.descriptions && { descriptions: keepSelected(selection.descriptions) }),
    ...(selection.pointOutput?.overrides && {
      pointOutput: remapPointOutput(selection.pointOutput, new Map([...remaining].map((key) => [key, key]))),
    }),
    namespaceUris: Object.fromEntries(
      Object.entries(selection.namespaceUris ?? {}).filter(([index]) => indices.has(index))
    ),
  };
}

export function selectedPointLabels(
  ids: string[],
  names: ReadonlyMap<string, string>,
  parentPaths: ReadonlyMap<string, string>
) {
  const repeated = (labels: string[]) => {
    const seen = new Set<string>();
    const duplicates = new Set<string>();
    for (const label of labels) {
      if (seen.has(label)) duplicates.add(label);
      seen.add(label);
    }
    return duplicates;
  };
  const labels = ids.map((id) => names.get(pointNodeId(id)) || id);
  const duplicateNames = repeated(labels);
  if (!duplicateNames.size) return labels;
  const qualified = labels.map((name, index) => {
    if (!duplicateNames.has(name)) return name;
    const path = parentPaths.get(pointNodeId(ids[index]));
    return path ? path + ' / ' + name : ids[index];
  });
  const ambiguous = repeated(qualified);
  return qualified.map((label, index) => (ambiguous.has(label) ? ids[index] : label));
}
