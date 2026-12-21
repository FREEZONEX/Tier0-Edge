import type { SourceDocument } from '@/apis/core-api/source-stream';

const master = /^ethercat:\/\/local\/(0|[1-9]\d{0,2})$/;
// 与 industrialread 的点位 ID 契约保持一致。
const pointID = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/;
const object = /^(0|[1-9]\d{0,4}):(0x[\da-fA-F]{4}):(0|[1-9]\d{0,2}):(?:bool|u?int(?:8|16|32|64)|float(?:32|64))$/;

export function ethercatFieldIssues(doc: SourceDocument) {
  const issues: Record<string, string> = {};
  const endpoint = master.exec(doc.endpoint);
  if (!endpoint || +endpoint[1] > 255) issues.endpoint = 'validation.ethercatMaster';

  return issues;
}

export function validSdo(id: string, address: string) {
  const fields = object.exec(address);
  return pointID.test(id) && !!fields && +fields[1] <= 65534 && +fields[2] !== 0 && +fields[3] <= 255;
}

export function sdoValueType(address: string) {
  const kind = address.split(':')[3];
  if (kind === 'bool') return 'boolean';
  if (kind === 'int64' || kind === 'uint64') return 'string';
  return kind?.startsWith('float') ? 'number' : 'integer';
}
