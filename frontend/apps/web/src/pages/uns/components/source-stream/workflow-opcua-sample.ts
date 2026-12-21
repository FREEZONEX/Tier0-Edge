import type { sourceStreamApi } from '@/apis/core-api/source-stream';
import { pointNodeId } from './opcua-points';
import { withWorkflow, type WorkflowTrigger } from './program-workflow';

type Catalog = Awaited<ReturnType<typeof sourceStreamApi.resourceCatalog>>;
export const readableRef = (catalog: Catalog | undefined, id: string) =>
  catalog?.resources.find(
    (resource) =>
      resource.resourceRef.startsWith('opcua:') &&
      pointNodeId(resource.resourceRef.slice(6)) === pointNodeId(id) &&
      resource.modes.includes('read')
  )?.resourceRef;
export const namespace = (id: string) => /^ns=(\d+);/.exec(id)?.[1] ?? '0';

export async function readOpcuaSample(
  api: typeof sourceStreamApi,
  trigger: WorkflowTrigger,
  point: string,
  directRef: string | undefined,
  canFetch: boolean,
  includeSchema = false
) {
  const source = trigger.source!;
  const opcua = trigger.opcua!;
  const revision = source.configRevision;
  if (!revision) return;
  const ref = 'opcua:' + point;
  const ns = namespace(point);
  const uri = opcua.namespaceUris?.[ns];
  let value: unknown;
  if (directRef) {
    const preview = await api.resourcePreview(Number(source.id), revision, directRef);
    if (preview.resourceRef === directRef && preview.configRevision === source.configRevision)
      value = preview.items?.[0];
  } else if (canFetch && uri) {
    const program = withWorkflow(
      { name: source.name, description: '', script: '', timeoutMs: 10000 },
      {
        version: 1,
        trigger: {
          ...trigger,
          opcua: { ...opcua, pointOutput: undefined, nodeIds: [point], namespaceUris: { [ns]: uri } },
        },
        actions: [
          {
            id: 'read',
            kind: 'source',
            operation: 'read',
            source: { ...source, resource: ref },
            method: 'GET',
            path: '/',
          },
        ],
      }
    );
    const preview = await api.test(program, { data: null }, revision, 'fetch', trigger.id);
    value = (preview.result.data as { result?: unknown } | null)?.result;
  }

  const sample = value as Record<string, unknown> | null;
  if (
    sample &&
    typeof sample.nodeId === 'string' &&
    pointNodeId(sample.nodeId) === pointNodeId(point) &&
    sample.namespaceUri === uri
  ) {
    if (!includeSchema || sample.sampleSchema) return sample;
    // A plain UA read has no declared type. Resolve only this node for the write preview.
    const page = await api.discover(Number(source.id), revision, '', [ref]);
    const resource = page.list?.find((item) => item.id === ref && item.metadata?.namespaceUri === uri);
    const meta = resource?.metadata;
    if (!meta?.sampleSchema) return sample;
    return {
      ...sample,
      name: sample.name ?? resource?.name,
      dataType: meta.dataType,
      valueRank: meta.valueRank,
      sampleSchema: meta.sampleSchema,
      ...(meta.sampleKind === 'structure' && sample.good === true && { sample: sample.value }),
    };
  }
}
