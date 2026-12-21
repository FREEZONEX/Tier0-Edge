import type { SourceDocument } from '@/apis/core-api/source-stream';
export const dpRates = [9600, 19200, 45450, 93750, 187500, 500000, 1500000, 3000000, 6000000, 12000000];
const mac = /^[a-f\d][02468ace](:[a-f\d]{2}){5}$/i;
const validMac = (v?: string) => v && mac.test(v) && v !== '00:00:00:00:00:00';
const inRange = (n: number | undefined, min: number, max: number) =>
  n !== undefined && Number.isInteger(n) && n >= min && n <= max;
export function monitorFieldIssues(doc: SourceDocument) {
  const issues: Record<string, string> = {};
  const pn = doc.protocol === 'profinet-io';
  const port = doc.endpoint.slice((doc.protocol + '://local/').length);
  if (
    !doc.endpoint.startsWith(doc.protocol + '://local/') ||
    !/^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$/.test(port) ||
    (pn && port.length > 15)
  )
    issues.endpoint = 'fieldHelp.endpoint.' + doc.protocol;
  const opts = doc.industrial ?? {};
  if (pn) {
    if (!validMac(opts.deviceMac)) issues.deviceMac = 'validation.monitorMac';
    if (!validMac(opts.controllerMac) || opts.deviceMac?.toLowerCase() === opts.controllerMac?.toLowerCase())
      issues.controllerMac = 'validation.monitorMac';
    if (!inRange(opts.frameIdentifier, 32768, 63487)) issues.frameIdentifier = 'validation.monitorFrame';
  } else {
    if (!inRange(opts.masterAddress, 0, 125)) issues.masterAddress = 'validation.monitorStation';
    if (!inRange(opts.slaveAddress, 0, 125) || opts.masterAddress === opts.slaveAddress)
      issues.slaveAddress = 'validation.monitorStation';
    if (!dpRates.includes(opts.baudRate ?? 0)) issues.baudRate = 'validation.monitorBaud';
  }
  if (!inRange(opts.inputBytes, pn ? 36 : 1, pn ? 1440 : 244))
    issues.inputBytes = pn ? 'validation.pnSize' : 'validation.dpSize';
  return issues;
}
