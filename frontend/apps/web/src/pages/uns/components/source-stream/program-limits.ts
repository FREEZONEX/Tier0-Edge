import type { ProgramDocument } from '@/apis/core-api/source-stream';
import { nativeProgramDocument } from '../../../../apis/core-api/source-stream-program-codec.ts';

export const MAX_STREAM_SCRIPT_BYTES = 128 * 1024;
export const MAX_SOURCE_RESOURCES = 1000;
const utf8 = new TextEncoder();

// 与后端 decodeDocument、ValidResourceCount 一致。只有显式绑定的 UA 资源列表享受更大的文档额度。
export function acquisitionLimit(doc: ProgramDocument) {
  let opcua = false;
  for (const { resources: refs } of doc.sources ?? []) {
    if (refs?.length && refs.every((ref) => ref.startsWith('opcua:') && ref.length > 'opcua:'.length)) opcua = true;
    else if (refs && refs.length > MAX_SOURCE_RESOURCES) return 'Acquisition.pointSizeLimit';
  }
  if (utf8.encode(doc.script).length > MAX_STREAM_SCRIPT_BYTES) return 'Acquisition.pointSizeLimit';
  // Go JSON 对 HTML 字符与行分隔符采用六字节转义。
  const native = JSON.stringify(nativeProgramDocument(doc)).replace(/[<>&\u2028\u2029]/g, '000000');
  if (utf8.encode(native).length > (opcua ? 8 : 1) * 1024 * 1024) return 'Acquisition.pointSizeLimit';
}
