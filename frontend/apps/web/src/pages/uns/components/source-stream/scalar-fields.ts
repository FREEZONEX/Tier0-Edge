import type { Protocol } from '@/apis/core-api/source-stream';
import { validSdo, sdoValueType } from './ethercat-fields.ts';

export const scalarLimit = 128;
export const scalarFields = {
  ethercat: { placeholder: '0:0x1000:0:uint32', hint: 'ethercatPoint' },
  'profinet-io': { placeholder: '0:2:uint16', hint: 'profinetPoint' },
  'profibus-dp': { placeholder: '0:uint16', hint: 'profibusPoint' },
  'io-link': { placeholder: '1:0:uint16', hint: 'ioLinkPoint' },
  'keyence-iv2': { placeholder: 'result', hint: 'iv2Point' },
};
export function scalarProtocol(protocol: string): protocol is keyof typeof scalarFields {
  return Object.hasOwn(scalarFields, protocol);
}
export function streamPointsOnly(protocol: string) {
  return protocol === 'ads' || scalarProtocol(protocol);
}

const ioField = /^([1-9]\d{0,2}):(0|[1-9]\d?):(bit[0-7]|u?int(?:8|16|32)|float32)$/;
const iv2Field = /^(program|number|result|tool:(0\d|1[0-6]):(status|raw))$/;
export function validScalar(protocol: Protocol, id: string, address: string) {
  if (protocol === 'ethercat') return validSdo(id, address);
  if (!/^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(id)) return false;
  if (protocol === 'keyence-iv2') return iv2Field.test(address);
  if (protocol === 'profinet-io' || protocol === 'profibus-dp') {
    const fields = /^(0|[1-9]\d{0,3}):(?:([1-9]\d{0,3}):)?(bit[0-7]|u?int(?:8|16|32)|float32)$/.exec(address);
    if (!fields) return false;
    const width = fields[3].endsWith('32') ? 4 : fields[3].endsWith('16') ? 2 : 1;
    return protocol === 'profinet-io'
      ? !!fields[2] && +fields[2] < 1440 && +fields[1] + width <= +fields[2]
      : !fields[2] && +fields[1] + width <= 244;
  }
  const fields = ioField.exec(address);
  if (protocol !== 'io-link' || !fields || +fields[1] > 255) return false;
  const width = fields[3].endsWith('32') ? 4 : fields[3].endsWith('16') ? 2 : 1;
  return +fields[2] + width <= 32;
}
export function scalarType(protocol: Protocol, address: string) {
  if (protocol === 'ethercat') return sdoValueType(address);
  if (protocol === 'keyence-iv2') return address === 'result' || address.endsWith(':status') ? 'string' : 'integer';
  if (address.includes(':bit')) return 'boolean';
  return address.endsWith(':float32') ? 'number' : 'integer';
}
