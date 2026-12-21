import { positiveRuntimeInt64, runtimeInt64 } from './runtime-int64.ts';
import type { AnyStreamDocument, JsonObject, Page, ProgramDocument, Stream } from './source-stream';

export const isProgramDocument = (document: unknown): document is ProgramDocument =>
  !!document &&
  typeof document === 'object' &&
  'script' in document &&
  typeof document.script === 'string' &&
  Object.keys(document).every((key) =>
    ['name', 'description', 'script', 'timeoutMs', 'extensions', 'sources', 'sourceBindings'].includes(key)
  );

// The code editor keeps its text/timeout controls locally; every request uses
// the common public script object. Native binding declarations remain intact.
export function nativeProgramDocument(document: ProgramDocument) {
  const { script, timeoutMs, ...fields } = document;
  return { ...fields, script: { code: script, timeoutMs } };
}
export function editorProgramDocument(document: AnyStreamDocument): AnyStreamDocument {
  if (isProgramDocument(document)) return document;
  const value = document as JsonObject;
  const script = value.script;
  if (
    script &&
    typeof script === 'object' &&
    'code' in script &&
    'timeoutMs' in script &&
    typeof script.code === 'string' &&
    typeof script.timeoutMs === 'number' &&
    typeof value.name === 'string' &&
    !('collection' in value) &&
    !('program' in value)
  ) {
    return {
      ...value,
      name: value.name,
      description: typeof value.description === 'string' ? value.description : '',
      script: script.code,
      timeoutMs: script.timeoutMs,
    };
  }
  return document;
}
export async function editorStream(response: Stream | Promise<Stream>): Promise<Stream> {
  const stream = await response;
  return stream.model === 'program' && stream.document
    ? {
        ...stream,
        document: editorProgramDocument(stream.document),
        ...(stream.activeDocument ? { activeDocument: editorProgramDocument(stream.activeDocument) } : {}),
      }
    : stream;
}

export function streamDecimalID(value: unknown): string | undefined {
  return typeof value === 'string' ? positiveRuntimeInt64(value) : undefined;
}

function streamVersionID(value: unknown): string | undefined {
  return typeof value === 'string' ? runtimeInt64(value) : undefined;
}

const record = (value: unknown): value is Record<string, unknown> =>
  !!value && typeof value === 'object' && !Array.isArray(value);

export async function readCreatedProgramStream(value: unknown): Promise<Stream> {
  const invalid = () => new Error('Invalid native Stream receipt');
  if (!record(value)) throw invalid();
  const id = streamDecimalID(value.id);
  const sourceId = streamVersionID(value.sourceId);
  const activeVersion = streamVersionID(value.activeVersion);
  const pendingVersion = streamVersionID(value.pendingVersion);
  const { document, model, name, createdAt, updatedAt } = value;
  const revision = positiveRuntimeInt64(value.revision);
  const status = value.status === 'active' ? 'enabled' : value.status;
  if (
    id === undefined ||
    sourceId === undefined ||
    activeVersion === undefined ||
    (value.pendingVersion != null && pendingVersion === undefined) ||
    model !== 'program' ||
    typeof name !== 'string' ||
    !name.trim() ||
    (status !== 'draft' && status !== 'enabled' && status !== 'disabled') ||
    revision === undefined ||
    typeof createdAt !== 'number' ||
    !Number.isSafeInteger(createdAt) ||
    typeof updatedAt !== 'number' ||
    !Number.isSafeInteger(updatedAt) ||
    !record(document) ||
    document.name !== name ||
    !record(document.script) ||
    typeof document.script.code !== 'string' ||
    typeof document.script.timeoutMs !== 'number' ||
    !Number.isSafeInteger(document.script.timeoutMs)
  )
    throw invalid();
  const stream = await editorStream({
    ...value,
    id,
    sourceId,
    activeVersion,
    pendingVersion,
    document: document as AnyStreamDocument,
    model,
    name,
    status,
    revision,
    createdAt,
    updatedAt,
  });
  if (!isProgramDocument(stream.document)) throw invalid();
  return stream;
}

export async function editorStreamPage(response: Promise<Page<Stream>>): Promise<Page<Stream>> {
  const page = await response;
  return { ...page, list: await Promise.all(page.list.map(editorStream)) };
}
